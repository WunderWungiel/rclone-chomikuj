# Chomikuj.pl rclone Backend Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A native rclone backend `chomikuj` so that `rclone ls/copy/sync/mount/move/delete/mkdir/about chomikuj:` work against a Chomikuj.pl account.

**Architecture:** A Go package `backend/chomikuj` written against rclone's backend interfaces (`fs.Fs`, `fs.Object`, plus optional features), talking to the **mobile JSON API v3** (`https://mobile.chomikuj.pl/api/v3`) — the same API the official Android app and Dejniel's *Chomikuj-Magic* use. It is built **out-of-tree**: this repo has its own `main.go`, which imports `rclone/cmd`, `rclone/backend/all` and our backend, so `go build` produces a full `rclone` binary with every stock backend plus `chomikuj`. The code follows upstream conventions so it can later be submitted as a PR to `rclone/rclone` with no changes.

**Tech Stack:** Go 1.27 (installed), `github.com/rclone/rclone v1.76.0` (`lib/rest`, `lib/pacer`, `lib/dircache`, `lib/encoder`, `fstest/fstests`), `net/http/httptest` for unit tests.

**Spec:** This document; the "Research findings" section below stands in for the spec. Reference sources (read-only), cloned into the session scratchpad:
- `Dejniel/Chomikuj-Magic-Downloader-Uploader`: `chomikuj/api_mobile.py`, `upload_worker.py`, `download_reader_mobile.py`, `base_account_folder.py`, `common_runtime.py`, `name_policy.py`
- `plintx/ChomikDownloader`: `chomyk.py` (legacy SOAP `ChomikBoxService`, download only)

---

## Research findings (the de-facto spec)

### Protocol: mobile API v3 (primary)
| Item | Value |
|---|---|
| Base URL | `https://mobile.chomikuj.pl` |
| User-Agent | `android/3.8.4 (python; python)` (any `android/x.y.z (...)` UA seems accepted; make it a config option) |
| Signing | header `Token: md5hex( (pathAndQuery + body + SECRET)[1:] )`, where `SECRET = "wzrwYua$.DSe8suk!` + "`" + `'2"` (that is, the characters ``wzrwYua$.DSe8suk!`'2``), `pathAndQuery` starts with `/`, so `[1:]` drops the leading slash. `body` is the exact JSON bytes sent (compact, no HTML escaping, non-ASCII characters as UTF-8), or empty. Measured: the server checks the Token against the UTF-8 characters, so signing a body with `\uXXXX` escapes for non-ASCII (Python's `json.dumps` default, which the reference client sends) gets 403 "Request token is invalid". |
| Auth | `POST /api/v3/account/login` `{"AccountName","Password"}` → `{ApiKey, AccountId, AccountName}`; afterwards every call sends header `Api-Key: <ApiKey>` |
| Errors | non-2xx; JSON body `{"Code":int,"Message":str}`. `401`+`Code 2` = account password required, `401`+`Code 12` = folder password required. Cloudflare challenge = HTML body / `cf-mitigated: challenge` header. |

Endpoints needed (request → response fields actually used by the reference code):
| Operation | Call | Notes |
|---|---|---|
| List folder | `GET /api/v3/folders?Parent=<id>&page=<n>` (optional leading `AccountId=` for other users) | → `Folders[] {Id, Name}`, `Files[] {FileId, FileName, FileType, ...}`, `IsNextPageAvailable`, `Owner`, `ParentId`. Root = `0`. Display name = `FileName` + `"."+FileType` unless already suffixed. Stop paging on empty page **or** `!IsNextPageAvailable`. |
| Create folder | `POST /api/v3/folders/create` `{"FolderName","ParentId":"<str>"}` | → `FolderId` (may be absent: then re-list the parent and find by name) |
| Rename folder | `POST /api/v3/folders/changeName` `{"FolderId":"<str>","FolderName"}` | |
| Rename file | `POST /api/v3/files/changeName` `{"FileId":<int>,"FileName"}` | **cannot change the extension** |
| Move | `POST /api/v3/files/move` `{"SourceFolderId":"<str>","TargetFolderId":"<str>","Files":[int],"Folders":[int]}` | works for files and folders |
| Delete | `POST /api/v3/files/delete` `{"Files":[int],"Folders":[int]}` | |
| Download URL | `GET /api/v3/files/download?fileId=<id>` | → `{FileUrl, Code, Message}`; `Code` 0 = ok, 604/605 = unavailable. `FileUrl` is a plain HTTP URL that honours `Range:` |
| Upload: start/resume | `POST /api/v3/files/upload/partialUpload` `{"Name","Size":<int>,"FolderId":"<str>","Hash":"<crc32 lowercase hex, no padding>"}` | → `{Url, Chunk (bytes already on server), UploadCompleted}` |
| Upload: chunk | `POST <Url>` multipart, field `files[]`, `filename="<name with ?*:<>/\"\\ → _>"`, header `File-Range: <start>-<end>` (end exclusive), chunk 524288 B | `206` = continue, `200` = done, `408` = re-query partialUpload & resume, `409` conflict, `410` expired, `500` server error |
| Account / quota | `GET /api/v3/account/info`, `GET /api/v3/account/transfer` | used for `About` |

Signature test vectors (computed from the reference algorithm; pin them in tests):
- `/api/v3/account/info`, empty body → `22dbb80e516477793934fa0add1b8929`
- `/api/v3/account/login`, body `{"AccountName":"a","Password":"b"}` → `aad620459d9baab0e5541d1159fdb0a8`
- `/api/v3/folders?Parent=0&page=1`, empty body → `0787e3152ed29acc0c0f94eb8e0c76f8`

### Protocol: SOAP `box.chomikuj.pl/services/ChomikBoxService.svc` (secondary, not in v1)
Legacy ChomikBox API (MD5 password hash `Auth`, `Download` with `agreementInfo`/transfer cost). Both references use it only for downloading **other users'** files that the mobile API hides. Out of scope for v1; see Phase 2.

### Measured on the real API (the former unknowns, settled by the probe)
1. **Listing fields:** `Size` is in KiB, rounded down (a 1048576-byte file lists `1024`; 1000 and 12 bytes list `0`). No dates, no hash. The exact byte size comes only from a ranged download: `files/download` gives `FileUrl`, and `GET <FileUrl>` with `Range: bytes=10-19` answers `206` with `Content-Range: bytes 10-19/1048576`. `HEAD <FileUrl>` answers `404`.
2. **API key / errors:** an invalid Api-Key answers `401` `{"Message":"Unauthorized","Code":0}`; the backend logs in again on it. (Whether a key expires by itself was not measured.)
3. **Delete is permanent:** no trash folder appears. Deleting a folder deletes its contents.
4. **Duplicate names:** same-name uploads are renamed by the server, never deduplicated, even with identical content (`one`, `one(1)`, `one(2)`, all `FileType "bin"`). `files/changeName` sets `FileName` literally and keeps `FileType`. A trailing period is stripped (`dot.` lists as `FileName "dot"`, `FileType ""`).
5. **Upload answer:** the final chunk answers `200` `{"IsSuccess":true,"FileId":<id>}`; earlier chunks answer `206` with an empty body.
6. **Download quota:** downloading your own files is free: a full 2 MiB download left `account/transfer` → `Transfer` unchanged (51200 KiB before and after).
7. **Maximum file size:** `partialUpload` accepted `Size` = 4 TiB, so there is no up-front limit.
8. **Zero-byte uploads work:** `partialUpload` with `Size` 0, one chunk with `File-Range: 0-0`, and a normal final answer `{"IsSuccess":true,"FileId":<id>}`; the file is listed.

## Global Constraints

- Module path: `github.com/wunderwungiel/rclone-chomikuj` (change if the user prefers another). Backend package `backend/chomikuj`, registered as rclone type **`chomikuj`**.
- Pin `github.com/rclone/rclone v1.76.0` in `go.mod`.
- Use rclone's own libraries (`lib/rest`, `lib/pacer`, `lib/dircache`, `lib/encoder`, `fs/config/obscure`) and no other third-party HTTP or JSON libs, so the package can go upstream unchanged.
- The password is stored with `IsPassword: true` (obscured); never log it or the `Api-Key` (redact at `--dump headers`).
- The signed `pathAndQuery` must be **byte-identical** to the request sent. Build the query string once, sign it, and send that string; don't let `rest`/`url.Values` reorder it after signing.
- Unit tests make no network calls (`httptest` only). Integration tests run only with `-remote TestChomikuj:` against a dedicated **throwaway test account**.
- All Go files: `gofmt`, `go vet ./...`, `golangci-lint run` clean (rclone's lint config).

## Review Focus

1. **Name round-tripping:** names with `? * : < > " \ /`, leading/trailing spaces, Polish diacritics in NFD vs NFC, and case-only differences (the server compares case-insensitively). Expected: what you upload lists back under the same rclone name, and `sync` doesn't re-upload forever. Pinned by `TestEncodingRoundTrip` (Task 4) plus `rclone test info` (Task 9).
2. **Extension-changing rename:** `rclone moveto a.txt a.md`. Expected: it works, falling back to server-side move plus copy-and-delete when `changeName` can't change the extension, and never silently produces `a.txt`. Pinned by `TestMoveChangesExtension` (Task 7).
3. **Streaming upload of unknown size** (`rclone rcat`, `mount` writes): the API needs size and CRC32 up front. Expected: the data is spooled to a temp file and uploaded correctly, with no truncated file. Pinned by `TestPutUnknownSize` (Task 6).
4. **Interrupted/408 upload resume:** expected to resume from `Chunk` and not restart or duplicate. Pinned by `TestUploadResumesAfter408` (Task 6).
5. **Paginated large folders (>1 page) and the empty-page terminator:** expected: every entry is listed exactly once. Pinned by `TestListPaginates` (Task 4).

---

## File structure

```
go.mod / go.sum
main.go                                  # custom rclone binary: rclone + chomikuj
backend/chomikuj/
  api/types.go                           # JSON request/response structs (from Task 3 fixtures)
  api/sign.go                            # Token signing
  api/sign_test.go
  chomikuj.go                            # registration, Options, Fs, NewFs, dircache glue, List, Mkdir, Rmdir, Purge, Move, DirMove, About
  client.go                              # signed call wrapper, login/relogin, error mapping, pacer
  object.go                              # Object: metadata, Open, Update, Remove
  upload.go                              # partialUpload + chunk loop, CRC32, spooling
  chomikuj_internal_test.go              # httptest fake server + unit tests
  chomikuj_test.go                       # fstests integration entry
  testdata/*.json                        # sanitized real responses captured in Task 3
cmd/chomikuj-probe/main.go               # one-off tool that captures API fixtures (Task 3)
docs/chomikuj.md                         # user docs in rclone docs format
```

---

### Task 1: Module scaffold and custom rclone binary

**Files:** Create `go.mod`, `main.go`, `backend/chomikuj/chomikuj.go` (registration stub only), `.gitignore` (`/rclone`, `/testdata-raw/`)

**Interfaces:**
- Produces: `chomikuj.Options` struct and `fs.Register(&fs.RegInfo{Name: "chomikuj", ...})` in `init()`.

- [ ] **Step 1:** `go mod init github.com/wunderwungiel/rclone-chomikuj && go get github.com/rclone/rclone@v1.76.0`
- [ ] **Step 2:** `main.go`: copy upstream `rclone.go` from the v1.76.0 tag verbatim (it blank-imports `backend/all` and `cmd/all` and calls `cmd.Main()`), then add `_ "github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj"`.
- [ ] **Step 3:** Register options in `chomikuj.go`:
  - `username` (required), `password` (required, `IsPassword: true`, `Sensitive: true`)
  - `user_agent` (advanced, default `android/3.8.4 (rclone; go)`)
  - `chunk_size` (advanced, `fs.SizeSuffix`, default `512Ki`)
  - `encoding` (advanced, `config.OptionEncoding`; default from Task 9, initially `encoder.Base | encoder.EncodeWin | encoder.EncodeBackSlash | encoder.EncodeInvalidUtf8 | encoder.EncodeLeftSpace | encoder.EncodeRightSpace`)
  - `root_folder_id` (advanced, default `"0"`)
  - `NewFs` returns `errors.New("not implemented")` for now.
- [ ] **Step 4:** Verify: `go build -o rclone . && ./rclone help backend chomikuj` lists the options; `./rclone config create t chomikuj username=x password=y` writes an obscured password.
- [ ] **Step 5:** Commit `feat: scaffold chomikuj rclone backend and custom binary`.

### Task 2: Request signing and the low-level client

**Files:** Create `backend/chomikuj/api/sign.go`, `api/sign_test.go`, `backend/chomikuj/client.go`; Test `chomikuj_internal_test.go`

**Interfaces:**
- Produces:
  - `api.Sign(pathAndQuery string, body []byte) string`
  - `api.Error struct { Status int; Code int; Message string }` implementing `error`; `api.ErrCloudflare` sentinel.
  - `(f *Fs) call(ctx context.Context, method, path string, query [][2]string, in, out any) (*http.Response, error)`: builds the ordered query string, marshals `in` compactly, signs, sets `Token`/`Api-Key`/`User-Agent`, runs through `f.pacer`, decodes `out`.
  - `(f *Fs) login(ctx) error`, which fills `f.apiKey`, `f.accountID`, `f.accountName`.
  - `shouldRetry(ctx, resp, err) (bool, error)`: retry on `fserrors.ShouldRetry`, HTTP 429/5xx/408. On `401` without Code 2/12, re-login once and retry. Cloudflare → `fserrors.NoRetryError` with a clear message.

- [ ] **Step 1: Failing tests:** `TestSignVectors` asserts the three vectors from Research findings. `TestCallSignsExactQuery` uses an httptest server that recomputes `Sign(r.URL.RequestURI(), body)` and compares it with the `Token` header for a call with query `[["AccountId","5"],["Parent","0"],["page","2"]]`. `TestCallRelogsOn401` has the server return 401 `{}` once, then accept; assert exactly 2 logins and a successful result. `TestCloudflareNotRetried` serves an HTML `Just a moment` page and asserts `errors.Is(err, api.ErrCloudflare)` and 1 request.
- [ ] **Step 2:** `go test ./backend/chomikuj/...` → FAIL (undefined).
- [ ] **Step 3:** Implement. Use `lib/rest.Client` with `Opts.Path` + `Opts.Parameters` **not used**; instead set `Opts.Path = path + "?" + qs` with `RootURL` so the signed string is what is sent. `Body` = pre-marshalled bytes. Pacer: `pacer.NewDefault(pacer.MinSleep(10ms), pacer.MaxSleep(2s), pacer.DecayConstant(2))`.
- [ ] **Step 4:** Tests PASS.
- [ ] **Step 5:** Commit `feat(chomikuj): signed API client with relogin and retry`.

### Task 3: Capture real API fixtures (needs a test account; human runs it)

**Files:** Create `cmd/chomikuj-probe/main.go`, `backend/chomikuj/testdata/*.json`, `backend/chomikuj/api/types.go`

**Interfaces:**
- Consumes: `Fs.call`, `Fs.login` (export a small `NewClient(username, password)` helper for the probe if needed)
- Produces (names fixed, fields filled from fixtures): `api.LoginResponse`, `api.FolderListing{Folders []Folder; Files []File; IsNextPageAvailable bool; ParentId ...}`, `api.Folder{Id int64; Name string}`, `api.File{FileId int64; FileName, FileType string; Size int64; <date field(s)>; <hash field if any>}`, `api.CreateFolderResponse{FolderId}`, `api.DownloadResponse{FileUrl string; Code int; Message string}`, `api.PartialUploadRequest/Response{Url string; Chunk int64; UploadCompleted bool}`, `api.TransferInfo` (About fields).

- [ ] **Step 1:** The probe reads `CHOMIKUJ_LOGIN`/`CHOMIKUJ_PASSWORD` from the environment and, inside a fresh `rclone-probe-<timestamp>` folder: logs in; lists root; creates a folder; uploads a 0-byte file, a 1 MiB file, and a 1 MiB file a second time with the same name (unknown #4); lists; asks for a download URL and does a `Range: bytes=10-19` GET; renames a file with and without an extension change; moves a file; deletes (unknown #3: check root for a trash folder afterwards); calls `account/info` and `account/transfer`. Every raw response goes to `testdata-raw/` (git-ignored).
- [ ] **Step 2:** The human runs `go run ./cmd/chomikuj-probe` once and reviews the output.
- [ ] **Step 3:** Sanitize (ApiKey, AccountId, e-mail, URLs → placeholders), copy into `backend/chomikuj/testdata/`, and write the answers to Unknowns 1–7 into the "Research findings" section of this plan.
- [ ] **Step 4:** Write `api/types.go` from the fixtures; `TestDecodeFixtures` unmarshals every fixture with `DisallowUnknownFields` **off** and asserts the key fields are non-zero.
- [ ] **Step 5:** Commit `feat(chomikuj): API types from captured fixtures`.

> **Decision gate:** if Unknown #1 shows **no size field** in listings, stop and redesign `List` (it would need a per-file info call). Report this to the user before continuing.

### Task 4: Fs, directory cache, listing, NewObject

**Files:** Modify `chomikuj.go`; Create `object.go`; Test `chomikuj_internal_test.go`

**Interfaces:**
- Consumes: Task 2 `call`, Task 3 types.
- Produces:
  - `type Fs struct { name, root string; opt Options; features *fs.Features; srv *rest.Client; pacer *fs.Pacer; dirCache *dircache.DirCache; apiKey, accountID string; ... }`
  - `NewFs(ctx, name, root string, m configmap.Mapper) (fs.Fs, error)`, which handles root pointing at a file (return `fs.ErrorIsFile` with the parent as root, standard pattern).
  - `(f *Fs) FindLeaf(ctx, pathID, leaf string) (string, bool, error)`, `(f *Fs) CreateDir(ctx, pathID, leaf string) (string, error)` for `dircache`.
  - `(f *Fs) listAll(ctx, dirID string, fn func(item listItem) (stop bool)) error`, which pages until `!IsNextPageAvailable` or an empty page.
  - `type Object struct { fs *Fs; remote string; id int64; parentID string; size int64; modTime time.Time; crc32 string }`, `(f *Fs) newObjectWithInfo(ctx, remote string, info *api.File) (fs.Object, error)`.
  - `fileDisplayName(f *api.File) string` (Name + "." + Type unless already suffixed, case-insensitively).
  - Features: `CaseInsensitive: true`, `CanHaveEmptyDirectories: true`, `ReadMimeType: false`, `DuplicateFiles`: set from Unknown #4.
  - `Precision()`: `fs.ModTimeNotSupported` unless Task 3 found a usable modified date. If it did, return `time.Second`, and `SetModTime` still returns `fs.ErrorCantSetModTime`.
  - `Hashes()`: `hash.Set(hash.CRC32)` if listings expose CRC32, else `hash.Set(hash.None)`.

- [ ] **Step 1: Failing tests** against the fake server (seeded from `testdata`):
  - `TestListPaginates`: 3 pages (2 non-empty plus a final page with `IsNextPageAvailable:false`). The listing has 5 unique entries, with no duplicates.
  - `TestFileDisplayName`: `{FileName:"a",FileType:"txt"}`→`a.txt`, `{FileName:"a.TXT",FileType:"txt"}`→`a.TXT`, `{FileName:"Makefile",FileType:""}`→`Makefile`.
  - `TestEncodingRoundTrip`: `f.opt.Enc.FromStandardName("a?b*:c")` sent to the server comes back from the listing as `a?b*:c`.
  - `TestNewObjectNotFound`: returns `fs.ErrorObjectNotFound`; a directory name returns `fs.ErrorIsDir`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. Then manually run `./rclone lsf -R TestChomikuj:` against the real account.
- [ ] **Step 5:** Commit `feat(chomikuj): listing, dircache and NewObject`.

### Task 5: Download (Open)

**Files:** Modify `object.go`; Test `chomikuj_internal_test.go`

**Interfaces:**
- Produces: `(o *Object) Open(ctx, options ...fs.OpenOption) (io.ReadCloser, error)`

- [ ] **Step 1: Failing tests:** `TestOpenRange` asserts that `Open` with `&fs.RangeOption{Start:10,End:19}` sends `Range: bytes=10-19` to the `FileUrl` host and returns 10 bytes. `TestOpenUnavailable` asserts that `Code:604` gives an error matching `fs.ErrorObjectNotFound`-style text "file unavailable", with no retry.
- [ ] **Step 2–4:** Implement: fetch `FileUrl` per `Open` call (never cache it, because it can expire) and GET it with `fs.OpenOptionAddHTTPHeaders`. On `Code` 605 with no URL, wrap the error as `fserrors.NoRetryError`. Run FAIL, then PASS.
- [ ] **Step 5:** Commit `feat(chomikuj): download with range support`.

### Task 6: Upload (Put, PutStream, Update)

**Files:** Create `upload.go`; Modify `chomikuj.go`, `object.go`; Test `chomikuj_internal_test.go`

**Interfaces:**
- Produces:
  - `(f *Fs) Put(ctx, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error)`
  - `(f *Fs) PutStream(...)`, the same as Put (Feature `PutStream`)
  - `(o *Object) Update(ctx, in, src, options...) error`
  - `(f *Fs) upload(ctx context.Context, in io.Reader, leaf, dirID string, size int64, crc string) (*api.File, error)`
  - `spool(ctx, in io.Reader) (file *os.File, size int64, crc string, err error)`: copies to a temp file under `config.GetCacheDir()` (or `os.CreateTemp("")`), hashing CRC32 while it writes.

- [ ] **Step 1: Failing tests:**
  - `TestUploadChunks`: a 1.2 MiB body with chunk size 512 KiB produces 3 chunk POSTs with `File-Range` `0-524288`, `524288-1048576`, `1048576-1258291`, and multipart field name `files[]`. The fake server answers `206`, `206`, `200`.
  - `TestUploadResumesAfter408`: the server answers 408 on the 2nd chunk, then `partialUpload` returns `Chunk:524288`. The next POST starts at `524288`, and the total partialUpload calls are 2.
  - `TestUploadAlreadyComplete`: `UploadCompleted:true` produces zero chunk POSTs.
  - `TestPutUnknownSize`: `src.Size() == -1`, so the reader is spooled and the server receives the correct `Size` and CRC32 (`hash.CRC32` of the body, lowercase hex, no zero-padding, to match `format(crc, "x")`).
  - `TestCRCFormat`: the CRC32 of `"a"` is `e8b7be43`. Also feed bytes whose CRC32 has a leading-zero byte and assert there is no padding.
  - `TestUpdateReplaces`: after `Update`, the listing holds exactly one file with the new size and the old file ID has been deleted.
- [ ] **Step 2:** FAIL.
- [ ] **Step 3:** Implement:
  - Size and CRC are needed up front. If `src.Size() >= 0` and `src.Hash(ctx, hash.CRC32)` is non-empty, stream directly. Otherwise spool (local sources give CRC32 cheaply).
  - Directly streamed input can't be re-read after a 408 or timeout. Allow resume only for an `io.ReaderAt`/spooled source. For a direct stream, wrap `in` in `readers.NewRepeatableReaderBuffer` per chunk, so a chunk can be re-sent.
  - Each chunk goes through the pacer and resumes per the status table (206/200/408/409/410/500).
  - After `200`, find the new file: re-list `dirID` and match name + size, preferring the highest `FileId`.
  - `Update` = upload under the same name, then delete the old `FileId` if the new ID differs. If Task 3 showed same-name uploads are deduplicated rather than duplicated, delete first and then upload, and document the risk.
- [ ] **Step 4:** PASS, then manually: `./rclone copy ./big.iso TestChomikuj:t/ -P` and `echo hi | ./rclone rcat TestChomikuj:t/x.txt`.
- [ ] **Step 5:** Commit `feat(chomikuj): chunked resumable upload`.

### Task 7: Mutations (Remove, Mkdir, Rmdir, Purge, Move, DirMove)

**Files:** Modify `chomikuj.go`, `object.go`; Test `chomikuj_internal_test.go`

**Interfaces:**
- Produces: `(o *Object) Remove(ctx) error`, `(f *Fs) Mkdir/Rmdir(ctx, dir string) error`, `(f *Fs) Purge(ctx, dir) error`, `(f *Fs) Move(ctx, src fs.Object, remote string) (fs.Object, error)`, `(f *Fs) DirMove(ctx, src fs.Fs, srcRemote, dstRemote string) error`, and helpers `(f *Fs) moveItems(ctx, srcDirID, dstDirID string, files, folders []int64) error`, `(f *Fs) renameFile(ctx, id int64, newLeaf string) error`, `(f *Fs) renameFolder(ctx, id, newLeaf string) error`.

- [ ] **Step 1: Failing tests:**
  - `TestRmdirNotEmpty` → `fs.ErrorDirectoryNotEmpty`, and no delete call is sent.
  - `TestPurgeDeletesFolder` → exactly one `files/delete` with `Folders:[id]`.
  - `TestMoveSameDirRename` → only `files/changeName` is called, with `FileName` = the new stem (no extension).
  - `TestMoveChangesExtension`: `a.txt`→`b.md` returns `fs.ErrorCantMove` (rclone then falls back to copy and delete). No API mutation happens.
  - `TestMoveOtherDir` → `files/move` with string folder IDs and int file IDs, then a rename only if the leaf changed.
  - `TestDirMove` → `files/move` with `Folders:[id]`, then `folders/changeName` if the leaf changed. If the destination exists → `fs.ErrorDirExists`.
- [ ] **Step 2–4:** Implement, then run FAIL and PASS. When the source is another `*Fs`, require the same `username`; otherwise return `fs.ErrorCantMove`/`fs.ErrorCantDirMove`. After every mutation call `dirCache.FlushDir` or `Put` as appropriate. If Task 3 showed that delete goes to trash, add an option `hard_delete` (bool, default false) plus `CleanUp` if a purge-trash endpoint is found.
- [ ] **Step 5:** Commit `feat(chomikuj): delete, mkdir, rmdir, purge, move, dirmove`.

### Task 8: About and the remaining Fs methods

**Files:** Modify `chomikuj.go`; Test `chomikuj_internal_test.go`

**Interfaces:** Produces `(f *Fs) About(ctx) (*fs.Usage, error)`. It maps account/transfer fields: transfer balance → `Free` (bytes). If storage used/total exist, map them to `Used`/`Total`, and leave everything else `nil`. It also produces `(o *Object) SetModTime` → `fs.ErrorCantSetModTime`, `Storable() true`, `ID() string` (Feature `IDer`), and `String()`.

- [ ] Steps: `TestAbout` against the fixture, then FAIL, implement, PASS, and commit `feat(chomikuj): about and object metadata`.

### Task 9: Integration test suite, encoding and docs

**Files:** Create `backend/chomikuj/chomikuj_test.go`, `docs/chomikuj.md`, `README.md`; Modify the default `encoding` in `chomikuj.go`

- [ ] **Step 1:** `chomikuj_test.go`:
  ```go
  func TestIntegration(t *testing.T) {
      fstests.Run(t, &fstests.Opt{RemoteName: "TestChomikuj:", NilObject: (*chomikuj.Object)(nil)})
  }
  ```
- [ ] **Step 2:** Configure the throwaway account as remote `TestChomikuj` and run `go test ./backend/chomikuj -remote TestChomikuj: -v -timeout 60m`. Fix failures until the suite passes; skips are allowed only where a Feature is legitimately absent.
- [ ] **Step 3:** Run `./rclone test info --all --write-json info.json TestChomikuj:` and set the default `encoding` from its "characters that need encoding" result. Re-run `TestEncodingRoundTrip` and the integration suite.
- [ ] **Step 4:** Run `go run github.com/rclone/rclone/fstest/test_all -backends chomikuj` (or the equivalent `-remotes`) to confirm.
- [ ] **Step 5:** Write `docs/chomikuj.md` in upstream's backend-docs layout: configuration walkthrough, modification times (not supported), hashes, restricted characters (generated table), limitations (rename cannot change the extension, transfer quota, Cloudflare challenges, no other-user browsing in v1), and the standard options block (`./rclone help backend chomikuj`). `README.md` covers build and install (`go build -o rclone .`) and how to use the binary as a drop-in replacement.
- [ ] **Step 6:** Commit `test(chomikuj): integration suite, encoding, docs`.

### Task 10: Mount smoke test and release build

- [ ] `./rclone mount TestChomikuj: /tmp/mnt --vfs-cache-mode writes` (CRC/size must be known up front, so VFS write caching is **required** for writes, and the docs must say so). Copy a file in, `ls`, rename it, delete it.
- [ ] Add `.github/workflows/ci.yml`: `go vet`, `golangci-lint`, unit tests (no network); a release job runs `GOOS={linux,darwin,windows} go build -trimpath -ldflags "-s -w"`.
- [ ] Commit `ci: build and test`.

---

## Phase 2 (separate plans, after v1 ships)

1. **Read-only access to other users' chomiks:** config `owner = <AccountName>`, resolved via `GET /api/v3/account/search` with an exact case-insensitive match. Listing uses `AccountId=`. Handle `401 Code 2/12` with options `account_password` / `folder_passwords` (`POST /api/v3/account/passwords/read`, `/api/v3/folders/password`). Make the Fs read-only (all mutators return `fs.ErrorPermissionDenied`).
2. **SOAP fallback for downloads** of files the mobile API hides, porting `api_soap.py` (`Auth` with MD5 password hash; `Download` with `agreementInfo` and transfer cost). Include the "suspicious transfer cost" guard (cost > 16 × size/1024 → refuse) from `download_reader_soap.py`.
3. **Server-side copy** via `POST /api/v3/files/copies` (`OwnerAccountId`, `FileId`), if Task 3 or a later probe shows it can target a chosen folder of your own account. Otherwise it is only useful for "save someone else's file to my chomik", exposed as `rclone backend copyfrom`.
4. **Upstream PR** to `rclone/rclone`: copy the package into the rclone tree as `backend/chomikuj`, add it to `backend/all/all.go`, `fstest/test_all/config.yaml`, `docs/content/chomikuj.md`, `bin/make_manual.py`, `README.md`. You must be willing to act as its maintainer.

## Risks

- **Unofficial API:** the signing secret and UA come from the Android app. Chomikuj can rotate them or add Cloudflare challenges at any time. Mitigations: keep both configurable (`user_agent`; add a hidden `api_secret` option), and give a clear error message on a challenge.
- **Terms of service and account bans:** heavy automated use may get the account limited. The pacer defaults stay conservative, and the docs recommend `--transfers 2 --checkers 4`.
- **Transfer quota:** downloads may cost quota (Unknown #6). Surface it via `About`, and the docs warn that `sync`/`check --download` read whole files.
