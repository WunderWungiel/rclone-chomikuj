package chomikuj

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/rest"
	"github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj/api"
)

// errFileUnavailable is wrapped by the error of downloadURL when the file
// is unavailable.
var errFileUnavailable = errors.New("file unavailable")

// downloadURL asks files/download for a URL to fetch the file id from.
// Codes 604 and 605 without a URL mean the file is unavailable: the error
// then wraps errFileUnavailable.
func (f *Fs) downloadURL(ctx context.Context, id int64) (string, error) {
	var dl api.DownloadResponse
	_, err := f.call(ctx, "GET", "/api/v3/files/download", [][2]string{{"fileId", strconv.FormatInt(id, 10)}}, nil, &dl)
	if err != nil {
		return "", fmt.Errorf("couldn't get download URL: %w", err)
	}
	switch {
	case dl.Code == 604 || (dl.Code == 605 && dl.FileURL == ""):
		return "", fserrors.NoRetryError(fmt.Errorf("%w (code %d: %s)", errFileUnavailable, dl.Code, dl.Message))
	case dl.Code != 0 && dl.Code != 605:
		return "", fserrors.NoRetryError(fmt.Errorf("download API error %d: %s", dl.Code, dl.Message))
	case dl.FileURL == "":
		return "", fserrors.NoRetryError(errors.New("download API returned no file URL"))
	}
	return dl.FileURL, nil
}

// exactSize fetches the size in bytes of the file id. Listings only give
// it in KiB, so it is read from a 1-byte ranged download (see sizeFromURL).
func (f *Fs) exactSize(ctx context.Context, id int64) (int64, error) {
	url, err := f.downloadURL(ctx, id)
	if err != nil {
		return 0, err
	}
	size, err := f.sizeFromURL(ctx, url)
	if err != nil {
		return 0, fmt.Errorf("couldn't get size of file %d: %w", id, err)
	}
	return size, nil
}

// fetchSize sets the size of o to the exact size of its file. If the file
// is unavailable this is logged and the size is left as it is.
func (o *Object) fetchSize(ctx context.Context) error {
	size, err := o.fs.exactSize(ctx, o.id)
	if errors.Is(err, errFileUnavailable) {
		fs.Logf(o, "couldn't get exact size: %v", err)
		return nil
	}
	if err != nil {
		return err
	}
	o.size = size
	return nil
}

// sizeFromURL GETs the first byte of the file at url and reads the total
// size from the Content-Range of the answer ("bytes 0-0/<total>"). An
// empty file has no first byte: a 416 with "Content-Range: bytes */0", or
// a 200 with "Content-Length: 0", means size 0. Any other answer is an
// error. HEAD can't be used: the file host answers it 404.
func (f *Fs) sizeFromURL(ctx context.Context, url string) (int64, error) {
	var resp *http.Response
	err := f.pacer.Call(func() (bool, error) {
		var err error
		resp, err = f.srv.Call(ctx, &rest.Opts{
			Method:       "GET",
			RootURL:      url,
			ExtraHeaders: map[string]string{"Range": "bytes=0-0"},
		})
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		// rest closed the body; the headers are still there
		if resp == nil || resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
			return 0, err
		}
		if resp.Header.Get("Content-Range") == "bytes */0" {
			return 0, nil
		}
		return 0, unexpectedRangeAnswer(resp)
	}
	// Read the (at most 1 byte) body so the connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if err := resp.Body.Close(); err != nil {
		fs.Debugf(f, "Failed to close size probe body: %v", err)
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		cr := resp.Header.Get("Content-Range")
		total, ok := strings.CutPrefix(cr, "bytes 0-0/")
		size, err := strconv.ParseInt(total, 10, 64)
		if !ok || err != nil || size < 1 {
			return 0, fmt.Errorf("bad Content-Range %q", cr)
		}
		return size, nil
	case http.StatusOK:
		if resp.ContentLength == 0 {
			return 0, nil
		}
	}
	return 0, unexpectedRangeAnswer(resp)
}

// unexpectedRangeAnswer describes an answer to the ranged GET of
// sizeFromURL that gives no size.
func unexpectedRangeAnswer(resp *http.Response) error {
	return fmt.Errorf("unexpected answer to a ranged GET: HTTP %d, Content-Length %d, Content-Range %q",
		resp.StatusCode, resp.ContentLength, resp.Header.Get("Content-Range"))
}
