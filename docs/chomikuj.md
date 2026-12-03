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
(`mobile.chomikuj.pl/api/v3`). Its behaviour was measured against the real
service with the probe. What is known:

- A file listing has a size in KiB, rounded down, and no dates and no
  hash. The exact size in bytes is only available from a ranged download.
- Deletes are permanent: there is no trash. Deleting a folder deletes its
  contents.
- A same-name upload is never deduplicated: the server stores it under a
  new name (`one`, `one(1)`, `one(2)`), even with identical content. The
  backend's overwrite then renames it back (see Uploads).
- Zero-byte uploads work.
- A name ending in a period loses the period on the server (`dot.` becomes
  `dot`).
- An invalid API key answers `401`; the backend logs in again. No key
  expired within 2 h 15 min of use (the longest run measured).
- **Ready for a 300 GB restic repository** (soak test, 2026-12-03, see
  [restic-trial.md](restic-trial.md)): a 50 GiB repository went through a
  full backup, restore (identical to the source), four incremental
  backups, four `forget --prune` runs and `check`s with no failed request
  and no 401, 429 or Cloudflare challenge. Expect about 13 hours for the
  first 300 GB on a 6.3 MiB/s uplink, and `prune` runs that repack a few
  GiB (minutes to tens of minutes) once unused data passes 5 %.
- There is no up-front file size limit (an upload of 4 TiB was accepted).
- Downloading your own files does not count against the transfer quota:
  a full 2 MiB download left `Transfer` unchanged.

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

Modification times are **not supported**: the API gives no dates.
`ModTime` returns the time the object was listed, so `--update`,
`--min-age` and `--max-age` do not work meaningfully.

No hashes are supported: the API gives none.

### Sizes

A listing only gives sizes in KiB, rounded down, so by default listed
files have an **unknown size (-1)**, unless their exact size is in the
size cache (see below). Since there are no modification times
or hashes either, `rclone sync` and `rclone check` then have nothing to
compare for a file that exists on both sides: it is treated as unchanged
even if its content changed. Only new and missing files are noticed.

Set `--chomikuj-exact-size` (or `exact_size = true` in the config) to
fetch the exact size of every listed file. This costs two extra small
requests per listed file (a download URL and a 1-byte ranged GET), so
listing large folders is slower. It is recommended for `sync` and `check`,
which then compare sizes. The integration tests run with it on. The sizes
are fetched `--checkers` at a time.

Exact sizes are remembered by FileId between runs (`--chomikuj-size-cache`,
on by default), in rclone's cache directory. A file's content never
changes under one FileId, so with the cache `exact_size` costs requests
only for files not seen before; uploaded files are remembered too. An
unavailable file's size is not remembered, so it is asked again next time,
and neither is a size that doesn't fit the KiB of the file's listing entry
(a remembered one that doesn't fit is fetched again).
Without `exact_size`, listings still use remembered sizes (they cost no
request), so files seen before show their exact size and the rest -1.
Set `--chomikuj-size-cache=false` to turn this off.

`rclone mount` and `rclone serve` need `--chomikuj-exact-size`: they show
a file of unknown size as 0 bytes, and reading it can stop there.

Looking up a single file by path always fetches the exact size, and so
does an object returned from an upload. A file that the service reports as
unavailable for download (codes 604/605), or whose ranged GET answers in a
form that gives no size, gets size -1, with a log line, instead of failing
the listing.

### Restricted filename characters

The default `encoding` is `Slash,LtGt,DoubleQuote,Colon,Question,Asterisk,Pipe,BackSlash,Ctl,LeftSpace,LeftPeriod,LeftCrLfHtVt,RightSpace,RightPeriod,RightCrLfHtVt,InvalidUtf8,Dot`
(the rclone base set plus Windows-reserved characters, backslash, control
characters, leading and trailing spaces and CR/LF/HT/VT, a leading and a
trailing period, and invalid UTF-8). On the real service:

- the server splits names at the last dot into name and extension and
  strips a trailing period (`dot.` is stored as `dot`);
- a name starting with a period never shows up in listings;
- a leading or trailing CR, LF, HT or VT is trimmed from folder names, and
  a file name with a control character gets no upload URL.

Without the encoding such names would not round-trip. The rest of the
default set has not yet been checked with `rclone test info`, see
Development below. Names are compared case-insensitively.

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

For `rclone mount` use `--vfs-cache-mode writes` (or `full`), and
`--chomikuj-exact-size` so that listed files show their real size (see
Sizes above). The same goes for `rclone serve`.

Uploading a name that already exists, or updating an object, replaces it
in three steps: the new content is uploaded (the server names it
`name(1).ext`), the old file is deleted, and the new file is renamed back
to the original name. The old file is only deleted once the new one is
completely uploaded, so for a moment both exist. If rclone is interrupted
between the delete and the rename, a `name(1).ext` file is left behind
holding the new content. If the rename fails, the error names both names.

### Deletes

Deletes are **permanent**: the service has no trash. Deleting a folder
deletes its contents.

### Custom root folder

`root_folder_id` selects a folder to act as the remote root. Only the
account root (`0`) is protected: with a custom `root_folder_id`,
`rclone purge remote:` **deletes that folder**, as does `rclone rmdir remote:`
if it is empty. The account root itself is never deleted: `purge` deletes
its contents file by file instead, and `rmdir` succeeds without doing
anything if the root is empty and fails with "directory not empty"
otherwise.

### Transfer quota and Cloudflare

Downloading your own files does not consume transfer quota (measured
with a 2 MiB download). Still use modest parallelism, for example
`--transfers 2 --checkers 4`.

If Cloudflare answers a request with an interactive challenge, the
backend waits 30 seconds and tries that request again, up to
`--low-level-retries` times (10 by default). Other requests are not held
back while it waits. If it
still fails with `blocked by Cloudflare challenge`, try a different
network or a different `user_agent`.

### Security: do not share debug logs

`--dump headers` and `--dump bodies` reveal the `Api-Key`, the request
`Token` and (with `bodies`) the login password. rclone only redacts the
`Authorization` header, so do **not** share such logs.

### Limitations

- `rclone about` is not supported, and free space can't be queried: the
  API's account answers (`account/login`, `account/info`,
  `account/transfer`) only give the download transfer quota, with no
  storage total, used or free figure. Watch the account's space yourself.
- Only your own chomiks are accessible. Browsing other users' chomiks is
  planned for a later phase.
- No modification times, no hashes, and unknown listed sizes unless
  `--chomikuj-exact-size` is set (see above).

## Using with restic and Backrest

[restic](https://restic.net) can keep its repository on a chomikuj remote
through `rclone serve restic`, and [Backrest](https://github.com/garethgeorge/backrest)
(a web UI that schedules restic) works the same way. This was tested end
to end with restic 0.20.0 (see [restic-trial.md](restic-trial.md)).

**`--chomikuj-exact-size` is required.** Without it listed files have
size -1 and `restic prune` fails with `pack size does not match
calculated size from index`.

restic starts rclone itself, so point it at this build of rclone (not a
stock one, which has no `chomikuj` backend) and pass the flag:

```console
restic -r rclone:remote:Prywatne/restic \
  -o rclone.program=/path/to/this/rclone \
  -o rclone.args="serve restic --stdio --chomikuj-exact-size" \
  --pack-size 64 \
  init
```

In Backrest, set the repository URI to `rclone:remote:Prywatne/restic` and
add these entries under the repository's "Flags":

```text
-o rclone.program=/path/to/this/rclone
-o rclone.args="serve restic --stdio --chomikuj-exact-size"
--pack-size 64
```

The rclone config must be readable by the user (or container) Backrest
runs as. In the Docker image, mount it at `/root/.config/rclone`, and put
this rclone binary in the container.

Recommendations:

- **`--pack-size 64`** (MiB) instead of restic's default 16 MiB: 4× fewer
  packs, so 4× fewer files to list, fewer exact-size fetches and less
  per-pack upload overhead (each pack costs an existence check, a
  `partialUpload` and a listing to find the new file). On a 50 GiB
  repository (822 packs) `check` took about 22 s.
- Exact sizes are remembered between runs (`--chomikuj-size-cache`, on by
  default, kept in rclone's cache directory, e.g. `~/.cache/rclone/kv`).
  The first `check` or `prune` after a backup only asks for the sizes of
  new packs. Keep that cache directory persistent (in Docker, the volume
  behind `XDG_CACHE_HOME`).
- The trials ran with restic's default 5 connections
  (`-o rclone.connections=5`).
- Downloading your own files does not use transfer quota, so
  `check --read-data-subset=…` and restores are free.
- Deletes are permanent (no trash): a `forget --prune` can't be undone.
- Keep the repository under `Prywatne/` (as in the examples above), which
  other users can't open without the account password; other folders may be public. restic encrypts
  everything anyway, so also use a strong repository password: anyone who
  can download the repository can try passwords offline.
- `prune` repacks partly used packs once unused data passes 5 %
  (`--max-unused`); a repack downloads and re-uploads the pack, so it is
  bounded by your uplink. In the soak test a prune repacked up to 7.5 GiB
  (21 min). Raise `--max-unused` (e.g. `10%`) to prune less often.

Expected times, from the 5 GiB trial (default 16 MiB packs, before the
size cache and parallel size fetches): the first backup ran at 4.4 MiB/s,
which was the tester's uplink. Upload speed is bounded by your uplink, so
at that rate a first backup of 300 GB takes about 19 hours. Later backups
upload only changed data. A restore ran at 6.7 MiB/s.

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
- Default:     Slash,LtGt,DoubleQuote,Colon,Question,Asterisk,Pipe,BackSlash,Ctl,LeftSpace,LeftPeriod,LeftCrLfHtVt,RightSpace,RightPeriod,RightCrLfHtVt,InvalidUtf8,Dot

#### --chomikuj-exact-size

Fetch the exact size of each listed file.

Listings only give file sizes rounded down to KiB, so by default listed
files have an unknown size (-1) unless it is in the size cache, and
sync can't tell that a file which kept its name has changed. With this
set each listed file costs two extra small requests (a download URL and
a 1-byte ranged GET) to find its exact size.

Looking up a single file always fetches its exact size.

Properties:

- Config:      exact_size
- Env Var:     RCLONE_CHOMIKUJ_EXACT_SIZE
- Type:        bool
- Default:     false

#### --chomikuj-size-cache

Remember the exact size of each file by its FileId between runs.

A file's content never changes under one FileId. Sizes are kept per
account, and a remembered size is only used if it fits the size in KiB
that the listing gives.

Properties:

- Config:      size_cache
- Env Var:     RCLONE_CHOMIKUJ_SIZE_CACHE
- Type:        bool
- Default:     true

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
writes` is required because the size and CRC32 must be known before upload,
and `--chomikuj-exact-size` so that files don't show as 0 bytes):

```console
mkdir -p /tmp/mnt
./rclone mount TestChomikuj: /tmp/mnt --vfs-cache-mode writes --chomikuj-exact-size &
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

The integration suite passes against the real service (2026-11-14). The
mount smoke test, `rclone test info` and `test_all` have not been run yet,
so the `encoding` may still miss characters.
