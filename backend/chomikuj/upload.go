package chomikuj

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/WunderWungiel/rclone-chomikuj/backend/chomikuj/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/readers"
	"github.com/rclone/rclone/lib/rest"
)

// crc32String formats a CRC32 the way the API wants it: lowercase hex with
// no zero padding, like Python's format(crc, "x").
func crc32String(sum uint32) string {
	return strconv.FormatUint(uint64(sum), 16)
}

// normaliseCRC converts a zero-padded hex CRC32 (as rclone's hash.CRC32
// gives) to the API form: lowercase with the leading zeros stripped.
func normaliseCRC(s string) string {
	s = strings.TrimLeft(strings.ToLower(s), "0")
	if s == "" {
		return "0"
	}
	return s
}

// multipartFilename makes name safe for the multipart filename: the
// characters ?*:<>/"\ and non-printable characters become "_".
func multipartFilename(name string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(`?*:<>/"\`, r) || !unicode.IsPrint(r) {
			return '_'
		}
		return r
	}, name)
}

// uploadChunk POSTs chunk, which starts at offset, to the upload url as the
// file name. It returns the HTTP status and body of a 2xx answer; other
// statuses come back as an *api.Error.
//
// The upload host gets a plain multipart POST like the official client
// sends: no Api-Key or Token. Only statuses where the server can't have
// taken the chunk (429, 502-504) are retried here at the same offset. 408
// and network errors (after which the server may hold part of the chunk)
// are left to the caller to re-query partialUpload for the offset.
func (f *Fs) uploadChunk(ctx context.Context, url, name string, offset int64, chunk []byte) (status int, body []byte, err error) {
	boundary := multipart.NewWriter(nil).Boundary()
	head := []byte("--" + boundary + "\r\n" +
		`Content-Disposition: form-data; name="files[]";filename="` + multipartFilename(name) + "\"\r\n" +
		"\r\n")
	tail := []byte("\r\n--" + boundary + "--\r\n")
	length := int64(len(head) + len(chunk) + len(tail))
	err = f.pacer.Call(func() (bool, error) {
		resp, err := f.srv.Call(ctx, &rest.Opts{
			Method:        "POST",
			RootURL:       url,
			Body:          io.MultiReader(bytes.NewReader(head), bytes.NewReader(chunk), bytes.NewReader(tail)),
			ContentType:   "multipart/form-data;boundary=" + boundary,
			ContentLength: &length,
			ExtraHeaders: map[string]string{
				"File-Range": fmt.Sprintf("%d-%d", offset, offset+int64(len(chunk))),
				"ENCTYPE":    "multipart/form-data",
			},
		})
		if err == nil {
			status = resp.StatusCode
			body, err = io.ReadAll(io.LimitReader(resp.Body, maxChunkAnswer))
			if cerr := resp.Body.Close(); err == nil {
				err = cerr
			}
		}
		return shouldRetryChunk(ctx, resp, err)
	})
	if err != nil {
		return 0, nil, err
	}
	return status, body, nil
}

// maxChunkAnswer caps how much of a chunk POST's answer is read.
const maxChunkAnswer = 64 * 1024

// finalFileID returns the FileId the server named in its answer to the
// final chunk, or 0 if the answer is not a success with a FileId.
func finalFileID(answer []byte) int64 {
	var out api.UploadChunkResponse
	if json.Unmarshal(answer, &out) != nil || !out.IsSuccess {
		return 0
	}
	return max(out.FileID, 0)
}

// chunkRetryCodes are the statuses for which a chunk is re-sent as is.
var chunkRetryCodes = []int{429, 502, 503, 504}

// shouldRetryChunk is shouldRetry for chunk POSTs: see uploadChunk.
func shouldRetryChunk(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if fserrors.ContextError(ctx, &err) || fserrors.IsNoRetryError(err) {
		return false, err
	}
	// A challenge comes before the upload host sees the chunk.
	if retry, err := retryCloudflare(ctx, err); retry {
		return true, err
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return slices.Contains(chunkRetryCodes, apiErr.Status), err
	}
	return false, err
}

// maxUploadResyncs is how many chunks in a row may fail with an answer
// that sends the upload back to partialUpload (see upload) before it is
// abandoned, like the reference client's 3 attempts.
const maxUploadResyncs = 3

// partialUpload starts or resumes the upload of name into dirID.
func (f *Fs) partialUpload(ctx context.Context, name string, size int64, dirID, crc string) (*api.PartialUploadResponse, error) {
	var out api.PartialUploadResponse
	_, err := f.call(ctx, "POST", "/api/v3/files/upload/partialUpload", nil, &api.PartialUploadRequest{
		Name:     name,
		Size:     size,
		FolderID: api.ID(dirID),
		Hash:     crc,
	}, &out)
	if err != nil {
		return nil, fmt.Errorf("couldn't start upload: %w", err)
	}
	if !out.UploadCompleted {
		if out.URL == "" {
			return nil, errors.New("couldn't start upload: no upload URL returned")
		}
		if out.Chunk < 0 || out.Chunk > size {
			return nil, fmt.Errorf("couldn't start upload: server reports %d bytes uploaded of %d", out.Chunk, size)
		}
	}
	return &out, nil
}

// chunkReader hands out the chunk at any offset the server asks for. A
// source that is an io.ReaderAt (such as a spooled file) is read at the
// offset. Otherwise the source is read in order, keeping the latest chunk
// in a buffer so it can be sent again; going back before that chunk is an
// error and skipping ahead discards the bytes in between.
type chunkReader struct {
	in        io.Reader
	at        io.ReaderAt
	size      int64
	chunkSize int64
	buf       []byte // stream: the latest chunk read
	bufStart  int64  // stream: offset of buf
}

func newChunkReader(in io.Reader, size, chunkSize int64) *chunkReader {
	r := &chunkReader{in: in, size: size, chunkSize: chunkSize}
	r.at, _ = in.(io.ReaderAt)
	return r
}

// chunk returns up to chunkSize bytes starting at offset.
func (r *chunkReader) chunk(offset int64) ([]byte, error) {
	n := min(r.chunkSize, r.size-offset)
	if r.at != nil {
		buf := make([]byte, n)
		// A full read may still report io.EOF at the end of the source.
		if m, err := r.at.ReadAt(buf, offset); m < len(buf) {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return nil, fmt.Errorf("couldn't read upload source at %d: %w", offset, err)
		}
		return buf, nil
	}
	end := r.bufStart + int64(len(r.buf))
	switch {
	case offset < r.bufStart:
		return nil, fmt.Errorf("server asked to resume at %d but the source can't be rewound before %d", offset, r.bufStart)
	case offset+n <= end:
		return r.buf[offset-r.bufStart : offset-r.bufStart+n], nil
	}
	// Keep the part of buf still needed, then read the rest.
	var keep []byte
	if offset < end {
		keep = r.buf[offset-r.bufStart:]
	} else if offset > end {
		if _, err := io.CopyN(io.Discard, r.in, offset-end); err != nil {
			return nil, fmt.Errorf("couldn't skip to %d in upload source: %w", offset, err)
		}
	}
	buf := make([]byte, n)
	copy(buf, keep)
	if _, err := io.ReadFull(r.in, buf[len(keep):]); err != nil {
		return nil, fmt.Errorf("couldn't read upload source at %d: %w", offset+int64(len(keep)), err)
	}
	r.buf, r.bufStart = buf, offset
	return buf, nil
}

// upload uploads size bytes from in as leaf into the folder dirID and
// returns the new file and the IDs of older files of the same name in
// dirID (see findUploaded). crc is the CRC32 of the data in API form (see
// crc32String).
//
// partialUpload gives the URL to send chunks to and how much the server
// already has. Each chunk answer means: 206 continue, 200 done, 409
// conflict (the upload fails), 408 the chunk timed out, 410 the upload
// expired, 500 server error. After 408, 410, 500 or a network error the
// server may hold some, all or none of the chunk (or, after 410, a fresh
// session may be needed), so partialUpload is asked again where to carry
// on. Those resyncs share one budget of maxUploadResyncs chunks in a row;
// when it runs out the error is marked with fserrors.RetryError so that
// rclone's low-level retries start the whole Put again.
func (f *Fs) upload(ctx context.Context, in io.Reader, leaf, dirID string, size int64, crc string) (*api.File, []int64, error) {
	name := f.opt.Enc.FromStandardName(leaf)
	state, err := f.partialUpload(ctx, name, size, dirID, crc)
	if err != nil {
		return nil, nil, err
	}
	src := newChunkReader(in, size, int64(f.opt.ChunkSize))
	offset := state.Chunk
	resyncs := 0
	var fileID int64 // from the final chunk answer; 0 if there was none
	for done := state.UploadCompleted; !done; {
		chunk, err := src.chunk(offset)
		if err != nil {
			return nil, nil, err
		}
		status, answer, err := f.uploadChunk(ctx, state.URL, name, offset, chunk)
		if err != nil {
			reason, resync := chunkResync(ctx, err)
			if !resync {
				return nil, nil, fmt.Errorf("upload of %q failed: %s: %w", leaf, reason, err)
			}
			resyncs++
			if resyncs >= maxUploadResyncs {
				return nil, nil, fserrors.RetryError(fmt.Errorf("upload of %q failed %d times in a row (last: %s): %w", leaf, resyncs, reason, err))
			}
			fs.Debugf(f, "Upload of %q at %d failed (%s), asking where to resume: %v", leaf, offset, reason, err)
			if state, err = f.partialUpload(ctx, name, size, dirID, crc); err != nil {
				return nil, nil, err
			}
			offset, done = state.Chunk, state.UploadCompleted
			continue
		}
		resyncs = 0
		switch status {
		case http.StatusOK:
			fileID = finalFileID(answer)
			done = true
		case http.StatusPartialContent:
			if len(chunk) == 0 {
				return nil, nil, fmt.Errorf("upload of %q failed: server wants more than the %d bytes of the file", leaf, size)
			}
			offset += int64(len(chunk))
		default:
			return nil, nil, fmt.Errorf("upload of %q failed: unexpected HTTP status %d", leaf, status)
		}
	}
	return f.findUploaded(ctx, leaf, dirID, size, fileID)
}

// chunkResync describes a failed chunk POST and reports whether the upload
// should ask partialUpload where to carry on (see upload) rather than fail.
func chunkResync(ctx context.Context, err error) (reason string, resync bool) {
	if ctx.Err() != nil {
		return "cancelled", false
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusRequestTimeout:
			return "timed out", true
		case http.StatusGone:
			return "upload expired", true
		case http.StatusInternalServerError:
			return "server error", true
		case http.StatusConflict:
			return "conflict", false
		}
		return fmt.Sprintf("HTTP %d", apiErr.Status), false
	}
	if fserrors.IsNoRetryError(err) {
		return "error", false
	}
	if errors.Is(err, api.ErrCloudflare) {
		// already retried with backoff in uploadChunk
		return "blocked by Cloudflare", false
	}
	return "network error", true
}

// findUploaded finds the file just uploaded as leaf into dirID. With a
// fileID (from the final chunk answer) it is the file with that FileId,
// which fails if the listing doesn't have it. Without one (fileID 0) it is
// the file with the display name leaf and the highest FileId. Either way
// the listing gives the server's real name and type, and the returned file
// has Size set to size, the bytes uploaded, because a listing only has KiB.
// From the same listing it also returns the IDs of the older files of that
// name (lower FileId, any size), which the upload replaces.
func (f *Fs) findUploaded(ctx context.Context, leaf, dirID string, size, fileID int64) (found *api.File, older []int64, err error) {
	var same []int64
	err = f.listAll(ctx, dirID, func(item listItem) bool {
		if item.File == nil {
			return false
		}
		if fileID != 0 && item.File.FileID == fileID {
			found = item.File
		}
		if sameName(f.opt.Enc.ToStandardName(fileDisplayName(item.File)), leaf) {
			same = append(same, item.File.FileID)
			if fileID == 0 && (found == nil || item.File.FileID > found.FileID) {
				found = item.File
			}
		}
		return false
	})
	if err != nil {
		return nil, nil, fmt.Errorf("couldn't find uploaded file %q: %w", leaf, err)
	}
	if found == nil {
		if fileID != 0 {
			return nil, nil, fmt.Errorf("uploaded %q as FileId %d but couldn't find it in its folder", leaf, fileID)
		}
		return nil, nil, fmt.Errorf("uploaded %q but couldn't find it in its folder", leaf)
	}
	file := *found
	file.Size = size
	// The content under a FileId is final, so its size can be cached now,
	// if it fits the listing.
	f.sizeCache.put(ctx, file.FileID, size, found.Size)
	for _, id := range same {
		if id < file.FileID {
			older = append(older, id)
		}
	}
	return &file, older, nil
}

// spoolDir is the directory for spooled uploads: "" is the default
// temporary directory. Tests change it.
var spoolDir = ""

// spool copies in to a temporary file, working out its size and CRC32 (in
// API form) on the way. The file is returned rewound; the caller must
// close and remove it.
func spool(ctx context.Context, in io.Reader) (file *os.File, size int64, crc string, err error) {
	tmp, err := os.CreateTemp(spoolDir, "rclone-chomikuj-upload-*")
	if err != nil {
		return nil, 0, "", fmt.Errorf("couldn't make temporary file for upload: %w", err)
	}
	// Clean up through tmp: the named result file is nil on error returns.
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	hasher := crc32.NewIEEE()
	size, err = io.Copy(io.MultiWriter(tmp, hasher), readers.NewContextReader(ctx, in))
	if err != nil {
		return nil, 0, "", fmt.Errorf("couldn't spool upload to temporary file: %w", err)
	}
	if _, err = tmp.Seek(0, io.SeekStart); err != nil {
		return nil, 0, "", fmt.Errorf("couldn't rewind temporary file: %w", err)
	}
	return tmp, size, crc32String(hasher.Sum32()), nil
}

// uploadSrc uploads in, described by src, as leaf into dirID, returning what
// upload returns. The upload needs the size and CRC32 up front: if src
// doesn't know both, in is spooled to a temporary file first.
func (f *Fs) uploadSrc(ctx context.Context, in io.Reader, src fs.ObjectInfo, leaf, dirID string) (*api.File, []int64, error) {
	size := src.Size()
	crc := ""
	if size >= 0 {
		if sum, err := src.Hash(ctx, hash.CRC32); err == nil && sum != "" {
			crc = normaliseCRC(sum)
		}
	}
	if crc == "" {
		fs.Debugf(src, "Spooling to a temporary file to find size and CRC32")
		file, spooledSize, spooledCRC, err := spool(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		defer func() {
			_ = file.Close()
			if err := os.Remove(file.Name()); err != nil {
				fs.Errorf(src, "Failed to remove temporary file: %v", err)
			}
		}()
		in, size, crc = file, spooledSize, spooledCRC
	}
	return f.upload(ctx, in, leaf, dirID, size, crc)
}
