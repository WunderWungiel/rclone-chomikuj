---
title: "Chomikuj"
description: "Rclone docs for Chomikuj.pl"
---

# Chomikuj

[Chomikuj.pl](https://chomikuj.pl) is a Polish file hosting service. This
backend is not part of upstream rclone: build the binary from this
repository (see [README.md](../README.md)).

It uses the unofficial mobile API (`mobile.chomikuj.pl/api/v3`), so it is
**experimental**: Chomikuj can change that API without notice.

Paths look like `remote:path`, e.g. `remote:Dokumenty/2026`.

## At a glance

| | |
|---|---|
| Modification times | no (the API has none) |
| Hashes | no (the API has none) |
| Exact sizes | only with `exact_size` (listings give KiB) |
| Trash | no: deletes are permanent |
| Server-side move/rename | yes, unless the extension changes |
| Free space (`rclone about`) | no |
| Case-sensitive names | no |
| Max file size | no limit found (a 4 TiB upload was accepted at the start) |

Tested against the real service: the rclone integration suite passes
(2026-11-14), and a 50 GiB restic repository went through backups,
restores, prunes and checks with no failed request (2026-12-03, see
[restic-trial.md](restic-trial.md)).

## Configuration

```console
rclone config
```

Choose `n` (new remote), give it a name, pick type `chomikuj`, then enter
your **username** (the chomik's name, as in `chomikuj.pl/<name>`) and
password. The password is stored obscured. The advanced options can
normally be left alone; turn on `exact_size` if you use `sync`, `check`,
`mount`, `serve` or restic.

```console
rclone lsd remote:
rclone ls remote:Dokumenty
rclone copy /home/source remote:backup --transfers 2 --checkers 4
```

Use modest parallelism, like `--transfers 2 --checkers 4`.

## How it behaves

### Sizes

A listing gives each file's size in KiB, rounded down. By default the
backend reports listed files with an **unknown size (-1)**. With no
modification times or hashes either, `sync` and `check` then can't tell
that a file with the same name changed: only new and missing files are
noticed.

**`exact_size`** (`--chomikuj-exact-size`, or `exact_size = true` in the
config) fetches the exact size of each listed file. It costs two small
requests per file (a download URL and a 1-byte ranged download), run
`--checkers` at a time. Use it for:

- `sync` and `check`, which can then compare sizes;
- `mount` and `serve`, which otherwise show files as 0 bytes and may stop
  reading there;
- restic and Backrest, where it is required.

**The size cache** (`size_cache`, on by default) remembers exact sizes
between runs, keyed by account and FileId, in rclone's cache directory
(e.g. `~/.cache/rclone/kv`). A file's content never changes under one
FileId, so with the cache `exact_size` only costs requests for files not
seen before. Uploaded files are remembered too. Even without
`exact_size`, listings use sizes already in the cache. Keep the cache
directory persistent (in Docker, a volume behind `XDG_CACHE_HOME`).

A cached size is only used if it fits the KiB of the listing, and a size
that doesn't fit is never cached. Looking up a single file by path always
fetches its exact size. A file Chomikuj reports as unavailable (codes
604/605) gets size -1 and a log line instead of failing the listing.

### Uploads

Chomikuj needs a file's size and CRC32 before the upload starts. When
rclone doesn't know them (`rclone rcat`, writes through `mount`), the data
is first **spooled to a temporary file** in the system temp directory, so
make sure it has room. For `mount` use `--vfs-cache-mode writes` (or
`full`).

Chomikuj never overwrites: uploading an existing name stores the new file
as `name(1).ext`. To overwrite, the backend uploads the new file, deletes
the old one once the upload is complete, then renames the new one back.
If rclone is stopped between the delete and the rename, a `name(1).ext`
holding the new content is left behind.

### Renames and moves

Files and folders are moved and renamed on the server, except that **a
file's extension can't be changed** there, not even its case (`a.TXT` to
`a.txt`). For those, rclone copies and deletes instead.

### Deletes

Deletes are **permanent**: there is no trash. Deleting a folder deletes
everything in it.

### File names

Names are case-insensitive. On the server:

- a trailing period is dropped (`dot.` becomes `dot`);
- a name starting with a period doesn't show up in listings;
- leading or trailing CR, LF, tab or VT is trimmed from folder names, and
  a file name with a control character can't be uploaded.

The default `encoding` escapes these characters (plus the Windows-reserved
ones, backslash and invalid UTF-8) so names survive a round trip. It
hasn't been checked with `rclone test info` yet, so it may still miss
some characters.

### Custom root folder

`root_folder_id` makes another folder act as the remote's root. Only the
account root (`0`) is protected: with a custom root, `rclone purge remote:`
**deletes that folder**, and so does `rclone rmdir remote:` if it is
empty. The account root itself is never deleted: `purge` empties it file
by file, and `rmdir` fails with "directory not empty" unless it is empty.

### Logins, quota and Cloudflare

- The backend logs in again when the API key is rejected (`401`). No key
  expired within 2 h 15 min of use, the longest session measured.
- Downloading **your own** files doesn't use transfer quota, so restores
  and `check --download` are free.
- If Cloudflare answers with a challenge, that request waits 30 seconds
  and tries again, up to `--low-level-retries` times (10 by default).
  Other requests carry on. If it still fails with
  `blocked by Cloudflare challenge`, try another network or another
  `user_agent`.

### File servers with broken HTTPS

Downloads come from separate file servers, and some of them sometimes
fail over HTTPS (connection or TLS errors) while working over plain HTTP.
With **`download_http_fallback`** (`--chomikuj-download-http-fallback`)
such a failure switches downloads from that server to plain HTTP at once,
and rclone logs it. After `download_http_fallback_recheck` (15 minutes by
default) HTTPS is tried again, and the server goes back to HTTPS if it
works. HTTP errors, such as a 404, don't trigger it.

- Only file downloads fall back: byte ranges work as over HTTPS, so
  restic and `rclone mount` work. The API, logins and uploads always use
  HTTPS.
- Over HTTP only the download URL, the range and the User-Agent are sent:
  no `Api-Key`, `Token`, cookies or `--header` / `--header-download`
  headers.
- Anyone on the network path can read the download URL and the content,
  and could change the content. Prefer it for encrypted data (crypt,
  restic). Off by default.

### Privacy

- The `Prywatne` folder can't be opened by others without your account
  password. Other folders may be public: keep anything private there.
- **Don't share logs** made with `--dump headers` or `--dump bodies`: they
  contain the `Api-Key`, the request `Token` and (with `bodies`) your
  password. rclone only redacts the `Authorization` header.

### Limitations

- **No `rclone about`.** The API only reports the download transfer quota,
  not storage used or free. Watch your space on the website.
- **Only your own chomik** is accessible, not other users'.
- **No modification times or hashes**: `--update`, `--min-age` and
  `--max-age` don't work meaningfully, and `ModTime` is the time the file
  was listed.

## Using with restic and Backrest

[restic](https://restic.net) can keep its repository on Chomikuj through
`rclone serve restic`, and [Backrest](https://github.com/garethgeorge/backrest),
a web UI for restic, works the same way. Tested with restic 0.20.0.

### Setup

1. **Turn on exact sizes** for the remote (required: without it
   `restic prune` fails with `pack size does not match calculated size
   from index`). Add to the remote's section in `rclone.conf`:

   ```ini
   exact_size = true
   ```

   (Or pass `-o rclone.args="serve restic --stdio --chomikuj-exact-size"`
   to restic instead.)

2. **Point restic at this binary**, since a stock rclone has no
   `chomikuj` backend:

   ```console
   restic -r rclone:remote:Prywatne/restic \
     -o rclone.program=/path/to/this/rclone \
     --pack-size 64 \
     init
   ```

3. **In Backrest**, set the repository URI to
   `rclone:remote:Prywatne/restic` and add the flags:

   ```text
   -o rclone.program=/path/to/this/rclone
   --pack-size 64
   ```

   The rclone config must be readable by the user Backrest runs as. In the
   Docker image, mount the config at `/root/.config/rclone`, mount the
   binary (built with `CGO_ENABLED=0`), and keep `XDG_CACHE_HOME` on a
   volume so the size cache survives restarts.

### Recommendations

- **`--pack-size 64`** (MiB) instead of the default 16: 4× fewer files to
  upload, list and size. It isn't stored in the repository and only
  affects new packs, so it can be added at any time.
- **Use `Prywatne/`** and a strong repository password, stored outside
  the backup. restic encrypts everything, but anyone who can download the
  repository can try passwords offline.
- **One repository per data set is fine.** You lose deduplication between
  them, but each `check` and `prune` is smaller. Don't run two big first
  backups at the same time: they share your uplink.
- **Expect `prune` to re-upload data.** Once unused data passes 5 %
  (`--max-unused`), prune repacks partly used packs; in testing that was
  up to 7.5 GiB (21 min). Raise `--max-unused` (e.g. `10%`) to prune less
  often. Deletes are permanent, so a `forget --prune` can't be undone.
- restic's default 5 connections were used in testing.

### Large repositories (terabytes)

- **File count.** At `--pack-size 64` a repository holds roughly one file
  per 64 MiB: about 16,000 files per TiB, so ~80,000 at 5 TiB. restic
  spreads them over 256 folders (`data/00` … `data/ff`), so each folder
  listing stays small (~300 files at 5 TiB).
- **`--pack-size 128`** (restic's maximum) halves that. The cost: `prune`
  re-uploads more data per repacked pack, a restore downloads whole larger
  packs, and restic needs more temporary disk space while uploading. With
  128, consider `prune --max-unused 10%` so repacks happen less often.
  Switching mid-backup is fine: existing packs keep their size.
- **Untested at this scale.** The soak test went to 50 GiB, and no
  storage or file-count limit is documented by Chomikuj (see
  [Terms of service](#terms-of-service)). Watch your account on the
  website during the first terabytes.

### Terms of service

Read from [the Chomikuj.pl terms](https://chomikuj.pl/Regulamin.aspx)
(in force since 1 July 2016) on 2026-12-04; not legal advice:

- No storage or file-count limit is stated; only download transfer is
  limited. Private storage is a recognised use (§I.7). Encryption, backups
  and unofficial clients or the API are not mentioned.
- Forbidden, among others: commercial use of an account (§III.1),
  "excessive traffic generation" on an account (§VII.1), executable
  programs and scripts (§VII.1), and interfering with the service in ways
  it isn't designed for (§VII.1).
- The operator may, at its discretion and without notice, delete files or
  the whole account for a violation (§VIII.4, §IX.2), and may delete a
  **free account not logged into for three months** (§III.16).
- Deletes are permanent here, so don't keep the **only** copy of anything
  on Chomikuj.

### Expected speed

Uploads run at your uplink speed. In testing:

| | speed | 300 GB would take |
|---|---:|---:|
| first backup | 6.3 MiB/s (the uplink) | ≈ 13 h |
| restore | 16.1 MiB/s | ≈ 5 h |
| `check` of 50 GiB (822 packs) | 22 s | |

Later backups only upload changed data.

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

#### --chomikuj-download-http-fallback

Download over plain HTTP from file hosts whose HTTPS fails.

Some Chomikuj file (download) servers sometimes fail over HTTPS, with a
connection or TLS error, while they work over plain HTTP. With this set,
such a failure makes downloads from that server go over plain HTTP
instead, for download_http_fallback_recheck, after which HTTPS is tried
again.

Only file downloads (and the 1-byte reads of exact_size) fall back: the
API, logins and uploads always use HTTPS. Over HTTP only the download
URL, the byte range and the User-Agent are sent: no Api-Key, Token,
cookie or --header. The download URL and the file's content can then be
read, and the content changed, by anyone on the network path. Use with
encrypted data (crypt, restic) if that matters.

Properties:

- Config:      download_http_fallback
- Env Var:     RCLONE_CHOMIKUJ_DOWNLOAD_HTTP_FALLBACK
- Type:        bool
- Default:     false

#### --chomikuj-download-http-fallback-recheck

How long a file host stays on plain HTTP before HTTPS is tried again.

Only used with download_http_fallback.

Properties:

- Config:      download_http_fallback_recheck
- Env Var:     RCLONE_CHOMIKUJ_DOWNLOAD_HTTP_FALLBACK_RECHECK
- Type:        Duration
- Default:     15m0s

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



## Development and testing

Unit tests run against a fake server:

```console
go build ./... && go vet ./... && go test ./backend/chomikuj/...
```

The integration suite needs a **throwaway** account, configured as a
remote called `TestChomikuj`:

```console
go test ./backend/chomikuj -remote TestChomikuj: -v -timeout 60m
```

Without `-remote` it is skipped. (The empty `fstest/testserver/init.d`
directory is there because `fstests` looks for it outside the rclone
source tree.)

The restic trial script is [`scripts/restic-trial.sh`](../scripts/restic-trial.sh);
results are in [restic-trial.md](restic-trial.md).

### Not run yet

These would check the parts that are still untested:

```console
# mount smoke test
mkdir -p /tmp/mnt
./rclone mount TestChomikuj: /tmp/mnt --vfs-cache-mode writes --chomikuj-exact-size &
cp somefile.txt /tmp/mnt/ && ls -l /tmp/mnt
mv /tmp/mnt/somefile.txt /tmp/mnt/renamed.txt && rm /tmp/mnt/renamed.txt
fusermount -u /tmp/mnt

# which characters need encoding
./rclone test info --all --write-json info.json TestChomikuj:

# everything, as rclone's CI would
go run github.com/rclone/rclone/fstest/test_all -backends chomikuj
```

### API probe

The probe records raw API answers, to check how the service behaves:

```console
CHOMIKUJ_LOGIN=user CHOMIKUJ_PASSWORD=pass go run ./cmd/chomikuj-probe
```

It writes `testdata-raw/`, which **contains the API key**: don't share it
unsanitised, and use a throwaway account.
