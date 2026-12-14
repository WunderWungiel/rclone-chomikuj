package chomikuj

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/rest"
)

// defaultFallbackRecheck is how long a file host stays on plain HTTP
// before HTTPS is tried again, by default.
const defaultFallbackRecheck = fs.Duration(15 * time.Minute)

// httpFallback remembers the file hosts whose HTTPS failed, and until
// when their downloads go over plain HTTP instead.
type httpFallback struct {
	recheck time.Duration
	now     func() time.Time

	mu    sync.Mutex
	until map[string]time.Time // host -> when to try HTTPS again
}

func newHTTPFallback(recheck time.Duration) *httpFallback {
	return &httpFallback{recheck: recheck, now: time.Now, until: map[string]time.Time{}}
}

// active reports whether downloads from host go over plain HTTP now. Once
// the recheck time is past it says no, so that HTTPS is tried again.
func (h *httpFallback) active(host string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.until[host]
	return ok && h.now().Before(t)
}

// mark puts host on plain HTTP for the recheck time. It reports whether
// host wasn't on it already, so that the switch is logged once.
func (h *httpFallback) mark(host string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, was := h.until[host]
	now := h.now()
	h.until[host] = now.Add(h.recheck)
	return !was || !now.Before(t)
}

// clear takes host off plain HTTP, after HTTPS to it worked again. It
// reports whether host was on it.
func (h *httpFallback) clear(host string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, was := h.until[host]
	delete(h.until, host)
	return was
}

// newPlainClient makes the client for plain HTTP downloads. It sends no
// cookies (--use-cookies is off) and no --header headers, whatever the
// configuration says: nothing but the request itself leaves over HTTP.
func newPlainClient(ctx context.Context) *rest.Client {
	ctx, ci := fs.AddConfig(ctx)
	ci.Cookie = false
	ci.Headers = nil
	client := fshttp.NewClient(ctx)
	client.Jar = nil
	return rest.NewClient(client).SetErrorHandler(errorHandler)
}

// isHTTPSFailure reports whether err, from a request over HTTPS, is a
// failure to connect or to set up TLS: no HTTP answer came back. A DNS
// failure doesn't count, as plain HTTP needs the same name.
func isHTTPSFailure(ctx context.Context, resp *http.Response, err error) bool {
	if err == nil || resp != nil || ctx.Err() != nil {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return false
	}
	var (
		recordErr  tls.RecordHeaderError
		verifyErr  *tls.CertificateVerificationError
		alertErr   tls.AlertError
		authErr    x509.UnknownAuthorityError
		hostErr    x509.HostnameError
		invalidErr x509.CertificateInvalidError
		opErr      *net.OpError
	)
	switch {
	case errors.As(err, &recordErr), errors.As(err, &verifyErr), errors.As(err, &alertErr),
		errors.As(err, &authErr), errors.As(err, &hostErr), errors.As(err, &invalidErr),
		errors.As(err, &opErr),
		// The host answered HTTPS with plain HTTP.
		errors.Is(err, http.ErrSchemeMismatch),
		// The host closed the connection during the handshake.
		errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "tls: ") || strings.Contains(msg, "TLS handshake")
}

// plainURL returns u over plain HTTP. An explicit port 443 is dropped.
func plainURL(u *url.URL) string {
	p := *u
	p.Scheme = "http"
	if p.Port() == "443" {
		p.Host = p.Hostname()
		if strings.Contains(p.Host, ":") {
			p.Host = "[" + p.Host + "]"
		}
	}
	return p.String()
}

// plainOptions keeps the options that may go over plain HTTP: the range
// to read. Any other header, such as from --header-download, is dropped.
func plainOptions(options []fs.OpenOption) []fs.OpenOption {
	var out []fs.OpenOption
	for _, o := range options {
		switch o.(type) {
		case *fs.RangeOption, *fs.SeekOption:
			out = append(out, o)
		}
	}
	return out
}

// fileGet GETs a file from the file host at rawURL (from files/download),
// sending options. Without download_http_fallback it goes over the URL as
// given. With it, if HTTPS to the host fails to connect or to set up TLS,
// the host is put on plain HTTP for download_http_fallback_recheck and
// the GET is made again over HTTP at once. Only file hosts are ever
// fetched over HTTP, never the API host, and only with the range, the URL
// itself and the User-Agent: no Api-Key, Token, cookie or --header.
func (f *Fs) fileGet(ctx context.Context, rawURL string, options []fs.OpenOption) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if f.fallback == nil || err != nil || u.Scheme != "https" || u.User != nil ||
		strings.EqualFold(u.Host, f.apiHost) {
		return f.srv.Call(ctx, &rest.Opts{Method: "GET", RootURL: rawURL, Options: options})
	}
	host := strings.ToLower(u.Host)
	if !f.fallback.active(host) {
		resp, err := f.srv.Call(ctx, &rest.Opts{Method: "GET", RootURL: rawURL, Options: options})
		if !isHTTPSFailure(ctx, resp, err) {
			if resp != nil && f.fallback.clear(host) {
				fs.Logf(f, "HTTPS to file host %s works again", host)
			}
			return resp, err
		}
		if f.fallback.mark(host) {
			fs.Logf(f, "HTTPS to file host %s failed, downloading over plain HTTP for %v: %v", host, f.fallback.recheck, err)
		}
	}
	fs.Debugf(f, "Downloading over plain HTTP from %s", host)
	return f.plainSrv.Call(ctx, &rest.Opts{Method: "GET", RootURL: plainURL(u), Options: plainOptions(options)})
}
