package chomikuj

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WunderWungiel/rclone-chomikuj/backend/chomikuj/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeServer struct {
	*httptest.Server
	logins   atomic.Int32
	requests atomic.Int32
	// handle serves non-login requests; body is the raw request body.
	handle func(w http.ResponseWriter, r *http.Request, body []byte)
	// lastKey is the Api-Key issued by the latest login.
	keyN atomic.Int32
	// accountID is the AccountId logins answer; 0 means 42.
	accountID int
}

func newFakeServer(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body []byte)) *fakeServer {
	fsrv := &fakeServer{handle: handle}
	fsrv.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fsrv.requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		// The signed string must equal the request URI as received.
		assert.Equal(t, api.Sign(r.URL.RequestURI(), body), r.Header.Get("Token"), "bad signature for %s", r.URL.RequestURI())
		if r.URL.Path == "/api/v3/account/login" {
			fsrv.logins.Add(1)
			assert.Empty(t, r.Header.Get("Api-Key"), "login must not send Api-Key")
			var req api.LoginRequest
			require.NoError(t, json.Unmarshal(body, &req))
			assert.Equal(t, "user", req.AccountName)
			assert.Equal(t, "secret", req.Password)
			n := fsrv.keyN.Add(1)
			account := fsrv.accountID
			if account == 0 {
				account = 42
			}
			_, _ = fmt.Fprintf(w, `{"ApiKey":"key%c","AccountId":%d,"AccountName":"user"}`, '0'+n, account)
			return
		}
		fsrv.handle(w, r, body)
	}))
	t.Cleanup(fsrv.Close)
	return fsrv
}

// newTestFs makes a logged-out Fs with no dircache.
func newTestFs(t *testing.T, rootURL string) *Fs {
	opt := &Options{
		Username:  "user",
		Password:  obscure.MustObscure("secret"),
		UserAgent: "android/3.8.4 (test)",
	}
	return newClientFs(context.Background(), opt, rootURL)
}

func TestCallSignsExactQuery(t *testing.T) {
	var gotURI, gotUA, gotKey string
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		gotURI = r.URL.RequestURI()
		gotUA = r.Header.Get("User-Agent")
		gotKey = r.Header.Get("Api-Key")
		_, _ = w.Write([]byte(`{"Owner":"x"}`))
	})
	f := newTestFs(t, srv.URL)
	require.NoError(t, f.login(context.Background()))
	assert.Equal(t, "key1", f.apiKey)
	assert.Equal(t, "42", f.accountID)
	assert.Equal(t, "user", f.accountName)

	var out struct{ Owner string }
	_, err := f.call(context.Background(), "GET", "/api/v3/folders", [][2]string{{"AccountId", "5"}, {"Parent", "0"}, {"page", "2"}}, nil, &out)
	require.NoError(t, err)
	assert.Equal(t, "x", out.Owner)
	assert.Equal(t, "/api/v3/folders?AccountId=5&Parent=0&page=2", gotURI)
	assert.Equal(t, "android/3.8.4 (test)", gotUA)
	assert.Equal(t, "key1", gotKey)
}

func TestCallEscapesQueryValues(t *testing.T) {
	var gotURI string
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		gotURI = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{}`))
	})
	f := newTestFs(t, srv.URL)
	_, err := f.call(context.Background(), "GET", "/api/v3/files/download", [][2]string{{"fileId", "a b&c"}}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "/api/v3/files/download?fileId=a+b%26c", gotURI)
}

func TestCallLogsInLazily(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		assert.Equal(t, "key1", r.Header.Get("Api-Key"))
		_, _ = w.Write([]byte(`{}`))
	})
	f := newTestFs(t, srv.URL)
	_, err := f.call(context.Background(), "GET", "/api/v3/account/info", nil, nil, nil)
	require.NoError(t, err)
	assert.EqualValues(t, 1, srv.logins.Load())
}

func TestCallBodyEncoding(t *testing.T) {
	var got []byte
	var gotToken string
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		got, gotToken = body, r.Header.Get("Token")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		_, _ = w.Write([]byte(`{}`))
	})
	f := newTestFs(t, srv.URL)
	in := map[string]any{"FolderName": "ż<&>😀\x7f", "ParentId": "0"}
	_, err := f.call(context.Background(), "POST", "/api/v3/folders/create", nil, in, nil)
	require.NoError(t, err)
	// Compact UTF-8, no HTML escaping: the real server checks the Token
	// against the characters themselves, not \uXXXX escapes (a name with
	// ż was refused with 403 "Request token is invalid" when escaped).
	assert.Equal(t, "{\"FolderName\":\"ż<&>😀\x7f\",\"ParentId\":\"0\"}", string(got))
	assert.Equal(t, api.Sign("/api/v3/folders/create", got), gotToken)
}

func TestCallRelogsOn401(t *testing.T) {
	var n atomic.Int32
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		assert.Equal(t, "key2", r.Header.Get("Api-Key"))
		_, _ = w.Write([]byte(`{"Owner":"ok"}`))
	})
	f := newTestFs(t, srv.URL)
	var out struct{ Owner string }
	_, err := f.call(context.Background(), "GET", "/api/v3/account/info", nil, nil, &out)
	require.NoError(t, err)
	assert.Equal(t, "ok", out.Owner)
	assert.EqualValues(t, 2, srv.logins.Load())
}

func TestCallRelogsOnlyOnce(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"Code":99,"Message":"nope"}`))
	})
	f := newTestFs(t, srv.URL)
	_, err := f.call(context.Background(), "GET", "/api/v3/account/info", nil, nil, nil)
	var e *api.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 401, e.Status)
	assert.Equal(t, 99, e.Code)
	assert.EqualValues(t, 2, srv.logins.Load())
}

func TestCallNoReloginOnPasswordRequired(t *testing.T) {
	// Code 2
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"Code":2,"Message":"pw"}`))
	})
	f := newTestFs(t, srv.URL)
	_, err := f.call(context.Background(), "GET", "/api/v3/folders", nil, nil, nil)
	var e *api.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 2, e.Code)
	assert.EqualValues(t, 1, srv.logins.Load())
	// Code 12
	srv = newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"Code":12,"Message":"pw"}`))
	})
	f = newTestFs(t, srv.URL)
	_, err = f.call(context.Background(), "GET", "/api/v3/folders", nil, nil, nil)
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 12, e.Code)
	assert.EqualValues(t, 1, srv.logins.Load())
}

// fastCloudflareBackoff makes Cloudflare retries wait 1 ms for the test.
func fastCloudflareBackoff(t *testing.T) {
	old := cloudflareBackoff
	cloudflareBackoff = time.Millisecond
	t.Cleanup(func() { cloudflareBackoff = old })
}

func TestCloudflareDetected(t *testing.T) {
	fastCloudflareBackoff(t)
	for name, serve := range map[string]func(w http.ResponseWriter){
		"html": writeCloudflare,
		"header": func(w http.ResponseWriter) {
			w.Header().Set("cf-mitigated", "challenge")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`x`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) { serve(w) })
			ctx, ci := fs.AddConfig(context.Background())
			ci.LowLevelRetries = 2
			f := newClientFs(ctx, &Options{Username: "user", Password: obscure.MustObscure("secret"), UserAgent: "android/3.8.4 (test)"}, srv.URL)
			// pre-login so request count is only the call
			require.NoError(t, f.login(context.Background()))
			before := srv.requests.Load()
			_, err := f.call(context.Background(), "GET", "/api/v3/account/info", nil, nil, nil)
			require.Error(t, err)
			assert.True(t, errors.Is(err, api.ErrCloudflare), "got %v", err)
			assert.EqualValues(t, 2, srv.requests.Load()-before, "tried --low-level-retries times")
		})
	}
}

// cloudflareListFixture answers the first challenges listing calls with a
// Cloudflare challenge (all of them if challenges < 0), and counts them.
func cloudflareListFixture(t *testing.T, ctx context.Context, challenges int32) (*Fs, *atomic.Int32) {
	fastCloudflareBackoff(t)
	ft := newFakeTree()
	ft.addFile("0", "a", "bin", 10)
	handle := ft.handle(t)
	var calls atomic.Int32
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/api/v3/folders" {
			if n := calls.Add(1); challenges < 0 || n <= challenges {
				writeCloudflare(w)
				return
			}
		}
		handle(w, r, body)
	})
	opt := &Options{Username: "user", Password: obscure.MustObscure("secret"), UserAgent: "android/3.8.4 (test)", RootFolderID: "0", Enc: defaultEncoding}
	f, err := newFs(ctx, "test", "", opt, srv.URL)
	require.NoError(t, err)
	return f.(*Fs), &calls
}

func TestCloudflareRetried(t *testing.T) {
	f, calls := cloudflareListFixture(t, context.Background(), 2)
	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	assert.EqualValues(t, 3, calls.Load())
}

func TestCloudflareGivesUp(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.LowLevelRetries = 3
	f, calls := cloudflareListFixture(t, ctx, -1)
	_, err := f.List(ctx, "")
	require.Error(t, err)
	assert.True(t, errors.Is(err, api.ErrCloudflare), "got %v", err)
	assert.EqualValues(t, 3, calls.Load(), "exactly --low-level-retries attempts")
}

// cloudflareFolderFs makes a logged-in client Fs whose folder listings are
// always answered with a Cloudflare challenge, signalling challenged after
// each one; other calls answer {}. Cloudflare retries wait backoff.
func cloudflareFolderFs(t *testing.T, ctx context.Context, backoff time.Duration) (f *Fs, challenged chan time.Time) {
	old := cloudflareBackoff
	cloudflareBackoff = backoff
	t.Cleanup(func() { cloudflareBackoff = old })
	challenged = make(chan time.Time, 10)
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/api/v3/folders" {
			writeCloudflare(w)
			challenged <- time.Now()
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	f = newClientFs(ctx, &Options{Username: "user", Password: obscure.MustObscure("secret"), UserAgent: "android/3.8.4 (test)"}, srv.URL)
	require.NoError(t, f.login(context.Background()))
	return f, challenged
}

func TestCloudflareFirstRetryWaits(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.LowLevelRetries = 2
	f, challenged := cloudflareFolderFs(t, ctx, 300*time.Millisecond)
	_, err := f.call(ctx, "GET", "/api/v3/folders", nil, nil, nil)
	require.ErrorIs(t, err, api.ErrCloudflare)
	first, second := <-challenged, <-challenged
	assert.GreaterOrEqual(t, second.Sub(first), 300*time.Millisecond, "the first retry waits the backoff")
}

func TestCloudflareDoesNotStallOtherCalls(t *testing.T) {
	// Only the challenged call waits: other calls go on at the usual pace.
	ctx, ci := fs.AddConfig(context.Background())
	ci.LowLevelRetries = 2
	f, challenged := cloudflareFolderFs(t, ctx, time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.call(ctx, "GET", "/api/v3/folders", nil, nil, nil)
	}()
	<-challenged
	start := time.Now()
	for range 3 {
		_, err := f.call(ctx, "GET", "/api/v3/account/info", nil, nil, nil)
		require.NoError(t, err)
	}
	assert.Less(t, time.Since(start), 500*time.Millisecond)
	<-done
}

func TestCloudflareWaitCancelled(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.LowLevelRetries = 2
	f, challenged := cloudflareFolderFs(t, ctx, time.Minute)
	ctx, cancel := context.WithCancel(ctx)
	go func() { <-challenged; cancel() }()
	start := time.Now()
	_, err := f.call(ctx, "GET", "/api/v3/folders", nil, nil, nil)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "a cancelled context ends the wait")
}

func TestUploadChunkCloudflareRetried(t *testing.T) {
	// A challenge comes before the upload host sees the chunk, so the
	// chunk is sent again at the same offset.
	fastCloudflareBackoff(t)
	ft, f := uploadFixture(t)
	ft.chunkCloudflare[1] = true
	data := testData(1000)
	info, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", int64(len(data)), crc32String(crc32.ChecksumIEEE(data)))
	require.NoError(t, err)
	assert.Equal(t, []string{"0-1000", "0-1000"}, chunkRanges(ft))
	assert.Equal(t, data, ft.fileContent(info.FileID))
}

func TestCallRetriesOn5xx(t *testing.T) {
	var n atomic.Int32
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if n.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`oops`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	f := newTestFs(t, srv.URL)
	_, err := f.call(context.Background(), "GET", "/api/v3/account/info", nil, nil, nil)
	require.NoError(t, err)
	assert.EqualValues(t, 3, n.Load())
}

func TestCallDecodesError(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"Code":7,"Message":"bad thing"}`))
	})
	f := newTestFs(t, srv.URL)
	_, err := f.call(context.Background(), "POST", "/api/v3/files/delete", nil, map[string]any{"Files": []int{1}}, nil)
	var e *api.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, api.Error{Status: 400, Code: 7, Message: "bad thing"}, *e)
}

func TestListPaginates(t *testing.T) {
	ft := newFakeTree()
	ft.pageSize = 2
	ft.addFolder("0", "d1")
	ft.addFolder("0", "d2")
	ft.addFile("0", "a", "txt", 1)
	ft.addFile("0", "b", "txt", 2)
	ft.addFile("0", "c", "txt", 3)
	srv := newFakeServer(t, ft.handle(t))
	f := newTestFs(t, srv.URL)

	var names []string
	err := f.listAll(context.Background(), "0", func(item listItem) bool {
		if item.Folder != nil {
			names = append(names, item.Folder.Name)
		} else {
			names = append(names, item.File.FileName)
		}
		return false
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"d1", "d2", "a", "b", "c"}, names)
	assert.Equal(t, 3, ft.listCalls)
}

func TestListStopsOnEmptyPage(t *testing.T) {
	// The server keeps claiming a next page; an empty page must end it.
	var pages []string
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		switch page {
		case "1":
			_, _ = w.Write([]byte(`{"Folders":[{"Id":1,"Name":"x"}],"Files":[],"IsNextPageAvailable":true}`))
		case "2":
			_, _ = w.Write([]byte(`{"Folders":[],"Files":[{"FileId":2,"FileName":"y","FileType":"","Size":1}],"IsNextPageAvailable":true}`))
		default:
			_, _ = w.Write([]byte(`{"Folders":[],"Files":[],"IsNextPageAvailable":true}`))
		}
	})
	f := newTestFs(t, srv.URL)
	n := 0
	require.NoError(t, f.listAll(context.Background(), "0", func(listItem) bool { n++; return false }))
	assert.Equal(t, 2, n)
	assert.Equal(t, []string{"1", "2", "3"}, pages)
}

func TestListStopsWhenCallbackSaysSo(t *testing.T) {
	ft := newFakeTree()
	ft.pageSize = 1
	ft.addFile("0", "a", "txt", 1)
	ft.addFile("0", "b", "txt", 2)
	srv := newFakeServer(t, ft.handle(t))
	f := newTestFs(t, srv.URL)
	require.NoError(t, f.listAll(context.Background(), "0", func(listItem) bool { return true }))
	assert.Equal(t, 1, ft.listCalls)
}

func TestFileDisplayName(t *testing.T) {
	for _, tc := range []struct {
		in   api.File
		want string
	}{
		{api.File{FileName: "a", FileType: "txt"}, "a.txt"},
		{api.File{FileName: "a.TXT", FileType: "txt"}, "a.TXT"},
		{api.File{FileName: "a.txt", FileType: "TXT"}, "a.txt"},
		{api.File{FileName: "Makefile", FileType: ""}, "Makefile"},
		{api.File{FileName: "archive.tar", FileType: "gz"}, "archive.tar.gz"},
		{api.File{FileName: "photo.jpg", FileType: "jpg"}, "photo.jpg"},
	} {
		assert.Equal(t, tc.want, fileDisplayName(&tc.in), "%+v", tc.in)
	}
}

// testNewFs builds a full Fs (as NewFs would) against the fake server.
func testNewFs(t *testing.T, srv *fakeServer, root string) (fs.Fs, error) {
	opt := &Options{
		Username:     "user",
		Password:     obscure.MustObscure("secret"),
		UserAgent:    "android/3.8.4 (test)",
		RootFolderID: "0",
		Enc:          defaultEncoding,
	}
	return newFs(context.Background(), "test", root, opt, srv.URL)
}

var defaultEncoding = encoder.Base |
	encoder.EncodeWin |
	encoder.EncodeBackSlash |
	encoder.EncodeInvalidUtf8 |
	encoder.EncodeLeftSpace |
	encoder.EncodeRightSpace

func TestFsFeatures(t *testing.T) {
	ft := newFakeTree()
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	assert.Equal(t, fs.ModTimeNotSupported, f.Precision())
	assert.Equal(t, hash.Set(hash.None), f.Hashes())
	assert.True(t, f.Features().CaseInsensitive)
	assert.True(t, f.Features().CanHaveEmptyDirectories)
	assert.False(t, f.Features().ReadMimeType)
	assert.False(t, f.Features().DuplicateFiles)
	assert.Equal(t, "test", f.Name())
	assert.Equal(t, "", f.Root())
}

func TestMkdirCreatesNestedAndFindLeafIsCaseInsensitive(t *testing.T) {
	ft := newFakeTree()
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, f.Mkdir(ctx, "a/b"))
	assert.Equal(t, []string{"a", "b"}, ft.created)

	// A case-different (and differently normalised) name finds the same folder.
	f2, err := testNewFs(t, srv, "A")
	require.NoError(t, err)
	require.NoError(t, f2.Mkdir(ctx, "B"))
	assert.Equal(t, []string{"a", "b"}, ft.created, "no new folder should be made")

	ft.addFolder("0", "café") // decomposed e + acute
	f3 := f.(*Fs)
	id, found, err := f3.FindLeaf(ctx, "0", "CAFÉ")
	require.NoError(t, err)
	assert.True(t, found)
	assert.NotEmpty(t, id)

	_, found, err = f3.FindLeaf(ctx, "0", "nope")
	require.NoError(t, err)
	assert.False(t, found)
}

func TestCreateDirWithoutFolderIDRelists(t *testing.T) {
	ft := newFakeTree()
	ft.omitCreateID = true
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	id, err := f.(*Fs).CreateDir(context.Background(), "0", "New")
	require.NoError(t, err)
	assert.Equal(t, string(ft.folders["0"][0].ID), id)
}

func TestCreateDirReturnsFolderID(t *testing.T) {
	ft := newFakeTree()
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	id, err := f.(*Fs).CreateDir(context.Background(), "0", "New")
	require.NoError(t, err)
	assert.Equal(t, string(ft.folders["0"][0].ID), id)
}

func TestEncodingRoundTrip(t *testing.T) {
	ft := newFakeTree()
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	ctx := context.Background()
	const name = "a?b*:c"
	require.NoError(t, f.Mkdir(ctx, name))
	require.Len(t, ft.created, 1)
	assert.NotEqual(t, name, ft.created[0], "name must be encoded on the wire")
	assert.Equal(t, f.(*Fs).opt.Enc.FromStandardName(name), ft.created[0])

	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, name, entries[0].Remote())
}

func TestNewFsRootIsFile(t *testing.T) {
	ft := newFakeTree()
	dir := ft.addFolder("0", "dir")
	ft.addFile(dir, "file", "txt", 7)
	srv := newFakeServer(t, ft.handle(t))

	f, err := testNewFs(t, srv, "dir/file.txt")
	assert.Equal(t, fs.ErrorIsFile, err)
	require.NotNil(t, f)
	assert.Equal(t, "dir", f.Root())
	o, err := f.NewObject(context.Background(), "file.txt")
	require.NoError(t, err)
	assert.Equal(t, int64(7), o.Size())

	// A missing root is not an error.
	f, err = testNewFs(t, srv, "dir/missing.txt")
	require.NoError(t, err)
	assert.Equal(t, "dir/missing.txt", f.Root())
	f, err = testNewFs(t, srv, "nodir/x")
	require.NoError(t, err)
	assert.Equal(t, "nodir/x", f.Root())
}

func TestNewObject(t *testing.T) {
	ft := newFakeTree()
	dir := ft.addFolder("0", "dir")
	ft.addFolder("0", "sub")
	ft.addFile("0", "hello", "txt", 1048576)
	id := ft.addFile(dir, "photo.jpg", "jpg", 2048)
	ft.addFile("0", "small", "bin", 1000) // lists as 0 KiB
	ft.addFile("0", "empty", "bin", 0)
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	ctx := context.Background()

	// The exact size is fetched, whatever exact_size says.
	for name, size := range map[string]int64{"small.bin": 1000, "empty.bin": 0} {
		o, err := f.NewObject(ctx, name)
		require.NoError(t, err)
		assert.Equal(t, size, o.Size(), name)
	}

	o, err := f.NewObject(ctx, "hello.txt")
	require.NoError(t, err)
	assert.Equal(t, "hello.txt", o.Remote())
	assert.Equal(t, int64(1048576), o.Size())
	assert.Equal(t, "hello.txt", o.String())
	assert.True(t, o.Storable())
	_, err = o.Hash(ctx, hash.CRC32)
	assert.Equal(t, hash.ErrUnsupported, err)
	assert.Equal(t, fs.ErrorCantSetModTime, o.SetModTime(ctx, time.Now()))

	// case-insensitive, nested
	o, err = f.NewObject(ctx, "DIR/Photo.JPG")
	require.NoError(t, err)
	assert.Equal(t, int64(2048), o.Size())
	assert.Equal(t, id, o.(*Object).id)
	assert.Equal(t, dir, o.(*Object).parentID)

	_, err = f.NewObject(ctx, "nothing.txt")
	assert.Equal(t, fs.ErrorObjectNotFound, err)
	_, err = f.NewObject(ctx, "nodir/nothing.txt")
	assert.Equal(t, fs.ErrorObjectNotFound, err)
	_, err = f.NewObject(ctx, "sub")
	assert.Equal(t, fs.ErrorIsDir, err)
}

func TestList(t *testing.T) {
	ft := newFakeTree()
	ft.pageSize = 2
	dir := ft.addFolder("0", "dir")
	ft.addFolder("0", "Music")
	ft.addFile("0", "hello", "txt", 5)
	ft.addFile("0", "photo.jpg", "jpg", 6)
	ft.addFile(dir, "inner", "md", 7)
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	ctx := context.Background()

	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	got := map[string]string{}
	for _, e := range entries {
		switch e.(type) {
		case fs.Directory:
			got[e.Remote()] = "dir"
		case fs.Object:
			got[e.Remote()] = "file"
		}
	}
	assert.Equal(t, map[string]string{"dir": "dir", "Music": "dir", "hello.txt": "file", "photo.jpg": "file"}, got)

	entries, err = f.List(ctx, "dir")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "dir/inner.md", entries[0].Remote())
	assert.Equal(t, int64(-1), entries[0].Size(), "listed sizes are unknown without exact_size")
	assert.Equal(t, 0, ft.downloadCalls, "no size fetch without exact_size")

	_, err = f.List(ctx, "missing")
	assert.Equal(t, fs.ErrorDirNotFound, err)
}

func TestListExactSize(t *testing.T) {
	ft := newFakeTree()
	ft.addFolder("0", "dir")
	ft.addFile("0", "big", "bin", 1048576)
	ft.addFile("0", "small", "bin", 1000) // lists as 0 KiB
	ft.addFile("0", "empty", "bin", 0)
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	f.(*Fs).opt.ExactSize = true

	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)
	got := map[string]int64{}
	for _, e := range entries {
		got[e.Remote()] = e.Size()
	}
	assert.Equal(t, map[string]int64{"dir": -1, "big.bin": 1048576, "small.bin": 1000, "empty.bin": 0}, got)
	assert.Equal(t, 3, ft.downloadCalls, "one size fetch per file")
	assert.Equal(t, []string{"bytes=0-0", "bytes=0-0", "bytes=0-0"}, ft.fileHostRanges)
}

func TestSizeFromURL(t *testing.T) {
	for _, tc := range []struct {
		name        string
		serve       func(w http.ResponseWriter)
		want        int64
		wantUnknown bool   // the answer gives no size: errSizeUnknown
		wantErr     string // any other error
	}{{
		name: "partial",
		serve: func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 0-0/1048576")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
		},
		want: 1048576,
	}, {
		name: "partial, other range",
		serve: func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 0-1/5")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("xy"))
		},
		want: 5,
	}, {
		// the real server sends the whole file for bytes=0-0
		name: "partial, whole file (real server)",
		serve: func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 0-1048575/1048576")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, 1048576))
		},
		want: 1048576,
	}, {
		// the real server's answer for an empty file
		name: "empty file, 206 (real server)",
		serve: func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 0--1/0")
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusPartialContent)
		},
		want: 0,
	}, {
		name: "empty file, 416",
		serve: func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes */0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		},
		want: 0,
	}, {
		name: "empty file, 200",
		serve: func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		},
		want: 0,
	}, {
		name: "range ignored",
		serve: func(w http.ResponseWriter) {
			_, _ = w.Write([]byte("hello"))
		},
		wantUnknown: true,
	}, {
		name: "range ignored, unknown length",
		serve: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte("hello"))
		},
		wantUnknown: true,
	}, {
		name: "416 not empty",
		serve: func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes */5")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		},
		wantUnknown: true,
	}, {
		name: "bad Content-Range",
		serve: func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 0-0/*")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
		},
		wantUnknown: true,
	}, {
		name: "no Content-Range",
		serve: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
		},
		wantUnknown: true,
	}, {
		name: "unexpected status",
		serve: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusNoContent)
		},
		wantUnknown: true,
	}, {
		name: "not found",
		serve: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusNotFound)
		},
		wantErr: "404",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			var ranges []string
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ranges = append(ranges, r.Header.Get("Range"))
				tc.serve(w)
			}))
			t.Cleanup(host.Close)
			f := newTestFs(t, host.URL)
			size, err := f.sizeFromURL(context.Background(), host.URL+"/dl/1")
			assert.Equal(t, []string{"bytes=0-0"}, ranges)
			switch {
			case tc.wantUnknown:
				require.Error(t, err)
				assert.ErrorIs(t, err, errSizeUnknown)
			case tc.wantErr != "":
				require.Error(t, err)
				assert.NotErrorIs(t, err, errSizeUnknown)
				assert.Contains(t, err.Error(), tc.wantErr)
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.want, size)
			}
		})
	}
}

// sizeUnknownFixture has a file "odd.bin" whose file host ignores the
// Range (so its answer gives no size) beside a 1000-byte "ok.bin".
func sizeUnknownFixture(t *testing.T) (*fakeTree, *Fs) {
	ft := newFakeTree()
	odd := ft.addFile("0", "odd", "bin", 10)
	ft.addFile("0", "ok", "bin", 1000)
	ft.ignoreRange[odd] = true
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	return ft, f.(*Fs)
}

func TestNewObjectSizeUnknown(t *testing.T) {
	_, f := sizeUnknownFixture(t)
	ctx := context.Background()
	o, err := f.NewObject(ctx, "odd.bin")
	require.NoError(t, err, "a file whose size answer is odd is still found")
	assert.Equal(t, int64(-1), o.Size())
	o, err = f.NewObject(ctx, "ok.bin")
	require.NoError(t, err)
	assert.Equal(t, int64(1000), o.Size())
}

func TestListExactSizeUnknown(t *testing.T) {
	_, f := sizeUnknownFixture(t)
	f.opt.ExactSize = true
	entries, err := f.List(context.Background(), "")
	require.NoError(t, err, "an odd size answer must not fail the listing")
	got := map[string]int64{}
	for _, e := range entries {
		got[e.Remote()] = e.Size()
	}
	assert.Equal(t, map[string]int64{"odd.bin": -1, "ok.bin": 1000}, got)
}

// unavailableFixture has an unavailable file "gone.bin" (files/download
// answers 604) beside a 1000-byte "ok.bin".
func unavailableFixture(t *testing.T) (*fakeTree, *Fs) {
	ft := newFakeTree()
	gone := ft.addFile("0", "gone", "bin", 10)
	ft.addFile("0", "ok", "bin", 1000)
	ft.downloadCode[gone] = 604
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	return ft, f.(*Fs)
}

func TestNewObjectUnavailable(t *testing.T) {
	_, f := unavailableFixture(t)
	ctx := context.Background()
	o, err := f.NewObject(ctx, "gone.bin")
	require.NoError(t, err, "an unavailable file is still found")
	assert.Equal(t, int64(-1), o.Size())
	o, err = f.NewObject(ctx, "ok.bin")
	require.NoError(t, err)
	assert.Equal(t, int64(1000), o.Size())
}

func TestListExactSizeUnavailable(t *testing.T) {
	_, f := unavailableFixture(t)
	f.opt.ExactSize = true
	entries, err := f.List(context.Background(), "")
	require.NoError(t, err, "an unavailable file must not fail the listing")
	got := map[string]int64{}
	for _, e := range entries {
		got[e.Remote()] = e.Size()
	}
	assert.Equal(t, map[string]int64{"gone.bin": -1, "ok.bin": 1000}, got)
}

func TestExactSizeOtherErrorsFail(t *testing.T) {
	// Only an unavailable file gets size -1: other errors still fail.
	ft, f := unavailableFixture(t)
	ft.downloadCode[ft.files["0"][1].FileID] = 7
	_, err := f.NewObject(context.Background(), "ok.bin")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "download API error 7")
	f.opt.ExactSize = true
	_, err = f.List(context.Background(), "")
	require.Error(t, err)
}

func TestOpenUnknownSize(t *testing.T) {
	ft := newFakeTree()
	ft.addFile("0", "f", "bin", 100)
	data := testData(100)
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	ctx := context.Background()
	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	o := entries[0].(fs.Object)
	require.Equal(t, int64(-1), o.Size())
	for _, tc := range []struct {
		opt  fs.OpenOption
		want []byte
	}{
		{&fs.RangeOption{Start: 10, End: 19}, data[10:20]},
		{&fs.RangeOption{Start: 90, End: -1}, data[90:]},
		{&fs.RangeOption{Start: -1, End: 5}, data[95:]},
		{&fs.SeekOption{Offset: 42}, data[42:]},
		{nil, data},
	} {
		var opts []fs.OpenOption
		if tc.opt != nil {
			opts = append(opts, tc.opt)
		}
		rc, err := o.Open(ctx, opts...)
		require.NoError(t, err)
		got, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		assert.Equal(t, tc.want, got, "%v", tc.opt)
	}
}

// downloadFixture serves a 100-byte file "f.bin" in the root.
func downloadFixture(t *testing.T) (*fakeTree, *fakeServer, fs.Object, []byte) {
	ft := newFakeTree()
	data := make([]byte, 100)
	for i := range data {
		data[i] = byte(i)
	}
	id := ft.addFile("0", "f", "bin", int64(len(data)))
	ft.setContent(id, data)
	ft.startFileHost(t)
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	o, err := f.NewObject(context.Background(), "f.bin")
	require.NoError(t, err)
	// Forget the size fetch of NewObject.
	ft.mu.Lock()
	ft.downloadCalls, ft.fileHostRanges = 0, nil
	ft.mu.Unlock()
	return ft, srv, o, data
}

func TestOpenRange(t *testing.T) {
	ft, _, o, data := downloadFixture(t)
	rc, err := o.Open(context.Background(), &fs.RangeOption{Start: 10, End: 19})
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, data[10:20], got)
	assert.Equal(t, []string{"bytes=10-19"}, ft.fileHostRanges)
	assert.Equal(t, []string{"", ""}, ft.fileHostAuth, "no credentials to the file host (size fetch, download)")
}

func TestOpenWhole(t *testing.T) {
	_, _, o, data := downloadFixture(t)
	rc, err := o.Open(context.Background())
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, data, got)
}

func TestOpenUnavailable(t *testing.T) {
	for _, code := range []int{604, 605} {
		ft, _, o, _ := downloadFixture(t)
		ft.downloadCode[o.(*Object).id] = code
		_, err := o.Open(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "file unavailable")
		assert.True(t, fserrors.IsNoRetryError(err))
		assert.Equal(t, 1, ft.downloadCalls)
		assert.Empty(t, ft.fileHostRanges)
	}
}

func TestOpenOtherCode(t *testing.T) {
	ft, _, o, _ := downloadFixture(t)
	ft.downloadCode[o.(*Object).id] = 7
	_, err := o.Open(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "download API error 7")
	assert.True(t, fserrors.IsNoRetryError(err))
	assert.Equal(t, 1, ft.downloadCalls)
}

func TestOpenFreshURL(t *testing.T) {
	ft, _, o, _ := downloadFixture(t)
	for i := 0; i < 2; i++ {
		rc, err := o.Open(context.Background())
		require.NoError(t, err)
		require.NoError(t, rc.Close())
	}
	assert.Equal(t, 2, ft.downloadCalls)
}

func TestListDetectsPaginationLoop(t *testing.T) {
	// The server ignores page and always repeats the same page.
	var calls int
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls++
		_, _ = w.Write([]byte(`{"Folders":[{"Id":1,"Name":"x"}],"Files":[{"FileId":2,"FileName":"y","FileType":"","Size":1}],"IsNextPageAvailable":true}`))
	})
	f := newTestFs(t, srv.URL)
	err := f.listAll(context.Background(), "0", func(listItem) bool { return false })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pagination loop detected")
	assert.Equal(t, 2, calls)
}

func TestListPageCap(t *testing.T) {
	old := maxListPages
	maxListPages = 5
	t.Cleanup(func() { maxListPages = old })
	// Every page is new and non-empty, forever.
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		page := r.URL.Query().Get("page")
		_, _ = w.Write([]byte(`{"Folders":[],"Files":[{"FileId":` + page + `,"FileName":"y","FileType":"","Size":1}],"IsNextPageAvailable":true}`))
	})
	f := newTestFs(t, srv.URL)
	err := f.listAll(context.Background(), "0", func(listItem) bool { return false })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too many pages")
}

func TestCRCFormat(t *testing.T) {
	assert.Equal(t, "e8b7be43", crc32String(crc32.ChecksumIEEE([]byte("a"))))
	assert.Equal(t, "0", crc32String(0))

	// Find an input whose CRC32 has a leading zero nibble: it must not
	// be padded, like Python's format(crc, "x").
	var in []byte
	var sum uint32
	for i := 0; ; i++ {
		in = []byte(strconv.Itoa(i))
		if sum = crc32.ChecksumIEEE(in); sum < 0x10000000 {
			break
		}
	}
	got := crc32String(sum)
	assert.Less(t, len(got), 8, "CRC %08x of %q must not be zero-padded", sum, in)
	assert.NotEqual(t, byte('0'), got[0])
	assert.Equal(t, strconv.FormatUint(uint64(sum), 16), got)

	// rclone's hash.CRC32 strings are zero-padded: strip the padding.
	h, err := hash.NewMultiHasherTypes(hash.NewHashSet(hash.CRC32))
	require.NoError(t, err)
	_, _ = h.Write(in)
	padded := h.Sums()[hash.CRC32]
	require.Len(t, padded, 8)
	assert.Equal(t, got, normaliseCRC(padded))
	assert.Equal(t, "0", normaliseCRC("00000000"))
	assert.Equal(t, "abcd", normaliseCRC("0000ABCD"))
}

func TestDeleteItems(t *testing.T) {
	ft := newFakeTree()
	dir := ft.addFolder("0", "d")
	id := ft.addFile("0", "f", "bin", 1)
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	n, _ := strconv.ParseInt(dir, 10, 64)
	require.NoError(t, f.(*Fs).deleteItems(context.Background(), []int64{id}, nil))
	require.NoError(t, f.(*Fs).deleteItems(context.Background(), nil, []int64{n}))
	assert.Equal(t, []int64{id}, ft.deletedFiles)
	assert.Equal(t, []int64{n}, ft.deletedFolders)
	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestUploadChunkRequest(t *testing.T) {
	var (
		statuses []int
		calls    int
		gotRange string
		gotType  string
		gotAuth  string
		gotField string
		gotName  string
		gotDisp  string
		gotData  []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotRange = r.Header.Get("File-Range")
		gotType = r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Api-Key") + r.Header.Get("Token")
		_, params, err := mime.ParseMediaType(gotType)
		assert.NoError(t, err)
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if !assert.NoError(t, err) {
			w.WriteHeader(400)
			return
		}
		gotField, gotName, gotDisp = part.FormName(), part.FileName(), part.Header.Get("Content-Disposition")
		gotData, _ = io.ReadAll(part)
		w.WriteHeader(statuses[0])
		if statuses[0] == 200 {
			_, _ = w.Write([]byte(`{"FileId":123}`))
		}
		statuses = statuses[1:]
	}))
	t.Cleanup(srv.Close)
	f := newTestFs(t, srv.URL)
	ctx := context.Background()

	statuses = []int{206}
	status, _, err := f.uploadChunk(ctx, srv.URL+"/up", "a?b*c:d<e>f/g\"h\\i\x01j.txt", 10, []byte("hello"))
	require.NoError(t, err)
	assert.Equal(t, 206, status)
	assert.Equal(t, "10-15", gotRange)
	assert.Regexp(t, `^multipart/form-data;boundary=\S+$`, gotType)
	assert.Empty(t, gotAuth, "no credentials on chunk POSTs")
	assert.Equal(t, "files[]", gotField)
	assert.Equal(t, "a_b_c_d_e_f_g_h_i_j.txt", gotName)
	assert.Equal(t, `form-data; name="files[]";filename="a_b_c_d_e_f_g_h_i_j.txt"`, gotDisp)
	assert.Equal(t, []byte("hello"), gotData)

	// 503 is retried by the pacer, 408 is not: it is handled by
	// re-querying partialUpload
	calls = 0
	statuses = []int{503, 200}
	status, body, err := f.uploadChunk(ctx, srv.URL+"/up", "x", 0, []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, 200, status)
	assert.Equal(t, 2, calls)
	assert.JSONEq(t, `{"FileId":123}`, string(body), "the final chunk's answer is returned")

	calls = 0
	statuses = []int{408}
	_, _, err = f.uploadChunk(ctx, srv.URL+"/up", "x", 0, []byte("x"))
	var apiErr *api.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 408, apiErr.Status)
	assert.Equal(t, 1, calls)

	calls = 0
	statuses = []int{500}
	_, _, err = f.uploadChunk(ctx, srv.URL+"/up", "x", 0, []byte("x"))
	require.Error(t, err)
	assert.Equal(t, 1, calls)
}

// uploadFixture is an empty root with partialUpload, the chunk host and a
// 512 KiB chunk size.
func uploadFixture(t *testing.T) (*fakeTree, *Fs) {
	ft := newFakeTree()
	ft.startUploadHost(t)
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	f.(*Fs).opt.ChunkSize = 512 * fs.Kibi
	return ft, f.(*Fs)
}

// testData returns n bytes of deterministic test data.
func testData(n int) []byte {
	b := make([]byte, n)
	x := uint32(1)
	for i := range b {
		x = x*1664525 + 1013904223
		b[i] = byte(x >> 24)
	}
	return b
}

// streamOnly hides any io.ReaderAt / io.Seeker of a reader.
func streamOnly(b []byte) io.Reader { return io.MultiReader(bytes.NewReader(b)) }

func chunkRanges(ft *fakeTree) []string {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	var out []string
	for _, c := range ft.chunks {
		out = append(out, c.Range)
	}
	return out
}

func TestUploadChunks(t *testing.T) {
	ft, f := uploadFixture(t)
	data := testData(1258291)
	crc := crc32String(crc32.ChecksumIEEE(data))
	info, _, err := f.upload(context.Background(), streamOnly(data), "big file.bin", "0", int64(len(data)), crc)
	require.NoError(t, err)
	assert.Equal(t, []string{"0-524288", "524288-1048576", "1048576-1258291"}, chunkRanges(ft))
	for _, c := range ft.chunks {
		assert.Equal(t, "files[]", c.Field)
		assert.Equal(t, "big file.bin", c.Filename)
		assert.Empty(t, c.Auth)
	}
	require.Len(t, ft.partialCalls, 1)
	assert.Equal(t, api.PartialUploadRequest{Name: "big file.bin", Size: 1258291, FolderID: "0", Hash: crc}, ft.partialCalls[0])
	require.NotNil(t, info)
	assert.Equal(t, int64(len(data)), info.Size)
	assert.Equal(t, "big file.bin", fileDisplayName(info))
	assert.Equal(t, data, ft.fileContent(info.FileID))
}

func TestUploadResumesAfter408(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   func([]byte) io.Reader
	}{
		{"stream", streamOnly},
		{"readerAt", func(b []byte) io.Reader { return bytes.NewReader(b) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ft, f := uploadFixture(t)
			ft.chunkStatus[2] = 408
			data := testData(1258291)
			info, _, err := f.upload(context.Background(), tc.in(data), "f.bin", "0", int64(len(data)), crc32String(crc32.ChecksumIEEE(data)))
			require.NoError(t, err)
			assert.Equal(t, []string{"0-524288", "524288-1048576", "524288-1048576", "1048576-1258291"}, chunkRanges(ft))
			assert.Len(t, ft.partialCalls, 2)
			assert.Equal(t, data, ft.fileContent(info.FileID))
		})
	}
}

func TestUploadResumesAtServerOffset(t *testing.T) {
	// The server may hold more or fewer bytes than the chunk boundaries
	// after a 408: resume exactly where it says.
	ft, f := uploadFixture(t)
	data := testData(1258291)
	crc := crc32String(crc32.ChecksumIEEE(data))
	// A previous attempt left 1000 bytes on the server.
	ft.uploads[uploadKey(api.PartialUploadRequest{Name: "f.bin", Size: int64(len(data)), FolderID: "0", Hash: crc})] = &fakeUpload{id: 1, req: api.PartialUploadRequest{Name: "f.bin", Size: int64(len(data)), FolderID: "0", Hash: crc}, data: data[:1000]}
	info, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", int64(len(data)), crc)
	require.NoError(t, err)
	assert.Equal(t, []string{"1000-525288", "525288-1049576", "1049576-1258291"}, chunkRanges(ft))
	assert.Equal(t, data, ft.fileContent(info.FileID))
}

func TestUploadGivesUpAfterRepeated408(t *testing.T) {
	ft, f := uploadFixture(t)
	ft.chunkStatus[1], ft.chunkStatus[2], ft.chunkStatus[3] = 408, 408, 408
	data := testData(1000)
	_, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", int64(len(data)), crc32String(crc32.ChecksumIEEE(data)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")
	assert.True(t, fserrors.IsRetryError(err), "rclone should restart the Put: %v", err)
	assert.Len(t, ft.chunks, 3)
}

func TestUploadResyncsAfter410And500(t *testing.T) {
	// An expired upload (410) or a server error (500) on a chunk asks
	// partialUpload where to carry on, like a 408.
	for _, status := range []int{http.StatusGone, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			ft, f := uploadFixture(t)
			ft.chunkStatus[2] = status
			data := testData(1258291)
			info, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", int64(len(data)), crc32String(crc32.ChecksumIEEE(data)))
			require.NoError(t, err)
			assert.Equal(t, []string{"0-524288", "524288-1048576", "524288-1048576", "1048576-1258291"}, chunkRanges(ft))
			assert.Len(t, ft.partialCalls, 2)
			assert.Equal(t, data, ft.fileContent(info.FileID))
		})
	}
}

func TestUploadRetryErrorAfterRepeated500(t *testing.T) {
	ft, f := uploadFixture(t)
	ft.chunkStatus[1], ft.chunkStatus[2], ft.chunkStatus[3] = 500, 500, 500
	data := testData(1000)
	_, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", int64(len(data)), crc32String(crc32.ChecksumIEEE(data)))
	require.Error(t, err)
	assert.True(t, fserrors.IsRetryError(err), "rclone should restart the Put: %v", err)
	assert.Contains(t, err.Error(), "server error")
	assert.Len(t, ft.chunks, 3)
}

func TestUploadResyncBudgetIsShared(t *testing.T) {
	// 408, 410 and 500 in a row share one budget.
	ft, f := uploadFixture(t)
	ft.chunkStatus[1], ft.chunkStatus[2], ft.chunkStatus[3] = 408, 410, 500
	data := testData(1000)
	_, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", int64(len(data)), crc32String(crc32.ChecksumIEEE(data)))
	require.Error(t, err)
	assert.True(t, fserrors.IsRetryError(err), "rclone should restart the Put: %v", err)
	assert.Len(t, ft.chunks, 3)
	assert.Len(t, ft.partialCalls, 3)
}

func TestUploadChunkErrors(t *testing.T) {
	// 410 and 500 are resynced instead: see TestUploadResyncsAfter410And500.
	for status, msg := range map[int]string{409: "conflict", 404: "HTTP 404"} {
		ft, f := uploadFixture(t)
		ft.chunkStatus[1] = status
		data := testData(10)
		_, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", int64(len(data)), crc32String(crc32.ChecksumIEEE(data)))
		require.Error(t, err, "status %d", status)
		assert.Contains(t, err.Error(), msg)
		assert.Len(t, ft.chunks, 1, "status %d", status)
	}
}

func TestUploadAlreadyComplete(t *testing.T) {
	ft, f := uploadFixture(t)
	data := testData(10)
	id := ft.addFile("0", "f", "bin", int64(len(data)))
	ft.uploadCompleted = true
	info, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", int64(len(data)), crc32String(crc32.ChecksumIEEE(data)))
	require.NoError(t, err)
	assert.Empty(t, ft.chunks)
	assert.Equal(t, id, info.FileID)
}

func TestUploadFallbackPicksHighestID(t *testing.T) {
	ft, f := uploadFixture(t)
	oldest := ft.addFile("0", "F", "BIN", 10)
	newer := ft.addFile("0", "f", "bin", 10)
	newest := ft.addFile("0", "f", "bin", 11) // any size counts in the fallback
	ft.addFile("0", "g", "bin", 10)           // other name
	ft.uploadCompleted = true
	data := testData(10)
	info, older, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", 10, crc32String(crc32.ChecksumIEEE(data)))
	require.NoError(t, err)
	assert.Equal(t, newest, info.FileID)
	assert.Equal(t, int64(10), info.Size)
	assert.ElementsMatch(t, []int64{oldest, newer}, older, "only same-name files older than the upload are replaced")
}

func TestUploadFindsFileByAnsweredID(t *testing.T) {
	ft, f := uploadFixture(t)
	ft.decoyAfterUpload = true
	data := testData(10)
	info, older, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", 10, crc32String(crc32.ChecksumIEEE(data)))
	require.NoError(t, err)
	assert.Equal(t, ft.nextID-1, int(info.FileID), "the answered file, not the newer decoy of the same name and size")
	assert.Equal(t, int64(10), info.Size)
	assert.Empty(t, older)
}

func TestUploadAnsweredIDNotListed(t *testing.T) {
	ft, f := uploadFixture(t)
	ft.answerFileID = 999999
	data := testData(10)
	_, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", 10, crc32String(crc32.ChecksumIEEE(data)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "f.bin")
	assert.Contains(t, err.Error(), "999999")
}

func TestUploadEmptyFile(t *testing.T) {
	ft, f := uploadFixture(t)
	info, _, err := f.upload(context.Background(), streamOnly(nil), "e.txt", "0", 0, "0")
	require.NoError(t, err)
	assert.Equal(t, []string{"0-0"}, chunkRanges(ft))
	assert.Equal(t, int64(0), info.Size)
}

func TestSpool(t *testing.T) {
	data := testData(100000)
	file, size, crc, err := spool(context.Background(), streamOnly(data))
	require.NoError(t, err)
	defer func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}()
	assert.Equal(t, int64(len(data)), size)
	assert.Equal(t, crc32String(crc32.ChecksumIEEE(data)), crc)
	got, err := io.ReadAll(file)
	require.NoError(t, err)
	assert.Equal(t, data, got)
}

func TestPutUnknownSize(t *testing.T) {
	ft, f := uploadFixture(t)
	assert.NotNil(t, f.Features().PutStream)
	data := testData(600000)
	src := object.NewStaticObjectInfo("dir/sub/x.txt", time.Now(), -1, true, nil, nil)
	o, err := f.PutStream(context.Background(), streamOnly(data), src)
	require.NoError(t, err)
	require.Len(t, ft.partialCalls, 1)
	assert.Equal(t, int64(len(data)), ft.partialCalls[0].Size)
	assert.Equal(t, crc32String(crc32.ChecksumIEEE(data)), ft.partialCalls[0].Hash)
	assert.Equal(t, "dir/sub/x.txt", o.Remote())
	assert.Equal(t, int64(len(data)), o.Size())
	assert.Equal(t, data, ft.fileContent(o.(*Object).id))
	// the parents were made
	o2, err := f.NewObject(context.Background(), "dir/sub/x.txt")
	require.NoError(t, err)
	assert.Equal(t, o.(*Object).id, o2.(*Object).id)
}

func TestPutWithoutCRCSpools(t *testing.T) {
	ft, f := uploadFixture(t)
	data := testData(1000)
	// size known, but no CRC32
	src := object.NewStaticObjectInfo("x.bin", time.Now(), int64(len(data)), true, map[hash.Type]string{hash.MD5: "x"}, nil)
	o, err := f.Put(context.Background(), streamOnly(data), src)
	require.NoError(t, err)
	assert.Equal(t, crc32String(crc32.ChecksumIEEE(data)), ft.partialCalls[0].Hash)
	assert.Equal(t, data, ft.fileContent(o.(*Object).id))
}

func TestPutWithCRCStreams(t *testing.T) {
	ft, f := uploadFixture(t)
	data := testData(1000)
	// The padded rclone CRC32 of the source is sent unpadded
	h, err := hash.NewMultiHasherTypes(hash.NewHashSet(hash.CRC32))
	require.NoError(t, err)
	_, _ = h.Write(data)
	src := object.NewStaticObjectInfo("x.bin", time.Now(), int64(len(data)), true, h.Sums(), nil)
	o, err := f.Put(context.Background(), streamOnly(data), src)
	require.NoError(t, err)
	assert.Equal(t, crc32String(crc32.ChecksumIEEE(data)), ft.partialCalls[0].Hash)
	assert.Equal(t, data, ft.fileContent(o.(*Object).id))
}

func TestUpdateReplaces(t *testing.T) {
	ft, f := uploadFixture(t)
	ctx := context.Background()
	dir := ft.addFolder("0", "d")
	oldID := ft.addFile(dir, "f", "txt", 5)
	o, err := f.NewObject(ctx, "d/f.txt")
	require.NoError(t, err)

	data := testData(700000)
	src := object.NewStaticObjectInfo("d/f.txt", time.Now(), -1, true, nil, nil)
	require.NoError(t, o.Update(ctx, streamOnly(data), src))

	assert.Equal(t, []int64{oldID}, ft.deletedFiles)
	entries, err := f.List(ctx, "d")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, int64(-1), entries[0].Size())
	newID := entries[0].(*Object).id
	assert.NotEqual(t, oldID, newID)
	assert.Equal(t, newID, o.(*Object).id)
	assert.Equal(t, int64(len(data)), o.Size())
	assert.Equal(t, "d/f.txt", o.Remote())
	assert.Equal(t, data, ft.fileContent(newID))
}

func TestUpdateSameIDKeepsFile(t *testing.T) {
	// If the server deduplicates (UploadCompleted for the same file) the
	// file found is the old one: it must not be deleted.
	ft, f := uploadFixture(t)
	ctx := context.Background()
	ft.addFile("0", "f", "txt", 10)
	o, err := f.NewObject(ctx, "f.txt")
	require.NoError(t, err)
	ft.uploadCompleted = true
	data := testData(10)
	require.NoError(t, o.Update(ctx, streamOnly(data), object.NewStaticObjectInfo("f.txt", time.Now(), -1, true, nil, nil)))
	assert.Empty(t, ft.deletedFiles)
}

// errAfterReader returns data then err.
type errAfterReader struct {
	data []byte
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestSpoolReadErrorCleansUp(t *testing.T) {
	dir := t.TempDir()
	old := spoolDir
	spoolDir = dir
	defer func() { spoolDir = old }()
	boom := errors.New("boom")
	file, _, _, err := spool(context.Background(), &errAfterReader{data: testData(5000), err: boom})
	require.ErrorIs(t, err, boom)
	assert.Nil(t, file)
	left, rerr := os.ReadDir(dir)
	require.NoError(t, rerr)
	assert.Empty(t, left, "temporary file left behind")
}

// mutFixture is an empty root with the full fake server.
func mutFixture(t *testing.T, root string) (*fakeTree, *Fs) {
	ft := newFakeTree()
	return ft, mutFs(t, ft, root)
}

func mutFs(t *testing.T, ft *fakeTree, root string) *Fs {
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, root)
	require.NoError(t, err)
	return f.(*Fs)
}

func TestRemove(t *testing.T) {
	ft, _ := mutFixture(t, "")
	id := ft.addFile("0", "a", "txt", 1)
	f := mutFs(t, ft, "")
	ctx := context.Background()
	o, err := f.NewObject(ctx, "a.txt")
	require.NoError(t, err)
	require.NoError(t, o.Remove(ctx))
	assert.Equal(t, []int64{id}, ft.deletedFiles)
	_, err = f.NewObject(ctx, "a.txt")
	assert.Equal(t, fs.ErrorObjectNotFound, err)
}

func TestRmdirNotEmpty(t *testing.T) {
	ft := newFakeTree()
	d := ft.addFolder("0", "d")
	ft.addFile(d, "a", "txt", 1)
	e := ft.addFolder("0", "e")
	ft.addFolder(e, "sub")
	f := mutFs(t, ft, "")
	ctx := context.Background()
	assert.Equal(t, fs.ErrorDirectoryNotEmpty, f.Rmdir(ctx, "d"))
	assert.Equal(t, fs.ErrorDirectoryNotEmpty, f.Rmdir(ctx, "e"))
	assert.Empty(t, ft.deletedFolders)
	assert.Empty(t, ft.deletedFiles)
}

func TestRmdirEmpty(t *testing.T) {
	ft := newFakeTree()
	d := ft.addFolder("0", "d")
	f := mutFs(t, ft, "")
	ctx := context.Background()
	require.NoError(t, f.Rmdir(ctx, "d"))
	n, _ := strconv.ParseInt(d, 10, 64)
	assert.Equal(t, []int64{n}, ft.deletedFolders)
	_, err := f.List(ctx, "d")
	assert.Equal(t, fs.ErrorDirNotFound, err)
	assert.Equal(t, fs.ErrorDirNotFound, f.Rmdir(ctx, "d"))
}

func TestRmdirAccountRoot(t *testing.T) {
	// The account root can't be deleted: Rmdir succeeds when it is empty
	// (so "rclone purge remote:" can finish) and is refused otherwise.
	ft := newFakeTree()
	f := mutFs(t, ft, "")
	ctx := context.Background()
	assert.NoError(t, f.Rmdir(ctx, ""))
	ft.addFile("0", "a", "txt", 1)
	assert.Equal(t, fs.ErrorDirectoryNotEmpty, f.Rmdir(ctx, ""))
	assert.Empty(t, ft.deletedFolders)
	assert.Empty(t, ft.deletedFiles)
}

func TestPurgeDeletesFolder(t *testing.T) {
	ft := newFakeTree()
	d := ft.addFolder("0", "d")
	sub := ft.addFolder(d, "sub")
	ft.addFile(sub, "a", "txt", 1)
	f := mutFs(t, ft, "")
	ctx := context.Background()
	require.NoError(t, f.Purge(ctx, "d"))
	n, _ := strconv.ParseInt(d, 10, 64)
	assert.Equal(t, []int64{n}, ft.deletedFolders)
	assert.Empty(t, ft.deletedFiles)
	_, err := f.List(ctx, "d/sub")
	assert.Equal(t, fs.ErrorDirNotFound, err)
}

func TestPurgeRootCantPurge(t *testing.T) {
	ft := newFakeTree()
	ft.addFolder("0", "d")
	f := mutFs(t, ft, "")
	assert.Equal(t, fs.ErrorCantPurge, f.Purge(context.Background(), ""))
	assert.Empty(t, ft.deletedFolders)
}

func TestMoveSameDirRename(t *testing.T) {
	ft := newFakeTree()
	id := ft.addFile("0", "a", "txt", 3)
	f := mutFs(t, ft, "")
	ctx := context.Background()
	o, err := f.NewObject(ctx, "a.txt")
	require.NoError(t, err)
	got, err := f.Move(ctx, o, "b.txt")
	require.NoError(t, err)
	assert.Empty(t, ft.moves)
	assert.Equal(t, []api.RenameFileRequest{{FileID: id, FileName: "b"}}, ft.fileRenames)
	assert.Equal(t, "b.txt", got.Remote())
	assert.Equal(t, id, got.(*Object).id)
	assert.Equal(t, int64(3), got.Size())
	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "b.txt", entries[0].Remote())
}

func TestMoveRenameKeepsDotsInStem(t *testing.T) {
	ft := newFakeTree()
	ft.addFile("0", "a.b", "gz", 3)
	ft.addFile("0", "noext", "", 3)
	f := mutFs(t, ft, "")
	ctx := context.Background()
	o, err := f.NewObject(ctx, "a.b.gz")
	require.NoError(t, err)
	_, err = f.Move(ctx, o, "c.d.gz")
	require.NoError(t, err)
	o, err = f.NewObject(ctx, "noext")
	require.NoError(t, err)
	_, err = f.Move(ctx, o, "other")
	require.NoError(t, err)
	require.Len(t, ft.fileRenames, 2)
	assert.Equal(t, "c.d", ft.fileRenames[0].FileName)
	assert.Equal(t, "other", ft.fileRenames[1].FileName)
}

func TestMoveChangesExtension(t *testing.T) {
	ft := newFakeTree()
	ft.addFile("0", "a", "txt", 3)
	ft.addFile("0", "x", "", 3)
	f := mutFs(t, ft, "")
	ctx := context.Background()
	o, err := f.NewObject(ctx, "a.txt")
	require.NoError(t, err)
	_, err = f.Move(ctx, o, "b.md")
	assert.Equal(t, fs.ErrorCantMove, err)
	_, err = f.Move(ctx, o, "newdir/b.md")
	assert.Equal(t, fs.ErrorCantMove, err)
	_, err = f.Move(ctx, o, "b.TXT")
	assert.Equal(t, fs.ErrorCantMove, err, "case-only extension change")
	o, err = f.NewObject(ctx, "x")
	require.NoError(t, err)
	_, err = f.Move(ctx, o, "x.txt")
	assert.Equal(t, fs.ErrorCantMove, err)
	assert.Empty(t, ft.moves)
	assert.Empty(t, ft.fileRenames)
	assert.Empty(t, ft.created, "no destination dir may be made")
}

func TestMoveExtensionComparedWithServerName(t *testing.T) {
	// An object found under a different case keeps the caller's spelling,
	// but the extension the server can't change is the server's.
	ft := newFakeTree()
	ft.addFile("0", "a", "txt", 3)
	f := mutFs(t, ft, "")
	ctx := context.Background()
	o, err := f.NewObject(ctx, "A.TXT")
	require.NoError(t, err)
	assert.Equal(t, "A.TXT", o.Remote())
	_, err = f.Move(ctx, o, "b.TXT")
	assert.Equal(t, fs.ErrorCantMove, err, "server extension is txt")
	assert.Empty(t, ft.fileRenames)
	got, err := f.Move(ctx, o, "b.txt")
	require.NoError(t, err)
	assert.Equal(t, "b.txt", got.Remote())
	require.Len(t, ft.fileRenames, 1)
	assert.Equal(t, "b", ft.fileRenames[0].FileName)
}

func TestMoveOtherDir(t *testing.T) {
	ft := newFakeTree()
	d1 := ft.addFolder("0", "d1")
	d2 := ft.addFolder("0", "d2")
	id := ft.addFile(d1, "a", "txt", 3)
	f := mutFs(t, ft, "")
	ctx := context.Background()
	o, err := f.NewObject(ctx, "d1/a.txt")
	require.NoError(t, err)
	got, err := f.Move(ctx, o, "d2/a.txt")
	require.NoError(t, err)
	assert.Equal(t, []api.MoveRequest{{SourceFolderID: api.ID(d1), TargetFolderID: api.ID(d2), Files: []int64{id}, Folders: []int64{}}}, ft.moves)
	assert.Empty(t, ft.fileRenames)
	assert.Equal(t, "d2/a.txt", got.Remote())
	assert.Equal(t, d2, got.(*Object).parentID)
	// with a changed leaf, into a new directory
	got, err = f.Move(ctx, got, "new/sub/z.txt")
	require.NoError(t, err)
	require.Len(t, ft.moves, 2)
	assert.Equal(t, api.ID(d2), ft.moves[1].SourceFolderID)
	assert.Equal(t, []api.RenameFileRequest{{FileID: id, FileName: "z"}}, ft.fileRenames)
	entries, err := f.List(ctx, "new/sub")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "new/sub/z.txt", entries[0].Remote())
	assert.Equal(t, "new/sub/z.txt", got.Remote())
}

func TestMoveOtherFs(t *testing.T) {
	ft := newFakeTree()
	ft.addFile("0", "a", "txt", 3)
	f := mutFs(t, ft, "")
	ctx := context.Background()
	o, err := f.NewObject(ctx, "a.txt")
	require.NoError(t, err)
	other := mutFs(t, newFakeTree(), "")
	other.opt.Username = "someone"
	_, err = other.Move(ctx, o, "a.txt")
	assert.Equal(t, fs.ErrorCantMove, err)
	_, err = f.Move(ctx, foreignObject{o}, "b.txt")
	assert.Equal(t, fs.ErrorCantMove, err)
	assert.Empty(t, ft.moves)
	assert.Empty(t, ft.fileRenames)
}

func TestDirMove(t *testing.T) {
	ft := newFakeTree()
	d1 := ft.addFolder("0", "d1")
	d2 := ft.addFolder("0", "d2")
	sub := ft.addFolder(d1, "sub")
	ft.addFile(sub, "a", "txt", 3)
	f := mutFs(t, ft, "")
	ctx := context.Background()
	// moved to another parent, same leaf
	require.NoError(t, f.DirMove(ctx, f, "d1/sub", "d2/sub"))
	n, _ := strconv.ParseInt(sub, 10, 64)
	assert.Equal(t, []api.MoveRequest{{SourceFolderID: api.ID(d1), TargetFolderID: api.ID(d2), Files: []int64{}, Folders: []int64{n}}}, ft.moves)
	assert.Empty(t, ft.folderRenames)
	_, err := f.List(ctx, "d1/sub")
	assert.Equal(t, fs.ErrorDirNotFound, err)
	entries, err := f.List(ctx, "d2/sub")
	require.NoError(t, err)
	require.Len(t, entries, 1)

	// renamed in the same parent
	require.NoError(t, f.DirMove(ctx, f, "d2/sub", "d2/renamed"))
	assert.Len(t, ft.moves, 1, "same parent needs no move")
	assert.Equal(t, []api.RenameFolderRequest{{FolderID: api.ID(sub), FolderName: "renamed"}}, ft.folderRenames)

	// moved and renamed, creating the destination parent
	require.NoError(t, f.DirMove(ctx, f, "d2/renamed", "new/x"))
	assert.Len(t, ft.moves, 2)
	require.Len(t, ft.folderRenames, 2)
	assert.Equal(t, "x", ft.folderRenames[1].FolderName)
	entries, err = f.List(ctx, "new/x")
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestDirMoveErrors(t *testing.T) {
	ft := newFakeTree()
	ft.addFolder("0", "a")
	ft.addFolder("0", "b")
	f := mutFs(t, ft, "")
	ctx := context.Background()
	assert.Equal(t, fs.ErrorDirExists, f.DirMove(ctx, f, "a", "b"))
	assert.Equal(t, fs.ErrorDirNotFound, f.DirMove(ctx, f, "missing", "c"))
	assert.Error(t, f.DirMove(ctx, f, "", "c"))
	other := mutFs(t, newFakeTree(), "")
	other.opt.Username = "someone"
	assert.Equal(t, fs.ErrorCantDirMove, f.DirMove(ctx, other, "a", "z"))
	assert.Equal(t, fs.ErrorCantDirMove, f.DirMove(ctx, nil, "a", "z"))
	assert.Empty(t, ft.moves)
	assert.Empty(t, ft.folderRenames)
}

// foreignObject is an fs.Object that isn't an *Object.
type foreignObject struct{ fs.Object }

// listCalls returns the number of folder listings served so far.
func (ft *fakeTree) listCallCount() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.listCalls
}

func TestPutExistingNameReplaces(t *testing.T) {
	ft, f := uploadFixture(t)
	ctx := context.Background()
	oldID := ft.addFile("0", "f", "txt", 5)
	olderID := ft.addFile("0", "F", "TXT", 7) // an earlier duplicate
	other := ft.addFile("0", "g", "txt", 5)
	data := testData(1000)
	src := object.NewStaticObjectInfo("f.txt", time.Now(), int64(len(data)), true, nil, nil)
	before := ft.listCallCount()
	o, err := f.Put(ctx, streamOnly(data), src)
	require.NoError(t, err)
	assert.Equal(t, 1, ft.listCallCount()-before, "Put must list the destination once")
	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, entries, 2, "Put onto an existing name must not leave a duplicate")
	assert.ElementsMatch(t, []int64{oldID, olderID}, ft.deletedFiles)
	assert.NotContains(t, ft.deletedFiles, other)
	assert.Equal(t, data, ft.fileContent(o.(*Object).id))
	assert.Equal(t, int64(len(data)), o.Size())
}

func TestPutOverwriteKeepsName(t *testing.T) {
	ft, f := uploadFixture(t)
	ctx := context.Background()
	ft.addFile("0", "a", "bin", 5)
	data := testData(1000)
	src := object.NewStaticObjectInfo("a.bin", time.Now(), int64(len(data)), true, nil, nil)
	o, err := f.Put(ctx, streamOnly(data), src)
	require.NoError(t, err)
	assert.Equal(t, "a.bin", o.Remote())
	assert.Equal(t, int64(len(data)), o.Size())
	assert.Equal(t, data, ft.fileContent(o.(*Object).id))
	assert.Equal(t, []string{"a.bin"}, fakeNames(ft, "0"))
}

func TestUpdateKeepsName(t *testing.T) {
	ft, f := uploadFixture(t)
	ctx := context.Background()
	ft.addFile("0", "a", "bin", 5)
	o, err := f.NewObject(ctx, "a.bin")
	require.NoError(t, err)
	data := testData(1000)
	require.NoError(t, o.Update(ctx, streamOnly(data), object.NewStaticObjectInfo("a.bin", time.Now(), int64(len(data)), true, nil, nil)))
	assert.Equal(t, []string{"a.bin"}, fakeNames(ft, "0"))
	assert.Equal(t, data, ft.fileContent(o.(*Object).id))
	assert.Equal(t, "a.bin", o.Remote())
}

func TestOverwriteRenameFailureNamesBoth(t *testing.T) {
	ft, f := uploadFixture(t)
	ctx := context.Background()
	oldID := ft.addFile("0", "a", "bin", 5)
	ft.failFileRename = true
	data := testData(1000)
	src := object.NewStaticObjectInfo("a.bin", time.Now(), int64(len(data)), true, nil, nil)
	_, err := f.Put(ctx, streamOnly(data), src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a.bin")
	assert.Contains(t, err.Error(), "a(1).bin")
	assert.Equal(t, []int64{oldID}, ft.deletedFiles)
	assert.Equal(t, []string{"a(1).bin"}, fakeNames(ft, "0"))
}

func TestUpdateRenameFailurePointsAtNewFile(t *testing.T) {
	// The old file is gone once the rename fails: the Object must point
	// at the new "a(1).bin", so that a retry removes it.
	ft, f := uploadFixture(t)
	ctx := context.Background()
	oldID := ft.addFile("0", "a", "bin", 5)
	o, err := f.NewObject(ctx, "a.bin")
	require.NoError(t, err)
	ft.failFileRename = true
	data := testData(1000)
	src := object.NewStaticObjectInfo("a.bin", time.Now(), int64(len(data)), true, nil, nil)
	err = o.Update(ctx, streamOnly(data), src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a.bin")
	assert.Contains(t, err.Error(), "a(1).bin")
	assert.Equal(t, []int64{oldID}, ft.deletedFiles)
	require.Len(t, ft.files["0"], 1)
	newID := ft.files["0"][0].FileID
	assert.NotEqual(t, oldID, newID)
	assert.Equal(t, strconv.FormatInt(newID, 10), o.(*Object).ID())
	assert.Equal(t, int64(len(data)), o.Size())
	assert.Equal(t, "a.bin", o.Remote())

	// A retry uploads again and deletes the leftover a(1).bin.
	ft.failFileRename = false
	require.NoError(t, o.Update(ctx, streamOnly(data), src))
	assert.Equal(t, []int64{oldID, newID}, ft.deletedFiles)
	assert.Equal(t, []string{"a.bin"}, fakeNames(ft, "0"))
}

// fakeNames returns the display names of the files in folder.
func fakeNames(ft *fakeTree, folder string) []string {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	var names []string
	for _, file := range ft.files[folder] {
		names = append(names, fileDisplayName(&file))
	}
	return names
}

func TestPutSizeWithoutFetch(t *testing.T) {
	ft, f := uploadFixture(t)
	f.opt.ExactSize = true
	ctx := context.Background()
	data := testData(1000) // lists as 0 KiB
	src := object.NewStaticObjectInfo("f.bin", time.Now(), int64(len(data)), true, nil, nil)
	o, err := f.Put(ctx, streamOnly(data), src)
	require.NoError(t, err)
	assert.Equal(t, int64(len(data)), o.Size())

	data = testData(2000)
	src = object.NewStaticObjectInfo("f.bin", time.Now(), int64(len(data)), true, nil, nil)
	require.NoError(t, o.Update(ctx, streamOnly(data), src))
	assert.Equal(t, int64(len(data)), o.Size())
	assert.Equal(t, 0, ft.downloadCalls, "the uploaded size needs no fetch")
}

func TestPutNewFileListsOnce(t *testing.T) {
	ft, f := uploadFixture(t)
	ctx := context.Background()
	ft.addFile("0", "g", "txt", 5)
	data := testData(1000)
	src := object.NewStaticObjectInfo("f.txt", time.Now(), int64(len(data)), true, nil, nil)
	before := ft.listCallCount()
	o, err := f.Put(ctx, streamOnly(data), src)
	require.NoError(t, err)
	assert.Equal(t, 1, ft.listCallCount()-before, "Put of a new file must list the destination once")
	assert.Empty(t, ft.deletedFiles)
	assert.Equal(t, data, ft.fileContent(o.(*Object).id))
}

func TestPutDeduplicatedKeepsFile(t *testing.T) {
	// If the server answers UploadCompleted for the existing file, the
	// file found is that one and nothing is deleted.
	ft, f := uploadFixture(t)
	ctx := context.Background()
	id := ft.addFile("0", "f", "txt", 10)
	ft.uploadCompleted = true
	data := testData(10)
	src := object.NewStaticObjectInfo("f.txt", time.Now(), int64(len(data)), true, nil, nil)
	o, err := f.Put(ctx, streamOnly(data), src)
	require.NoError(t, err)
	assert.Equal(t, id, o.(*Object).id)
	assert.Empty(t, ft.deletedFiles)
}

func TestPutFailedUploadKeepsOld(t *testing.T) {
	ft, f := uploadFixture(t)
	ctx := context.Background()
	ft.addFile("0", "f", "txt", 5)
	ft.chunkStatus[1] = http.StatusConflict
	data := testData(1000)
	src := object.NewStaticObjectInfo("f.txt", time.Now(), int64(len(data)), true, nil, nil)
	_, err := f.Put(ctx, streamOnly(data), src)
	require.Error(t, err)
	assert.Empty(t, ft.deletedFiles)
}

func TestDirMovePartialFailureFlushesCache(t *testing.T) {
	ft := newFakeTree()
	d1 := ft.addFolder("0", "d1")
	d2 := ft.addFolder("0", "d2")
	ft.addFolder(d1, "sub")
	ft.failFolderRename = true
	f := mutFs(t, ft, "")
	ctx := context.Background()
	_, err := f.List(ctx, "d1/sub") // primes the dircache
	require.NoError(t, err)
	require.Error(t, f.DirMove(ctx, f, "d1/sub", "d2/other"))
	require.Len(t, ft.moves, 1)
	assert.Equal(t, api.ID(d1), ft.moves[0].SourceFolderID)
	assert.Equal(t, api.ID(d2), ft.moves[0].TargetFolderID)
	_, err = f.List(ctx, "d1/sub")
	assert.Equal(t, fs.ErrorDirNotFound, err, "stale source cache")
	_, err = f.List(ctx, "d2/sub")
	assert.NoError(t, err, "the folder is now in d2 under its old name")
}

func TestFsOptionalInterfaces(t *testing.T) {
	ft := newFakeTree()
	srv := newFakeServer(t, ft.handle(t))
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	var i any = f
	_, isAbouter := i.(fs.Abouter)
	assert.False(t, isAbouter, "About is not implemented")
	assert.NotNil(t, f.Features().Move)
	assert.NotNil(t, f.Features().DirMove)
	assert.NotNil(t, f.Features().Purge)
	assert.NotNil(t, f.Features().PutStream)
	assert.Nil(t, f.Features().About)
}

func TestOverviewMatchesFeatures(t *testing.T) {
	reg, err := fs.Find("chomikuj")
	require.NoError(t, err)
	assert.NotContains(t, reg.Overview.Features, "About")
}

func TestObjectID(t *testing.T) {
	o := &Object{id: 1234567890123}
	assert.Equal(t, "1234567890123", o.ID())
}

func TestObjectMetadata(t *testing.T) {
	o := &Object{remote: "dir/a.txt"}
	assert.Equal(t, "dir/a.txt", o.String())
	assert.True(t, o.Storable())
	assert.Equal(t, fs.ErrorCantSetModTime, o.SetModTime(context.Background(), time.Now()))
	var nilObj *Object
	assert.Equal(t, "<nil>", nilObj.String())
}

func TestProbeClientUploadChunk(t *testing.T) {
	// The probe sends chunks with the backend's own code; error statuses
	// come back as a status, not an error, so they can be recorded.
	statuses := []int{200, 410}
	var gotName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		assert.NoError(t, err)
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if assert.NoError(t, err) {
			gotName = part.FileName()
		}
		w.WriteHeader(statuses[0])
		if statuses[0] == 200 {
			_, _ = w.Write([]byte(`{"FileId":7}`))
		} else {
			_, _ = w.Write([]byte(`{"Code":0,"Message":"expired"}`))
		}
		statuses = statuses[1:]
	}))
	t.Cleanup(srv.Close)
	p := &ProbeClient{f: newTestFs(t, srv.URL)}
	ctx := context.Background()
	status, body, err := p.UploadChunk(ctx, srv.URL+"/up", "a:b.bin", 0, []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, 200, status)
	assert.JSONEq(t, `{"FileId":7}`, string(body))
	assert.Equal(t, "a_b.bin", gotName)
	status, body, err = p.UploadChunk(ctx, srv.URL+"/up", "a.bin", 0, []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, 410, status)
	assert.Equal(t, "expired", string(body))
}

// TestListExactSizeParallel checks List fetches sizes --checkers at a time:
// each files/download call waits until 4 are in flight at once.
func TestListExactSizeParallel(t *testing.T) {
	ft := newFakeTree()
	want := map[string]int64{}
	for i := range 20 {
		name := fmt.Sprintf("f%02d", i)
		ft.addFile("0", name, "bin", int64(1000+i))
		want[name+".bin"] = int64(1000 + i)
	}
	var mu sync.Mutex
	inFlight, timedOut := 0, false
	reached := make(chan struct{})
	handle := ft.handle(t)
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/api/v3/files/download" {
			mu.Lock()
			inFlight++
			if inFlight == 4 {
				close(reached)
			}
			gaveUp := timedOut // once timed out, don't wait again
			mu.Unlock()
			if !gaveUp {
				select {
				case <-reached:
				case <-time.After(time.Second):
					mu.Lock()
					timedOut = true
					mu.Unlock()
				}
			}
			defer func() { mu.Lock(); inFlight--; mu.Unlock() }()
		}
		handle(w, r, body)
	})
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	f.(*Fs).opt.ExactSize = true
	ctx, ci := fs.AddConfig(context.Background())
	ci.Checkers = 4

	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	got := map[string]int64{}
	for _, e := range entries {
		got[e.Remote()] = e.Size()
	}
	assert.Equal(t, want, got)
	mu.Lock()
	defer mu.Unlock()
	assert.False(t, timedOut, "4 size fetches were never in flight at once")
}

// TestListExactSizeCancel checks a listing cancelled during its size
// fetches returns the context error and makes no size request after.
func TestListExactSizeCancel(t *testing.T) {
	ft := newFakeTree()
	for i := range 20 {
		ft.addFile("0", fmt.Sprintf("f%02d", i), "bin", 1000)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sizeRequests atomic.Int32
	handle := ft.handle(t)
	srv := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/api/v3/files/download" && sizeRequests.Add(1) == 1 {
			cancel()
		}
		handle(w, r, body)
	})
	f, err := testNewFs(t, srv, "")
	require.NoError(t, err)
	f.(*Fs).opt.ExactSize = true
	ctx, ci := fs.AddConfig(ctx)
	ci.Checkers = 4

	_, err = f.List(ctx, "")
	assert.ErrorIs(t, err, context.Canceled)
	n := sizeRequests.Load()
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, n, sizeRequests.Load(), "size requests after List returned")
}

func TestUploadChunkCloudflareGivesUp(t *testing.T) {
	// A chunk still challenged after --low-level-retries fails the upload
	// without asking partialUpload again: a resync would only repeat it.
	fastCloudflareBackoff(t)
	ft, f := uploadFixture(t)
	for i := 1; i <= 100; i++ {
		ft.chunkCloudflare[i] = true
	}
	data := testData(1000)
	_, _, err := f.upload(context.Background(), streamOnly(data), "f.bin", "0", int64(len(data)), crc32String(crc32.ChecksumIEEE(data)))
	require.Error(t, err)
	assert.True(t, errors.Is(err, api.ErrCloudflare), "got %v", err)
	assert.Len(t, ft.chunks, fs.GetConfig(context.Background()).LowLevelRetries)
	assert.Len(t, ft.partialCalls, 1)
}
