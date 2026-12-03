package chomikuj

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/kv"
)

// sizeCache remembers the exact size of files by FileId between runs, in
// a key-value store per remote name (see lib/kv), keyed by account and
// FileId: FileIds are only unique per account. The content of a file never
// changes under one FileId, so an entry never goes stale. Sizes are checked
// against the size in KiB of the file's listing entry, when known, so a
// wrong size is neither stored nor used. A nil *sizeCache is valid and
// caches nothing.
type sizeCache struct {
	db      *kv.DB
	account string
	// closeOnce stops db once: Fs of one remote share the store, and each
	// stop drops one of its references.
	closeOnce sync.Once
	closeErr  error
}

// openSizeCache opens the size cache of the remote of f, for the account
// f is logged in to.
func openSizeCache(ctx context.Context, f *Fs) (*sizeCache, error) {
	f.mu.RLock()
	account := f.accountID
	f.mu.RUnlock()
	if account == "" {
		return nil, errors.New("couldn't open size cache: account unknown")
	}
	db, err := kv.Start(ctx, "chomikuj-size", f)
	if err != nil {
		return nil, fmt.Errorf("couldn't open size cache: %w", err)
	}
	return &sizeCache{db: db, account: account}, nil
}

// fitsKiB reports whether size bytes is consistent with a listing's size
// in KiB (rounded down); a negative kib is unknown and fits anything.
func fitsKiB(size, kib int64) bool {
	return kib < 0 || size/1024 == kib
}

// kvOp adapts a function to kv.Op.
type kvOp func(ctx context.Context, b kv.Bucket) error

// Do runs the function.
func (op kvOp) Do(ctx context.Context, b kv.Bucket) error { return op(ctx, b) }

// do runs fn on the store and returns its result, or ctx's error as soon
// as ctx is done: the store runs one operation at a time and can wait
// seconds for another process to release the file. An abandoned operation
// still runs later; its result is dropped.
func do[T any](ctx context.Context, db *kv.DB, write bool, fn func(b kv.Bucket) (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	done := make(chan result, 1)
	go func() {
		var r result
		r.err = db.Do(write, kvOp(func(_ context.Context, b kv.Bucket) error {
			var err error
			r.v, err = fn(b)
			return err
		}))
		done <- r
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// key is the key of file id in the cache.
func (c *sizeCache) key(id int64) []byte {
	return []byte(c.account + "/" + strconv.FormatInt(id, 10))
}

// get returns the cached size of file id, if there is one and it fits kib,
// the size in KiB of the file's listing entry (-1 if unknown).
func (c *sizeCache) get(ctx context.Context, id, kib int64) (size int64, ok bool) {
	if c == nil {
		return 0, false
	}
	size, err := do(ctx, c.db, false, func(b kv.Bucket) (int64, error) {
		v := b.Get(c.key(id))
		if v == nil {
			return -1, nil
		}
		n, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil || n < 0 {
			return -1, fmt.Errorf("bad size cache entry %q for file %d", v, id)
		}
		return n, nil
	})
	if errors.Is(err, kv.ErrEmpty) {
		return 0, false
	}
	if err != nil {
		fs.Debugf(nil, "chomikuj: couldn't read size cache: %v", err)
		return 0, false
	}
	if size < 0 {
		return 0, false
	}
	if !fitsKiB(size, kib) {
		fs.Debugf(nil, "chomikuj: ignoring cached size %d of file %d: listed as %d KiB", size, id, kib)
		return 0, false
	}
	return size, true
}

// put remembers size as the size of file id, unless it doesn't fit kib,
// the size in KiB of the file's listing entry (-1 if unknown). Failures are
// only logged.
func (c *sizeCache) put(ctx context.Context, id, size, kib int64) {
	if c == nil || size < 0 {
		return
	}
	if !fitsKiB(size, kib) {
		fs.Debugf(nil, "chomikuj: not caching size %d of file %d: listed as %d KiB", size, id, kib)
		return
	}
	_, err := do(ctx, c.db, true, func(b kv.Bucket) (struct{}, error) {
		return struct{}{}, b.Put(c.key(id), []byte(strconv.FormatInt(size, 10)))
	})
	if err != nil {
		fs.Debugf(nil, "chomikuj: couldn't write size cache: %v", err)
	}
}

// close stops the cache's store. Only the first call does anything.
func (c *sizeCache) close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() { c.closeErr = c.db.Stop(false) })
	return c.closeErr
}
