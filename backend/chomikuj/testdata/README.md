# Test fixtures

Response bodies captured from the real API with `go run ./cmd/chomikuj-probe`
(raw output lands in the git-ignored `testdata-raw/`), then sanitized: the
ApiKey, account name and account IDs are replaced (the login `AccountId` and
the listing `Owner.Id` differ on the real API, so they get different
placeholders), and upload and download URLs point at `chomikuj.example`.

Real: `login.json`, `folders_root.json`, `folders_files.json`,
`folders_after_rename.json`, `folder_create.json`, `partial_upload.json`,
`upload_chunk_final.json`, `download.json`, `ok.json`, `account_info.json`,
`account_transfer.json`, `error_401.json`.

Still SYNTHETIC (the probe never got such an answer), shaped like the real
ones: `folders_page2.json`, `folders_empty.json`,
`partial_upload_completed.json`, `download_604.json`.
