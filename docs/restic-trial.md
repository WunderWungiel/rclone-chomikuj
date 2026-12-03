# restic over `rclone serve restic`: trial results

Measured with [`scripts/restic-trial.sh`](../scripts/restic-trial.sh)
against a throwaway account, restic 0.20.0, rclone v1.76.0 with this
backend, default restic pack size (16 MiB) and connections (5). Source
data is random (incompressible): 40 % in files of 4 KiB–1 MiB, the rest in
files of 50–500 MiB. `backup2` is an incremental backup after rewriting
about 5 % of the files. `requests` counts every HTTP request the backend
made (API and file host).

## 2026-12-02: 200 MiB smoke test, default options

| phase | seconds | requests | result |
|---|---:|---:|---|
| init | 12 | 26 | ok |
| backup | 68 | 487 | ok |
| backup2 | 19 | 65 | ok |
| snapshots | 7 | 21 | ok |
| restore | 39 | 100 | ok, identical to source |
| forget --prune | 22 | 40 | **failed** |

`prune` failed with `pack 5aa0ff7b: calculated size 17115922 does not
match real size -1` / `Fatal: pack size does not match calculated size
from index`: without `--chomikuj-exact-size` listed packs have size -1.
**`--chomikuj-exact-size` is required for restic.**

## 2026-12-02: 200 MiB smoke test, `--chomikuj-exact-size`

| phase | seconds | requests | result |
|---|---:|---:|---|
| init | 11 | 26 | ok |
| backup | 64 | 499 | ok (≈ 3.3 MB/s) |
| backup2 | 47 | 345 | ok |
| snapshots | 10 | 29 | ok |
| restore | 47 | 188 | ok, identical to source |
| forget --prune | 107 | 478 | ok |
| check | 15 | 96 | ok |
| check --read-data-subset=10% | 18 | 98 | ok |

Where the requests go: `backup` is 412 chunk POSTs to the file host (one
per 512 KiB), 44 folder listings, 17 `partialUpload`, 14 `folders/create`
(restic's `data/xx` folders, created on first use). `prune` repacked
partly unused packs (278 chunk POSTs ≈ 140 MB uploaded again, normal
restic behaviour after forgetting a snapshot whose data was 5 % rewritten)
and fetched 58 exact sizes at 2 requests each (`files/download` plus a
ranged GET). `check` fetched 25 exact sizes. No errors, no 401 re-login,
no 429, no Cloudflare challenge.

## 2026-12-02: 5 GiB baseline, `--chomikuj-exact-size`

5 368 709 120 bytes in 4039 files; 316 packs after the first backup.

| phase | seconds | requests | result |
|---|---:|---:|---|
| init | 11 | 26 | ok |
| backup | 1168 | 11 669 | ok, **4.4 MiB/s** |
| backup2 | 48 | 313 | ok |
| snapshots | 11 | 29 | ok |
| restore | 769 | 2 046 | ok, identical to source (6.7 MiB/s) |
| forget --prune | 71 | 927 | ok (3 packs repacked) |
| check | 55 | 858 | ok |
| check --read-data-subset=10% | 139 | 920 | ok |

- Upload speed may be limited by the tester's uplink, not by the backend:
  Task 2 of the plan tells the two apart.
- At 4.4 MiB/s a first backup of 300 GB takes about 19 hours.
- Listing sizes: `prune` and `check` spent most of their requests on exact
  sizes (≈ 330 `files/download` + 330 ranged GETs for 316 packs, about
  40 s, one after another). At 300 GB (≈ 19 000 packs of 16 MiB) that is
  ≈ 38 000 requests and ≈ 40 min per `prune` or `check` before any work:
  Tasks 3 and 4 of the plan address it.
- `restore` costs a folder listing and a download URL per pack it opens
  (752 listings, 643 download URLs for 316 packs).
- 5 chunk POSTs answered HTTP 500 within one second (three file hosts,
  plus `partialUpload`); every upload resumed via `partialUpload` and
  succeeded. One login per phase, no 401 re-login, no 429, no Cloudflare
  challenge.

## 2026-12-02/03: 50 GiB soak, round 1, `--chomikuj-exact-size`, `--pack-size 64`

53 687 091 200 bytes in 40 905 files; 822 packs of 64 MiB. Parallel size
fetches and the size cache (Tasks 3 and 4) are in this build. The
repository is kept for later incremental rounds.

| phase | seconds | requests | result |
|---|---:|---:|---|
| init | 18 | 26 | ok |
| backup | 8 125 | 105 592 | ok, **6.3 MiB/s** |
| backup2 | 295 | 3 924 | ok (1.84 GiB added) |
| snapshots | 6 | 19 | ok |
| restore | 3 174 | 6 806 | ok, identical to source (16.1 MiB/s) |
| forget --prune | 24 | 311 | ok (1 pack repacked) |
| check | 21 | 285 | ok |
| check --read-data-subset=10% | 315 | 453 | ok (82 packs read) |

- The size cache works. `prune` and `check` listed all 822 packs but
  fetched only 2 and 7 exact sizes. The 5 GiB baseline fetched one size
  per pack (≈ 660 requests for 316 packs). `check` took 21 s, against
  55 s for a repository 10× smaller.
- At 6.3 MiB/s a first backup of 300 GB takes about 13 hours.
- Every HTTP answer was 200 or 206: no 5xx, no 401 re-login (one login
  per phase), no 429, no Cloudflare challenge (`cf-mitigated`).
