package chomikuj

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useTempCacheDir points rclone's cache dir at a fresh temporary dir for
// the test.
func useTempCacheDir(t *testing.T) {
	old := config.GetCacheDir()
	require.NoError(t, config.SetCacheDir(t.TempDir()))
	t.Cleanup(func() { _ = config.SetCacheDir(old) })
}

// newCacheFs makes an Fs for the remote name on srv with exact_size and
// size_cache on. It is shut down when the test ends.
func newCacheFs(t *testing.T, srv *fakeServer, name string) *Fs {
	opt := &Options{
		Username:     "user",
		Password:     obscure.MustObscure("secret"),
		UserAgent:    "android/3.8.4 (test)",
		RootFolderID: "0",
		Enc:          defaultEncoding,
		ChunkSize:    512 * fs.Kibi,
		ExactSize:    true,
		SizeCache:    true,
	}
	f, err := newFs(context.Background(), name, "", opt, srv.URL)
	require.NoError(t, err)
	t.Cleanup(func() {
		if s, ok := f.(fs.Shutdowner); ok {
			assert.NoError(t, s.Shutdown(context.Background()))
		}
	})
	return f.(*Fs)
}

// sizeRequests is the number of files/download calls plus ranged GETs
// the fake has seen.
func sizeRequests(ft *fakeTree) int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.downloadCalls + len(ft.fileHostRanges)
}

// listSizes lists the root of f and returns the size of each entry.
func listSizes(t *testing.T, f *Fs) map[string]int64 {
	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)
	got := map[string]int64{}
	for _, e := range entries {
		got[e.Remote()] = e.Size()
	}
	return got
}

func TestSizeCacheSecondListNoRequests(t *testing.T) {
	useTempCacheDir(t)
	ft := newFakeTree()
	want := map[string]int64{}
	for i := range 10 {
		name := string(rune('a' + i))
		ft.addFile("0", name, "bin", int64(1000*i+7))
		want[name+".bin"] = int64(1000*i + 7)
	}
	srv := newFakeServer(t, ft.handle(t))

	assert.Equal(t, want, listSizes(t, newCacheFs(t, srv, t.Name())))
	assert.Equal(t, 20, sizeRequests(ft))

	assert.Equal(t, want, listSizes(t, newCacheFs(t, srv, t.Name())))
	assert.Equal(t, 20, sizeRequests(ft), "a new Fs gets the sizes from the cache")
}

func TestSizeCacheNotUnavailable(t *testing.T) {
	useTempCacheDir(t)
	ft := newFakeTree()
	gone := ft.addFile("0", "gone", "bin", 10)
	ft.addFile("0", "ok", "bin", 1000)
	ft.downloadCode[gone] = 604
	srv := newFakeServer(t, ft.handle(t))
	want := map[string]int64{"gone.bin": -1, "ok.bin": 1000}

	assert.Equal(t, want, listSizes(t, newCacheFs(t, srv, t.Name())))
	assert.Equal(t, 3, sizeRequests(ft))

	assert.Equal(t, want, listSizes(t, newCacheFs(t, srv, t.Name())))
	assert.Equal(t, 4, sizeRequests(ft), "only the unavailable file is asked again")
}

func TestSizeCacheUploadSeeds(t *testing.T) {
	useTempCacheDir(t)
	ft := newFakeTree()
	ft.startUploadHost(t)
	srv := newFakeServer(t, ft.handle(t))
	f := newCacheFs(t, srv, t.Name())
	data := testData(3000)
	src := object.NewStaticObjectInfo("up.bin", time.Now(), int64(len(data)), true, nil, nil)
	_, err := f.Put(context.Background(), streamOnly(data), src)
	require.NoError(t, err)
	before := sizeRequests(ft)

	assert.Equal(t, map[string]int64{"up.bin": 3000}, listSizes(t, newCacheFs(t, srv, t.Name())))
	assert.Equal(t, before, sizeRequests(ft), "the uploaded size is cached")
}

func TestSizeCacheTwoFs(t *testing.T) {
	useTempCacheDir(t)
	ft := newFakeTree()
	want := map[string]int64{}
	for i := range 10 {
		name := string(rune('a' + i))
		ft.addFile("0", name, "bin", int64(100*i+3))
		want[name+".bin"] = int64(100*i + 3)
	}
	srv := newFakeServer(t, ft.handle(t))
	f1, f2 := newCacheFs(t, srv, t.Name()), newCacheFs(t, srv, t.Name())

	var wg sync.WaitGroup
	for _, f := range []*Fs{f1, f2} {
		wg.Go(func() { assert.Equal(t, want, listSizes(t, f)) })
	}
	wg.Wait()

	before := sizeRequests(ft)
	assert.Equal(t, want, listSizes(t, newCacheFs(t, srv, t.Name()+"-other")))
	assert.Equal(t, before+20, sizeRequests(ft), "another remote starts with an empty cache")
}

func TestSizeCacheIgnoresContradictedEntry(t *testing.T) {
	// A cached size that doesn't fit the listed KiB is not used.
	useTempCacheDir(t)
	ft := newFakeTree()
	id := ft.addFile("0", "a", "bin", 5000) // lists as 4 KiB
	srv := newFakeServer(t, ft.handle(t))
	f := newCacheFs(t, srv, t.Name())
	f.sizeCache.put(context.Background(), id, 7, -1)

	assert.Equal(t, map[string]int64{"a.bin": 5000}, listSizes(t, newCacheFs(t, srv, t.Name())))
	assert.Equal(t, 2, sizeRequests(ft), "the contradicted entry is fetched again")
}

func TestSizeCacheNotContradictedFetch(t *testing.T) {
	// A fetched size that doesn't fit the listed KiB is not cached.
	useTempCacheDir(t)
	ft := newFakeTree()
	id := ft.addFile("0", "a", "bin", 5000) // lists as 4 KiB
	ft.emptyOnce[id] = true
	srv := newFakeServer(t, ft.handle(t))
	listSizes(t, newCacheFs(t, srv, t.Name()))
	before := sizeRequests(ft)

	assert.Equal(t, map[string]int64{"a.bin": 5000}, listSizes(t, newCacheFs(t, srv, t.Name())))
	assert.Equal(t, before+2, sizeRequests(ft), "the bad answer was not cached")
}

func TestSizeCacheNoContradictedSeed(t *testing.T) {
	// An upload whose found file doesn't fit the uploaded size (here the
	// final chunk answer names another, 5000-byte file) doesn't seed the
	// cache with the uploaded size for that FileId.
	useTempCacheDir(t)
	ft := newFakeTree()
	ft.startUploadHost(t)
	other := ft.addFile("0", "other", "bin", 5000) // lists as 4 KiB
	ft.answerFileID = other
	srv := newFakeServer(t, ft.handle(t))
	f := newCacheFs(t, srv, t.Name())
	data := testData(100)
	src := object.NewStaticObjectInfo("up.bin", time.Now(), int64(len(data)), true, nil, nil)
	_, _ = f.Put(context.Background(), streamOnly(data), src)

	got, ok := f.sizeCache.get(context.Background(), other, -1)
	assert.False(t, ok && got == 100, "cached the uploaded size %d for another file", got)
}

func TestSizeCachePerAccount(t *testing.T) {
	// Two accounts under one remote name (e.g. a remote recreated for
	// another account) don't share sizes: FileIds are per account.
	useTempCacheDir(t)
	ftA, ftB := newFakeTree(), newFakeTree()
	ftA.addFile("0", "a", "bin", 1000)
	ftB.addFile("0", "a", "bin", 1500) // same FileId, same KiB
	srvA := newFakeServer(t, ftA.handle(t))
	srvB := newFakeServer(t, ftB.handle(t))
	srvB.accountID = 43

	assert.Equal(t, map[string]int64{"a.bin": 1000}, listSizes(t, newCacheFs(t, srvA, t.Name())))
	assert.Equal(t, map[string]int64{"a.bin": 1500}, listSizes(t, newCacheFs(t, srvB, t.Name())))
}
