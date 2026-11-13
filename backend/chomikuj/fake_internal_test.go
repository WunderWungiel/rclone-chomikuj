package chomikuj

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj/api"
)

// fakeTree is an in-memory Chomikuj folder tree served by a fakeServer. Entries
// of a folder are folders first, then files, paged pageSize at a time.
type fakeTree struct {
	mu       sync.Mutex
	nextID   int
	pageSize int
	folders  map[string][]api.Folder // parent ID -> sub-folders
	files    map[string][]api.File   // parent ID -> files
	// omitCreateID makes folders/create answer without a FolderId.
	omitCreateID bool
	// created records the (encoded) names sent to folders/create.
	created []string
	// listCalls counts GET /folders calls.
	listCalls int
}

func newFakeTree() *fakeTree {
	return &fakeTree{
		nextID:   5000,
		pageSize: 100,
		folders:  map[string][]api.Folder{},
		files:    map[string][]api.File{},
	}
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

func (ft *fakeTree) addFile(parent, name, typ string, size int64) int64 {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.nextID++
	id := int64(ft.nextID)
	ft.files[parent] = append(ft.files[parent], api.File{FileID: id, FileName: name, FileType: typ, Size: size})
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

// handle serves the folder endpoints.
func (ft *fakeTree) handle(t *testing.T) func(w http.ResponseWriter, r *http.Request, body []byte) {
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
					out.Files = append(out.Files, files[i-len(folders)])
				}
			}
			writeJSON(w, out)
		case r.Method == "POST" && r.URL.Path == "/api/v3/folders/create":
			var req struct{ FolderName, ParentId string }
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("bad create body %s: %v", body, err)
			}
			if _, ok := ft.known(req.ParentId); !ok {
				writeAPIError(w, 404, 0, "no such folder")
				return
			}
			ft.created = append(ft.created, req.FolderName)
			id := ft.addFolderLocked(req.ParentId, req.FolderName)
			if ft.omitCreateID {
				writeJSON(w, map[string]any{})
				return
			}
			n, _ := strconv.Atoi(id)
			writeJSON(w, map[string]any{"FolderId": n})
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
