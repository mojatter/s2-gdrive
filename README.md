# s2-gdrive

A Google Drive backend for [s2](https://github.com/mojatter/s2). It stores objects in a Drive folder and implements the `s2.Storage` contract. Where Drive's model differs from s2's, the backend says so and refuses rather than guesses. It lives outside the s2 repository and is not one of the bundled backends. The design is recorded in [mojatter/s2#516](https://github.com/mojatter/s2/issues/516).

Drive works well as a modest backup target or source. It is not suited to bulk transfer: see [Request cost](#request-cost).

## Usage

### As a library

Importing the package registers the `gdrive` type:

```go
import (
	"encoding/json"

	"github.com/mojatter/s2"
	_ "github.com/mojatter/s2-gdrive"
)

strg, err := s2.NewStorage(ctx, s2.Config{
	Type:  "gdrive",
	Root:  "<folderID>/optional/prefix",
	Extra: json.RawMessage(`{"credentials_file": "/path/to/credentials.json"}`),
})
```

`Root` is the ID of the Drive folder the storage lives in (the last part of the folder's URL, or `root` for My Drive's root), optionally followed by `/prefix`. `NewStorage` checks that the folder exists and is a folder.

### As a server

s2-server picks its backends at build time, so this repository ships its own build of it with the `gdrive` backend added. It takes the same flags and variables:

```sh
go install github.com/mojatter/s2-gdrive/cmd/s2-gdrive-server@latest

S2_SERVER_TYPE=gdrive \
S2_SERVER_ROOT='<folderID>' \
S2_SERVER_EXTRA='{"credentials_file":"/path/to/credentials.json"}' \
s2-gdrive-server
```

### Settings

These go under `extra`. Unknown keys are rejected, so a misspelt one does not get silently ignored.

| Key | Meaning |
| --- | --- |
| `credentials_file` | A `service_account`, `authorized_user`, `impersonated_service_account` or `external_account` JSON file. Empty uses Application Default Credentials. |
| `subject` | The user a service account impersonates through domain-wide delegation. Requires a `service_account` file. |
| `permanent_delete` | `Delete` and `DeleteRecursive` delete files outright instead of moving them to the trash. |

### Authentication

Service accounts have no storage quota and cannot own files. A service account given a My Drive folder can read and update the files already there, but cannot create new ones. One of these setups works:

1. **Shared drive (Workspace).** A service account key, with the service account added as a member of the shared drive that holds the root folder.
2. **Domain-wide delegation (Workspace).** A service account key with `subject` set to the user whose Drive is used.
3. **Personal Drive.** An `authorized_user` file (client ID, client secret, refresh token) issued with the `https://www.googleapis.com/auth/drive` scope, for example by `gcloud auth application-default login --scopes=https://www.googleapis.com/auth/drive,https://www.googleapis.com/auth/cloud-platform` or by an OAuth client of your own. s2-gdrive only reads the file.

## How objects map to Drive

The `/`-separated segments of an object name map to nested folders under the root folder, and the last segment is a file: `a/b/c.txt` is the file `c.txt` in folder `b` in folder `a`. Every lookup walks the segments with one `files.list` per segment. Trashed items are never seen.

- **Metadata** is stored in the file's `appProperties`. **Content-Type** is the file's `mimeType`. **ETag** is the quoted `md5Checksum`.
- **Overwriting** an object uploads new content to the same file ID. **`Move`** is a single rename-and-reparent of the same ID, so no data is streamed and metadata is kept. **`Copy`** uses `files.copy`.
- **Directory markers** (names ending in `/`, as the AWS console writes them) are the folder itself, carrying `appProperties` that record the marker, its Content-Type and its metadata. A marker cannot hold a body; a `Put` with one is refused with `errors.ErrUnsupported`.
- **Empty folders go with their last object.** After a `Delete` or `Move`, any folder the operation left empty is removed, working upward and stopping at a folder that holds a marker, so a prefix disappears from listings as it does on S3. The configured root folder is never removed. A folder emptied by someone else outside s2 still lists as a common prefix.
- **Listing order** is produced in Go, because Drive cannot sort or filter by `name >`. Each folder is read completely and sorted, and a recursive listing walks folders depth-first, which is already in lexicographic order. A continuation token is simply the last key returned.

## Differences from other backends

- **Names are not unique on Drive.** If a folder holds more than one file, or more than one folder, under a name the backend needs to resolve, the operation fails with `gdrive.ErrDuplicate` and names the segment; it does not pick one. A file and a folder may share a name (`x` and `x/` on S3).
- **Single writer.** Drive has no create-if-absent, so creating a folder is a lookup followed by a create. Within one process, a lock per (parent, name) stops concurrent writes from creating duplicates. Two processes, or another app writing to the same folder, can still create duplicates; once that happens, every operation under the name fails until one of the duplicates is removed in Drive.
- **Conditional uploads.** A condition that already fails is reported as usual (`ErrPreconditionFailed`, or `ErrNotExist` for `IfMatch` on a missing object). A condition that holds cannot be kept true until the write lands, so the upload is refused with `errors.ErrUnsupported` and nothing is written. s2-server answers such a request with `501 NotImplemented`.
- **No `SignedURL`.** It returns `errors.ErrUnsupported`.
- **`Open` cannot detect changes.** It reads the file ID that `Get` or `List` returned. It does not return `ErrModified` if the object has since been replaced, and a file that has since been trashed can still be read. `s2test.TestStorageOpenSinceGet` is therefore not run.
- **Google Workspace files and shortcuts** (Docs, Sheets, …) have no stored bytes. `List` and `Exists` report them, with no ETag and the Workspace `mimeType`. `Get` and `Open` return `errors.ErrUnsupported`, which s2-server answers with `403 InvalidObjectState`. Writing, copying or moving onto their name is refused, so a document is never overwritten. Shortcuts are not followed.
- **Names s2 cannot express** (containing `/`, or exactly `.` or `..`) are skipped by listings and never matched.
- **Metadata limits.** Drive allows at most 30 `appProperties` per file and 124 bytes per key plus value. A write that exceeds either fails with `gdrive.ErrMetadataLimit`; nothing is truncated. For a marker, each key carries a 2-byte prefix and two entries are taken by the marker itself. `appProperties` are private to the OAuth client that wrote them, so a different client ID sees no metadata.
- **Content-Type.** An object written without one is stored as `application/octet-stream` (rather than leaving Drive to guess) and reads back as that.
- **Delete goes to the trash** unless `permanent_delete` is set. Trashed files count against quota until Drive purges them after 30 days. Only the owner of a file can trash it, so in a My Drive folder with several owners, deleting another user's file fails. This does not happen in a shared drive, where files are owned by the organization.
- **Multiple parents.** Older My Drive files can sit in several folders at once. Such a file is reachable under more than one s2 name, and deleting it under one name removes it under all of them.
- **Rate limits.** Requests rejected with `429`, or `403 rateLimitExceeded` / `userRateLimitExceeded`, are retried up to five times with truncated exponential backoff (1s doubling to 32s, plus jitter). Reads are also retried on `5xx`. Uploads with a body are not retried by the backend.

## Request cost

Without a folder-ID cache, every operation walks the path. A `Get` on `a/b/c/d.txt` costs 4 `files.list` requests plus 1 download, about 600 quota units at Drive's published costs. At the per-user limit of 325,000 units a minute, that is roughly 540 such reads a minute. Reading 10,000 objects at that depth takes about 19 minutes before download time. A recursive `List` reads every folder in the subtree completely, with one request per 1,000 entries.

## Testing

`go test ./...` runs the s2 conformance suite (`s2test`) against an in-memory model of Drive. The model covers IDs, parents, duplicate names, trash, `appProperties` and `mimeType`. It decodes the JSON the generated client would send, so the null entries used to remove metadata keys are tested as Drive receives them.

The model can only assume Drive's real behaviour. To check that behaviour, the same suite runs against a real Drive folder when these variables are set:

```sh
S2_GDRIVE_TEST_ROOT='<folderID>' \
S2_GDRIVE_TEST_EXTRA='{"credentials_file":"/path/to/credentials.json","permanent_delete":true}' \
go test -v -count=1 -run Integ ./...
```

Each run works in a new subfolder and removes it afterwards. The `Integration (real Drive)` workflow runs the suite on demand when the repository secrets `S2_GDRIVE_TEST_ROOT` and `S2_GDRIVE_TEST_CREDENTIALS` are set. `TestIntegNameCase` logs whether Drive's `name =` search term ignores case. Lookups compare names exactly either way.

## License

MIT
