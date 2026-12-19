// The Azure Files SDK memory-maps its upload buffers and builds only on these
// platforms; js/wasm in particular has no azfile driver.
//go:build linux || darwin || dragonfly || freebsd || openbsd || netbsd || solaris || aix || windows

package aznet

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/file"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/fileerror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/sas"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/service"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/share"
)

// MaxFileRangeSize is the maximum size of a single Put Range request (4 MiB).
const MaxFileRangeSize = 4 * 1024 * 1024

// fileRecordHeader is the length prefix written before every chunk. A file has
// no append operation and unwritten ranges read as zeros, so a zero prefix is
// how the reader tells "nothing written yet" from data.
const fileRecordHeader = 4

// MaxFileRecordSize is the largest chunk one Put Range carries with its prefix.
const MaxFileRecordSize = MaxFileRangeSize - fileRecordHeader

// Session files are created at fileInitialSize and grown by the writer; a
// range can only be written inside the file's current size.
const (
	fileInitialSize = 64 << 20
	fileGrowthStep  = 1 << 30
)

// MaxFileSize is the largest file Azure Files accepts (4 TiB), and so the most
// one direction of a session can carry.
const MaxFileSize int64 = 4 << 40

// maxFileBootstrapPayload bounds a handshake or token, which travels base64
// encoded in file metadata (8 KiB for all of a file's metadata).
const maxFileBootstrapPayload = 4096

const fileMetadataPayload = "payload"

func init() {
	RegisterFactory(fileDriverName, &fileFactory{})
}

type fileFactory struct{}

func (d *fileFactory) NewDriver(ep *Endpoint, cfg *Config) (Driver, error) {
	client, err := newFileClient(ep, cfg)
	if err != nil {
		return nil, err
	}

	if client != nil {
		for _, name := range []string{cfg.handshakeEndpoint, cfg.tokenEndpoint} {
			if _, err := client.CreateShare(cfg.ctx, name, nil); err != nil && !fileerror.HasCode(err, fileerror.ShareAlreadyExists) {
				// Azure holds a deleted share's name for a while; surface that as
				// the shared sentinel so callers can decide whether to wait.
				if fileerror.HasCode(err, fileerror.ShareBeingDeleted) {
					return nil, fmt.Errorf("%w: share %q: %w", ErrResourceBeingDeleted, name, err)
				}
				return nil, err
			}
		}
	}

	var hSAS, tSAS string
	if client == nil {
		hSAS, tSAS, _ = ep.ParseSAS(cfg)
	}

	hs, err := resolveShareClient(client, ep, cfg.handshakeEndpoint, hSAS, cfg)
	if err != nil {
		return nil, err
	}
	ts, err := resolveShareClient(client, ep, cfg.tokenEndpoint, tSAS, cfg)
	if err != nil {
		return nil, err
	}

	return &fileDriver{ep: ep, client: client, cfg: cfg, handshakeShare: hs, tokenShare: ts}, nil
}

func fileClientOptions(cfg *Config, ep *Endpoint) azcore.ClientOptions {
	return sdkClientOptions(fileDriverName, cfg, ep)
}

func resolveShareClient(client *service.Client, ep *Endpoint, name, sasToken string, cfg *Config) (*share.Client, error) {
	if client != nil && sasToken == "" {
		return client.NewShareClient(name), nil
	}
	c, err := share.NewClientWithNoCredential(ep.JoinURL(name, sasToken), &share.ClientOptions{ClientOptions: fileClientOptions(cfg, ep)})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrClientCreationFailed, err)
	}
	return c, nil
}

type fileDriver struct {
	ep     *Endpoint
	client *service.Client
	cfg    *Config

	handshakeShare, tokenShare *share.Client
}

// postFilePayload creates an empty file carrying msg in its metadata. Creating
// a file and writing its content are two requests; metadata makes the entry
// appear complete in one.
func postFilePayload(ctx context.Context, s *share.Client, name string, msg []byte) error {
	if len(msg) > maxFileBootstrapPayload {
		return fmt.Errorf("file bootstrap payload of %d bytes: %w", len(msg), ErrBufferLimit)
	}
	encoded := base64.StdEncoding.EncodeToString(msg)
	_, err := s.NewRootDirectoryClient().NewFileClient(name).Create(ctx, 0, &file.CreateOptions{
		Metadata: map[string]*string{fileMetadataPayload: &encoded},
	})
	return err
}

// getFilePayload returns the payload of a bootstrap file. found is false when
// the file does not exist; an undecodable payload is returned empty.
func getFilePayload(ctx context.Context, s *share.Client, name string) (payload []byte, found bool, err error) {
	resp, err := s.NewRootDirectoryClient().NewFileClient(name).GetProperties(ctx, nil)
	if err != nil {
		if fileerror.HasCode(err, fileerror.ResourceNotFound) || fileStatus(err) == http.StatusNotFound {
			return nil, false, nil
		}
		return nil, false, err
	}
	// Metadata arrives as response headers, whose names Go canonicalizes.
	for key, value := range resp.Metadata {
		if value != nil && strings.EqualFold(key, fileMetadataPayload) {
			payload, _ = base64.StdEncoding.DecodeString(*value)
		}
	}
	return payload, true, nil
}

func fileStatus(err error) int {
	var respErr *azcore.ResponseError
	if errors.As(err, &respErr) {
		return respErr.StatusCode
	}
	return 0
}

func (p *fileDriver) PostHandshake(ctx context.Context, connID string, msg []byte) error {
	return postFilePayload(ctx, p.handshakeShare, connID, msg)
}

// GetHandshakes lists the handshake share and reads each file's metadata; a
// listing does not include it.
func (p *fileDriver) GetHandshakes(ctx context.Context) ([]Handshake, error) {
	pager := p.handshakeShare.NewRootDirectoryClient().NewListFilesAndDirectoriesPager(nil)
	var handshakes []Handshake
	for pager.More() {
		resp, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		if resp.Segment == nil {
			continue
		}
		for _, item := range resp.Segment.Files {
			if item == nil || item.Name == nil {
				continue
			}
			payload, found, err := getFilePayload(ctx, p.handshakeShare, *item.Name)
			if err != nil {
				return nil, err
			}
			if !found {
				continue // deleted since the listing
			}
			// A file without a decodable payload is still returned, with an
			// empty one, so the listener deletes it instead of listing it on
			// every poll.
			handshakes = append(handshakes, Handshake{ID: *item.Name, Payload: payload})
		}
	}
	return handshakes, nil
}

func (p *fileDriver) DeleteHandshake(ctx context.Context, id string) error {
	_, err := p.handshakeShare.NewRootDirectoryClient().NewFileClient(id).Delete(ctx, nil)
	return err
}

func (p *fileDriver) PostToken(ctx context.Context, connID string, msg []byte) error {
	return postFilePayload(ctx, p.tokenShare, connID, msg)
}

func (p *fileDriver) GetToken(ctx context.Context, connID string) ([]byte, error) {
	payload, found, err := getFilePayload(ctx, p.tokenShare, connID)
	if err != nil {
		return nil, err
	}
	if !found || len(payload) == 0 {
		return nil, ErrNoData
	}
	return payload, nil
}

func (p *fileDriver) DeleteToken(ctx context.Context, connID string) error {
	_, err := p.tokenShare.NewRootDirectoryClient().NewFileClient(connID).Delete(ctx, nil)
	return err
}

// makeSAS signs a share SAS, or a file SAS when filePath is set.
func (p *fileDriver) makeSAS(shareName, filePath, permissions string, duration time.Duration) (string, error) {
	start, end := p.cfg.sasTimes(duration)
	protocol := sas.ProtocolHTTPSandHTTP
	if p.ep.URL.Scheme == "https" {
		protocol = sas.ProtocolHTTPS
	}
	sv := sas.SignatureValues{
		Protocol: protocol, ShareName: shareName, FilePath: filePath,
		Permissions: permissions, StartTime: start, ExpiryTime: end,
	}
	cred, err := service.NewSharedKeyCredential(p.ep.Account, p.ep.Key)
	if err != nil {
		return "", err
	}
	sasToken, err := sv.SignWithSharedKey(cred)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(sasToken.Encode(), "?"), nil
}

func (p *fileDriver) CreateBootstrapTokens() (string, string, error) {
	return p.CreateBootstrapTokensFor(p.cfg.sasExpiry)
}

func (p *fileDriver) CreateBootstrapTokensFor(duration time.Duration) (string, string, error) {
	if err := validateCredentialDuration(duration); err != nil {
		return "", "", err
	}
	if p.ep.Account == "" || p.ep.Key == "" {
		return "", "", ErrSASGenerationFailed
	}

	hSAS, err := p.makeSAS(p.cfg.handshakeEndpoint, "", (&sas.SharePermissions{Create: true, Write: true}).String(), duration)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrSASGenerationFailed, err)
	}
	tSAS, err := p.makeSAS(p.cfg.tokenEndpoint, "", (&sas.SharePermissions{Read: true}).String(), duration)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrSASGenerationFailed, err)
	}
	return hSAS, tSAS, nil
}

// CreateSession creates the session share and both of its files, so a dialed
// connection never polls a file that does not exist yet. The initiator gets a
// write-only SAS for the request file and a read-only SAS for the response file.
func (p *fileDriver) CreateSession(ctx context.Context, connID string) (SessionTokens, error) {
	if _, err := p.client.CreateShare(ctx, connID, nil); err != nil && !fileerror.HasCode(err, fileerror.ShareAlreadyExists) {
		return SessionTokens{}, fmt.Errorf("create session share: %w", err)
	}
	root := p.client.NewShareClient(connID).NewRootDirectoryClient()
	for _, name := range []string{p.cfg.reqPrefix, p.cfg.resPrefix} {
		// Creating a file again resets it; no data exists before the tokens
		// are issued, so a retried acquisition is harmless.
		if _, err := root.NewFileClient(name).Create(ctx, fileInitialSize, nil); err != nil {
			return SessionTokens{}, fmt.Errorf("create session file %s: %w", name, err)
		}
	}
	reqSAS, err := p.makeSAS(connID, p.cfg.reqPrefix, (&sas.FilePermissions{Write: true}).String(), p.cfg.sessionDuration)
	if err != nil {
		return SessionTokens{}, fmt.Errorf("%w: %v", ErrSASGenerationFailed, err)
	}
	resSAS, err := p.makeSAS(connID, p.cfg.resPrefix, (&sas.FilePermissions{Read: true}).String(), p.cfg.sessionDuration)
	if err != nil {
		return SessionTokens{}, fmt.Errorf("%w: %v", ErrSASGenerationFailed, err)
	}
	return issuedSessionTokens(reqSAS, resSAS)
}

func (p *fileDriver) NewTransport(_ context.Context, connID string, tokens SessionTokens, isInitiator bool) (Transport, error) {
	t := &fileTransport{connID: connID, cfg: p.cfg, ep: p.ep, txSize: fileInitialSize}
	if !isInitiator {
		root := p.client.NewShareClient(connID).NewRootDirectoryClient()
		t.txName, t.rxName = p.cfg.resPrefix, p.cfg.reqPrefix
		t.tx, t.rx = root.NewFileClient(t.txName), root.NewFileClient(t.rxName)
		return t, nil
	}
	t.txName, t.rxName = p.cfg.reqPrefix, p.cfg.resPrefix
	var err error
	if t.tx, err = p.sessionFileClient(connID, t.txName, tokens.Req); err != nil {
		return nil, err
	}
	if t.rx, err = p.sessionFileClient(connID, t.rxName, tokens.Res); err != nil {
		return nil, err
	}
	return t, nil
}

func (p *fileDriver) sessionFileClient(connID, name, sasToken string) (*file.Client, error) {
	c, err := file.NewClientWithNoCredential(p.ep.JoinURL(connID+"/"+name, sasToken), &file.ClientOptions{ClientOptions: fileClientOptions(p.cfg, p.ep)})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrClientCreationFailed, err)
	}
	return c, nil
}

func (p *fileDriver) CleanupBootstrap(ctx context.Context) error {
	if p.client == nil {
		return nil
	}
	_, a := p.client.DeleteShare(ctx, p.cfg.handshakeEndpoint, nil)
	_, b := p.client.DeleteShare(ctx, p.cfg.tokenEndpoint, nil)
	return errors.Join(missingDelete(a), missingDelete(b))
}

func (p *fileDriver) CleanupSession(ctx context.Context, connID string) error {
	if p.client == nil {
		return nil
	}
	_, err := p.client.DeleteShare(ctx, connID, nil)
	return missingDelete(err)
}

// fileTransport writes each chunk as one record, [4B length BE][chunk], at the
// next offset of the transmit file and reads records in order from the receive
// file. The peer's records are never rewritten, so a range that has been read
// stays valid.
type fileTransport struct {
	tx, rx *file.Client
	cfg    *Config
	ep     *Endpoint

	connID         string
	txName, rxName string
	txOffset       int64 // where the next record is written
	txSize         int64 // current size of the transmit file
	rxOffset       int64 // next unread byte of the receive file
	rxRemain       int64 // unread bytes of the record at rxOffset; 0 at a prefix
	// HTTP calls serialize only their own direction; TX and RX use distinct files.
	txMu, rxMu sync.Mutex
	rxNext     uint32 // length of the record at rxOffset, read ahead; 0 if unknown
}

// fileRecord streams a record without copying the chunk: the length prefix,
// then the caller's data. The SDK seeks it to size the request and to rewind
// before a retry.
type fileRecord struct {
	data   io.ReadSeeker
	pos    int64
	size   int64 // prefix included
	header [fileRecordHeader]byte
}

func (r *fileRecord) Read(p []byte) (int, error) {
	if r.pos < fileRecordHeader {
		n := copy(p, r.header[r.pos:])
		r.pos += int64(n)
		return n, nil
	}
	n, err := r.data.Read(p)
	r.pos += int64(n)
	return n, err
}

func (r *fileRecord) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += r.pos
	case io.SeekEnd:
		offset += r.size
	}
	if offset < 0 {
		return 0, errors.New("file record: negative seek position")
	}
	if _, err := r.data.Seek(max(0, offset-fileRecordHeader), io.SeekStart); err != nil {
		return 0, err
	}
	r.pos = offset
	return offset, nil
}

func (r *fileRecord) Close() error { return nil }

// WriteRaw writes the record at txOffset. Rewriting a range with the same
// bytes leaves the file unchanged, so a resend after an uncertain outcome is
// idempotent without a precondition. seq is unused; the offset is the key.
func (t *fileTransport) WriteRaw(ctx context.Context, _ uint64, data io.ReadSeeker) error {
	t.txMu.Lock()
	defer t.txMu.Unlock()

	n, err := data.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = data.Seek(0, io.SeekStart)
	}
	if err != nil {
		return fmt.Errorf("size file write: %w", err)
	}
	if n == 0 {
		return nil // a zero prefix would read as "nothing written"
	}
	if n > MaxFileRecordSize {
		return ErrBufferLimit
	}
	end := t.txOffset + fileRecordHeader + n
	if end > MaxFileSize {
		return fmt.Errorf("session file exhausted: %w", ErrBufferLimit)
	}
	if end > t.txSize {
		// Resizing to an absolute size is idempotent as well.
		size := min(MaxFileSize, max(end, t.txSize+min(t.txSize, fileGrowthStep)))
		if _, err := t.tx.Resize(ctx, size, nil); err != nil {
			return fmt.Errorf("grow session file: %w", err)
		}
		t.txSize = size
	}
	record := &fileRecord{data: data, size: fileRecordHeader + n}
	binary.BigEndian.PutUint32(record.header[:], uint32(n))
	if _, err := t.tx.UploadRange(ctx, t.txOffset, record, nil); err != nil {
		return err
	}
	t.txOffset = end
	return nil
}

func (t *fileTransport) ReadRaw(ctx context.Context) (io.ReadCloser, error) {
	return t.ReadRawLimit(ctx, t.MaxRawSize())
}

// ReadRawLimit returns at most limit bytes of the current record. An empty
// poll costs one 4-byte request. A request that reaches the end of a record
// also fetches the next prefix, so a stream of records costs one request each.
func (t *fileTransport) ReadRawLimit(ctx context.Context, limit int) (io.ReadCloser, error) {
	if limit <= 0 {
		return nil, ErrBufferLimit
	}
	t.rxMu.Lock()
	defer t.rxMu.Unlock()

	if t.rxRemain == 0 {
		if t.rxNext == 0 {
			next, err := t.readPrefix(ctx)
			if err != nil {
				return nil, err
			}
			t.rxNext = next
		}
		if t.rxNext > MaxFileRecordSize {
			return nil, fmt.Errorf("file record of %d bytes at offset %d: %w", t.rxNext, t.rxOffset, ErrBufferLimit)
		}
		t.rxRemain, t.rxNext = int64(t.rxNext), 0
		t.rxOffset += fileRecordHeader
	}

	count := min(int64(limit), t.rxRemain, int64(max(1, t.cfg.limits().Pending/2)))
	fetch := count
	whole := count == t.rxRemain
	if whole {
		fetch += fileRecordHeader
	}
	resp, err := t.rx.DownloadStream(ctx, &file.DownloadStreamOptions{Range: file.HTTPRange{Offset: t.rxOffset, Count: fetch}})
	if err != nil {
		return nil, fileSessionGone(err)
	}
	return &fileReadBody{body: resp.Body, transport: t, remain: count, peek: whole}, nil
}

// readPrefix reads the length prefix at rxOffset. Caller holds rxMu.
func (t *fileTransport) readPrefix(ctx context.Context) (uint32, error) {
	resp, err := t.rx.DownloadStream(ctx, &file.DownloadStreamOptions{Range: file.HTTPRange{Offset: t.rxOffset, Count: fileRecordHeader}})
	if err != nil {
		// The writer has not grown the file this far yet.
		if fileStatus(err) == http.StatusRequestedRangeNotSatisfiable {
			return 0, ErrNoData
		}
		return 0, fileSessionGone(err)
	}
	defer resp.Body.Close()
	var prefix [fileRecordHeader]byte
	if _, err := io.ReadFull(resp.Body, prefix[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, ErrNoData // the file ends inside the prefix
		}
		return 0, fmt.Errorf("read file record prefix: %w", err)
	}
	next := binary.BigEndian.Uint32(prefix[:])
	if next == 0 {
		return 0, ErrNoData
	}
	return next, nil
}

// fileSessionGone marks a read against a deleted share or file: the session's
// storage is gone, so nothing will ever arrive.
func fileSessionGone(err error) error {
	if fileStatus(err) == http.StatusNotFound || fileerror.HasCode(err, fileerror.ShareBeingDeleted) {
		return fmt.Errorf("%w: %w", ErrSessionGone, err)
	}
	return err
}

// The connection retains every returned byte, including n > 0 with an error.
// Commit only those bytes so a later poll resumes interrupted ciphertext.
type fileReadBody struct {
	body      io.ReadCloser
	transport *fileTransport
	remain    int64 // record bytes this response still owes
	peek      bool  // the next record's prefix follows the record bytes
}

func (b *fileReadBody) Read(p []byte) (int, error) {
	if b.remain == 0 {
		return 0, b.finish()
	}
	if int64(len(p)) > b.remain {
		p = p[:b.remain]
	}
	n, err := b.body.Read(p)
	b.remain -= int64(n)
	b.transport.rxMu.Lock()
	b.transport.rxOffset += int64(n)
	b.transport.rxRemain -= int64(n)
	b.transport.rxMu.Unlock()
	if b.remain == 0 {
		if err == nil || err == io.EOF {
			err = b.finish()
		}
	} else if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// finish reads the next record's prefix when the response carries it. A
// nonzero prefix means that record is written; anything else stays unknown.
func (b *fileReadBody) finish() error {
	if b.peek {
		b.peek = false
		var prefix [fileRecordHeader]byte
		if _, err := io.ReadFull(b.body, prefix[:]); err == nil {
			b.transport.rxMu.Lock()
			b.transport.rxNext = binary.BigEndian.Uint32(prefix[:])
			b.transport.rxMu.Unlock()
		}
	}
	return io.EOF
}

func (b *fileReadBody) Close() error { return b.body.Close() }

func (t *fileTransport) Close() error    { return nil }
func (t *fileTransport) MaxRawSize() int { return MaxFileRecordSize }
func (t *fileTransport) LocalAddr() net.Addr {
	return ServiceAddr{fileDriverName, t.ep.ServiceURL(), t.connID + "/" + t.rxName}
}
func (t *fileTransport) RemoteAddr() net.Addr {
	return ServiceAddr{fileDriverName, t.ep.ServiceURL(), t.connID + "/" + t.txName}
}

func newFileClient(ep *Endpoint, cfg *Config) (*service.Client, error) {
	if ep.Account != "" && ep.Key != "" {
		cred, err := service.NewSharedKeyCredential(ep.Account, ep.Key)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrClientCreationFailed, err)
		}
		c, err := service.NewClientWithSharedKeyCredential(ep.ServiceURL(), cred, &service.ClientOptions{ClientOptions: fileClientOptions(cfg, ep)})
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrClientCreationFailed, err)
		}
		return c, nil
	}
	return nil, nil
}
