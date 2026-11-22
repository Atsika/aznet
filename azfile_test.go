//go:build linux || darwin || dragonfly || freebsd || openbsd || netbsd || solaris || aix || windows

package aznet

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/file"
	"github.com/google/uuid"
)

// fakeFiles is an in-memory Azure Files REST endpoint, path-style like
// Azurite (/account/share/file). It models what the driver relies on: shares,
// fixed-size sparse files, ranged writes and reads, metadata, and the
// permission a SAS must carry for each operation.
type fakeFiles struct {
	shares   map[string]map[string]*fakeFile
	hook     func(r *http.Request) (status int, code string) // injected failure when status != 0
	requests []string                                        // "METHOD path?comp" of every request
	denied   []string
	mu       sync.Mutex
}

type fakeFile struct {
	meta map[string]string
	data []byte // written prefix; the rest of size reads as zeros
	size int64
}

func newFakeFiles(t *testing.T) (*fakeFiles, *url.URL) {
	t.Helper()
	f := &fakeFiles{shares: map[string]map[string]*fakeFile{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL + "/account")
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("account", "dGVzdC1rZXk=")
	return f, u
}

func fakeFilesError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("x-ms-error-code", code)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<Error><Code>%s</Code><Message>fake</Message></Error>`, code)
}

func fakeFilesRange(r *http.Request) (start, end int64, ok bool) {
	for key, values := range r.Header {
		if strings.EqualFold(key, "x-ms-range") && len(values) > 0 {
			_, err := fmt.Sscanf(values[0], "bytes=%d-%d", &start, &end)
			return start, end, err == nil
		}
	}
	return 0, 0, false
}

func (f *fakeFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/account/"), "/", 2)
	shareName, fileName := parts[0], ""
	if len(parts) == 2 {
		fileName = parts[1]
	}
	op := r.Method + " " + r.URL.Path
	if comp := q.Get("comp"); comp != "" {
		op += "?" + comp
	}
	f.requests = append(f.requests, op)
	if f.hook != nil {
		if status, code := f.hook(r); status != 0 {
			fakeFilesError(w, status, code)
			return
		}
	}

	// A request without the account key must present a SAS scoped to the
	// share ("s") or to exactly this file ("f") with the operation's permission.
	need := "r"
	switch {
	case q.Get("comp") == "list":
		need = "l"
	case r.Method == http.MethodDelete:
		need = "d"
	case r.Method == http.MethodPut && q.Get("comp") == "":
		need = "c"
	case r.Method == http.MethodPut:
		need = "w"
	}
	if r.Header.Get("Authorization") == "" {
		scoped := q.Get("sr") == "s" || (q.Get("sr") == "f" && fileName != "")
		if q.Get("sig") == "" || !scoped || !strings.Contains(q.Get("sp"), need) {
			f.denied = append(f.denied, op+" needs "+need+" has "+q.Get("sp"))
			fakeFilesError(w, http.StatusForbidden, "AuthorizationPermissionMismatch")
			return
		}
	}

	files, exists := f.shares[shareName]
	if q.Get("restype") == "share" {
		switch r.Method {
		case http.MethodPut:
			if exists {
				fakeFilesError(w, http.StatusConflict, "ShareAlreadyExists")
				return
			}
			f.shares[shareName] = map[string]*fakeFile{}
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			if !exists {
				fakeFilesError(w, http.StatusNotFound, "ShareNotFound")
				return
			}
			delete(f.shares, shareName)
			w.WriteHeader(http.StatusAccepted)
		}
		return
	}
	if !exists {
		fakeFilesError(w, http.StatusNotFound, "ShareNotFound")
		return
	}
	if q.Get("comp") == "list" {
		names := make([]string, 0, len(files))
		for name := range files {
			names = append(names, name)
		}
		sort.Strings(names)
		var b strings.Builder
		fmt.Fprintf(&b, `<?xml version="1.0" encoding="utf-8"?><EnumerationResults ShareName=%q DirectoryPath=""><Entries>`, shareName)
		for _, name := range names {
			fmt.Fprintf(&b, `<File><Name>%s</Name><Properties><Content-Length>%d</Content-Length></Properties></File>`, name, files[name].size)
		}
		b.WriteString(`</Entries><NextMarker /></EnumerationResults>`)
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, b.String())
		return
	}

	target := files[fileName]
	if r.Method == http.MethodPut && q.Get("comp") == "" {
		size, _ := strconv.ParseInt(r.Header.Get("x-ms-content-length"), 10, 64)
		created := &fakeFile{size: size, meta: map[string]string{}}
		for key, values := range r.Header {
			if len(key) > len("x-ms-meta-") && strings.EqualFold(key[:len("x-ms-meta-")], "x-ms-meta-") {
				created.meta[strings.ToLower(key[len("x-ms-meta-"):])] = values[0]
			}
		}
		files[fileName] = created
		w.WriteHeader(http.StatusCreated)
		return
	}
	if target == nil {
		fakeFilesError(w, http.StatusNotFound, "ResourceNotFound")
		return
	}
	switch {
	case r.Method == http.MethodPut && q.Get("comp") == "properties":
		size, err := strconv.ParseInt(r.Header.Get("x-ms-content-length"), 10, 64)
		if err == nil {
			target.size = size
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut && q.Get("comp") == "range":
		start, end, ok := fakeFilesRange(r)
		body, _ := io.ReadAll(r.Body)
		if !ok || end >= target.size || end-start+1 != int64(len(body)) || len(body) > MaxFileRangeSize {
			fakeFilesError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
			return
		}
		if int64(len(target.data)) <= end {
			target.data = append(target.data, make([]byte, end+1-int64(len(target.data)))...)
		}
		copy(target.data[start:], body)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodHead:
		for key, value := range target.meta {
			w.Header().Set("x-ms-meta-"+key, value)
		}
		w.Header().Set("Content-Length", strconv.FormatInt(target.size, 10))
		w.Header().Set("x-ms-type", "File")
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet:
		start, end, ok := fakeFilesRange(r)
		if !ok {
			start, end = 0, target.size-1
		}
		if start >= target.size {
			fakeFilesError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
			return
		}
		end = min(end, target.size-1)
		out := make([]byte, end+1-start)
		if start < int64(len(target.data)) {
			copy(out, target.data[start:])
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(out)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(out)
	case r.Method == http.MethodDelete:
		delete(files, fileName)
		w.WriteHeader(http.StatusAccepted)
	}
}

func (f *fakeFiles) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, op := range f.requests {
		if strings.HasPrefix(op, prefix) {
			n++
		}
	}
	return n
}

// fileTestTransports returns both ends of one session over the fake, with the
// initiator restricted to its session SAS.
func fileTestTransports(t *testing.T, opts ...Option) (*fakeFiles, Driver, string, *fileTransport, *fileTransport) {
	t.Helper()
	fake, u := newFakeFiles(t)
	cfg := applyConfig(append([]Option{WithPing(0)}, opts...))
	t.Cleanup(cfg.cancel)
	factory, _ := lookupFactory(fileDriverName)
	driver, err := factory.NewDriver(NewEndpoint(u), cfg)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	tokens, err := driver.CreateSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	server, err := driver.NewTransport(context.Background(), id, tokens, false)
	if err != nil {
		t.Fatal(err)
	}
	client, err := driver.NewTransport(context.Background(), id, tokens, true)
	if err != nil {
		t.Fatal(err)
	}
	return fake, driver, id, client.(*fileTransport), server.(*fileTransport)
}

func readFileRaw(t *testing.T, tr *fileTransport, limit int) ([]byte, error) {
	t.Helper()
	body, err := tr.ReadRawLimit(context.Background(), limit)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(body)
}

// A full session through the real SDK: bootstrap over share SAS, data over the
// two file SAS, in both directions and across more than one record.
func TestFileEndToEnd(t *testing.T) {
	fake, u := newFakeFiles(t)
	fileEcho(t, u.String(), 9<<20) // three records each way
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.denied) != 0 {
		t.Fatalf("requests exceeded their SAS: %v", fake.denied)
	}
}

// fileEcho listens at address, dials the connection string and echoes size
// random bytes through the session.
func fileEcho(t *testing.T, address string, size int, opts ...Option) {
	t.Helper()
	opts = append([]Option{WithPing(0)}, opts...)
	listener, err := Listen(fileDriverName, address, opts...)
	if err != nil {
		t.Fatalf("listen: %s", fileTestError(err))
	}
	defer listener.Close()
	dialAddress, err := listener.(*Listener).ConnectionString()
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := url.Parse(address); u != nil {
		if key, _ := u.User.Password(); key != "" && strings.Contains(dialAddress, key) {
			t.Fatal("connection string carries the account key")
		}
	}

	payload := make([]byte, size)
	rand.Read(payload)
	accepted := make(chan error, 1)
	read := make(chan struct{}) // closing deletes the session; wait for the echo to be read
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			accepted <- err
			return
		}
		defer conn.Close()
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, got); err != nil {
			accepted <- err
			return
		}
		_, err = conn.Write(got)
		<-read
		accepted <- err
	}()

	conn, err := Dial(fileDriverName, dialAddress, opts...)
	if err != nil {
		t.Fatalf("dial: %s", fileTestError(err))
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Minute))
	echoed := make([]byte, len(payload))
	_, err = conn.Write(payload)
	if err == nil {
		_, err = io.ReadFull(conn, echoed)
	}
	close(read)
	if err != nil {
		t.Fatalf("echo: %s", fileTestError(err))
	}
	if !bytes.Equal(echoed, payload) {
		t.Fatal("echo changed the payload")
	}
	if err := <-accepted; err != nil {
		t.Fatalf("accepted side: %s", fileTestError(err))
	}
}

// SDK errors may contain credential-bearing request URLs. Never print them.
func fileTestError(err error) string {
	var response *azcore.ResponseError
	if errors.As(err, &response) {
		return fmt.Sprintf("%T status=%d code=%s", err, response.StatusCode, response.ErrorCode)
	}
	return fmt.Sprintf("error type %T", err)
}

// TestLiveFileSession is opt-in, like TestLiveBootstrapDeletionWindow:
// AZNET_LIVE_CONFIG names a JSON configuration whose "listeners" include an
// "azfile" entry. Azurite does not implement Azure Files, so this is the only test
// of the driver against the real service. It uses UUID-named bootstrap shares
// and removes them.
func TestLiveFileSession(t *testing.T) {
	path := os.Getenv("AZNET_LIVE_CONFIG")
	if path == "" {
		t.Skip("set AZNET_LIVE_CONFIG to explicitly enable live Azure resource operations")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("cannot read live configuration")
	}
	var config struct {
		Listeners []struct {
			Driver  string `json:"driver"`
			Address string `json:"address"`
			Account string `json:"storage_account"`
			Key     string `json:"storage_account_key"`
		} `json:"listeners"`
	}
	if json.Unmarshal(raw, &config) != nil {
		t.Fatal("invalid live configuration")
	}
	var address string
	for _, c := range config.Listeners {
		u, err := url.Parse(c.Address)
		if err == nil && c.Driver == fileDriverName && u.Scheme == "https" && isAzureHost(u.Hostname()) && c.Account != "" && c.Key != "" {
			u.User = url.UserPassword(c.Account, c.Key)
			u.RawQuery, u.Path = "", ""
			address = u.String()
			break
		}
	}
	if address == "" {
		t.Skip("no live account-key configuration for azfile")
	}
	prefix := "aznetfile" + strings.ReplaceAll(uuid.NewString(), "-", "")
	handshake, token := prefix+"h", prefix+"t"
	t.Logf("isolated bootstrap shares: %s, %s", handshake, token)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		u, _ := url.Parse(address)
		client, err := newFileClient(NewEndpoint(u), nil)
		if err != nil {
			t.Errorf("cleanup client: %s", fileTestError(err))
			return
		}
		for _, name := range []string{handshake, token} {
			if _, err := client.DeleteShare(ctx, name, nil); missingDelete(err) != nil {
				t.Errorf("cleanup %s: %s", name, fileTestError(err))
			}
		}
	})
	// More than the initial file size, so the session also grows its files.
	fileEcho(t, address, fileInitialSize+(1<<20), WithEndpoints(handshake, token))
}

// Closing the accepted connection deletes the session share, and the dialed
// side then reports the session as gone instead of polling forever.
func TestFileDeletedSessionIsTerminal(t *testing.T) {
	fake, driver, id, client, _ := fileTestTransports(t)
	if _, err := client.ReadRaw(context.Background()); !errors.Is(err, ErrNoData) {
		t.Fatalf("live session: %v", err)
	}
	if err := driver.CleanupSession(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ReadRaw(context.Background()); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("deleted session: %v", err)
	}
	if err := driver.CleanupSession(context.Background(), id); err != nil {
		t.Fatalf("second cleanup: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if _, ok := fake.shares[id]; ok {
		t.Fatal("session share survived cleanup")
	}
}

// The initiator may only write the request file and read the response file.
func TestFileSessionSASIsPerDirection(t *testing.T) {
	fake, _, _, client, _ := fileTestTransports(t)
	if _, err := client.rx.UploadRange(context.Background(), 0, &fileRecord{data: bytes.NewReader([]byte{1}), size: 5}, nil); fileStatus(err) != http.StatusForbidden {
		t.Fatalf("write to the response file: %v", err)
	}
	if _, err := client.tx.DownloadStream(context.Background(), &file.DownloadStreamOptions{Range: file.HTTPRange{Count: 4}}); fileStatus(err) != http.StatusForbidden {
		t.Fatalf("read of the request file: %v", err)
	}
	if _, err := client.tx.Delete(context.Background(), nil); fileStatus(err) != http.StatusForbidden {
		t.Fatalf("delete of the request file: %v", err)
	}
	if len(fake.denied) != 3 {
		t.Fatalf("denied = %v", fake.denied)
	}
}

// An uncertain write is resent at the same offset with the same bytes; the
// receiver must see the record once.
func TestFileResendIsIdempotent(t *testing.T) {
	fake, _, _, client, server := fileTestTransports(t)
	lose := true
	fake.hook = func(r *http.Request) (int, string) {
		if r.URL.Query().Get("comp") == "range" && lose {
			lose = false
			return http.StatusForbidden, "AuthorizationFailure" // not retried by the SDK
		}
		return 0, ""
	}
	first, second := []byte("first chunk"), []byte("second")
	if err := client.WriteRaw(context.Background(), 0, bytes.NewReader(first)); err == nil {
		t.Fatal("expected the injected failure")
	}
	if client.txOffset != 0 {
		t.Fatal("failed write advanced the offset")
	}
	// The same record landing twice, as when only the response was lost.
	for range 2 {
		client.txOffset = 0
		if err := client.WriteRaw(context.Background(), 0, bytes.NewReader(first)); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.WriteRaw(context.Background(), 1, bytes.NewReader(second)); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]byte{first, second} {
		got, err := readFileRaw(t, server, MaxFileRecordSize)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("read %q, %v; want %q", got, err, want)
		}
	}
	if _, err := readFileRaw(t, server, MaxFileRecordSize); !errors.Is(err, ErrNoData) {
		t.Fatalf("after the last record: %v", err)
	}
}

// A record is written inside the file's size, so the writer grows the file
// first; the reader treats the end of the file as an empty poll.
func TestFileGrowsBeforeWritingPastTheEnd(t *testing.T) {
	fake, _, id, client, server := fileTestTransports(t)
	fake.mu.Lock()
	fake.shares[id]["req"].size = 8
	fake.mu.Unlock()
	client.txSize = 8

	if _, err := readFileRaw(t, server, 100); !errors.Is(err, ErrNoData) {
		t.Fatalf("empty file: %v", err)
	}
	chunk := bytes.Repeat([]byte{7}, 4) // record ends exactly at the file's end
	if err := client.WriteRaw(context.Background(), 0, bytes.NewReader(chunk)); err != nil {
		t.Fatal(err)
	}
	if fake.count("PUT /account/"+id+"/req?properties") != 0 {
		t.Fatal("resized a file the record fits in")
	}
	if got, err := readFileRaw(t, server, 100); err != nil || !bytes.Equal(got, chunk) {
		t.Fatalf("read %v, %v", got, err)
	}
	if _, err := readFileRaw(t, server, 100); !errors.Is(err, ErrNoData) {
		t.Fatalf("prefix past the end of the file: %v", err)
	}

	big := bytes.Repeat([]byte{9}, 1000)
	if err := client.WriteRaw(context.Background(), 1, bytes.NewReader(big)); err != nil {
		t.Fatal(err)
	}
	if fake.count("PUT /account/"+id+"/req?properties") != 1 || client.txSize < 8+fileRecordHeader+1000 {
		t.Fatalf("growth: size %d", client.txSize)
	}
	if got, err := readFileRaw(t, server, 4096); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}

	client.txOffset = MaxFileSize - 8
	if err := client.WriteRaw(context.Background(), 2, bytes.NewReader(big)); !errors.Is(err, ErrBufferLimit) {
		t.Fatalf("write past the largest file: %v", err)
	}
}

// A response is bounded by the caller's limit and the next call resumes inside
// the record. Records read whole cost one request each after the first prefix.
func TestFileReadLimitAndReadAhead(t *testing.T) {
	fake, _, id, client, server := fileTestTransports(t)
	records := [][]byte{bytes.Repeat([]byte{1}, 1000), bytes.Repeat([]byte{2}, 10), bytes.Repeat([]byte{3}, 300)}
	for i, record := range records {
		if err := client.WriteRaw(context.Background(), uint64(i), bytes.NewReader(record)); err != nil {
			t.Fatal(err)
		}
	}
	gets := func() int { return fake.count("GET /account/" + id + "/req") }

	var first []byte
	for _, limit := range []int{400, 400, 400} {
		part, err := readFileRaw(t, server, limit)
		if err != nil || len(part) > limit {
			t.Fatalf("limited read: %d bytes, %v", len(part), err)
		}
		first = append(first, part...)
	}
	if !bytes.Equal(first, records[0]) {
		t.Fatal("resumed reads changed the record")
	}
	if got := gets(); got != 4 { // prefix + three ranges
		t.Fatalf("requests for the first record = %d", got)
	}
	for _, want := range records[1:] {
		got, err := readFileRaw(t, server, MaxFileRecordSize)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("read %d bytes, %v", len(got), err)
		}
	}
	if got := gets(); got != 6 { // read-ahead: no prefix requests
		t.Fatalf("requests after three records = %d", got)
	}
	if _, err := readFileRaw(t, server, MaxFileRecordSize); !errors.Is(err, ErrNoData) {
		t.Fatalf("empty poll: %v", err)
	}
	if got := gets(); got != 7 {
		t.Fatalf("an empty poll cost %d requests", got-6)
	}
	if _, err := server.ReadRawLimit(context.Background(), 0); !errors.Is(err, ErrBufferLimit) {
		t.Fatalf("no allowance: %v", err)
	}
}

// A body that fails mid-record commits only the bytes it delivered.
func TestFileReadInterruptedBodyResumes(t *testing.T) {
	record := bytes.Repeat([]byte{5}, 100)
	stored := binary.BigEndian.AppendUint32(nil, uint32(len(record)))
	stored = append(append(stored, record...), 0, 0, 0, 0)
	interrupt := true
	client, err := file.NewClientWithNoCredential("https://read.invalid/session/res", &file.ClientOptions{ClientOptions: azcore.ClientOptions{
		Retry: policy.RetryOptions{MaxRetries: -1},
		Transport: rotationHTTP(func(r *http.Request) (*http.Response, error) {
			start, end, _ := fakeFilesRange(r)
			out := stored[start:min(end+1, int64(len(stored)))]
			var body io.Reader = bytes.NewReader(out)
			if interrupt && len(out) > fileRecordHeader {
				interrupt = false
				body = io.MultiReader(bytes.NewReader(out[:30]), errorReader{io.ErrUnexpectedEOF})
			}
			return &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Length": {strconv.Itoa(len(out))}}, ContentLength: int64(len(out)), Body: io.NopCloser(body), Request: r}, nil
		}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	tr := &fileTransport{rx: client, cfg: applyConfig(nil)}
	defer tr.cfg.cancel()
	part, err := readFileRaw(t, tr, MaxFileRecordSize)
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(part) != 30 {
		t.Fatalf("interrupted read: %d bytes, %v", len(part), err)
	}
	rest, err := readFileRaw(t, tr, MaxFileRecordSize)
	if err != nil || !bytes.Equal(append(part, rest...), record) {
		t.Fatalf("resumed read: %d bytes, %v", len(rest), err)
	}
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

// The record wrapper must rewind and report its size the way the SDK asks.
func TestFileRecordSeeks(t *testing.T) {
	record := &fileRecord{data: bytes.NewReader([]byte("abcdef")), size: fileRecordHeader + 6}
	binary.BigEndian.PutUint32(record.header[:], 6)
	want := append([]byte{0, 0, 0, 6}, "abcdef"...)
	if size, err := record.Seek(0, io.SeekEnd); err != nil || size != int64(len(want)) {
		t.Fatalf("size %d, %v", size, err)
	}
	for _, start := range []int64{0, 2, 4, 7} {
		if _, err := record.Seek(start, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(record)
		if err != nil || !bytes.Equal(got, want[start:]) {
			t.Fatalf("from %d: %q, %v", start, got, err)
		}
	}
	if _, err := record.Seek(-1, io.SeekStart); err == nil {
		t.Fatal("negative position accepted")
	}
}

// Bootstrap entries travel in metadata: an entry without a decodable payload
// is still listed so the listener can delete it, and oversized ones are refused.
func TestFileBootstrapPayloads(t *testing.T) {
	fake, u := newFakeFiles(t)
	cfg := applyConfig(nil)
	defer cfg.cancel()
	factory, _ := lookupFactory(fileDriverName)
	driver, err := factory.NewDriver(NewEndpoint(u), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := driver.PostHandshake(ctx, "good", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.shares["handshake"]["bad"] = &fakeFile{meta: map[string]string{"payload": "%%%"}}
	fake.shares["handshake"]["bare"] = &fakeFile{}
	fake.mu.Unlock()
	handshakes, err := driver.GetHandshakes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, h := range handshakes {
		got[h.ID] = string(h.Payload)
	}
	if len(got) != 3 || got["good"] != "\x01\x02\x03" || got["bad"] != "" || got["bare"] != "" {
		t.Fatalf("handshakes = %q", got)
	}
	for id := range got {
		if err := driver.DeleteHandshake(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if handshakes, err := driver.GetHandshakes(ctx); err != nil || len(handshakes) != 0 {
		t.Fatalf("after deletion: %v, %v", handshakes, err)
	}

	if _, err := driver.GetToken(ctx, "session"); !errors.Is(err, ErrNoData) {
		t.Fatalf("missing token: %v", err)
	}
	if err := driver.PostToken(ctx, "session", []byte("token")); err != nil {
		t.Fatal(err)
	}
	if token, err := driver.GetToken(ctx, "session"); err != nil || string(token) != "token" {
		t.Fatalf("token = %q, %v", token, err)
	}
	if err := driver.PostToken(ctx, "large", make([]byte, maxFileBootstrapPayload+1)); !errors.Is(err, ErrBufferLimit) {
		t.Fatalf("oversized token: %v", err)
	}
}
