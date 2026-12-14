package chomikuj

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/WunderWungiel/rclone-chomikuj/backend/chomikuj/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"
)

const (
	rootURL   = "https://mobile.chomikuj.pl"
	minSleep  = 10 * time.Millisecond
	maxSleep  = 2 * time.Second
	decayCons = 2
)

// retryErrorCodes are the HTTP statuses that are retried
var retryErrorCodes = []int{
	408, // Request Timeout
	429, // Too Many Requests
	500, // Internal Server Error
	502, // Bad Gateway
	503, // Service Unavailable
	504, // Gateway Timeout
}

// newClientFs makes an Fs with its HTTP client and pacer set up against
// baseURL, without logging in.
func newClientFs(ctx context.Context, opt *Options, baseURL string) *Fs {
	// The HTTP transport stamps its configured User-Agent on every request
	// so set ours there.
	ctx, ci := fs.AddConfig(ctx)
	ci.UserAgent = opt.UserAgent
	f := &Fs{
		opt:   *opt,
		srv:   rest.NewClient(fshttp.NewClient(ctx)).SetRoot(baseURL),
		pacer: fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(minSleep), pacer.MaxSleep(maxSleep), pacer.DecayConstant(decayCons))),
	}
	f.srv.SetErrorHandler(errorHandler)
	if u, err := url.Parse(baseURL); err == nil {
		f.apiHost = u.Host
	}
	if opt.DownloadHTTPFallback {
		recheck := time.Duration(opt.DownloadHTTPFallbackRecheck)
		if recheck <= 0 {
			recheck = time.Duration(defaultFallbackRecheck)
		}
		f.fallback = newHTTPFallback(recheck)
		f.plainSrv = newPlainClient(ctx)
	}
	return f
}

// cloudflareBackoff is how long to wait before retrying a request that was
// answered with a Cloudflare challenge.
var cloudflareBackoff = 30 * time.Second

// isCloudflare reports whether a response looks like a Cloudflare challenge
func isCloudflare(resp *http.Response, body []byte) bool {
	if strings.EqualFold(resp.Header.Get("cf-mitigated"), "challenge") {
		return true
	}
	lower := strings.ToLower(string(body))
	for _, marker := range []string{"/cdn-cgi/challenge-platform/", "challenges.cloudflare.com", "<title>just a moment", "cf-chl-"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// errorHandler decodes a non-2xx response into an *api.Error, or
// api.ErrCloudflare for a Cloudflare challenge (see retryCloudflare)
func errorHandler(resp *http.Response) error {
	body, err := rest.ReadBody(resp)
	if err != nil {
		return fmt.Errorf("error reading error out of body: %w", err)
	}
	if isCloudflare(resp, body) {
		return api.ErrCloudflare
	}
	return api.ParseError(resp.StatusCode, body)
}

// retryCloudflare reports whether err is a Cloudflare challenge, and if so
// waits cloudflareBackoff (or until ctx is done) before saying to retry.
// The wait happens here, in the challenged call, and not through the
// pacer: a pacer.RetryAfterError only delays the call after the next one,
// so the first retry would go out at once, and it would space every other
// call by the backoff too. Having waited, the error is marked for the
// pacer to add no backoff of its own. Retries stay bounded by
// --low-level-retries.
func retryCloudflare(ctx context.Context, err error) (bool, error) {
	if !errors.Is(err, api.ErrCloudflare) {
		return false, err
	}
	t := time.NewTimer(cloudflareBackoff)
	defer t.Stop()
	select {
	case <-t.C:
		return true, pacer.RetryAfterError(err, 0)
	case <-ctx.Done():
		return false, err
	}
}

// shouldRetry returns a boolean as to whether this resp and err deserve to
// be retried. It returns the err as a convenience.
func shouldRetry(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if fserrors.ContextError(ctx, &err) {
		return false, err
	}
	if fserrors.IsNoRetryError(err) {
		return false, err
	}
	if retry, err := retryCloudflare(ctx, err); retry {
		return true, err
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		for _, code := range retryErrorCodes {
			if apiErr.Status == code {
				return true, err
			}
		}
		return false, err
	}
	return fserrors.ShouldRetry(err) || fserrors.ShouldRetryHTTP(resp, retryErrorCodes), err
}

// encodeBody marshals in as compact JSON with no HTML escaping and
// non-ASCII characters left as UTF-8. The Token is the signature of these
// exact bytes: the server checks it against the characters themselves, so
// a body with \uXXXX escapes for non-ASCII characters (what Python's
// json.dumps sends by default) is refused with 403 "Request token is
// invalid".
func encodeBody(in any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(in); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// encodeQuery builds the query string in the given order
func encodeQuery(query [][2]string) string {
	var sb strings.Builder
	for i, kv := range query {
		if i > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(url.QueryEscape(kv[0]))
		sb.WriteByte('=')
		sb.WriteString(url.QueryEscape(kv[1]))
	}
	return sb.String()
}

// currentKey returns the Api-Key in use
func (f *Fs) currentKey() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.apiKey
}

// doLogin logs in and stores the credentials. Call with loginMu held (or
// from a context where no concurrent logins are possible).
func (f *Fs) doLogin(ctx context.Context) error {
	pass, err := obscure.Reveal(f.opt.Password)
	if err != nil {
		return fmt.Errorf("couldn't decrypt password: %w", err)
	}
	var resp api.LoginResponse
	_, err = f.doCallKey(ctx, "POST", "/api/v3/account/login", nil,
		&api.LoginRequest{AccountName: f.opt.Username, Password: pass}, &resp, "")
	if err != nil {
		return fmt.Errorf("login failed: %w", err)
	}
	if resp.APIKey == "" {
		return errors.New("login failed: no ApiKey in response")
	}
	f.mu.Lock()
	f.apiKey = resp.APIKey
	f.accountID = resp.AccountID.String()
	f.accountName = resp.AccountName
	f.mu.Unlock()
	return nil
}

// login logs in to the account, filling in apiKey, accountID and accountName
func (f *Fs) login(ctx context.Context) error {
	f.loginMu.Lock()
	defer f.loginMu.Unlock()
	return f.doLogin(ctx)
}

// ensureLoggedIn logs in if there is no Api-Key yet
func (f *Fs) ensureLoggedIn(ctx context.Context) error {
	f.loginMu.Lock()
	defer f.loginMu.Unlock()
	if f.currentKey() != "" {
		return nil
	}
	return f.doLogin(ctx)
}

// relogin logs in again unless another caller already replaced usedKey
func (f *Fs) relogin(ctx context.Context, usedKey string) error {
	f.loginMu.Lock()
	defer f.loginMu.Unlock()
	if f.currentKey() != usedKey {
		return nil
	}
	return f.doLogin(ctx)
}

// call makes a signed API call. query is sent in the given order and
// in (if non-nil) is sent as compact JSON; out (if non-nil) receives the
// decoded JSON response. It logs in on demand and re-logs in once if the
// session has expired.
func (f *Fs) call(ctx context.Context, method, path string, query [][2]string, in, out any) (*http.Response, error) {
	if err := f.ensureLoggedIn(ctx); err != nil {
		return nil, err
	}
	for relogged := false; ; relogged = true {
		usedKey := f.currentKey()
		resp, err := f.doCallKey(ctx, method, path, query, in, out, usedKey)
		var apiErr *api.Error
		if !relogged && errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized &&
			apiErr.Code != 2 && apiErr.Code != 12 {
			fs.Debugf(f, "Api-Key rejected (HTTP 401), logging in again")
			if lerr := f.relogin(ctx, usedKey); lerr != nil {
				return resp, lerr
			}
			continue
		}
		return resp, err
	}
}

// doCallKey makes a signed call sending apiKey if not empty
func (f *Fs) doCallKey(ctx context.Context, method, path string, query [][2]string, in, out any, apiKey string) (*http.Response, error) {
	pathAndQuery := path
	if len(query) > 0 {
		pathAndQuery += "?" + encodeQuery(query)
	}
	var body []byte
	if in != nil {
		var err error
		body, err = encodeBody(in)
		if err != nil {
			return nil, fmt.Errorf("failed to encode request: %w", err)
		}
	}
	headers := map[string]string{
		"Token": api.Sign(pathAndQuery, body),
	}
	if apiKey != "" {
		headers["Api-Key"] = apiKey
	}
	var resp *http.Response
	err := f.pacer.Call(func() (bool, error) {
		opts := rest.Opts{
			Method:       method,
			Path:         pathAndQuery, // sent verbatim: this is what was signed
			ExtraHeaders: headers,
			NoResponse:   out == nil,
		}
		if in != nil {
			opts.Body = bytes.NewReader(body)
			opts.ContentType = "application/json"
			opts.ContentLength = new(int64)
			*opts.ContentLength = int64(len(body))
		}
		var err error
		resp, err = f.srv.Call(ctx, &opts)
		if err == nil && out != nil {
			err = rest.DecodeJSON(resp, out)
		}
		return shouldRetry(ctx, resp, err)
	})
	return resp, err
}
