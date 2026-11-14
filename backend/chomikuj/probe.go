package chomikuj

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/lib/rest"
	"github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj/api"
)

// ProbeClient exposes the backend's signed HTTP client for the one-off
// cmd/chomikuj-probe tool. It is not used by the backend itself and not
// part of any stable API. Unlike Fs.call it never decodes, retries on
// status or re-logs in: it returns exactly what the server sent.
type ProbeClient struct {
	f *Fs
}

// NewProbeClient makes a client and logs in.
func NewProbeClient(ctx context.Context, username, password string) (*ProbeClient, error) {
	obscured, err := obscure.Obscure(password)
	if err != nil {
		return nil, err
	}
	f := newClientFs(ctx, &Options{Username: username, Password: obscured, UserAgent: defaultUserAgent}, rootURL)
	if err := f.login(ctx); err != nil {
		return nil, err
	}
	return &ProbeClient{f: f}, nil
}

// AccountID returns the logged in account id.
func (p *ProbeClient) AccountID() string {
	p.f.mu.RLock()
	defer p.f.mu.RUnlock()
	return p.f.accountID
}

// Raw makes a signed API call (query sent in order, in as compact JSON if
// non-nil) and returns the status, headers and raw body of the response.
func (p *ProbeClient) Raw(ctx context.Context, method, path string, query [][2]string, in any) (status int, header http.Header, body []byte, err error) {
	pathAndQuery := path
	if len(query) > 0 {
		pathAndQuery += "?" + encodeQuery(query)
	}
	var reqBody []byte
	if in != nil {
		if reqBody, err = encodeBody(in); err != nil {
			return 0, nil, nil, err
		}
	}
	headers := map[string]string{"Token": api.Sign(pathAndQuery, reqBody)}
	if key := p.f.currentKey(); key != "" {
		headers["Api-Key"] = key
	}
	opts := rest.Opts{Method: method, Path: pathAndQuery, ExtraHeaders: headers, IgnoreStatus: true}
	if in != nil {
		opts.Body = bytes.NewReader(reqBody)
		opts.ContentType = "application/json"
	}
	return p.do(ctx, &opts)
}

// Signing variants for RawVariant: which bytes are sent as the body and
// which are signed. "Escaped" is encodeBody's output (non-ASCII as
// \uXXXX, what the backend sends); "UTF-8" is the same JSON with the
// characters left as UTF-8.
const (
	SendEscapedSignEscaped = iota // what the backend does
	SendUTF8SignUTF8
	SendEscapedSignUTF8
	SendUTF8SignEscaped
)

// RawVariant is Raw with a choice of body encoding and signed bytes (see
// the Send… constants), to find which form the server checks the Token
// against.
func (p *ProbeClient) RawVariant(ctx context.Context, method, path string, in any, variant int) (status int, header http.Header, body []byte, err error) {
	escaped, err := encodeBody(in)
	if err != nil {
		return 0, nil, nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(in); err != nil {
		return 0, nil, nil, err
	}
	utf8Body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	send, sign := escaped, escaped
	switch variant {
	case SendUTF8SignUTF8:
		send, sign = utf8Body, utf8Body
	case SendEscapedSignUTF8:
		sign = utf8Body
	case SendUTF8SignEscaped:
		send = utf8Body
	}
	headers := map[string]string{"Token": api.Sign(path, sign)}
	if key := p.f.currentKey(); key != "" {
		headers["Api-Key"] = key
	}
	opts := rest.Opts{Method: method, Path: path, ExtraHeaders: headers, IgnoreStatus: true,
		Body: bytes.NewReader(send), ContentType: "application/json"}
	return p.do(ctx, &opts)
}

// RawURL makes an unsigned request to an absolute URL (upload chunks and
// downloads) with extra headers and an optional body.
func (p *ProbeClient) RawURL(ctx context.Context, method, url string, headers map[string]string, contentType string, body io.Reader) (int, http.Header, []byte, error) {
	opts := rest.Opts{Method: method, RootURL: url, ExtraHeaders: headers, ContentType: contentType, Body: body, IgnoreStatus: true}
	return p.do(ctx, &opts)
}

func (p *ProbeClient) do(ctx context.Context, opts *rest.Opts) (int, http.Header, []byte, error) {
	resp, err := p.f.srv.Call(ctx, opts)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, resp.Header, b, fmt.Errorf("reading body: %w", err)
	}
	return resp.StatusCode, resp.Header, b, nil
}

// SetAPIKey replaces the Api-Key sent by Raw (to probe how a bad key is
// rejected).
func (p *ProbeClient) SetAPIKey(key string) {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	p.f.apiKey = key
}

// UploadChunk sends one upload chunk exactly as the backend does (see
// Fs.uploadChunk), so a probe that succeeds with it validates the
// backend's chunk format. A non-2xx answer comes back as its status and
// error message rather than as an error.
func (p *ProbeClient) UploadChunk(ctx context.Context, url, name string, offset int64, chunk []byte) (status int, body []byte, err error) {
	status, body, err = p.f.uploadChunk(ctx, url, name, offset, chunk)
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return apiErr.Status, []byte(apiErr.Message), nil
	}
	return status, body, err
}

// ChunkSize is the backend's default upload chunk size.
const ChunkSize = int64(defaultChunkSize)
