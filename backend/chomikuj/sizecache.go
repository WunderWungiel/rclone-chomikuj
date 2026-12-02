package chomikuj

import (
	"context"
	"errors"
	"fmt"
	"strconv"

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
	err := c.db.Do(false, kvOp(func(ctx context.Context, b kv.Bucket) error {
		v := b.Get(c.key(id))
		if v == nil {
			return nil
		}
		n, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("bad size cache entry %q for file %d", v, id)
		}
		size, ok = n, true
		return nil
	}))
	if err != nil && !errors.Is(err, kv.ErrEmpty) {
		fs.Debugf(nil, "chomikuj: couldn't read size cache: %v", err)
		return 0, false
	}
	if ok && !fitsKiB(size, kib) {
		fs.Debugf(nil, "chomikuj: ignoring cached size %d of file %d: listed as %d KiB", size, id, kib)
		return 0, false
	}
	return size, ok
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
	err := c.db.Do(true, kvOp(func(ctx context.Context, b kv.Bucket) error {
		return b.Put(c.key(id), []byte(strconv.FormatInt(size, 10)))
	}))
	if err != nil {
		fs.Debugf(nil, "chomikuj: couldn't write size cache: %v", err)
	}
}

// close stops the cache's store.
func (c *sizeCache) close() error {
	if c == nil {
		return nil
	}
	return c.db.Stop(false)
}
