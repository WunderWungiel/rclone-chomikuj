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

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/rest"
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
	ext      string // the extension the server keeps for the file (see serverExt)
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

// newObjectFromListing makes an Object from a listing entry.
func (f *Fs) newObjectFromListing(remote, parentID string, info *api.File) *Object {
	return &Object{
		fs:       f,
		remote:   remote,
		id:       info.FileID,
		parentID: parentID,
		size:     info.Size,
		ext:      f.serverExt(info),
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

// ID returns the file ID
func (o *Object) ID() string { return strconv.FormatInt(o.id, 10) }

// Hash returns no hash: none is exposed by the listing
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}

// Open opens the file for read. The download URL is fetched afresh on every
// call, as it can expire.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	fs.FixRangeOption(options, o.size)
	var dl api.DownloadResponse
	_, err := o.fs.call(ctx, "GET", "/api/v3/files/download", [][2]string{{"fileId", strconv.FormatInt(o.id, 10)}}, nil, &dl)
	if err != nil {
		return nil, fmt.Errorf("couldn't get download URL: %w", err)
	}
	switch {
	case dl.Code == 604 || (dl.Code == 605 && dl.FileURL == ""):
		return nil, fserrors.NoRetryError(fmt.Errorf("file unavailable (code %d: %s)", dl.Code, dl.Message))
	case dl.Code != 0 && dl.Code != 605:
		return nil, fserrors.NoRetryError(fmt.Errorf("download API error %d: %s", dl.Code, dl.Message))
	case dl.FileURL == "":
		return nil, fserrors.NoRetryError(errors.New("download API returned no file URL"))
	}
	var resp *http.Response
	err = o.fs.pacer.Call(func() (bool, error) {
		var err error
		resp, err = o.fs.srv.Call(ctx, &rest.Opts{
			Method:  "GET",
			RootURL: dl.FileURL,
			Options: options,
		})
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't download file: %w", err)
	}
	return resp.Body, nil
}

// Update the object with new content: the new content is uploaded under
// the same name, then the old file (and any other older file of that name)
// is deleted if the upload made a new one.
//
// This assumes a same-name upload makes a second file beside the old one
// (unknown #4, not yet checked against a real account). If the server
// deduplicates instead (answering UploadCompleted for identical content)
// the old file is found again with the same ID and kept. If it turns out
// that the server refuses or renames same-name uploads, the alternative is
// to delete the old file first and then upload, at the risk of losing it
// when the upload fails.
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
	if err := o.fs.deleteReplaced(ctx, o.remote, older); err != nil {
		return err
	}
	*o = *o.fs.newObjectFromListing(o.remote, dirID, info)
	return nil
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
	_ dircache.DirCacher = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ fs.IDer            = (*Object)(nil)
)
