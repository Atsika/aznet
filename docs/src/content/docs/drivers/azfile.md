---
title: Azure Files Driver
description: Length-prefixed records in ranged files, with a SAS per direction.
---

`azfile` uses one session share holding a request file and a response file. The initiator writes the request file and reads the response file; the listener uses the opposite direction. It talks to the Azure Files REST endpoint (`ACCOUNT.file.core.windows.net`), not SMB.

:::caution
Azurite does not implement Azure Files, so this driver cannot be exercised locally. Its tests run against an in-memory model of the REST API, and the opt-in `TestLiveFileSession` is the only check against the real service. It has passed against a real account; run it against your own account before relying on the driver. See [validation](/guides/validation#azure-files).
:::

## Data path

A file has no append operation and its unwritten ranges read as zeros. Each sealed chunk is therefore written as one record, a 4-byte big-endian length followed by the chunk, in a single Put Range at the next offset. A zero length is how the reader tells "nothing written yet" from data.

Rewriting a range with the same bytes leaves the file unchanged, so resending a chunk after an uncertain outcome needs no precondition. The core retains the identical sealed chunk until completion, and the transmit offset advances only after a confirmed write.

A range can only be written inside the file's current size. Session files start at 64 MiB; the writer doubles the size, by at most 1 GiB at a time, before a record that would not fit. A read past the end of the file is an empty poll.

An empty poll costs one 4-byte ranged read. A read that reaches the end of a record also fetches the next record's length, so a stream of records costs one request each. The receive offset advances only by bytes actually read, including bytes returned alongside an error.

A read that finds the share or file missing fails with `aznet.ErrSessionGone`, because the listener has deleted the session and nothing further can arrive. Data the dialed side had not yet read is lost with the share, so delivery-sensitive exchanges still need the half-close pattern in [closing ownership](/reference/api#closing-and-resource-ownership).

Independent transmit and receive locks allow writes to progress while a download is waiting, and the reverse.

## Limits

The sealed-chunk ceiling is **4 MiB minus the 4-byte length** (`MaxFileRecordSize`), the most one Put Range carries. The application MTU is smaller and also respects configured write/retry limits.

There is no rotation. One direction of a session can carry up to the largest file Azure Files accepts, 4 TiB (`MaxFileSize`); a write beyond it fails. Records are not reclaimed while the session lives; the share is deleted when the accepted connection closes.

File implements `ReadRawLimit`: ranged reads respect the remaining receive allowance and may stop inside an encrypted chunk, whose unread suffix is fetched later. See the [driver contract](/guides/developing-drivers).

Handshakes and tokens travel base64-encoded in the metadata of empty files, so an entry appears complete in one request. A payload is limited to 4,096 bytes. Listing handshakes costs one request for the listing plus one per pending handshake.

## Deployment and authorization

Use a standard general-purpose v2 account, where shares are billed for the data they hold. Every session creates and deletes a share. On provisioned accounts (Premium FileStorage, provisioned v2) each share is billed for its provisioned size and the number of shares is limited, which makes one share per session costly.

Share soft delete, enabled by default on new accounts, keeps each deleted session share for the retention period. Disable it or shorten the retention on an account used for aznet.

The session credential is two file SAS tokens: Write on the request file and Read on the response file. The initiator cannot read what it sent, write the response file, list the share or delete anything. Accepted-connection teardown owns session-share deletion. Shared bootstrap shares require separate administrator cleanup.

The driver is not available on js/wasm: the Azure Files SDK does not build there.

See [security](/core-concepts/security), [cost](/drivers/cost), and [closing ownership](/reference/api#closing-and-resource-ownership).
