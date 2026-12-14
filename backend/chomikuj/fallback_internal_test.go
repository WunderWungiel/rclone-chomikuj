package chomikuj

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fallbackFixture serves a 100-byte file "f.bin" from a file host whose
// download URLs say https:// but which only speaks plain HTTP. ctx
// configures the Fs's HTTP clients.
func fallbackFixture(ctx context.Context, t *testing.T, enabled bool) (*fakeTree, *Fs, []byte) {
	ft := newFakeTree()
	data := testData(100)
	ft.addFile("0", "f", "bin", int64(len(data)))
	ft.fileURLHTTPS = true
	srv := newFakeServer(t, ft.handle(t))
	opt := &Options{
		Username:             "user",
		Password:             obscure.MustObscure("secret"),
		UserAgent:            "android/3.8.4 (test)",
		RootFolderID:         "0",
		Enc:                  defaultEncoding,
		DownloadHTTPFallback: enabled,
	}
	f, err := newFs(ctx, "test", "", opt, srv.URL)
	require.NoError(t, err)
	return ft, f.(*Fs), data
}

func fileHostName(ft *fakeTree) string {
	return strings.TrimPrefix(ft.fileHost.URL, "http://")
}

func readAll(t *testing.T, rc io.ReadCloser) []byte {
	t.Helper()
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	return got
}

func TestHTTPFallbackOffFails(t *testing.T) {
	ft, f, _ := fallbackFixture(context.Background(), t, false)
	_, err := f.NewObject(context.Background(), "f.bin")
	require.Error(t, err, "without the option a broken HTTPS host fails")
	assert.Empty(t, ft.fileHostRanges, "nothing reached the host over HTTP")
}

func TestHTTPFallbackOpen(t *testing.T) {
	// --header and --use-cookies must not reach the host over HTTP.
	ctx, ci := fs.AddConfig(context.Background())
	ci.Headers = []*fs.HTTPOption{{Key: "Authorization", Value: "Bearer secret"}}
	ci.Cookie = true
	ft, f, data := fallbackFixture(ctx, t, true)
	host := fileHostName(ft)

	o, err := f.NewObject(ctx, "f.bin")
	require.NoError(t, err)
	assert.Equal(t, int64(100), o.Size(), "the size read falls back too")
	assert.True(t, f.fallback.active(host))

	// Ranges are kept; other headers (--header-download) are dropped.
	rc, err := o.Open(ctx, &fs.RangeOption{Start: 10, End: 19}, &fs.HTTPOption{Key: "X-Secret", Value: "x"})
	require.NoError(t, err)
	assert.Equal(t, data[10:20], readAll(t, rc))
	rc, err = o.Open(ctx, &fs.SeekOption{Offset: 95})
	require.NoError(t, err)
	assert.Equal(t, data[95:], readAll(t, rc))
	rc, err = o.Open(ctx)
	require.NoError(t, err)
	assert.Equal(t, data, readAll(t, rc))

	assert.Equal(t, []string{"bytes=0-0", "bytes=10-19", "bytes=95-99", ""}, ft.fileHostRanges)
	assert.Equal(t, []string{"", "", "", ""}, ft.fileHostAuth, "no credentials, cookies or extra headers over HTTP")
}

func TestHTTPFallbackRecheck(t *testing.T) {
	ft, f, _ := fallbackFixture(context.Background(), t, true)
	host := fileHostName(ft)
	now := time.Unix(1000, 0)
	f.fallback.now = func() time.Time { return now }
	ctx := context.Background()

	o, err := f.NewObject(ctx, "f.bin")
	require.NoError(t, err)
	first := f.fallback.until[host]
	assert.Equal(t, now.Add(f.fallback.recheck), first)

	// While on HTTP, HTTPS isn't tried: the deadline stays.
	now = now.Add(f.fallback.recheck / 2)
	rc, err := o.Open(ctx)
	require.NoError(t, err)
	readAll(t, rc)
	assert.Equal(t, first, f.fallback.until[host])

	// Past it HTTPS is tried again, fails, and the host goes back on HTTP.
	now = first
	assert.False(t, f.fallback.active(host))
	rc, err = o.Open(ctx)
	require.NoError(t, err)
	readAll(t, rc)
	assert.Equal(t, now.Add(f.fallback.recheck), f.fallback.until[host])
}

func TestHTTPFallbackHTTPSWorksAgain(t *testing.T) {
	tlsHost := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ok" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(tlsHost.Close)
	ctx, ci := fs.AddConfig(context.Background())
	ci.InsecureSkipVerify = true
	f := newClientFs(ctx, &Options{DownloadHTTPFallback: true}, "https://api.invalid")
	host := strings.TrimPrefix(tlsHost.URL, "https://")
	now := time.Unix(1000, 0)
	f.fallback.now = func() time.Time { return now }

	// An HTTP error over HTTPS is an answer: no fallback.
	_, err := f.fileGet(ctx, tlsHost.URL+"/missing", nil)
	require.Error(t, err)
	assert.False(t, f.fallback.active(host))

	// Once the recheck time is past, HTTPS that works takes the host off HTTP.
	f.fallback.mark(host)
	now = now.Add(f.fallback.recheck)
	resp, err := f.fileGet(ctx, tlsHost.URL+"/ok", nil)
	require.NoError(t, err)
	assert.Equal(t, []byte("hello"), readAll(t, resp.Body))
	assert.NotContains(t, f.fallback.until, host)
}

func TestHTTPFallbackNeverForAPIHost(t *testing.T) {
	f := newClientFs(context.Background(), &Options{DownloadHTTPFallback: true}, "https://127.0.0.1:1")
	_, err := f.fileGet(context.Background(), "https://127.0.0.1:1/dl/1", nil)
	require.Error(t, err)
	assert.Empty(t, f.fallback.until, "the API host is never put on HTTP")
}

func TestIsHTTPSFailure(t *testing.T) {
	ctx := context.Background()
	opErr := &url.Error{Op: "Get", URL: "https://x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}
	assert.True(t, isHTTPSFailure(ctx, nil, opErr))
	assert.True(t, isHTTPSFailure(ctx, nil, &url.Error{Op: "Get", URL: "https://x", Err: io.EOF}))
	assert.True(t, isHTTPSFailure(ctx, nil, errors.New("net/http: TLS handshake timeout")))
	assert.False(t, isHTTPSFailure(ctx, nil, nil))
	assert.False(t, isHTTPSFailure(ctx, &http.Response{StatusCode: 404}, errors.New("not found")), "the host answered")
	dnsErr := &url.Error{Op: "Get", URL: "https://x", Err: &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "x"}}}
	assert.False(t, isHTTPSFailure(ctx, nil, dnsErr), "HTTP needs the same name")
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	assert.False(t, isHTTPSFailure(cctx, nil, opErr), "cancelled, not failed")
}

func TestPlainURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://s1.chomikuj.pl/File.aspx?e=a&pv=2": "http://s1.chomikuj.pl/File.aspx?e=a&pv=2",
		"https://s1.chomikuj.pl:443/f":              "http://s1.chomikuj.pl/f",
		"https://s1.chomikuj.pl:8443/f":             "http://s1.chomikuj.pl:8443/f",
		"https://[::1]:443/f":                       "http://[::1]/f",
	} {
		u, err := url.Parse(in)
		require.NoError(t, err)
		assert.Equal(t, want, plainURL(u), in)
	}
}
