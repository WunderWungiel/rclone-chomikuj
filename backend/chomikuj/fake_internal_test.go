package chomikuj

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WunderWungiel/rclone-chomikuj/backend/chomikuj/api"
)

// fakeTree is an in-memory Chomikuj folder tree served by a fakeServer. Entries
// of a folder are folders first, then files, paged pageSize at a time.
type fakeTree struct {
	mu       sync.Mutex
	nextID   int
	pageSize int
	folders  map[string][]api.Folder // parent ID -> sub-folders
	// files holds the files of each parent ID. Their Size is the exact
	// byte size; listings report it in KiB rounded down, as the real API.
	files map[string][]api.File
	// omitCreateID makes folders/create answer without a FolderId.
	omitCreateID bool
	// created records the (encoded) names sent to folders/create.
	created []string
	// listCalls counts GET /folders calls.
	listCalls int
	// contents holds file bodies by file ID, served by the file host.
	contents map[int64][]byte
	// downloadCode, if non-zero for a file ID, is the Code answered by
	// files/download (with an empty FileUrl).
	downloadCode map[int64]int
	// downloadCalls counts GET files/download calls.
	downloadCalls int
	// fileHost serves the file contents; fileHostRanges records the Range
	// header of each request to it and fileHostAuth any Api-Key/Token seen.
	fileHost       *httptest.Server
	fileHostRanges []string
	fileHostAuth   []string
	// ignoreRange makes the file host ignore the Range for a file ID: it
	// answers 200 with the whole body and no Content-Length.
	ignoreRange map[int64]bool
	// fileURLHTTPS makes files/download answer https:// URLs to the
	// (plain HTTP) file host, as a file host with broken HTTPS.
	fileURLHTTPS bool
	// emptyOnce makes the file host answer the next request for a file ID
	// with an empty 200, as a misbehaving host might.
	emptyOnce map[int64]bool

	// uploadHost receives upload chunks at the Url given by partialUpload.
	uploadHost *httptest.Server
	// uploads are the in-progress upload sessions by session key.
	uploads map[string]*fakeUpload
	// partialCalls records the partialUpload requests.
	partialCalls []api.PartialUploadRequest
	// uploadCompleted makes partialUpload answer UploadCompleted:true.
	uploadCompleted bool
	// decoyAfterUpload makes a finished upload also list a second file of
	// the same name and size, with a higher FileId than the new one.
	decoyAfterUpload bool
	// answerFileID, when not 0, replaces the FileId in the final chunk answer.
	answerFileID int64
	// chunks records the chunk POSTs received.
	chunks []fakeChunk
	// chunkStatus, if set for the n-th chunk POST (1-based), is answered
	// instead of processing the chunk.
	chunkStatus map[int]int
	// chunkCloudflare, if set for the n-th chunk POST (1-based), answers
	// it with a Cloudflare challenge page.
	chunkCloudflare map[int]bool
	// deleted records the IDs sent to files/delete.
	deletedFiles, deletedFolders []int64
	// moves, fileRenames and folderRenames record the mutation calls.
	moves         []api.MoveRequest
	fileRenames   []api.RenameFileRequest
	folderRenames []api.RenameFolderRequest
	// failFolderRename makes folders/changeName answer 500.
	failFolderRename bool
	// failFileRename makes files/changeName answer 400.
	failFileRename bool
}

// fakeUpload is an upload session: the bytes received so far.
type fakeUpload struct {
	id   int
	req  api.PartialUploadRequest
	data []byte
}

// fakeChunk is one chunk POST as received by the upload host.
type fakeChunk struct {
	Range       string // File-Range header
	Field       string // multipart field name
	Filename    string // multipart filename
	ContentType string // Content-Type header
	Auth        string // any Api-Key/Token sent
	Len         int    // bytes in the part
}

func newFakeTree() *fakeTree {
	return &fakeTree{
		nextID:   5000,
		pageSize: 100,
		folders:  map[string][]api.Folder{},
		files:    map[string][]api.File{},

		contents:     map[int64][]byte{},
		downloadCode: map[int64]int{},
		ignoreRange:  map[int64]bool{},
		emptyOnce:    map[int64]bool{},
		uploads:      map[string]*fakeUpload{},
		chunkStatus:  map[int]int{},

		chunkCloudflare: map[int]bool{},
	}
}

// setContent makes file id serve data.
func (ft *fakeTree) setContent(id int64, data []byte) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.contents[id] = data
}

// startFileHost starts the file-content host, unless it runs already:
// GET /dl/<fileId> with Range support. For an empty file http.ServeContent
// ignores the Range and answers 200 with "Content-Length: 0".
func (ft *fakeTree) startFileHost(t *testing.T) {
	if ft.fileHost != nil {
		return
	}
	ft.fileHost = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ft.mu.Lock()
		ft.fileHostRanges = append(ft.fileHostRanges, r.Header.Get("Range"))
		ft.fileHostAuth = append(ft.fileHostAuth, r.Header.Get("Api-Key")+r.Header.Get("Token")+
			r.Header.Get("Cookie")+r.Header.Get("Authorization")+r.Header.Get("X-Secret"))
		id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/dl/"), 10, 64)
		data, ok := ft.contents[id]
		ignore := ft.ignoreRange[id]
		empty := ft.emptyOnce[id]
		delete(ft.emptyOnce, id)
		ft.mu.Unlock()
		if empty {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		if err != nil || !ok {
			http.NotFound(w, r)
			return
		}
		if ignore {
			// Flushing first makes the answer chunked, without a length.
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			_, _ = w.Write(data)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(ft.fileHost.Close)
}

// startUploadHost starts the host receiving upload chunks: POST /up/<id>.
// It checks the File-Range continues the session, reassembles the bytes and
// on the last one checks size and CRC32 and adds the file to the tree.
func (ft *fakeTree) startUploadHost(t *testing.T) {
	ft.uploadHost = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ft.mu.Lock()
		defer ft.mu.Unlock()
		c := fakeChunk{
			Range:       r.Header.Get("File-Range"),
			ContentType: r.Header.Get("Content-Type"),
			Auth:        r.Header.Get("Api-Key") + r.Header.Get("Token"),
		}
		var data []byte
		mediaType, params, err := mime.ParseMediaType(c.ContentType)
		if err != nil || mediaType != "multipart/form-data" {
			t.Errorf("bad chunk Content-Type %q: %v", c.ContentType, err)
		} else {
			part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
			if err != nil {
				t.Errorf("bad multipart chunk: %v", err)
			} else {
				c.Field, c.Filename = part.FormName(), part.FileName()
				data, err = io.ReadAll(part)
				if err != nil {
					t.Errorf("bad multipart part: %v", err)
				}
			}
		}
		c.Len = len(data)
		ft.chunks = append(ft.chunks, c)
		if ft.chunkCloudflare[len(ft.chunks)] {
			writeCloudflare(w)
			return
		}
		if status := ft.chunkStatus[len(ft.chunks)]; status != 0 {
			w.WriteHeader(status)
			return
		}
		var up *fakeUpload
		for _, u := range ft.uploads {
			if "/up/"+strconv.Itoa(u.id) == r.URL.Path {
				up = u
			}
		}
		if up == nil {
			w.WriteHeader(http.StatusGone)
			return
		}
		var start, end int64
		if _, err := fmt.Sscanf(c.Range, "%d-%d", &start, &end); err != nil ||
			start != int64(len(up.data)) || end-start != int64(len(data)) || end > up.req.Size {
			t.Errorf("bad File-Range %q: have %d bytes of %d, got %d", c.Range, len(up.data), up.req.Size, len(data))
			w.WriteHeader(http.StatusConflict)
			return
		}
		up.data = append(up.data, data...)
		if int64(len(up.data)) < up.req.Size {
			w.WriteHeader(http.StatusPartialContent)
			return
		}
		delete(ft.uploads, uploadKey(up.req))
		if got := crc32String(crc32.ChecksumIEEE(up.data)); got != up.req.Hash {
			t.Errorf("upload CRC32 mismatch: sent %q, data has %q", up.req.Hash, got)
			w.WriteHeader(http.StatusConflict)
			return
		}
		name, typ := up.req.Name, ""
		if i := strings.LastIndexByte(name, '.'); i > 0 {
			name, typ = name[:i], name[i+1:]
		}
		ft.nextID++
		id := int64(ft.nextID)
		folder := string(up.req.FolderID)
		name = ft.freeName(folder, name, typ)
		ft.files[folder] = append(ft.files[folder], api.File{FileID: id, FileName: name, FileType: typ, Size: up.req.Size})
		ft.contents[id] = up.data
		answerID := id
		if ft.decoyAfterUpload {
			ft.nextID++
			ft.files[folder] = append(ft.files[folder], api.File{FileID: int64(ft.nextID), FileName: name, FileType: typ, Size: up.req.Size})
		}
		if ft.answerFileID != 0 {
			answerID = ft.answerFileID
		}
		writeJSON(w, api.UploadChunkResponse{IsSuccess: true, FileID: answerID})
	}))
	t.Cleanup(ft.uploadHost.Close)
}

// freeName returns the stem for a new file stem.typ in folder like the real
// server: stem if no file of that display name (compared case-insensitively)
// is there, else stem(1), stem(2), ... the lowest free number.
func (ft *fakeTree) freeName(folder, stem, typ string) string {
	taken := func(candidate string) bool {
		for _, file := range ft.files[folder] {
			if strings.EqualFold(fileDisplayName(&file), fileDisplayName(&api.File{FileName: candidate, FileType: typ})) {
				return true
			}
		}
		return false
	}
	candidate := stem
	for n := 1; taken(candidate); n++ {
		candidate = fmt.Sprintf("%s(%d)", stem, n)
	}
	return candidate
}

// uploadKey identifies an upload session.
func uploadKey(req api.PartialUploadRequest) string {
	return fmt.Sprintf("%s|%d|%s|%s", req.FolderID, req.Size, req.Name, req.Hash)
}

// fileContent returns the content of the file id.
func (ft *fakeTree) fileContent(id int64) []byte {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.contents[id]
}

func (ft *fakeTree) addFolder(parent, name string) string {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.addFolderLocked(parent, name)
}

func (ft *fakeTree) addFolderLocked(parent, name string) string {
	ft.nextID++
	id := strconv.Itoa(ft.nextID)
	ft.folders[parent] = append(ft.folders[parent], api.Folder{ID: api.ID(id), Name: name})
	return id
}

// addFile adds a file of size bytes (of testData) and returns its ID.
func (ft *fakeTree) addFile(parent, name, typ string, size int64) int64 {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.nextID++
	id := int64(ft.nextID)
	ft.files[parent] = append(ft.files[parent], api.File{FileID: id, FileName: name, FileType: typ, Size: size})
	ft.contents[id] = testData(int(size))
	return id
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status, code int, msg string) {
	w.WriteHeader(status)
	writeJSON(w, map[string]any{"Code": code, "Message": msg})
}

// handle serves the folder endpoints. It starts the file host, so that
// files/download works.
func (ft *fakeTree) handle(t *testing.T) func(w http.ResponseWriter, r *http.Request, body []byte) {
	ft.startFileHost(t)
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		ft.mu.Lock()
		defer ft.mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v3/folders":
			ft.listCalls++
			parent := r.URL.Query().Get("Parent")
			page, err := strconv.Atoi(r.URL.Query().Get("page"))
			if err != nil || page < 1 {
				writeAPIError(w, 400, 0, "bad page")
				return
			}
			if _, ok := ft.known(parent); !ok {
				writeAPIError(w, 404, 0, "no such folder")
				return
			}
			folders, files := ft.folders[parent], ft.files[parent]
			total := len(folders) + len(files)
			start, end := (page-1)*ft.pageSize, page*ft.pageSize
			out := api.FolderListing{Folders: []api.Folder{}, Files: []api.File{}, IsNextPageAvailable: end < total, ParentID: api.ID(parent)}
			for i := start; i < end && i < total; i++ {
				if i < len(folders) {
					out.Folders = append(out.Folders, folders[i])
				} else {
					file := files[i-len(folders)]
					file.Size /= 1024 // listings give KiB, rounded down
					out.Files = append(out.Files, file)
				}
			}
			writeJSON(w, out)
		case r.Method == "POST" && r.URL.Path == "/api/v3/folders/create":
			var req struct {
				FolderName string
				ParentID   string `json:"ParentId"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("bad create body %s: %v", body, err)
			}
			if _, ok := ft.known(req.ParentID); !ok {
				writeAPIError(w, 404, 0, "no such folder")
				return
			}
			ft.created = append(ft.created, req.FolderName)
			id := ft.addFolderLocked(req.ParentID, req.FolderName)
			if ft.omitCreateID {
				writeJSON(w, map[string]any{})
				return
			}
			n, _ := strconv.Atoi(id)
			writeJSON(w, map[string]any{"FolderId": n})
		case r.Method == "GET" && r.URL.Path == "/api/v3/files/download":
			ft.downloadCalls++
			id, err := strconv.ParseInt(r.URL.Query().Get("fileId"), 10, 64)
			if err != nil {
				writeAPIError(w, 400, 0, "bad fileId")
				return
			}
			if code := ft.downloadCode[id]; code != 0 {
				writeJSON(w, api.DownloadResponse{Code: code, Message: "File not available"})
				return
			}
			if _, ok := ft.contents[id]; !ok || ft.fileHost == nil {
				writeAPIError(w, 404, 0, "no such file")
				return
			}
			fileURL := ft.fileHost.URL + "/dl/" + strconv.FormatInt(id, 10)
			if ft.fileURLHTTPS {
				fileURL = "https://" + strings.TrimPrefix(fileURL, "http://")
			}
			writeJSON(w, api.DownloadResponse{FileURL: fileURL})
		case r.Method == "POST" && r.URL.Path == "/api/v3/files/upload/partialUpload":
			// The request must carry FolderId as a string
			var raw map[string]any
			if err := json.Unmarshal(body, &raw); err != nil {
				t.Errorf("bad partialUpload body %s: %v", body, err)
			}
			if _, ok := raw["FolderId"].(string); !ok {
				t.Errorf("partialUpload FolderId not a string: %s", body)
			}
			var req api.PartialUploadRequest
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("bad partialUpload body %s: %v", body, err)
			}
			ft.partialCalls = append(ft.partialCalls, req)
			if _, ok := ft.known(string(req.FolderID)); !ok {
				writeAPIError(w, 404, 0, "no such folder")
				return
			}
			if ft.uploadCompleted {
				writeJSON(w, api.PartialUploadResponse{UploadCompleted: true})
				return
			}
			if ft.uploadHost == nil {
				t.Errorf("partialUpload without an upload host")
				writeAPIError(w, 500, 0, "no upload host")
				return
			}
			up := ft.uploads[uploadKey(req)]
			if up == nil {
				ft.nextID++
				up = &fakeUpload{id: ft.nextID, req: req}
				ft.uploads[uploadKey(req)] = up
			}
			writeJSON(w, api.PartialUploadResponse{
				URL:   ft.uploadHost.URL + "/up/" + strconv.Itoa(up.id),
				Chunk: int64(len(up.data)),
			})
		case r.Method == "POST" && r.URL.Path == "/api/v3/files/delete":
			var req struct{ Files, Folders []int64 }
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("bad delete body %s: %v", body, err)
			}
			if req.Files == nil || req.Folders == nil {
				t.Errorf("delete arrays must not be null: %s", body)
			}
			ft.deletedFiles = append(ft.deletedFiles, req.Files...)
			ft.deletedFolders = append(ft.deletedFolders, req.Folders...)
			for _, id := range req.Files {
				for parent, files := range ft.files {
					for i := range files {
						if files[i].FileID == id {
							ft.files[parent] = append(files[:i:i], files[i+1:]...)
							break
						}
					}
				}
				delete(ft.contents, id)
			}
			for _, id := range req.Folders {
				for parent, folders := range ft.folders {
					for i := range folders {
						if string(folders[i].ID) == strconv.FormatInt(id, 10) {
							ft.folders[parent] = append(folders[:i:i], folders[i+1:]...)
							break
						}
					}
				}
			}
			writeJSON(w, map[string]any{})
		case r.Method == "POST" && r.URL.Path == "/api/v3/files/move":
			var raw map[string]any
			if err := json.Unmarshal(body, &raw); err != nil {
				t.Errorf("bad move body %s: %v", body, err)
			}
			for _, k := range []string{"SourceFolderId", "TargetFolderId"} {
				if _, ok := raw[k].(string); !ok {
					t.Errorf("move %s not a string: %s", k, body)
				}
			}
			for _, k := range []string{"Files", "Folders"} {
				if _, ok := raw[k].([]any); !ok {
					t.Errorf("move %s must be a non-null array: %s", k, body)
				}
			}
			var req api.MoveRequest
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("bad move body %s: %v", body, err)
			}
			ft.moves = append(ft.moves, req)
			src, dst := string(req.SourceFolderID), string(req.TargetFolderID)
			if _, ok := ft.known(dst); !ok {
				writeAPIError(w, 404, 0, "no such folder")
				return
			}
			for _, id := range req.Files {
				for i, fi := range ft.files[src] {
					if fi.FileID == id {
						ft.files[src] = append(ft.files[src][:i:i], ft.files[src][i+1:]...)
						ft.files[dst] = append(ft.files[dst], fi)
						break
					}
				}
			}
			for _, id := range req.Folders {
				for i, fo := range ft.folders[src] {
					if string(fo.ID) == strconv.FormatInt(id, 10) {
						ft.folders[src] = append(ft.folders[src][:i:i], ft.folders[src][i+1:]...)
						ft.folders[dst] = append(ft.folders[dst], fo)
						break
					}
				}
			}
			writeJSON(w, map[string]any{})
		case r.Method == "POST" && r.URL.Path == "/api/v3/files/changeName":
			var raw map[string]any
			if err := json.Unmarshal(body, &raw); err != nil {
				t.Errorf("bad changeName body %s: %v", body, err)
			}
			if _, ok := raw["FileId"].(float64); !ok {
				t.Errorf("changeName FileId not a number: %s", body)
			}
			var req api.RenameFileRequest
			_ = json.Unmarshal(body, &req)
			if ft.failFileRename {
				writeAPIError(w, 400, 0, "rename failed")
				return
			}
			ft.fileRenames = append(ft.fileRenames, req)
			for parent := range ft.files {
				for i := range ft.files[parent] {
					if ft.files[parent][i].FileID == req.FileID {
						ft.files[parent][i].FileName = req.FileName
					}
				}
			}
			writeJSON(w, map[string]any{})
		case r.Method == "POST" && r.URL.Path == "/api/v3/folders/changeName":
			var raw map[string]any
			if err := json.Unmarshal(body, &raw); err != nil {
				t.Errorf("bad folder changeName body %s: %v", body, err)
			}
			if _, ok := raw["FolderId"].(string); !ok {
				t.Errorf("folders/changeName FolderId not a string: %s", body)
			}
			if ft.failFolderRename {
				writeAPIError(w, 400, 0, "rename failed")
				return
			}
			var req api.RenameFolderRequest
			_ = json.Unmarshal(body, &req)
			ft.folderRenames = append(ft.folderRenames, req)
			for parent := range ft.folders {
				for i := range ft.folders[parent] {
					if ft.folders[parent][i].ID == req.FolderID {
						ft.folders[parent][i].Name = req.FolderName
					}
				}
			}
			writeJSON(w, map[string]any{})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			writeAPIError(w, 404, 0, "unexpected")
		}
	}
}

// known reports whether a folder ID exists ("0" is the root).
func (ft *fakeTree) known(id string) (string, bool) {
	if id == "0" {
		return id, true
	}
	for _, fs := range ft.folders {
		for _, f := range fs {
			if string(f.ID) == id {
				return id, true
			}
		}
	}
	return "", false
}

// writeCloudflare answers with a Cloudflare challenge page.
func writeCloudflare(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Just a moment...</title></head></html>`))
}
