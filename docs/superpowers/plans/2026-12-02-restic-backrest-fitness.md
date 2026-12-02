# Chomikuj backend: fit for restic / Backrest at ~300 GB — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** make `rclone serve restic` on a `chomikuj` remote usable as a Backrest repository for a ~300 GB source folder, with scheduled `backup`, `forget/prune` and `check` finishing in reasonable time and without failures.

**Architecture:** Backrest runs restic with `-r rclone:remote:path`, so restic starts `rclone serve restic --stdio` and talks the REST v2 protocol to it. Every restic file is written once and never overwritten (content-addressed hex names, no extension). The bottlenecks are (a) the exact size that `serve restic` puts in every list answer (`cmd/serve/restic/restic.go:547` uses `o.Size()`), which this backend can only learn with 2 requests per file, and (b) upload throughput (sequential 512 KiB chunks). Task 1 measures first; later tasks are fixed in scope but their numeric defaults come from Task 1's measurements.

**Tech Stack:** Go, rclone v1.76.0 libraries (`lib/kv` for the persistent cache, `golang.org/x/sync/errgroup` already in `go.mod`), restic (latest release) for the trials.

**Spec:** the assessment in the conversation of 2026-12-02, restated here as "Known problems" below.

## Known problems (the spec)

1. With `exact_size` off, `serve restic` lists packs with size `-1`; restic `prune`/`check` will then report size mismatches. With it on, each listed file costs a `files/download` call plus a 1-byte ranged GET, done one after another (`chomikuj.go` `List` → `newListedObject` → `fetchSize`). ~19 000 packs at 300 GB / 16 MiB.
2. Upload: 512 KiB chunks, sequential, one POST each; real throughput never measured; whether bigger chunks are accepted is unknown.
3. Per pack upload: existence lookup by `serve restic` (a folder listing), `partialUpload`, chunks, `findUploaded` listing; the data is spooled to a temp file because the CRC32 is needed up front.
4. Cloudflare challenges fail immediately (`client.go` `checkResponse` → `fserrors.NoRetryError(api.ErrCloudflare)`).
5. Unmeasured: API key expiry over a long run, rate limiting, storage quota, `rclone about`.
6. No end-to-end restic run has ever been done.

## Status (2026-12-02)

- **Task 1 is done** (commit 9d0c5f4): results in `docs/restic-trial.md`. restic works end to end with `--chomikuj-exact-size` and fails `prune` without it. 5 GiB backup at 4.4 MiB/s; 5 HTTP 500s on chunk POSTs were all resumed.
- **Task 2 is skipped** (user decision): the user's uplink is ≤ 40 Mbit/s, which the measured 4.4 MiB/s (≈ 37 Mbit/s) already reaches, so bigger chunks can't help. Keep `defaultChunkSize` at 512 KiB.
- Start at **Task 3**. The trial script needs `restic` on `PATH` or `RESTIC_BIN` (restic 0.20.0 was built with `GOBIN=<dir> go install github.com/restic/restic/cmd/restic@v0.20.0`) and the remote `TestChomikuj:` configured. `TRIAL_DIR` needs about 2× the trial size of free space.

## Global Constraints

- Module `github.com/wunderwungiel/rclone-chomikuj`, rclone `v1.76.0`. rclone's own libraries only; no new third-party module in `go.mod` (moving `golang.org/x/sync` or `go.etcd.io/bbolt` from indirect to direct is allowed).
- Unit tests make no network calls: `httptest` and the fake server (`fake_internal_test.go`) only.
- Never log or commit the password, the Api-Key, or a `--dump` log. Trial logs live outside the repo (scratchpad or `testdata-raw/`, which is gitignored).
- Trials run only against the throwaway remote `TestChomikuj:`, under the folder `restic-trial/`, which the trial script deletes at the end.
- `gofmt`, `go vet ./...` clean; `go test ./backend/chomikuj/...` passes at every commit.
- Existing style: short plain-English doc comment on every function; errors wrapped `fmt.Errorf("couldn't …: %w", err)`.
- Commits: conventional (`feat(chomikuj): …`, `docs(chomikuj): …`, `test(chomikuj): …`), ending with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- Test-first for every code change, RED/GREEN evidence recorded.

## Review Focus

1. A listed file whose size fetch fails with 604/605 (unavailable): the cached and parallel paths must still give `-1` plus a log line, not fail the whole listing — and must **not** cache `-1`.
2. The size cache must survive two rclone processes using the same remote at once (Backrest can run `check` while a `backup` is queued): `lib/kv` handles locking; the test opens two `Fs` on one remote name.
3. Cancelling a listing (context cancelled) mid-way through parallel size fetches returns the context error, with no goroutine left running.
4. A remote renamed in the config (different `f.name`) must not reuse another remote's cache: the cache is keyed per remote by `kv.Start` (`makeName` uses the remote name only, so all roots of one remote share it — fine, FileIds are per account) — FileIds are only unique per account.
5. Cloudflare retry must not spin forever: bounded by `--low-level-retries` and the pacer's max sleep.

---

### Task 1: restic end-to-end trial harness and baseline measurement

**Files:**
- Create: `scripts/restic-trial.sh`
- Create: `docs/restic-trial.md` (results table; one section per run)

**Interfaces:**
- Produces: `scripts/restic-trial.sh SIZE [extra rclone flags…]`, env `RESTIC_BIN` (default `restic`), `RCLONE_BIN` (default `./rclone`), `TRIAL_DIR` (scratch dir for source data, logs and restore; required). It prints one summary line per phase: `phase=<name> seconds=<n> requests=<n> errors=<n>`.

- [x] **Step 1: Write the script.** Phases, in order: generate `SIZE` of incompressible data in `$TRIAL_DIR/src` (files of mixed sizes: many 4 KiB–1 MiB, a few 50–500 MiB, made with `head -c … /dev/urandom`); `init`; `backup`; second `backup` after changing 5 % of the files (incremental); `snapshots`; `restore` to `$TRIAL_DIR/restore` then `diff -r` against `src`; `forget --keep-last 1 --prune`; `check`; `check --read-data-subset=10%`; finally `rclone purge TestChomikuj:restic-trial`. restic is run with `-r rclone:TestChomikuj:restic-trial`, `RESTIC_PASSWORD=trial`, `-o rclone.program="$RCLONE_BIN"` and `-o rclone.args="serve restic --stdio -vv --dump headers --log-file $TRIAL_DIR/<phase>.rclone.log <extra flags>"`. Requests per phase = count of `HTTP REQUEST` lines in that phase's log; errors = count of `ERROR` lines. Fails (exit non-zero) on the first failing phase, after still running the purge.
- [x] **Step 2: Smoke run** `TRIAL_DIR=<scratch> scripts/restic-trial.sh 200M` with no extra flags. Expected: `prune`/`check` complain about pack sizes (problem 1). Record the output in `docs/restic-trial.md`.
- [x] **Step 3: Smoke run with** `--chomikuj-exact-size`. Expected: all phases pass. Record.
- [x] **Step 4: Baseline run** `5G` with `--chomikuj-exact-size`. Record per-phase seconds, requests, MB/s for `backup`, and requests per pack for `check`. Also note any 401 re-login, 429, Cloudflare, or 5xx lines in the logs.
- [x] **Step 5: Commit** `scripts/restic-trial.sh` and `docs/restic-trial.md` (`test(chomikuj): restic end-to-end trial and baseline`).

### Task 2: upload chunk size — SKIPPED (see Status)

**Files:** `backend/chomikuj/chomikuj.go` (`defaultChunkSize`), `docs/chomikuj.md` (option default), `docs/restic-trial.md`.

- [ ] **Step 1:** Run `scripts/restic-trial.sh 1G --chomikuj-chunk-size X` for X = 1M, 2M, 4M, 8M (backup phase only matters; the rest may be skipped with `PHASES=init,backup`, add that env var to the script). Record MB/s and any chunk errors.
- [ ] **Step 2:** If a size is accepted and faster, set `defaultChunkSize` to the fastest size that had no errors, capped at 8 MiB (memory: one chunk buffer per transfer). If 512 KiB stays best, record that and change nothing.
- [ ] **Step 3:** `go test ./backend/chomikuj/...` passes (fake server accepts any chunk size); update the docs default; commit `perf(chomikuj): upload in N MiB chunks`.

### Task 3: fetch listed sizes in parallel

**Files:**
- Modify: `backend/chomikuj/chomikuj.go` (`List`), `backend/chomikuj/object.go` (`newListedObject`)
- Test: `backend/chomikuj/chomikuj_internal_test.go`

**Interfaces:**
- Produces: `func (f *Fs) fetchSizes(ctx context.Context, objs []*Object) error` in `size.go` — calls `o.fetchSize` for each, at most `fs.GetConfig(ctx).Checkers` at once (`errgroup.SetLimit`), returns the first error. `newListedObject` no longer fetches; `List` builds all objects then calls `fetchSizes` when `ExactSize`.

- [ ] **Step 1: Failing test** `TestListExactSizeParallel`: fake server with 20 files whose download endpoint blocks until 4 requests are in flight at once (or 1 s timeout → test fails); `--checkers 4`; `List` returns all 20 with exact sizes.
- [ ] **Step 2: Failing test** `TestListExactSizeCancel`: cancel the context after the first size request; `List` returns `context.Canceled`; `goleak`-style check not available, so assert the fake server sees no further size requests 200 ms after `List` returns.
- [ ] **Step 3:** Existing test for the 604/605 → `-1` case still passes unchanged (Review Focus 1).
- [ ] **Step 4:** Implement; run all tests; commit `perf(chomikuj): fetch listed sizes in parallel`.

### Task 4: persistent size cache keyed by FileId

**Files:**
- Create: `backend/chomikuj/sizecache.go`
- Modify: `backend/chomikuj/size.go` (`exactSize`), `backend/chomikuj/chomikuj.go` (option, `newFs`, `Shutdown`)
- Test: `backend/chomikuj/sizecache_internal_test.go`

**Interfaces:**
- Produces: option `size_cache` (bool, Advanced, default `true`; help: "Remember the exact size of each file by its FileId between runs. A file's content never changes under one FileId, so this is always safe."). `type sizeCache struct{ db *kv.DB }`, `func openSizeCache(ctx context.Context, f *Fs) (*sizeCache, error)` (`kv.Start(ctx, "chomikuj-size", f)`), `func (c *sizeCache) get(ctx context.Context, id int64) (int64, bool)`, `func (c *sizeCache) put(ctx context.Context, id, size int64)`. A nil `*sizeCache` is valid and caches nothing. `exactSize` consults `get` first and `put`s only successful sizes. `Put`/`Update` also `put` the uploaded size (the FileId from `findUploaded`). `Remove` need not delete entries (FileIds are not reused). `Fs` implements `fs.Shutdowner` to `kv.Stop` it.

- [ ] **Step 1: Failing test** `TestSizeCacheSecondListNoRequests`: `exact_size` on, cache dir set to `t.TempDir()` via `config.SetCacheDir`; list 10 files (fake counts 20 size requests); make a *new* `Fs` for the same remote, list again → 0 size requests, same sizes.
- [ ] **Step 2: Failing test** `TestSizeCacheNotUnavailable`: a 604 file is not cached — second listing asks again (Review Focus 1).
- [ ] **Step 3: Failing test** `TestSizeCacheUploadSeeds`: after `Put` of a 3000-byte file, a fresh `Fs` lists it with size 3000 and 0 size requests.
- [ ] **Step 4: Failing test** `TestSizeCacheTwoFs`: two `Fs` on the same remote name list concurrently without error (Review Focus 2); and an `Fs` with another remote name starts empty (Review Focus 4).
- [ ] **Step 5:** Implement; document `size_cache` in `docs/chomikuj.md` (Sizes section: with the cache, `exact_size` costs requests only for files not seen before); commit `feat(chomikuj): remember exact sizes by FileId between runs`.

### Task 5: retry Cloudflare challenges

**Files:** `backend/chomikuj/client.go` (`checkResponse`, `shouldRetry`), `backend/chomikuj/upload.go` (`shouldRetryChunk`), tests in `chomikuj_internal_test.go`, `docs/chomikuj.md` (Transfer quota and Cloudflare section).

**Interfaces:** `api.ErrCloudflare` stays the wrapped error; it is no longer wrapped in `NoRetryError`. `shouldRetry` returns `true` for it after sleeping `cloudflareBackoff` (package var, `30 * time.Second`, tests set it to 1 ms) — implemented as `fserrors.NewErrorRetryAfter(cloudflareBackoff)` so the pacer waits.

- [ ] **Step 1: Failing test** `TestCloudflareRetried`: fake answers the first 2 listing calls with a Cloudflare challenge page, then normally; `List` succeeds.
- [ ] **Step 2: Failing test** `TestCloudflareGivesUp`: fake always answers with the challenge; with `--low-level-retries 3`, `List` fails with an error that `errors.Is(err, api.ErrCloudflare)` after exactly 3 attempts (Review Focus 5).
- [ ] **Step 3:** Implement; run tests; update docs; commit `fix(chomikuj): retry Cloudflare challenges with a long backoff`.

### Task 6: storage quota (`About`) — only if the API has it

- [ ] **Step 1:** Extend `cmd/chomikuj-probe` to record `GET /api/v3/account/info` and any account/space endpoint the mobile app uses (check the existing probe's endpoint list); look for total/used/free space fields.
- [ ] **Step 2:** If such fields exist: add a sanitized fixture to `backend/chomikuj/testdata/`, a failing `TestAbout`, implement `About` returning `Total`/`Used`/`Free`, update the Limitations section; commit `feat(chomikuj): about`. If not: record in `docs/chomikuj.md` that free space can't be queried, and close the task.

### Task 7: Backrest / restic documentation

**Files:** `docs/chomikuj.md` (new section "Using with restic and Backrest"), `README.md` (one link line).

- [ ] **Step 1:** Write the section from `docs/restic-trial.md`: repository string `rclone:remote:path`; restic option `-o rclone.args="serve restic --stdio --chomikuj-exact-size"` (and how to put it in Backrest's repo "Flags"); recommended `--pack-size 64` (4× fewer packs, so 4× fewer size fetches and uploads' per-pack overhead; its measured effect comes from Task 8 — if Task 8 hasn't run yet, state it as a recommendation without numbers); connection count (`-o rclone.connections`) used in the trial; that downloads of your own files don't use transfer quota so `check --read-data-subset` is free; deletes are permanent; folders may be publicly visible — use a strong repository password; the measured times for 5 GiB from `docs/restic-trial.md`, scaled to 300 GB (≈ 19 h first backup at 4.4 MiB/s; upload speed is bounded by the user's uplink).
- [ ] **Step 2:** Commit `docs(chomikuj): using with restic and Backrest`.

### Task 8: soak test

- [ ] **Step 1:** Re-run Task 1's script at `50G` with the final defaults and `--pack-size 64`; then three more incremental `backup` + `forget --prune` + `check` rounds on later days (5 % changed each time). Record each round in `docs/restic-trial.md`, including any 401 re-login seen (key expiry, problem 5).
- [ ] **Step 2:** Update the Status section of `docs/chomikuj.md` with the verdict (ready / not ready for 300 GB, and why); commit `docs(chomikuj): restic soak test results`.
