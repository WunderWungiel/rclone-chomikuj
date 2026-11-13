package chomikuj

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/rest"
	"github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj/api"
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
// file name. It returns the HTTP status for a 2xx answer; other statuses
// come back as an *api.Error.
//
// The upload host gets a plain multipart POST like the official client
// sends: no Api-Key or Token. Only statuses where the server can't have
// taken the chunk (429, 502-504) are retried here at the same offset. 408
// and network errors (after which the server may hold part of the chunk)
// are left to the caller to re-query partialUpload for the offset.
func (f *Fs) uploadChunk(ctx context.Context, url, name string, offset int64, chunk []byte) (status int, err error) {
	boundary := multipart.NewWriter(nil).Boundary()
	head := []byte("--" + boundary + "\r\n" +
		`Content-Disposition: form-data; name="files[]";filename="` + multipartFilename(name) + "\"\r\n" +
		"\r\n")
	tail := []byte("\r\n--" + boundary + "--\r\n")
	length := int64(len(head) + len(chunk) + len(tail))
	var resp *http.Response
	err = f.pacer.Call(func() (bool, error) {
		var err error
		resp, err = f.srv.Call(ctx, &rest.Opts{
			Method:        "POST",
			RootURL:       url,
			Body:          io.MultiReader(bytes.NewReader(head), bytes.NewReader(chunk), bytes.NewReader(tail)),
			ContentType:   "multipart/form-data;boundary=" + boundary,
			ContentLength: &length,
			ExtraHeaders: map[string]string{
				"File-Range": fmt.Sprintf("%d-%d", offset, offset+int64(len(chunk))),
				"ENCTYPE":    "multipart/form-data",
			},
			NoResponse: true,
		})
		return shouldRetryChunk(ctx, resp, err)
	})
	if err != nil {
		return 0, err
	}
	return resp.StatusCode, nil
}

// chunkRetryCodes are the statuses for which a chunk is re-sent as is.
var chunkRetryCodes = []int{429, 502, 503, 504}

// shouldRetryChunk is shouldRetry for chunk POSTs: see uploadChunk.
func shouldRetryChunk(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if fserrors.ContextError(ctx, &err) || fserrors.IsNoRetryError(err) {
		return false, err
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return slices.Contains(chunkRetryCodes, apiErr.Status), err
	}
	return false, err
}
