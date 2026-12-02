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
// a key-value store per remote name (see lib/kv). The content of a file
// never changes under one FileId, so an entry never goes stale. A nil
// *sizeCache is valid and caches nothing.
type sizeCache struct {
	db *kv.DB
}

// openSizeCache opens the size cache of the remote of f.
func openSizeCache(ctx context.Context, f *Fs) (*sizeCache, error) {
	db, err := kv.Start(ctx, "chomikuj-size", f)
	if err != nil {
		return nil, fmt.Errorf("couldn't open size cache: %w", err)
	}
	return &sizeCache{db: db}, nil
}

// kvOp adapts a function to kv.Op.
type kvOp func(ctx context.Context, b kv.Bucket) error

// Do runs the function.
func (op kvOp) Do(ctx context.Context, b kv.Bucket) error { return op(ctx, b) }

// sizeKey is the key of file id in the cache.
func sizeKey(id int64) []byte { return []byte(strconv.FormatInt(id, 10)) }

// get returns the cached size of file id, if there is one.
func (c *sizeCache) get(ctx context.Context, id int64) (size int64, ok bool) {
	if c == nil {
		return 0, false
	}
	err := c.db.Do(false, kvOp(func(ctx context.Context, b kv.Bucket) error {
		v := b.Get(sizeKey(id))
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
	return size, ok
}

// put remembers size as the size of file id. Failures are only logged.
func (c *sizeCache) put(ctx context.Context, id, size int64) {
	if c == nil || size < 0 {
		return
	}
	err := c.db.Do(true, kvOp(func(ctx context.Context, b kv.Bucket) error {
		return b.Put(sizeKey(id), []byte(strconv.FormatInt(size, 10)))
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
