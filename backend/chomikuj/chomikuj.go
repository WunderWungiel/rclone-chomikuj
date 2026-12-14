// Package chomikuj provides an interface to the Chomikuj.pl storage service
package chomikuj

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/WunderWungiel/rclone-chomikuj/backend/chomikuj/api"
	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/rest"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	defaultUserAgent = "android/3.8.4 (rclone; go)"
	defaultChunkSize = 512 * fs.Kibi
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "chomikuj",
		Description: "Chomikuj.pl",
		NewFs:       NewFs,
		Overview: &overview.BackendConfig{
			Backend:          "chomikuj",
			Name:             "Chomikuj",
			Tier:             "Tier 4",
			Maintainers:      "Third party",
			FeaturesScore:    1,
			IntegrationTests: "Not run",
			DataIntegrity:    "Size only",
			Performance:      "Medium",
			Adoption:         "Experimental",
			Docs:             "Full",
			Security:         "Medium",
			Virtual:          false,
			Remote:           "TestChomikuj:",
			Features: []string{
				"CanHaveEmptyDirectories",
				"DirMove",
				"Move",
				"Purge",
				"PutStream",
			},
			Hashes:    []string{},
			Precision: int64(fs.ModTimeNotSupported),
		},
		Options: []fs.Option{{
			Name:     "username",
			Help:     "Chomikuj account name.",
			Required: true,
		}, {
			Name:       "password",
			Help:       "Chomikuj account password.",
			Required:   true,
			IsPassword: true,
			Sensitive:  true,
		}, {
			Name:     "user_agent",
			Help:     "User-Agent sent to the Chomikuj mobile API.\n\nAny string of the form `android/x.y.z (...)` appears to be accepted.",
			Default:  defaultUserAgent,
			Advanced: true,
		}, {
			Name:     "chunk_size",
			Help:     "Upload chunk size.",
			Default:  defaultChunkSize,
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			Default: encoder.Base |
				encoder.EncodeWin |
				encoder.EncodeBackSlash |
				encoder.EncodeInvalidUtf8 |
				encoder.EncodeLeftSpace |
				encoder.EncodeRightSpace |
				// The server strips control characters (a leading or
				// trailing CR, LF, HT or VT is trimmed from folder
				// names, and an upload with one gets no upload URL).
				encoder.EncodeCtl |
				encoder.EncodeLeftCrLfHtVt |
				encoder.EncodeRightCrLfHtVt |
				// A name starting with a dot never shows up in listings.
				encoder.EncodeLeftPeriod |
				// The server splits the extension at the last dot and
				// strips a trailing one (dot. is stored as dot).
				encoder.EncodeRightPeriod,
		}, {
			Name: "exact_size",
			Help: `Fetch the exact size of each listed file.

Listings only give file sizes rounded down to KiB, so by default listed
files have an unknown size (-1) unless it is in the size cache, and
sync can't tell that a file which kept its name has changed. With this
set each listed file costs two extra small requests (a download URL and
a 1-byte ranged GET) to find its exact size.

Looking up a single file always fetches its exact size.`,
			Default:  false,
			Advanced: true,
		}, {
			Name: "size_cache",
			Help: `Remember the exact size of each file by its FileId between runs.

A file's content never changes under one FileId. Sizes are kept per
account, and a remembered size is only used if it fits the size in KiB
that the listing gives.`,
			Default:  true,
			Advanced: true,
		}, {
			Name: "download_http_fallback",
			Help: `Download over plain HTTP from file hosts whose HTTPS fails.

Some Chomikuj file (download) servers sometimes fail over HTTPS, with a
connection or TLS error, while they work over plain HTTP. With this set,
such a failure makes downloads from that server go over plain HTTP
instead, for download_http_fallback_recheck, after which HTTPS is tried
again.

Only file downloads (and the 1-byte reads of exact_size) fall back: the
API, logins and uploads always use HTTPS. Over HTTP only the download
URL, the byte range and the User-Agent are sent: no Api-Key, Token,
cookie or --header. The download URL and the file's content can then be
read, and the content changed, by anyone on the network path. Use with
encrypted data (crypt, restic) if that matters.`,
			Default:  false,
			Advanced: true,
		}, {
			Name:     "download_http_fallback_recheck",
			Help:     "How long a file host stays on plain HTTP before HTTPS is tried again.\n\nOnly used with download_http_fallback.",
			Default:  defaultFallbackRecheck,
			Advanced: true,
		}, {
			Name:     "root_folder_id",
			Help:     "ID of the folder to use as root.\n\nDefaults to \"0\", the account root.",
			Default:  "0",
			Advanced: true,
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	Username     string               `config:"username"`
	Password     string               `config:"password"`
	UserAgent    string               `config:"user_agent"`
	ChunkSize    fs.SizeSuffix        `config:"chunk_size"`
	Enc          encoder.MultiEncoder `config:"encoding"`
	RootFolderID string               `config:"root_folder_id"`
	ExactSize    bool                 `config:"exact_size"`
	SizeCache    bool                 `config:"size_cache"`

	DownloadHTTPFallback        bool        `config:"download_http_fallback"`
	DownloadHTTPFallbackRecheck fs.Duration `config:"download_http_fallback_recheck"`
}

// Fs represents a remote Chomikuj account
type Fs struct {
	name     string
	root     string
	opt      Options
	features *fs.Features
	srv      *rest.Client
	pacer    *fs.Pacer
	dirCache *dircache.DirCache
	// sizeCache remembers exact sizes by FileId; nil without size_cache.
	sizeCache *sizeCache
	// fallback and plainSrv serve download_http_fallback; nil without it.
	fallback *httpFallback
	plainSrv *rest.Client
	apiHost  string // host[:port] of the API, never fetched over HTTP

	loginMu     sync.Mutex // serialises logins so concurrent 401s don't stampede
	mu          sync.RWMutex
	apiKey      string // protected by mu
	accountID   string // protected by mu
	accountName string // protected by mu
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	if err := configstruct.Set(m, opt); err != nil {
		return nil, err
	}
	return newFs(ctx, name, root, opt, rootURL)
}

// newFs makes an Fs talking to baseURL: it logs in, finds the root folder and
// handles root pointing at a file (returning fs.ErrorIsFile with an Fs rooted
// at the parent).
func newFs(ctx context.Context, name, root string, opt *Options, baseURL string) (fs.Fs, error) {
	if opt.RootFolderID == "" {
		opt.RootFolderID = "0"
	}
	root = strings.Trim(root, "/")
	f := newClientFs(ctx, opt, baseURL)
	f.name = name
	f.root = root
	f.features = (&fs.Features{
		CaseInsensitive:         true,
		CanHaveEmptyDirectories: true,
	}).Fill(ctx, f)
	if err := f.login(ctx); err != nil {
		return nil, err
	}
	if opt.SizeCache {
		c, err := openSizeCache(ctx, f)
		if err != nil {
			fs.Logf(f, "Not caching sizes: %v", err)
		} else {
			f.sizeCache = c
		}
	}
	f.dirCache = dircache.New(root, f.opt.RootFolderID, f)

	// Find the current root
	err := f.dirCache.FindRoot(ctx, false)
	if err == nil {
		return f, nil
	}
	// Maybe the root is a file: look for it in the parent.
	newRoot, remote := dircache.SplitPath(root)
	oldDirCache := f.dirCache
	f.dirCache = dircache.New(newRoot, f.opt.RootFolderID, f)
	f.root = newRoot
	if err := f.dirCache.FindRoot(ctx, false); err != nil {
		// No parent either, so the root just doesn't exist yet.
		f.dirCache, f.root = oldDirCache, root
		return f, nil
	}
	if _, _, err := f.findFile(ctx, remote); err != nil {
		f.dirCache, f.root = oldDirCache, root
		if err == fs.ErrorObjectNotFound || err == fs.ErrorIsDir {
			return f, nil
		}
		_ = f.sizeCache.close()
		return nil, err
	}
	// f now points at the parent
	return f, fs.ErrorIsFile
}

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string { return f.name }

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string { return f.root }

// String converts this Fs to a string
func (f *Fs) String() string { return fmt.Sprintf("Chomikuj root '%s'", f.root) }

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features { return f.features }

// Precision returns fs.ModTimeNotSupported: no modification time has been
// seen in the API.
func (f *Fs) Precision() time.Duration { return fs.ModTimeNotSupported }

// Hashes returns the supported hash sets: none known so far.
func (f *Fs) Hashes() hash.Set { return hash.Set(hash.None) }

// sameName compares two names the way the server does: case-insensitively
// and ignoring Unicode normalisation form.
func sameName(a, b string) bool {
	return a == b || foldName(a) == foldName(b)
}

var nameFolder = cases.Fold()

func foldName(s string) string {
	return nameFolder.String(norm.NFC.String(s))
}

// FindLeaf finds a directory of name leaf in the folder with ID pathID
func (f *Fs) FindLeaf(ctx context.Context, pathID, leaf string) (pathIDOut string, found bool, err error) {
	err = f.listAll(ctx, pathID, func(item listItem) bool {
		if item.Folder != nil && sameName(f.opt.Enc.ToStandardName(item.Folder.Name), leaf) {
			pathIDOut = string(item.Folder.ID)
			found = true
			return true
		}
		return false
	})
	return pathIDOut, found, err
}

// CreateDir makes a directory with pathID as parent and name leaf
func (f *Fs) CreateDir(ctx context.Context, pathID, leaf string) (newID string, err error) {
	var out api.CreateFolderResponse
	_, err = f.call(ctx, "POST", "/api/v3/folders/create", nil, &api.CreateFolderRequest{
		FolderName: f.opt.Enc.FromStandardName(leaf),
		ParentID:   api.ID(pathID),
	}, &out)
	if err != nil {
		return "", fmt.Errorf("couldn't create folder %q: %w", leaf, err)
	}
	if out.FolderID != "" {
		return string(out.FolderID), nil
	}
	// No FolderId in the response: find the new folder in the parent.
	id, found, err := f.FindLeaf(ctx, pathID, leaf)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("created folder %q but couldn't find it again", leaf)
	}
	return id, nil
}

// Mkdir makes the directory (and any missing parents)
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	_, err := f.dirCache.FindDir(ctx, dir, true)
	return err
}

// Rmdir removes the directory, which must be empty. The account root
// can't be removed: for it Rmdir only checks that it is empty, so that
// "rclone purge remote:" (which empties it file by file, see Purge) ends
// without an error.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	dirID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return err
	}
	empty := true
	err = f.listAll(ctx, dirID, func(item listItem) bool {
		empty = false
		return true
	})
	if err != nil {
		return err
	}
	if !empty {
		return fs.ErrorDirectoryNotEmpty
	}
	if dirID == accountRootID {
		return nil
	}
	return f.deleteFolder(ctx, dir, dirID)
}

// accountRootID is the ID of the root folder of an account.
const accountRootID = "0"

// deleteFolder deletes the folder dir with ID dirID and forgets it.
func (f *Fs) deleteFolder(ctx context.Context, dir, dirID string) error {
	id, err := api.ID(dirID).Int64()
	if err != nil {
		return fmt.Errorf("bad folder ID %q: %w", dirID, err)
	}
	if err := f.deleteItems(ctx, nil, []int64{id}); err != nil {
		return err
	}
	f.dirCache.FlushDir(dir)
	return nil
}

// Purge deletes dir and everything in it with one call. The account root
// can't be deleted, so for it fs.ErrorCantPurge makes rclone delete the
// files one by one instead.
func (f *Fs) Purge(ctx context.Context, dir string) error {
	dirID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return err
	}
	if dirID == accountRootID {
		return fs.ErrorCantPurge
	}
	return f.deleteFolder(ctx, dir, dirID)
}

// deleteItems deletes the files and folders with the given IDs.
func (f *Fs) deleteItems(ctx context.Context, files, folders []int64) error {
	req := api.DeleteRequest{Files: files, Folders: folders}
	if req.Files == nil {
		req.Files = []int64{}
	}
	if req.Folders == nil {
		req.Folders = []int64{}
	}
	_, err := f.call(ctx, "POST", "/api/v3/files/delete", nil, &req, nil)
	if err != nil {
		return fmt.Errorf("couldn't delete: %w", err)
	}
	return nil
}

// Put uploads in to the remote path given by src, making any missing
// parent folders. If the data isn't of known size and CRC32 it is spooled
// to a temporary file first (see uploadSrc).
//
// A file that already has the name is replaced rather than duplicated: the
// upload goes up beside it (the server names it e.g. "a(1).bin"), and once
// it is complete the older files of that name, found in the same listing as
// the new file, are deleted and the new file is renamed to the original name.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	remote := src.Remote()
	leaf, dirID, err := f.dirCache.FindPath(ctx, remote, true)
	if err != nil {
		return nil, err
	}
	info, older, err := f.uploadSrc(ctx, in, src, leaf, dirID)
	if err != nil {
		return nil, err
	}
	if err := f.finishReplace(ctx, remote, leaf, older, info); err != nil {
		return nil, err
	}
	return f.newUploadedObject(remote, dirID, info), nil
}

// errOldRemoved is wrapped by the error of finishReplace when the older
// files are deleted but the new file couldn't be renamed.
var errOldRemoved = errors.New("the old file is already removed")

// finishReplace completes an upload of info as leaf (the name of remote):
// it deletes the older files of that name, then, if the server gave the new
// file another name (it renames same-name uploads to e.g. "a(1).bin"), renames
// it to leaf. The new file only ever replaces the old one once it is complete.
// If only the rename fails the error wraps errOldRemoved.
func (f *Fs) finishReplace(ctx context.Context, remote, leaf string, older []int64, info *api.File) error {
	if err := f.deleteReplaced(ctx, remote, older); err != nil {
		return err
	}
	have := f.opt.Enc.ToStandardName(fileDisplayName(info))
	if sameName(have, leaf) {
		return nil
	}
	if err := f.renameFile(ctx, info.FileID, leaf); err != nil {
		return fmt.Errorf("uploaded new version but couldn't rename it from %q to %q (%w): %w", have, leaf, errOldRemoved, err)
	}
	return nil
}

// deleteReplaced deletes the files with the given IDs, which a new upload
// to remote replaces.
func (f *Fs) deleteReplaced(ctx context.Context, remote string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	fs.Debugf(f, "Removing %d older file(s) replaced by %q: %v", len(ids), remote, ids)
	if err := f.deleteItems(ctx, ids, nil); err != nil {
		return fmt.Errorf("uploaded new version but couldn't remove the old one: %w", err)
	}
	return nil
}

// PutStream uploads in, of unknown size, to the remote path given by src.
// It is Put: data of unknown size is spooled to find its size and CRC32.
func (f *Fs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.Put(ctx, in, src, options...)
}

// NewObject finds the Object at remote, with its exact size whatever
// exact_size says (or -1 if the file is unavailable or its size can't be
// read, see fetchSize). If it can't be found it returns the error
// fs.ErrorObjectNotFound, or fs.ErrorIsDir if remote is a directory.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	info, parentID, err := f.findFile(ctx, remote)
	if err != nil {
		return nil, err
	}
	o := f.newListedObject(remote, parentID, info)
	if err := o.fetchSize(ctx); err != nil {
		return nil, err
	}
	return o, nil
}

// List the objects and directories in dir into entries. It returns
// fs.ErrorDirNotFound if the directory isn't found.
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	dirID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	var files []*api.File
	err = f.listAll(ctx, dirID, func(item listItem) bool {
		if item.Folder != nil {
			remote := path.Join(dir, f.opt.Enc.ToStandardName(item.Folder.Name))
			id := string(item.Folder.ID)
			f.dirCache.Put(remote, id)
			entries = append(entries, fs.NewDir(remote, time.Time{}).SetID(id))
			return false
		}
		files = append(files, item.File)
		return false
	})
	if err != nil {
		return nil, err
	}
	// Any size fetches (see fetchSizes) come after the listing.
	objs := make([]*Object, 0, len(files))
	for _, info := range files {
		remote := path.Join(dir, f.opt.Enc.ToStandardName(fileDisplayName(info)))
		objs = append(objs, f.newListedObject(remote, dirID, info))
	}
	if f.opt.ExactSize {
		if err := f.fetchSizes(ctx, objs); err != nil {
			return nil, err
		}
	} else {
		// Cached sizes cost no request, so use them anyway.
		for _, o := range objs {
			if size, ok := f.sizeCache.get(ctx, o.id, o.kib); ok {
				o.size = size
			}
		}
	}
	for _, o := range objs {
		entries = append(entries, o)
	}
	return entries, nil
}

// listItem is one entry of a folder listing: exactly one of Folder and File
// is set.
type listItem struct {
	Folder *api.Folder
	File   *api.File
}

// listAll lists the folder with ID dirID, calling fn for each entry until it
// returns true. Pages start at 1; paging stops after a page that is empty or
// reports no next page.
func (f *Fs) listAll(ctx context.Context, dirID string, fn func(item listItem) (stop bool)) error {
	var prevKey string
	for page := 1; ; page++ {
		if page > maxListPages {
			return fmt.Errorf("couldn't list folder %q: too many pages (more than %d)", dirID, maxListPages)
		}
		var out api.FolderListing
		_, err := f.call(ctx, "GET", "/api/v3/folders", [][2]string{{"Parent", dirID}, {"page", strconv.Itoa(page)}}, nil, &out)
		if err != nil {
			return fmt.Errorf("couldn't list folder %q: %w", dirID, err)
		}
		// A server that ignores "page" repeats the same page forever.
		key := pageKey(&out)
		if page > 1 && key == prevKey {
			return fmt.Errorf("couldn't list folder %q: pagination loop detected at page %d", dirID, page)
		}
		prevKey = key
		for i := range out.Folders {
			if fn(listItem{Folder: &out.Folders[i]}) {
				return nil
			}
		}
		for i := range out.Files {
			if fn(listItem{File: &out.Files[i]}) {
				return nil
			}
		}
		if len(out.Folders)+len(out.Files) == 0 || !out.IsNextPageAvailable {
			return nil
		}
	}
}

// maxListPages is a hard cap on the pages read from one folder.
var maxListPages = 10000

// pageKey identifies a listing page by the IDs of its entries.
func pageKey(l *api.FolderListing) string {
	var b strings.Builder
	for _, d := range l.Folders {
		b.WriteString("d" + string(d.ID) + ",")
	}
	for _, fi := range l.Files {
		b.WriteString("f" + strconv.FormatInt(fi.FileID, 10) + ",")
	}
	return b.String()
}

// splitExt splits a file name into stem and extension (without the dot) at
// the last dot, as the server does: a leading dot doesn't start an extension.
func splitExt(name string) (stem, ext string) {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 {
		return name, ""
	}
	return name[:i], name[i+1:]
}

// moveItems moves the files and folders with the given IDs from the folder
// srcDirID to dstDirID.
func (f *Fs) moveItems(ctx context.Context, srcDirID, dstDirID string, files, folders []int64) error {
	req := api.MoveRequest{
		SourceFolderID: api.ID(srcDirID),
		TargetFolderID: api.ID(dstDirID),
		Files:          files,
		Folders:        folders,
	}
	if req.Files == nil {
		req.Files = []int64{}
	}
	if req.Folders == nil {
		req.Folders = []int64{}
	}
	if _, err := f.call(ctx, "POST", "/api/v3/files/move", nil, &req, nil); err != nil {
		return fmt.Errorf("couldn't move: %w", err)
	}
	return nil
}

// renameFile gives the file id the name newLeaf. The API can't change the
// extension, so only the stem is sent: the caller must have checked that
// newLeaf has the extension the file already has.
func (f *Fs) renameFile(ctx context.Context, id int64, newLeaf string) error {
	stem, _ := splitExt(f.opt.Enc.FromStandardName(newLeaf))
	req := api.RenameFileRequest{FileID: id, FileName: stem}
	if _, err := f.call(ctx, "POST", "/api/v3/files/changeName", nil, &req, nil); err != nil {
		return fmt.Errorf("couldn't rename file: %w", err)
	}
	return nil
}

// renameFolder gives the folder id the name newLeaf.
func (f *Fs) renameFolder(ctx context.Context, id, newLeaf string) error {
	req := api.RenameFolderRequest{FolderID: api.ID(id), FolderName: f.opt.Enc.FromStandardName(newLeaf)}
	if _, err := f.call(ctx, "POST", "/api/v3/folders/changeName", nil, &req, nil); err != nil {
		return fmt.Errorf("couldn't rename folder: %w", err)
	}
	return nil
}

// Move src to this remote using server-side move operations. The API
// can't change extensions, so if the new name's extension differs from the
// one the server keeps for the file (even only in case) it returns
// fs.ErrorCantMove and rclone falls back to copy and delete.
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok || srcObj.fs.opt.Username != f.opt.Username {
		return nil, fs.ErrorCantMove
	}
	oldLeaf := path.Base(srcObj.remote)
	_, newExt := splitExt(path.Base(remote))
	if newExt != srcObj.ext {
		return nil, fs.ErrorCantMove
	}
	leaf, dstDirID, err := f.dirCache.FindPath(ctx, remote, true)
	if err != nil {
		return nil, err
	}
	if dstDirID != srcObj.parentID {
		if err := f.moveItems(ctx, srcObj.parentID, dstDirID, []int64{srcObj.id}, nil); err != nil {
			return nil, err
		}
	}
	if leaf != oldLeaf {
		if err := f.renameFile(ctx, srcObj.id, leaf); err != nil {
			return nil, err
		}
	}
	dst := *srcObj
	dst.fs = f
	dst.remote = remote
	dst.parentID = dstDirID
	return &dst, nil
}

// DirMove moves src, srcRemote to this remote at dstRemote using
// server-side move operations. It returns fs.ErrorDirExists if the
// destination already exists.
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok || srcFs.opt.Username != f.opt.Username {
		return fs.ErrorCantDirMove
	}
	srcID, srcDirID, srcLeaf, dstDirID, dstLeaf, err := f.dirCache.DirMove(ctx, srcFs.dirCache, srcFs.root, srcRemote, f.root, dstRemote)
	if err != nil {
		return err
	}
	id, err := api.ID(srcID).Int64()
	if err != nil {
		return fmt.Errorf("bad folder ID %q: %w", srcID, err)
	}
	// Whatever happens next, the cached paths may be stale (a failed
	// rename leaves the folder moved), so forget both.
	defer func() {
		srcFs.dirCache.FlushDir(srcRemote)
		f.dirCache.FlushDir(dstRemote)
	}()
	if srcDirID != dstDirID {
		if err := f.moveItems(ctx, srcDirID, dstDirID, nil, []int64{id}); err != nil {
			return err
		}
	}
	if srcLeaf != dstLeaf {
		if err := f.renameFolder(ctx, srcID, dstLeaf); err != nil {
			return err
		}
	}
	return nil
}

// Shutdown closes the size cache.
func (f *Fs) Shutdown(ctx context.Context) error {
	return f.sizeCache.close()
}
