package chomikuj

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/WunderWungiel/rclone-chomikuj/backend/chomikuj/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/rest"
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
	ext      string // the extension the server keeps for the file (see serverExt)
	kib      int64  // size in KiB of the file's listing entry, -1 if unknown
}

// serverExt returns the extension of the file info as the server keeps it,
// in standard form: from FileType, which a rename can't change, or if there
// is none from FileName. It may differ from the extension of the remote,
// for example when the object was looked up under another case.
func (f *Fs) serverExt(info *api.File) string {
	name := info.FileName
	if info.FileType != "" {
		name += "." + info.FileType
	}
	_, ext := splitExt(f.opt.Enc.ToStandardName(name))
	return ext
}

// newObject makes an Object for the file info in the folder parentID,
// of size bytes. info.Size is not used: in a listing it is in KiB.
func (f *Fs) newObject(remote, parentID string, info *api.File, size int64) *Object {
	return &Object{
		fs:       f,
		remote:   remote,
		id:       info.FileID,
		parentID: parentID,
		size:     size,
		ext:      f.serverExt(info),
		// The API exposes no modification time (see Fs.Precision), so
		// like other backends without one (e.g. fichier) report the
		// time the object was read: the value is fixed for the Object.
		modTime: time.Now(),
		kib:     -1,
	}
}

// newUploadedObject makes an Object for the file info just uploaded (as
// returned by upload), whose Size is the exact number of bytes uploaded.
func (f *Fs) newUploadedObject(remote, parentID string, info *api.File) *Object {
	return f.newObject(remote, parentID, info, info.Size)
}

// newListedObject makes an Object from the listing entry info, whose Size
// is only in KiB: the size is unknown (-1) until fetched (see fetchSizes).
func (f *Fs) newListedObject(remote, parentID string, info *api.File) *Object {
	o := f.newObject(remote, parentID, info, -1)
	o.kib = info.Size
	return o
}

// findFile looks remote up in the listing of its parent folder, returning
// the listing entry and the parent's ID. It returns fs.ErrorObjectNotFound
// if there is none, or fs.ErrorIsDir if remote is a folder.
func (f *Fs) findFile(ctx context.Context, remote string) (info *api.File, parentID string, err error) {
	leaf, parentID, err := f.dirCache.FindPath(ctx, remote, false)
	if err != nil {
		if err == fs.ErrorDirNotFound {
			return nil, "", fs.ErrorObjectNotFound
		}
		return nil, "", err
	}
	isDir := false
	err = f.listAll(ctx, parentID, func(item listItem) bool {
		if item.File != nil {
			if sameName(f.opt.Enc.ToStandardName(fileDisplayName(item.File)), leaf) {
				info = item.File
				return true
			}
		} else if sameName(f.opt.Enc.ToStandardName(item.Folder.Name), leaf) {
			isDir = true
		}
		return false
	})
	switch {
	case err != nil:
		return nil, "", err
	case info != nil:
		return info, parentID, nil
	case isDir:
		return nil, "", fs.ErrorIsDir
	}
	return nil, "", fs.ErrorObjectNotFound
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

// ID returns the file ID
func (o *Object) ID() string { return strconv.FormatInt(o.id, 10) }

// Hash returns no hash: none is exposed by the listing
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}

// Open opens the file for read. The download URL is fetched afresh on every
// call, as it can expire.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	// With an unknown size (-1) the options are left as they are, and
	// render as open-ended ranges ("bytes=10-").
	fs.FixRangeOption(options, o.size)
	url, err := o.fs.downloadURL(ctx, o.id)
	if err != nil {
		return nil, err
	}
	var resp *http.Response
	err = o.fs.pacer.Call(func() (bool, error) {
		var err error
		resp, err = o.fs.srv.Call(ctx, &rest.Opts{
			Method:  "GET",
			RootURL: url,
			Options: options,
		})
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't download file: %w", err)
	}
	return resp.Body, nil
}

// Update the object with new content: the new content is uploaded beside
// the old file (the server renames a same-name upload, e.g. to "a(1).bin"),
// then the old file (and any other older file of that name) is deleted and
// the new file is renamed to the original name. The old file is only deleted
// once the new one is completely uploaded. If the server deduplicates
// instead (answering UploadCompleted for identical content) the old file is
// found again with the same ID and kept. If only the rename fails, the
// error is returned with o pointing at the new file, which then keeps the
// server's name.
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	leaf, dirID, err := o.fs.dirCache.FindPath(ctx, o.remote, true)
	if err != nil {
		return err
	}
	info, older, err := o.fs.uploadSrc(ctx, in, src, leaf, dirID)
	if err != nil {
		return err
	}
	if info.FileID != o.id && !slices.Contains(older, o.id) {
		older = append(older, o.id)
	}
	err = o.fs.finishReplace(ctx, o.remote, leaf, older, info)
	if err == nil || errors.Is(err, errOldRemoved) {
		// The old file is gone: from now on o is the new one, so that a
		// retry also removes it if it kept the server's name.
		*o = *o.fs.newUploadedObject(o.remote, dirID, info)
	}
	return err
}

// Remove an object
func (o *Object) Remove(ctx context.Context) error {
	return o.fs.deleteItems(ctx, []int64{o.id}, nil)
}

// Check the interfaces are satisfied
var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.PutStreamer     = (*Fs)(nil)
	_ fs.Purger          = (*Fs)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.Shutdowner      = (*Fs)(nil)
	_ dircache.DirCacher = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ fs.IDer            = (*Object)(nil)
)
