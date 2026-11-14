# Chomikuj backend: fixes from the real-API probe

**Goal:** make the backend work against the real Chomikuj API, whose behaviour the probe (`cmd/chomikuj-probe`, commit 38ec584) has now measured. Today the unit tests pass only because the fake server in `backend/chomikuj/fake_internal_test.go` behaves like the old guesses, not like the real API.

**Spec:** this document. The real responses are in `backend/chomikuj/testdata/` (sanitized; see its README).

## Facts measured on the real API (binding)

1. **Listing `Size` is in KiB, rounded down**: a 1048576-byte file lists `Size: 1024`, a 1000-byte and a 12-byte file list `Size: 0`. The listing has no dates and no hash.
2. **The exact byte size** is only available from a ranged download: `GET /api/v3/files/download?fileId=<id>` gives `FileUrl`; `GET <FileUrl>` with `Range: bytes=10-19` answered `206` with `Content-Range: bytes 10-19/1048576`. `HEAD <FileUrl>` answers `404`, so don't use HEAD.
3. **Final upload chunk** answers HTTP 200 with body `{"IsSuccess":true,"FileId":10857117389}` (fixture `testdata/upload_chunk_final.json`, type `api.UploadChunkResponse`). Earlier chunks answer 206 with an empty body.
4. **Same-name uploads are renamed by the server**, never deduplicated, even with identical content: uploading `one.bin` three times into one folder lists `FileName "one"`, `"one(1)"`, `"one(2)"`, all with `FileType "bin"`.
5. **`files/changeName`** sets `FileName` literally and keeps `FileType`: renaming to `renamed.dat` a file with `FileType "bin"` lists `FileName "renamed.dat"`, `FileType "bin"`. The backend already sends only the stem (`renameFile` in `chomikuj.go`).
6. **Trailing period is stripped**: `dot.` lists as `FileName "dot"`, `FileType ""`.
7. **Deletes are permanent** (no trash folder appears). Deleting a folder deletes its contents.
8. **Invalid Api-Key** answers `401` `{"Message":"Unauthorized","Code":0}` (fixture `error_401.json`); the backend already logs in again on it.
9. `partialUpload` accepted `Size` = 4 TiB: no up-front size limit.
10. Download quota (`account/transfer` → `Transfer`, in KiB) did not change after a 10-byte download; inconclusive (KiB resolution).

## Decisions (made by the user)

- **Sizes:** a new config option `exact_size` (bool, default `false`, Advanced). When false, objects from a listing report `Size() == -1` (unknown). When true, `List` fetches each listed file's exact size with the ranged GET of fact 2. Regardless of the option, `NewObject` (a lookup of one file) fetches the exact size, and an object returned from `Put`/`Update` has the exact size that was uploaded.
- **Overwrite:** upload the new content first (the server names it e.g. `a(1).bin`), then delete the old file(s), then rename the new file back to the original name with `changeName`. The old file is only deleted after the new one is fully uploaded.

## Global Constraints

- Module `github.com/wunderwungiel/rclone-chomikuj`, package `backend/chomikuj`, rclone `v1.76.0`. Use rclone's own libraries only (`lib/rest`, `lib/pacer`, `lib/dircache`, `lib/encoder`, …); no new third-party dependencies.
- Unit tests make no network calls: `httptest` and the fake server only.
- Never log the password or the Api-Key.
- `gofmt`, `go vet ./...` clean; `go test ./...` passes at every commit. (`golangci-lint` is not installed in this environment; don't try to install it.)
- Follow the existing code style: short doc comments in plain English on every function, errors wrapped with `fmt.Errorf("couldn't …: %w", err)`.
- Commit messages: conventional style as in `git log` (e.g. `fix(chomikuj): …`, `test(chomikuj): …`), ending with the line `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- Test-first: change the fake server and write/adjust the failing test before the fix, and record RED/GREEN evidence.

---

### Task 1: Find the uploaded file by the FileId of the final chunk answer

**Files:** `backend/chomikuj/upload.go`, `backend/chomikuj/fake_internal_test.go`, `backend/chomikuj/chomikuj_internal_test.go` (tests).

Today `upload` ends with `findUploaded(ctx, leaf, dirID, size)` (`upload.go`), which re-lists the folder and picks the file with that name and `Size == size` in bytes. Against the real API the size never matches (fact 1) and a same-name upload has a different name (fact 4).

- **Fake:** the upload host's final chunk (HTTP 200) must answer the body `{"IsSuccess":true,"FileId":<id>}` with the new file's ID, like the real server (fact 3). Keep listing sizes as they are for this task (Task 2 switches the fake to KiB).
- **Code:** decode the final chunk answer as `api.UploadChunkResponse` (replace `logChunkAnswer`, which only logs). Then find the file in the folder listing **by that FileId** (still one listing per upload, so the object gets the server's real `FileName`/`FileType`). The returned `*api.File` must carry the exact uploaded byte size in `Size` for the object built from it (see note below). The "older files" returned alongside are the other files in the folder whose display name equals `leaf` (as today, any size).
- **No FileId:** if `partialUpload` answered `UploadCompleted: true` straight away (no chunk sent; never seen on the real API, fixture `partial_upload_completed.json` is synthetic) or the 200 answer has no usable FileId (`IsSuccess` false or `FileId` 0/missing), fall back to the current behaviour: the file with the display name `leaf` and the highest FileId; error if there is none. Don't match on size in the fallback.
- If the FileId from the answer isn't in the listing, return an error naming the file and ID.
- **Note on Size:** after this task `api.File.Size` from a listing is still taken as bytes everywhere else; Task 2 changes that. Keep the change in this task to the upload path.
- **Tests:** an upload whose final answer names a FileId finds that file even when another file of the same name and same size exists with a higher FileId; the fallback path (UploadCompleted immediately) still works; a FileId missing from the listing gives an error.

### Task 2: Listing sizes are KiB: the `exact_size` option and exact sizes on lookup

**Files:** `backend/chomikuj/chomikuj.go`, `backend/chomikuj/object.go`, `backend/chomikuj/fake_internal_test.go`, `backend/chomikuj/chomikuj_internal_test.go`, `backend/chomikuj/chomikuj_test.go`. A new small file (e.g. `backend/chomikuj/size.go`) for the size fetch is fine.

- **Fake:** listings report `Size` as the stored byte length divided by 1024, rounded down (fact 1); the fake keeps the exact bytes internally. The fake file host must answer ranged GETs with a correct `Content-Range` (it uses `http.ServeContent`; check what it does for an empty file and for `bytes=0-0`). Adjust helpers such as `addFile` so tests state byte sizes.
- **Option:** `exact_size`, bool, default false, `Advanced: true`, help text explaining: listings only give sizes rounded down to KiB, so by default listed files have an unknown size (-1) and `sync` cannot detect a changed file that kept its name; with `exact_size` each listed file costs two extra small requests (download URL + a 1-byte ranged GET).
- **Exact size fetch:** a function that, given a file ID, calls `files/download` (same error handling as `Object.Open`, factor it out rather than duplicating) and then GETs the `FileUrl` with `Range: bytes=0-0`, and parses the total from `Content-Range` (`bytes 0-0/<total>`). An empty file: a 1-byte range of a 0-byte file is unsatisfiable; handle a `416` with `Content-Range: bytes */0`, and a `200` with `Content-Length: 0`, as size 0. Use the pacer and drain/close bodies. Any other answer is an error.
- **Where sizes come from:**
  - listing entries (`List`, and anything else built with `newObjectFromListing` from a listing): `-1`, or the fetched exact size when `exact_size` is on;
  - `NewObject` (lookup of one file): always the fetched exact size;
  - objects returned by `Put`/`Update`: the uploaded byte size (no fetch).
- **`Object.Open`** with an unknown size (`-1`): make sure range/seek options still work (check what `fs.FixRangeOption` does with size `-1`, and that downloads of unknown-size objects aren't truncated).
- **Integration test** (`chomikuj_test.go`): run the fstests suite with `exact_size = true` (e.g. via `fstests.Opt.ExtraConfig`), since it needs exact sizes.
- **Tests:** listing with the option off gives `-1`; on gives exact sizes (including a 1000-byte file that lists as 0 KiB, and an empty file); `NewObject` gives the exact size with the option off; the object from `Put` has the exact size without an extra size fetch; `Open` with a range on a `-1`-size object returns the right bytes.

### Task 3: Overwrite keeps the original name

**Files:** `backend/chomikuj/object.go`, `backend/chomikuj/chomikuj.go`, `backend/chomikuj/upload.go` (if needed), `backend/chomikuj/fake_internal_test.go`, `backend/chomikuj/chomikuj_internal_test.go`.

- **Fake:** an upload into a folder that already has a file with the same display name (case-insensitive) stores the new file as `<stem>(1)` (then `(2)`, …: the lowest free number) with the same `FileType`, like the real server (fact 4).
- **Code:** after an upload, when the new file's display name differs from the intended name (`leaf`), and after the old file(s) of that name have been deleted (`deleteReplaced`), rename the new file to `leaf` with `renameFile`. This applies to `Put` over an existing name and to `Object.Update`. The returned object has the intended name. Update the `Update` doc comment, which still describes unknown #4 as unchecked.
- **Failure:** if the rename fails, return an error that names both the intended name and the name the new file has now (the old file is already gone, so the data is not lost).
- **Tests:** `Update` of `a.bin` leaves exactly one `a.bin` with the new content and no `a(1).bin`; `Put` over an existing name does the same; a failing rename (add a fake failure switch like the existing `failFolderRename`) gives the error naming both names.

### Task 4: Documentation from the probe

**Files:** `docs/chomikuj.md`, `docs/superpowers/plans/2026-11-13-chomikuj-rclone-backend.md` (the "Research findings" / "Unknowns" sections only).

- Replace the list of open unknowns with the measured facts above (1–10), stated as facts.
- `docs/chomikuj.md`: say deletes are permanent; there are no modification times or hashes; listed sizes are unknown unless `--chomikuj-exact-size` is set (what it costs, and that it is recommended for `sync`/`check`); `NewObject`-style lookups are exact; overwrite works by upload → delete old → rename, so an interrupted overwrite can leave a `name(1).ext` file; the trailing-period encoding is confirmed necessary. Add the `exact_size` option to the options reference in the same format as the other options (if the options section is generated, follow its format by hand). Download quota: say it is not yet known whether downloading your own files costs quota.
- Keep the existing structure and tone; don't rewrite unrelated sections.

### Task 5: Probe: clean output folder, settle the download quota

**Files:** `cmd/chomikuj-probe/main.go`.

- At start, remove the previous `testdata-raw/*.json` files (only `*.json` in that directory) so runs don't mix.
- Upload a 2 MiB random file and download it in full between the two `account/transfer` calls (instead of, or in addition to, the 10-byte range download, which must stay), check the bytes, and note `Transfer` before and after in the summary (the value is in KiB; a drop of ~2048 means downloads of your own files are charged).
- Keep the 50 MB quota in mind: the probe must not download more than 2 MiB in total plus the existing 10 bytes.
- `go vet ./cmd/...` clean. The probe isn't unit-tested; build it.
