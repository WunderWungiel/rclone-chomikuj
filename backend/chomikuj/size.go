package chomikuj

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/WunderWungiel/rclone-chomikuj/backend/chomikuj/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/rest"
	"golang.org/x/sync/errgroup"
)

// errFileUnavailable is wrapped by the error of downloadURL when the file
// is unavailable.
var errFileUnavailable = errors.New("file unavailable")

// errSizeUnknown is wrapped by the error of sizeFromURL when the file
// host's answer gives no size.
var errSizeUnknown = errors.New("size unknown")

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
// A size in the size cache is returned without a request, and a fetched
// size is put there.
// kib is the size in KiB of the file's listing entry, or -1 if unknown.
func (f *Fs) exactSize(ctx context.Context, id, kib int64) (int64, error) {
	if size, ok := f.sizeCache.get(ctx, id, kib); ok {
		return size, nil
	}
	url, err := f.downloadURL(ctx, id)
	if err != nil {
		return 0, err
	}
	size, err := f.sizeFromURL(ctx, url)
	if err != nil {
		return 0, fmt.Errorf("couldn't get size of file %d: %w", id, err)
	}
	f.sizeCache.put(ctx, id, size, kib)
	return size, nil
}

// fetchSize sets the size of o to the exact size of its file. If the file
// is unavailable, or the answer gives no size, this is logged and the size
// is left as it is.
func (o *Object) fetchSize(ctx context.Context) error {
	size, err := o.fs.exactSize(ctx, o.id, o.kib)
	if errors.Is(err, errFileUnavailable) || errors.Is(err, errSizeUnknown) {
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
// a 200 with "Content-Length: 0", means size 0. Any other 2xx or 416
// answer gives no size: its error wraps errSizeUnknown. Other HTTP errors
// and network errors are returned as they are. HEAD can't be used: the
// file host answers it 404.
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
		if size, ok := rangeTotal(resp.Header.Get("Content-Range")); ok {
			return size, nil
		}
	case http.StatusOK:
		if resp.ContentLength == 0 {
			return 0, nil
		}
	}
	return 0, unexpectedRangeAnswer(resp)
}

// rangeTotal returns the total size N of a Content-Range "bytes A-B/N".
func rangeTotal(cr string) (int64, bool) {
	rng, ok := strings.CutPrefix(cr, "bytes ")
	if !ok {
		return 0, false
	}
	i := strings.LastIndexByte(rng, '/')
	if i < 0 {
		return 0, false
	}
	// N may be 0: the real server answers bytes=0-0 of an empty file
	// with 206 "bytes 0--1/0".
	size, err := strconv.ParseInt(rng[i+1:], 10, 64)
	if err != nil || size < 0 {
		return 0, false
	}
	return size, true
}

// unexpectedRangeAnswer describes an answer to the ranged GET of
// sizeFromURL that gives no size. The error wraps errSizeUnknown.
func unexpectedRangeAnswer(resp *http.Response) error {
	return fmt.Errorf("%w: unexpected answer to a ranged GET: HTTP %d, Content-Length %d, Content-Range %q",
		errSizeUnknown, resp.StatusCode, resp.ContentLength, resp.Header.Get("Content-Range"))
}

// fetchSizes sets the size of each of objs with fetchSize, at most
// --checkers at a time. It returns the first error; then, or when ctx is
// cancelled, no further fetch is started.
func (f *Fs) fetchSizes(ctx context.Context, objs []*Object) error {
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(max(fs.GetConfig(ctx).Checkers, 1))
	for _, o := range objs {
		if gCtx.Err() != nil {
			break
		}
		g.Go(func() error { return o.fetchSize(gCtx) })
	}
	if err := g.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}
