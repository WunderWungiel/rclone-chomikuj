# rclone-chomikuj

An out-of-tree [rclone](https://rclone.org) backend for
[Chomikuj.pl](https://chomikuj.pl) (rclone v1.76.0). **Experimental**: it
uses an unofficial API and has not been verified against the live service.
See [docs/chomikuj.md](docs/chomikuj.md) for configuration, behaviour and
limitations.

## Build and install

```console
go build -o rclone .
```

The resulting `rclone` is a full rclone with all the stock backends plus
`chomikuj`, so it can be used as a drop-in replacement for your usual
rclone binary (copy it somewhere on your `PATH`, or run `./rclone`).

## Use

```console
./rclone config        # new remote, type chomikuj, username, password
./rclone lsd remote:
./rclone copy ~/photos remote:photos --transfers 2 --checkers 4
```

For `rclone mount` use `--vfs-cache-mode writes` (or `full`): uploads need
the size and CRC32 up front.

For restic or Backrest backups see
[Using with restic and Backrest](docs/chomikuj.md#using-with-restic-and-backrest).

## Test

```console
go build ./... && go vet ./... && go test ./backend/chomikuj/...
```

The integration suite needs a throwaway account configured as remote
`TestChomikuj`:

```console
go test ./backend/chomikuj -remote TestChomikuj: -v -timeout 60m
```

More in [docs/chomikuj.md](docs/chomikuj.md#development--testing).

## Help verify the API

Run `CHOMIKUJ_LOGIN=user CHOMIKUJ_PASSWORD=pass go run ./cmd/chomikuj-probe`
with a throwaway account. It writes `testdata-raw/`, which contains the API
key: do not share it unsanitised.
