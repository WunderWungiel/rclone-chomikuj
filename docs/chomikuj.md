---
title: "Chomikuj"
description: "Rclone docs for Chomikuj.pl"
---

# Chomikuj

[Chomikuj.pl](https://chomikuj.pl) is a Polish file hosting service. This
backend is **experimental** and lives out of tree: it is not part of
upstream rclone, so you have to build the binary yourself (see
[README.md](../README.md)).

Paths are specified as `remote:path`

Paths may be as deep as required, e.g. `remote:directory/subdirectory`.

## Status

The backend talks to the unofficial mobile API
(`mobile.chomikuj.pl/api/v3`). It was written without a live account to
test against, so several behaviours are **not verified** against the real
service:

1. The exact fields of a file listing (size, dates, any hash).
2. Whether the API key expires, and what an expired key returns.
3. Whether deleting moves files to a trash or removes them permanently.
4. Whether duplicate names in one folder are allowed, and what a same-name
   upload does.
5. Whether zero-byte uploads work.
6. Whether downloading your own files counts against the transfer quota.
7. The maximum file size.

If you have a throwaway account you can help by running the probe, which
records raw API responses:

```console
CHOMIKUJ_LOGIN=user CHOMIKUJ_PASSWORD=pass go run ./cmd/chomikuj-probe
```

**Warning:** the probe writes `testdata-raw/`, which contains the API key
(and request details). Do not share it unsanitised. Use a throwaway
account, not your real one.

## Configuration

Run

```console
rclone config
```

choose `n) New remote`, give it a name, pick type `chomikuj`, then enter
your Chomikuj username and password (the password is stored obscured in
the config file). The advanced options can normally be left alone.

Once configured:

```console
rclone lsd remote:
rclone ls remote:folder
rclone copy /home/source remote:backup --transfers 2 --checkers 4
```

### Modification times and hashes

Modification times are **not supported**. `ModTime` returns the time the
object was listed, so sync compares **size only**. `--update`,
`--min-age` and `--max-age` therefore do not work meaningfully.

No hashes are supported (yet), so `rclone check` can only compare sizes.

### Restricted filename characters

The default `encoding` is `Slash,LtGt,DoubleQuote,Colon,Question,Asterisk,Pipe,BackSlash,LeftSpace,RightSpace,RightPeriod,InvalidUtf8,Dot`
(the rclone base set plus Windows-reserved characters, backslash, leading
and trailing spaces, a trailing period and invalid UTF-8). The trailing
period is encoded because the server splits names at the last dot into
name and extension, so a name ending in `.` would likely not round-trip.
This is **provisional**: it has not yet been checked with `rclone test
info`, see Development below. Names are compared case-insensitively.

### Renames that change the extension

The server cannot change a file's extension. Server-side `Move` is
therefore refused when the new extension differs from the one stored on
the server, **including a change of case only** (`a.TXT` to `a.txt`), and
rclone falls back to copy and delete.
Other renames and moves, and directory moves, are server-side.

### Uploads

Chomikuj needs the size and CRC32 of a file before upload starts. When
rclone does not already know both (streamed input from `rclone rcat`,
writes through `rclone mount`), the data is **spooled to a temporary file**
in the system temp directory first. Make sure there is space for it.

For `rclone mount` use `--vfs-cache-mode writes` (or `full`).

Uploading a name that already exists, or updating an object, replaces it
by uploading the new file and then deleting the old one, so for a moment
both exist.

### Deletes

Whether deleted files go to a trash on the service is **unverified**;
assume they are gone permanently.

### Custom root folder

`root_folder_id` selects a folder to act as the remote root. Only the
account root (`0`) is protected: with a custom `root_folder_id`,
`rclone purge remote:` **deletes that folder**, as does `rclone rmdir remote:`
if it is empty. The account root itself is never deleted: `purge` deletes
its contents file by file instead, and `rmdir` succeeds without doing
anything if the root is empty and fails with "directory not empty"
otherwise.

### Transfer quota and Cloudflare

Downloads may consume your transfer quota. Use modest parallelism, for
example `--transfers 2 --checkers 4`.

If requests fail with `blocked by Cloudflare challenge`, Cloudflare is
serving an interactive challenge to the client. The backend does not
retry this. Try a different network or a different `user_agent`.

### Security: do not share debug logs

`--dump headers` and `--dump bodies` reveal the `Api-Key`, the request
`Token` and (with `bodies`) the login password. rclone only redacts the
`Authorization` header, so do **not** share such logs.

### Limitations

- `rclone about` is not supported yet.
- Only your own chomiks are accessible. Browsing other users' chomiks is
  planned for a later phase.
- No modification times, no hashes (see above).

## Options

### Standard options

Here are the Standard options specific to chomikuj (Chomikuj.pl).

#### --chomikuj-username

Chomikuj account name.

Properties:

- Config:      username
- Env Var:     RCLONE_CHOMIKUJ_USERNAME
- Type:        string
- Required:    true

#### --chomikuj-password

Chomikuj account password.

**NB** Input to this must be obscured - see [rclone obscure](/commands/rclone_obscure/).

Properties:

- Config:      password
- Env Var:     RCLONE_CHOMIKUJ_PASSWORD
- Type:        string
- Required:    true

### Advanced options

Here are the Advanced options specific to chomikuj (Chomikuj.pl).

#### --chomikuj-user-agent

User-Agent sent to the Chomikuj mobile API.

Any string of the form `android/x.y.z (...)` appears to be accepted.

Properties:

- Config:      user_agent
- Env Var:     RCLONE_CHOMIKUJ_USER_AGENT
- Type:        string
- Default:     "android/3.8.4 (rclone; go)"

#### --chomikuj-chunk-size

Upload chunk size.

Properties:

- Config:      chunk_size
- Env Var:     RCLONE_CHOMIKUJ_CHUNK_SIZE
- Type:        SizeSuffix
- Default:     512Ki

#### --chomikuj-encoding

The encoding for the backend.

See the [encoding section in the overview](/overview/#encoding) for more info.

Properties:

- Config:      encoding
- Env Var:     RCLONE_CHOMIKUJ_ENCODING
- Type:        Encoding
- Default:     Slash,LtGt,DoubleQuote,Colon,Question,Asterisk,Pipe,BackSlash,LeftSpace,RightSpace,RightPeriod,InvalidUtf8,Dot

#### --chomikuj-root-folder-id

ID of the folder to use as root.

Defaults to "0", the account root.

Properties:

- Config:      root_folder_id
- Env Var:     RCLONE_CHOMIKUJ_ROOT_FOLDER_ID
- Type:        string
- Default:     "0"

#### --chomikuj-description

Description of the remote.

Properties:

- Config:      description
- Env Var:     RCLONE_CHOMIKUJ_DESCRIPTION
- Type:        string
- Required:    false


## Development / testing

The integration suite needs a real throwaway account. Configure it as a
remote called `TestChomikuj` (`rclone config`), then, from the repository
root:

```console
go test ./backend/chomikuj -remote TestChomikuj: -v -timeout 60m
```

Without `-remote` the integration test is skipped. The empty
`fstest/testserver/init.d` directory exists only because `fstests` looks
for it when run outside the rclone source tree.

To smoke-test a mount (needs the `TestChomikuj` remote; `--vfs-cache-mode
writes` is required because the size and CRC32 must be known before upload):

```console
mkdir -p /tmp/mnt
./rclone mount TestChomikuj: /tmp/mnt --vfs-cache-mode writes &
cp somefile.txt /tmp/mnt/
ls -l /tmp/mnt
mv /tmp/mnt/somefile.txt /tmp/mnt/renamed.txt
rm /tmp/mnt/renamed.txt
fusermount -u /tmp/mnt
```

To find which characters need encoding (and then fix the default
`encoding`):

```console
./rclone test info --all --write-json info.json TestChomikuj:
```

To run everything as rclone's CI would:

```console
go run github.com/rclone/rclone/fstest/test_all -backends chomikuj
```

None of this has been run yet; the integration results and `encoding` are
pending.
