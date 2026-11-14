package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrCloudflare is returned when the API answers with a Cloudflare challenge.
var ErrCloudflare = errors.New("chomikuj: blocked by Cloudflare challenge (try a different user_agent or network)")

// Error is a non-2xx response from the API.
type Error struct {
	Status  int    // HTTP status
	Code    int    // API error code, 0 if none
	Message string // API error message
}

// Error implements error.
func (e *Error) Error() string {
	return fmt.Sprintf("chomikuj API error: HTTP %d, code %d: %s", e.Status, e.Code, e.Message)
}

// ParseError builds an Error from an HTTP status and response body.
func ParseError(status int, body []byte) *Error {
	e := &Error{Status: status}
	var v struct {
		Code     int    `json:"Code"`
		Message  string `json:"Message"`
		MessageL string `json:"message"`
	}
	if err := json.Unmarshal(body, &v); err == nil {
		e.Code = v.Code
		e.Message = v.Message
		if e.Message == "" {
			e.Message = v.MessageL
		}
		return e
	}
	e.Message = string(body)
	if len(e.Message) > 200 {
		// cut on a rune boundary so the message stays valid UTF-8
		cut := 200
		for cut > 0 && !utf8.RuneStart(e.Message[cut]) {
			cut--
		}
		e.Message = e.Message[:cut] + "..."
	}
	return e
}

// LoginRequest is the body of POST /api/v3/account/login.
type LoginRequest struct {
	AccountName string `json:"AccountName"`
	Password    string `json:"Password"`
}

// LoginResponse is the response of POST /api/v3/account/login.
type LoginResponse struct {
	APIKey      string      `json:"ApiKey"`
	AccountID   json.Number `json:"AccountId"`
	AccountName string      `json:"AccountName"`
}

// ID is an identifier whose JSON type (number or string) is not known for
// certain. It decodes from either and encodes as a JSON string, which is
// what the request bodies use ("FolderId":"<str>").
type ID string

// UnmarshalJSON accepts a JSON number, string or null.
func (i *ID) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	switch {
	case s == "null":
		*i = ""
	case strings.HasPrefix(s, `"`):
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		*i = ID(str)
	default:
		var n json.Number
		if err := json.Unmarshal(b, &n); err != nil {
			return fmt.Errorf("chomikuj: ID must be a number or string: %w", err)
		}
		*i = ID(n.String())
	}
	return nil
}

// Int64 returns the ID as an integer (for the "Files":[int] request fields).
func (i ID) Int64() (int64, error) {
	return strconv.ParseInt(string(i), 10, 64)
}

// flexInt64 decodes an integer sent as a JSON number or string.
type flexInt64 int64

func (n *flexInt64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*n = 0
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("chomikuj: bad integer %s: %w", b, err)
	}
	*n = flexInt64(v)
	return nil
}

// Folder is a sub-folder entry of a listing.
type Folder struct {
	ID   ID     `json:"Id"`
	Name string `json:"Name"`
}

// File is a file entry of a listing. The display name is FileName + "." +
// FileType unless FileName already has that suffix. The listing has no
// dates and no hash (checked against the real API).
type File struct {
	FileID   int64  `json:"FileId"`
	FileName string `json:"FileName"`
	FileType string `json:"FileType"`
	// Size is in KiB, rounded down (1 MiB lists as 1024, 1000 bytes as
	// 0), not in bytes. The exact size is only in the Content-Range of
	// a ranged download.
	Size int64 `json:"Size"`
}

// UnmarshalJSON tolerates FileId and Size being sent as strings.
func (f *File) UnmarshalJSON(b []byte) error {
	var aux struct {
		FileID   flexInt64 `json:"FileId"`
		FileName string    `json:"FileName"`
		FileType string    `json:"FileType"`
		Size     flexInt64 `json:"Size"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*f = File{FileID: int64(aux.FileID), FileName: aux.FileName, FileType: aux.FileType, Size: int64(aux.Size)}
	return nil
}

// FolderListing is the response of GET /api/v3/folders.
type FolderListing struct {
	Folders             []Folder        `json:"Folders"`
	Files               []File          `json:"Files"`
	IsNextPageAvailable bool            `json:"IsNextPageAvailable"`
	Owner               json.RawMessage `json:"Owner"` // type unknown; kept raw
	ParentID            ID              `json:"ParentId"`
	ParentName          string          `json:"ParentName"` // "" for the root
}

// CreateFolderRequest is the body of POST /api/v3/folders/create.
type CreateFolderRequest struct {
	FolderName string `json:"FolderName"`
	ParentID   ID     `json:"ParentId"`
}

// CreateFolderResponse is the response of POST /api/v3/folders/create.
// FolderId may be absent; then re-list the parent and find by name.
type CreateFolderResponse struct {
	FolderID ID `json:"FolderId"`
}

// DownloadResponse is the response of GET /api/v3/files/download. Code 0 is
// ok, 604/605 mean unavailable.
type DownloadResponse struct {
	FileURL string `json:"FileUrl"`
	Code    int    `json:"Code"`
	Message string `json:"Message"`
}

// PartialUploadRequest is the body of POST /api/v3/files/upload/partialUpload.
type PartialUploadRequest struct {
	Name     string `json:"Name"`
	Size     int64  `json:"Size"`
	FolderID ID     `json:"FolderId"`
	Hash     string `json:"Hash"` // CRC32, lowercase hex, no padding
}

// PartialUploadResponse starts or resumes an upload. Chunk is the number of
// bytes already on the server.
type PartialUploadResponse struct {
	URL             string `json:"Url"`
	Chunk           int64  `json:"Chunk"`
	UploadCompleted bool   `json:"UploadCompleted"`
}

// TransferInfo is the response of GET /api/v3/account/transfer.
type TransferInfo struct {
	Transfer             int64  `json:"Transfer"` // transfer left, in KiB
	HasUnlimitedTransfer bool   `json:"HasUnlimitedTransfer"`
	BalanceInfo          string `json:"BalanceInfo"` // human-readable, in Polish
}

// UploadChunkResponse is the answer to the final upload chunk (HTTP 200);
// earlier chunks get HTTP 206 with an empty body.
type UploadChunkResponse struct {
	IsSuccess bool  `json:"IsSuccess"`
	FileID    int64 `json:"FileId"`
}

// DeleteRequest is the body of POST /api/v3/files/delete. Both arrays are
// always sent, empty rather than null.
type DeleteRequest struct {
	Files   []int64 `json:"Files"`
	Folders []int64 `json:"Folders"`
}

// MoveRequest is the body of POST /api/v3/files/move. It moves files and
// folders (by numeric ID) between folders (by string ID). Both arrays are
// always sent, empty rather than null.
type MoveRequest struct {
	SourceFolderID ID      `json:"SourceFolderId"`
	TargetFolderID ID      `json:"TargetFolderId"`
	Files          []int64 `json:"Files"`
	Folders        []int64 `json:"Folders"`
}

// RenameFileRequest is the body of POST /api/v3/files/changeName. FileName
// is the new name without the extension, which can't be changed.
type RenameFileRequest struct {
	FileID   int64  `json:"FileId"`
	FileName string `json:"FileName"`
}

// RenameFolderRequest is the body of POST /api/v3/folders/changeName.
type RenameFolderRequest struct {
	FolderID   ID     `json:"FolderId"`
	FolderName string `json:"FolderName"`
}
