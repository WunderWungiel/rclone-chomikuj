package chomikuj

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj/api"
)

// fileDisplayName returns the name a file is shown with: FileName plus
// "." plus FileType, unless FileName already ends with that suffix
// (compared case-insensitively) or there is no FileType.
func fileDisplayName(f *api.File) string {
	if f.FileType == "" {
		return f.FileName
	}
	suffix := "." + f.FileType
	if len(f.FileName) >= len(suffix) && strings.EqualFold(f.FileName[len(f.FileName)-len(suffix):], suffix) {
		return f.FileName
	}
	return f.FileName + suffix
}

// Object describes a Chomikuj file
type Object struct {
	fs       *Fs
	remote   string
	id       int64
	parentID string
	size     int64
	modTime  time.Time
	crc32    string
}

// newObjectFromListing makes an Object from a listing entry.
func (f *Fs) newObjectFromListing(remote, parentID string, info *api.File) *Object {
	return &Object{
		fs:       f,
		remote:   remote,
		id:       info.FileID,
		parentID: parentID,
		size:     info.Size,
		// The API exposes no modification time (see Fs.Precision), so
		// like other backends without one (e.g. fichier) report the
		// time the object was read: the value is fixed for the Object.
		modTime: time.Now(),
	}
}

// newObjectWithInfo makes an Object for remote. If info is nil the object is
// looked up in its parent folder.
func (f *Fs) newObjectWithInfo(ctx context.Context, remote string, info *api.File) (fs.Object, error) {
	if info != nil {
		dir, _ := dircache.SplitPath(remote)
		parentID, err := f.dirCache.FindDir(ctx, dir, false)
		if err != nil {
			return nil, err
		}
		return f.newObjectFromListing(remote, parentID, info), nil
	}
	leaf, parentID, err := f.dirCache.FindPath(ctx, remote, false)
	if err != nil {
		if err == fs.ErrorDirNotFound {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	var found *api.File
	isDir := false
	err = f.listAll(ctx, parentID, func(item listItem) bool {
		if item.File != nil {
			if sameName(f.opt.Enc.ToStandardName(fileDisplayName(item.File)), leaf) {
				found = item.File
				return true
			}
		} else if sameName(f.opt.Enc.ToStandardName(item.Folder.Name), leaf) {
			isDir = true
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	if found != nil {
		return f.newObjectFromListing(remote, parentID, found), nil
	}
	if isDir {
		return nil, fs.ErrorIsDir
	}
	return nil, fs.ErrorObjectNotFound
}

// Fs returns the parent Fs
func (o *Object) Fs() fs.Info { return o.fs }

// String returns a description of the Object
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}
	return o.remote
}

// Remote returns the remote path
func (o *Object) Remote() string { return o.remote }

// Size returns the size of the file
func (o *Object) Size() int64 { return o.size }

// ModTime returns a best guess at the modification time: the API has none
func (o *Object) ModTime(ctx context.Context) time.Time { return o.modTime }

// SetModTime is not supported
func (o *Object) SetModTime(ctx context.Context, t time.Time) error {
	return fs.ErrorCantSetModTime
}

// Storable returns whether this object is storable
func (o *Object) Storable() bool { return true }

// Hash returns no hash: none is exposed by the listing
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}

// Open opens the file for read (not implemented yet)
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	return nil, errors.New("not implemented yet")
}

// Update the object with new content (not implemented yet)
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	return errors.New("not implemented yet")
}

// Remove an object (not implemented yet)
func (o *Object) Remove(ctx context.Context) error {
	return errors.New("not implemented yet")
}

// Check the interfaces are satisfied
var (
	_ fs.Fs     = (*Fs)(nil)
	_ fs.Object = (*Object)(nil)
)
