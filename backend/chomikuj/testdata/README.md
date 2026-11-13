# Test fixtures

These files are SYNTHETIC placeholders written from the reference client's
field names, not captured from the real API. Replace them with sanitized
output of `go run ./cmd/chomikuj-probe` (raw output lands in the git-ignored
`testdata-raw/`; replace ApiKey, AccountId, e-mail and URLs with placeholders).
Fields marked `SYNTHETIC: verify with probe` in `api/types.go` are guesses.
