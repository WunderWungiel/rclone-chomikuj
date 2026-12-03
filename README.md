# rclone-chomikuj

An [rclone](https://rclone.org) backend for [Chomikuj.pl](https://chomikuj.pl),
built as a custom rclone binary (rclone v1.76.0 plus `chomikuj`).

It talks to the unofficial Chomikuj mobile API, so treat it as
**experimental**: Chomikuj can change that API at any time. It is tested
against the real service, including a 50 GiB restic soak test (see
[docs/restic-trial.md](docs/restic-trial.md)).

Full reference: [docs/chomikuj.md](docs/chomikuj.md).

## Build

```console
go build -o rclone .
```

The result is a complete rclone with every stock backend plus `chomikuj`.

For Docker images based on Alpine (such as Backrest), build a static
binary, and set `GOARCH` if the target isn't x86_64:

```console
CGO_ENABLED=0 go build -o rclone-chomikuj .
```

## Set up a remote

```console
./rclone config
```

Choose `n` (new remote), name it (e.g. `chomikuj`), pick type `chomikuj`,
then enter your **username** (your chomik's name, as in
`chomikuj.pl/<name>`) and password. Check it works:

```console
./rclone lsd chomikuj:
```

## Everyday use

```console
./rclone ls chomikuj:Dokumenty
./rclone copy ~/photos chomikuj:Galeria/photos --transfers 2 --checkers 4
./rclone sync ~/docs chomikuj:Dokumenty/docs --chomikuj-exact-size
```

For `sync`, `check`, `mount` and `serve`, turn on exact sizes (see the
notes below): pass `--chomikuj-exact-size`, or set `exact_size = true` in
the remote's config.

## Backups with restic or Backrest

restic stores its repository on Chomikuj through `rclone serve restic`.

1. Add `exact_size = true` to the remote in `rclone.conf` (**required**:
   without it `restic prune` fails):

   ```ini
   [chomikuj]
   type = chomikuj
   username = yourname
   password = ...
   exact_size = true
   ```

2. Point restic at this binary:

   ```console
   restic -r rclone:chomikuj:Prywatne/restic \
     -o rclone.program=/usr/local/bin/rclone-chomikuj \
     --pack-size 64 \
     init
   ```

   In **Backrest**, use the URI `rclone:chomikuj:Prywatne/restic` and add
   these flags to the repository:

   ```text
   -o rclone.program=/usr/local/bin/rclone-chomikuj
   --pack-size 64
   ```

3. In Docker, mount the binary, the rclone config and a persistent cache
   directory, e.g. in the Backrest compose file:

   ```yaml
   environment:
     XDG_CACHE_HOME: /cache
   volumes:
     - ./rclone-chomikuj:/usr/local/bin/rclone-chomikuj:ro
     - ./rclone:/root/.config/rclone
     - ./cache:/cache
   ```

   Then add the remote from inside the container:
   `docker exec -it backrest rclone-chomikuj config`.

Tips:

- Keep repositories under **`Prywatne/`**: other users can't open it
  without your account password. Other folders may be public.
- Use a strong repository password and store it outside the backup.
- `--pack-size 64` means fewer, larger files, which is faster here.
  It only affects new packs, so adding it later is fine.
- Expect the first backup to run at your upload speed: 300 GB took an
  estimated 13 hours at 6.3 MiB/s in testing. Restores are free (your own
  downloads don't use transfer quota).
- Run big first backups of different repositories one after another, not
  at the same time.

More in [Using with restic and Backrest](docs/chomikuj.md#using-with-restic-and-backrest).

## Good to know

- **No modification times or hashes.** The API gives neither. Listings
  give sizes in KiB only, so by default files have an unknown size (-1)
  and `sync` can't see that a file changed. `exact_size` fixes this at
  the cost of two small requests per file; sizes are then cached between
  runs, so it is cheap after the first time.
- **Deletes are permanent.** There is no trash.
- **Uploads need the size and CRC32 up front.** Streamed input (`rcat`,
  `mount` writes) is spooled to a temporary file first. For `mount`, use
  `--vfs-cache-mode writes` (or `full`).
- **No `rclone about`.** The API can't report free space: watch it on the
  website.
- **Only your own chomik** is accessible.
- **Don't share debug logs** made with `--dump headers` or
  `--dump bodies`: they contain your API key and, with `bodies`, your
  password.

## Development

```console
go build ./... && go vet ./... && go test ./backend/chomikuj/...
```

Integration tests need a throwaway account configured as remote
`TestChomikuj`:

```console
go test ./backend/chomikuj -remote TestChomikuj: -v -timeout 60m
```

See [Development and testing](docs/chomikuj.md#development-and-testing).

## License and disclaimer

MIT, see [LICENSE](LICENSE). rclone itself is MIT too.

This project is not affiliated with, endorsed by or supported by
Chomikuj.pl. It uses an unofficial API: use it at your own risk and within
Chomikuj's terms of service.
