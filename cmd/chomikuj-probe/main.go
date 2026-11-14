// Command chomikuj-probe is a one-off tool that exercises the Chomikuj mobile
// API against a real (throwaway!) account and records every raw response in
// testdata-raw/ so the API types and fixtures can be written from real data.
//
// Usage:
//
//	CHOMIKUJ_LOGIN=user CHOMIKUJ_PASSWORD=pass go run ./cmd/chomikuj-probe
//
// With CHOMIKUJ_PROBE_NAMES=1 it only runs the name experiment: it creates
// folders with non-ASCII names under four signing variants and reports
// which ones the server accepts.
//
// Everything happens inside a fresh rclone-probe-<timestamp> folder, which is
// deleted at the end, also when a step fails. The raw output contains your
// ApiKey, AccountId and file URLs: sanitize before copying anything into
// backend/chomikuj/testdata/.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj"
	"github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj/api"
)

const (
	apiPrefix = "/api/v3"
	outDir    = "testdata-raw"
)

type probe struct {
	ctx         context.Context
	c           *chomikuj.ProbeClient
	login, pass string
	n           int
	summary     []string
	badKey      bool // the Api-Key was replaced to probe Unknown 2
}

type record struct {
	Step    string            `json:"step"`
	Request any               `json:"request,omitempty"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    json.RawMessage   `json:"body,omitempty"`
	BodyRaw string            `json:"bodyText,omitempty"` // when the body is not JSON
	Extra   string            `json:"extra,omitempty"`
}

func main() {
	login, pass := os.Getenv("CHOMIKUJ_LOGIN"), os.Getenv("CHOMIKUJ_PASSWORD")
	if login == "" {
		fmt.Fprintln(os.Stderr, "usage: CHOMIKUJ_LOGIN=user CHOMIKUJ_PASSWORD=pass go run ./cmd/chomikuj-probe\n(use a throwaway test account)")
		os.Exit(2)
	}
	if err := realMain(login, pass); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// realMain runs the probe and prints the summary. It returns, rather than
// exits, on errors so that the probe folder is always cleaned up.
func realMain(login, pass string) error {
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return err
	}
	// Remove the previous run's records (only *.json directly in outDir) so
	// runs don't mix.
	old, err := filepath.Glob(filepath.Join(outDir, "*.json"))
	if err != nil {
		return err
	}
	for _, name := range old {
		if err := os.Remove(name); err != nil {
			return fmt.Errorf("couldn't remove old record: %w", err)
		}
	}
	ctx := context.Background()
	c, err := chomikuj.NewProbeClient(ctx, login, pass)
	if err != nil {
		return err
	}
	p := &probe{ctx: ctx, c: c, login: login, pass: pass}
	err = p.run()
	fmt.Println("\n=== Summary (raw responses are in " + outDir + "/) ===")
	for _, s := range p.summary {
		fmt.Println("-", s)
	}
	return err
}

func (p *probe) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	fmt.Println("  *", s)
	p.summary = append(p.summary, s)
}

// save writes one record to testdata-raw/NN-step.json
func (p *probe) save(step string, req any, status int, h http.Header, body []byte, extra string) error {
	p.n++
	r := record{Step: step, Request: req, Status: status, Extra: extra, Headers: map[string]string{}}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Cf-Mitigated", "Retry-After", "Location", "Last-Modified", "Etag", "Content-Disposition", "Content-Md5"} {
		if v := h.Get(k); v != "" {
			r.Headers[k] = v
		}
	}
	if json.Valid(body) {
		r.Body = body
	} else {
		r.BodyRaw = string(body)
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("%s: %w", step, err)
	}
	name := filepath.Join(outDir, fmt.Sprintf("%02d-%s.json", p.n, step))
	if err := os.WriteFile(name, b, 0o600); err != nil {
		return err
	}
	fmt.Printf("%02d %-28s HTTP %d (%d bytes)\n", p.n, step, status, len(body))
	return nil
}

// call makes a signed API call and records it
func (p *probe) call(step, method, path string, query [][2]string, in any) (int, []byte, error) {
	status, h, body, err := p.c.Raw(p.ctx, method, apiPrefix+path, query, in)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w", step, err)
	}
	if err := p.save(step, map[string]any{"method": method, "path": apiPrefix + path, "query": query, "body": in}, status, h, body, ""); err != nil {
		return 0, nil, err
	}
	return status, body, nil
}

func (p *probe) list(step string, folder api.ID) (api.FolderListing, map[string]any, error) {
	var all api.FolderListing
	var firstRaw map[string]any
	for page := 1; page < 50; page++ {
		_, body, err := p.call(fmt.Sprintf("%s-p%d", step, page), "GET", "/folders",
			[][2]string{{"Parent", string(folder)}, {"page", strconv.Itoa(page)}}, nil)
		if err != nil {
			return all, firstRaw, err
		}
		var l api.FolderListing
		if err := json.Unmarshal(body, &l); err != nil {
			p.note("%s page %d: could not decode as FolderListing: %v", step, page, err)
			break
		}
		if page == 1 {
			_ = json.Unmarshal(body, &firstRaw)
		}
		all.Folders = append(all.Folders, l.Folders...)
		all.Files = append(all.Files, l.Files...)
		all.ParentID = l.ParentID
		if !l.IsNextPageAvailable || (len(l.Files) == 0 && len(l.Folders) == 0) {
			break
		}
	}
	return all, firstRaw, nil
}

func findFile(l api.FolderListing, base string) *api.File {
	for i, f := range l.Files {
		if strings.HasPrefix(f.FileName, base) {
			return &l.Files[i]
		}
	}
	return nil
}

// describeFiles lists the files whose FileName starts with base.
func describeFiles(l api.FolderListing, base string) []string {
	var out []string
	for _, f := range l.Files {
		if strings.HasPrefix(f.FileName, base) {
			out = append(out, fmt.Sprintf("FileName %q FileType %q (id %d, size %d)", f.FileName, f.FileType, f.FileID, f.Size))
		}
	}
	return out
}

func (p *probe) mkdir(step string, parent api.ID, name string) (api.ID, error) {
	_, body, err := p.call(step, "POST", "/folders/create", nil, map[string]any{"FolderName": name, "ParentId": string(parent)})
	if err != nil {
		return "", err
	}
	var r api.CreateFolderResponse
	_ = json.Unmarshal(body, &r)
	if r.FolderID != "" {
		return r.FolderID, nil
	}
	p.note("folders/create returned no FolderId; re-listing parent to find %q", name)
	l, _, err := p.list(step+"-relist", parent)
	if err != nil {
		return "", err
	}
	for _, f := range l.Folders {
		if f.Name == name {
			return f.ID, nil
		}
	}
	return "", fmt.Errorf("could not create/find folder %q", name)
}

// upload does partialUpload and the chunk loop, recording everything. The
// chunks are sent by the backend's own code (ProbeClient.UploadChunk).
// uploadResult is what upload learned: the partialUpload answer and the
// FileId from the final chunk's answer (0 if none).
type uploadResult struct {
	api.PartialUploadResponse
	FileID int64
}

func (p *probe) upload(step string, folder api.ID, name string, data []byte) (uploadResult, error) {
	req := api.PartialUploadRequest{Name: name, Size: int64(len(data)), FolderID: folder,
		Hash: strconv.FormatUint(uint64(crc32.ChecksumIEEE(data)), 16)}
	_, body, err := p.call(step+"-partial", "POST", "/files/upload/partialUpload", nil, req)
	if err != nil {
		return uploadResult{}, err
	}
	var resp uploadResult
	if err := json.Unmarshal(body, &resp.PartialUploadResponse); err != nil || (resp.URL == "" && !resp.UploadCompleted) {
		p.note("%s: partialUpload gave no Url and not completed (see raw)", step)
		return resp, nil
	}
	if resp.UploadCompleted {
		p.note("%s: partialUpload said UploadCompleted immediately (dedup/zero-byte?) Chunk=%d", step, resp.Chunk)
		return resp, nil
	}
	if resp.Chunk < 0 || resp.Chunk > int64(len(data)) {
		p.note("%s: partialUpload reported Chunk=%d outside 0..%d; not uploading", step, resp.Chunk, len(data))
		return resp, nil
	}
	start := resp.Chunk
	for i := 0; ; i++ {
		end := min(start+chomikuj.ChunkSize, int64(len(data)))
		status, rb, err := p.c.UploadChunk(p.ctx, resp.URL, name, start, data[start:end])
		if err != nil {
			return resp, fmt.Errorf("%s chunk: %w", step, err)
		}
		chunkStep := fmt.Sprintf("%s-chunk%d", step, i)
		if err := p.save(chunkStep, map[string]any{"url": "<upload url>", "File-Range": fmt.Sprintf("%d-%d", start, end)}, status, http.Header{}, rb, ""); err != nil {
			return resp, err
		}
		if status != 206 && status != 200 {
			p.note("%s: chunk %d returned HTTP %d", step, i, status)
			break
		}
		if status == 200 {
			p.note("%s: final chunk HTTP 200 body (%d bytes): %s", step, len(rb), strconv.Quote(string(rb)))
			var fin struct {
				FileID int64 `json:"FileId"`
			}
			_ = json.Unmarshal(rb, &fin)
			resp.FileID = fin.FileID
			break
		}
		if end >= int64(len(data)) {
			p.note("%s: last chunk got HTTP 206, not 200", step)
			break
		}
		start = end
	}
	return resp, nil
}

// run runs the probe steps inside a fresh folder, which it always tries to
// delete afterwards.
func (p *probe) run() (err error) {
	// 1. login (raw capture) and root listing
	status, h, body, err := p.c.Raw(p.ctx, "POST", apiPrefix+"/account/login", nil, map[string]string{"AccountName": p.login, "Password": p.pass})
	if err != nil {
		return err
	}
	if err := p.save("login", "(credentials omitted)", status, h, body, ""); err != nil {
		return err
	}
	var lr map[string]any
	_ = json.Unmarshal(body, &lr)
	p.note("login response keys: %v; AccountId JSON type: %T", keys(lr), lr["AccountId"])
	if _, _, err := p.list("list-root", "0"); err != nil {
		return err
	}

	// 2. work inside a fresh folder; always try to clean it up
	probeName := fmt.Sprintf("rclone-probe-%d", time.Now().Unix())
	root, err := p.mkdir("create-probe-folder", "0", probeName)
	if err != nil {
		return fmt.Errorf("%w (check the account root for a folder %q)", err, probeName)
	}
	defer func() {
		if cerr := p.cleanup(root); cerr != nil {
			cerr = fmt.Errorf("cleanup failed, delete the folder %q (id %s) by hand: %w", probeName, root, cerr)
			err = errors.Join(err, cerr)
		} else if err != nil {
			err = fmt.Errorf("%w (the probe folder %q was deleted)", err, probeName)
		}
	}()
	if os.Getenv("CHOMIKUJ_PROBE_NAMES") != "" {
		return p.nameSteps(root)
	}
	return p.steps(root)
}

// probeNames are folder names with characters the backend sends as
// \uXXXX escapes: Polish letters, and the replacement characters
// rclone's encoder uses for a trailing space, '?', a trailing period and
// control characters, plus one outside the BMP.
var probeNames = []string{
	"ascii only",
	"zażółć gęślą jaźń",
	"trailing space␠",
	"hello？ sausage",
	"dot．",
	"ctl␀␁",
	"emoji😀",
}

// nameSteps finds which body encoding and signed bytes the server accepts
// for names with non-ASCII characters (folders/create answered 403
// "Request token is invalid" for them in the integration suite), then
// lists the folder to show how each accepted name was stored.
func (p *probe) nameSteps(root api.ID) error {
	variants := []string{"send-escaped-sign-escaped", "send-utf8-sign-utf8", "send-escaped-sign-utf8", "send-utf8-sign-escaped"}
	for i, name := range probeNames {
		var ok []string
		for v, vname := range variants {
			folder := fmt.Sprintf("n%d v%d %s", i, v, name)
			in := map[string]any{"FolderName": folder, "ParentId": string(root)}
			st, h, body, err := p.c.RawVariant(p.ctx, "POST", apiPrefix+"/folders/create", in, v)
			if err != nil {
				return fmt.Errorf("names %q %s: %w", name, vname, err)
			}
			step := fmt.Sprintf("names-%d-%s", i, vname)
			if err := p.save(step, map[string]any{"variant": vname, "body": in}, st, h, body, ""); err != nil {
				return err
			}
			if st == http.StatusOK {
				ok = append(ok, vname)
			}
		}
		p.note("name %q: accepted by %v", name, ok)
	}
	l, _, err := p.list("names-list", root)
	if err != nil {
		return err
	}
	var stored []string
	for _, f := range l.Folders {
		stored = append(stored, strconv.QuoteToASCII(f.Name))
	}
	p.note("names stored as: %v", stored)
	return nil
}

// cleanup deletes the probe folder, logging in again first if the
// Api-Key was replaced.
func (p *probe) cleanup(root api.ID) error {
	if p.badKey {
		_, _, lb, err := p.c.Raw(p.ctx, "POST", apiPrefix+"/account/login", nil, map[string]string{"AccountName": p.login, "Password": p.pass})
		if err != nil {
			return fmt.Errorf("logging in again: %w", err)
		}
		var l2 api.LoginResponse
		if err := json.Unmarshal(lb, &l2); err != nil || l2.APIKey == "" {
			return fmt.Errorf("logging in again: no ApiKey in %q", lb)
		}
		p.c.SetAPIKey(l2.APIKey)
		p.badKey = false
	}
	id, err := idInt(root)
	if err != nil {
		return err
	}
	if _, _, err := p.call("cleanup-delete-probe-folder", "POST", "/files/delete", nil, map[string]any{"Files": []int64{}, "Folders": []int64{id}}); err != nil {
		return err
	}
	_, _, err = p.list("cleanup-list-root", "0")
	return err
}

// steps runs the probe steps in the probe folder root.
func (p *probe) steps(root api.ID) error {
	sub, err := p.mkdir("create-subfolder", root, "sub")
	if err != nil {
		return err
	}

	// 3. uploads (Unknowns 4, 5)
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	oneMiB := make([]byte, 1<<20)
	rng.Read(oneMiB)
	r0, err := p.upload("upload-empty", root, "empty.bin", nil)
	if err != nil {
		return err
	}
	r1, err := p.upload("upload-1mib", root, "one.bin", oneMiB)
	if err != nil {
		return err
	}
	twoMiB := make([]byte, 2<<20)
	rng.Read(twoMiB)
	r3, err := p.upload("upload-2mib", root, "two.bin", twoMiB)
	if err != nil {
		return err
	}
	r2, err := p.upload("upload-1mib-dup", root, "one.bin", oneMiB)
	if err != nil {
		return err
	}
	if r2.UploadCompleted {
		p.note("Unknown 4: second upload of same name+CRC32 returned UploadCompleted immediately (dedup)")
	}
	other := make([]byte, 1000)
	rng.Read(other)
	if _, err := p.upload("upload-same-name-new-content", root, "one.bin", other); err != nil {
		return err
	}
	if _, err := p.upload("upload-trailing-dot", root, "dot.", []byte("trailing dot")); err != nil {
		return err
	}
	huge := api.PartialUploadRequest{Name: "huge.bin", Size: 1 << 42, FolderID: root, Hash: "0"}
	st, _, err := p.call("partial-huge-size", "POST", "/files/upload/partialUpload", nil, huge)
	if err != nil {
		return err
	}
	p.note("Unknown 7: partialUpload with Size=4TiB -> HTTP %d (read the message in the raw file for any size limit)", st)

	l, rawListing, err := p.list("list-probe-folder", root)
	if err != nil {
		return err
	}
	p.note("Unknown 1: listing top-level keys: %v", keys(rawListing))
	if files, ok := rawListing["Files"].([]any); ok && len(files) > 0 {
		if f0, ok := files[0].(map[string]any); ok {
			p.note("Unknown 1: Files[0] keys: %v (look for size/date/hash fields)", keys(f0))
			_, hasSize := f0["Size"]
			p.note("Unknown 1: has exact key \"Size\": %v", hasSize)
			if !hasSize {
				p.note("DECISION GATE: no \"Size\" key in listing; check the raw file for the real name or redesign List")
			}
		}
	} else {
		p.note("Unknown 1: no files in listing (uploads failed?)")
	}
	var names []string
	for _, f := range l.Files {
		names = append(names, fmt.Sprintf("%s.%s(id %d, size %d)", f.FileName, f.FileType, f.FileID, f.Size))
	}
	p.note("Unknown 4: all files in folder: %d: %v", len(l.Files), names)
	p.note("Unknown 4: after 2x upload of one.bin (same data) then 1x with new data, files named one*: %v (duplicate, rename or dedup?)", describeFiles(l, "one"))
	p.note("Trailing dot: upload of %q lists back as: %v", "dot.", describeFiles(l, "dot"))
	if findFile(l, "empty") != nil {
		p.note("Unknown 5: zero-byte upload produced a listed file")
	} else {
		p.note("Unknown 5: zero-byte upload produced NO listed file")
	}
	// Find the 1 MiB file by the FileId its final chunk answered: the
	// listing's Size is not in bytes (1 MiB lists as 1024).
	var one *api.File
	for i, f := range l.Files {
		if r1.FileID != 0 && f.FileID == r1.FileID {
			one = &l.Files[i]
			break
		}
	}
	if one == nil {
		p.note("cannot continue file steps: the 1 MiB one.bin (FileId %d) is not listed", r1.FileID)
		return nil
	}
	var two *api.File
	for i, f := range l.Files {
		if r3.FileID != 0 && f.FileID == r3.FileID {
			two = &l.Files[i]
			break
		}
	}
	p.note("Size unit: %d-byte file lists with Size %d (1024 means KiB)", len(oneMiB), one.Size)

	// 4. download (Unknowns 6) with before/after transfer info
	_, tbBody, err := p.call("transfer-before-download", "GET", "/account/transfer", nil, nil)
	if err != nil {
		return err
	}
	_, dbody, err := p.call("download-url", "GET", "/files/download", [][2]string{{"fileId", strconv.FormatInt(one.FileID, 10)}}, nil)
	if err != nil {
		return err
	}
	var dl api.DownloadResponse
	_ = json.Unmarshal(dbody, &dl)
	if dl.FileURL != "" {
		// Does a HEAD of the download URL give the exact byte size?
		hst, hh, _, err := p.c.RawURL(p.ctx, "HEAD", dl.FileURL, nil, "", nil)
		if err != nil {
			return fmt.Errorf("download-head: %w", err)
		}
		if err := p.save("download-head", map[string]any{"method": "HEAD"}, hst, hh, nil, ""); err != nil {
			return err
		}
		p.note("HEAD of download URL -> HTTP %d, Content-Length %q (want %d)", hst, hh.Get("Content-Length"), len(oneMiB))
		st, h, rb, err := p.c.RawURL(p.ctx, "GET", dl.FileURL, map[string]string{"Range": "bytes=10-19"}, "", nil)
		if err != nil {
			return fmt.Errorf("download-range: %w", err)
		}
		match := len(rb) == 10 && bytes.Equal(rb, oneMiB[10:20])
		if err := p.save("download-range", map[string]any{"Range": "bytes=10-19"}, st, h, []byte(strconv.Quote("base64:"+base64.StdEncoding.EncodeToString(rb))), fmt.Sprintf("bytes match: %v", match)); err != nil {
			return err
		}
		p.note("Range GET bytes=10-19 -> HTTP %d, %d bytes, content correct: %v", st, len(rb), match)
	} else {
		p.note("download URL missing (Code %d %q)", dl.Code, dl.Message)
	}
	// Download the whole 2 MiB file (the quota is 50 MB, so only once).
	if two == nil {
		p.note("full download skipped: the 2 MiB two.bin (FileId %d) is not listed", r3.FileID)
	} else {
		_, d2body, err := p.call("download-url-2mib", "GET", "/files/download", [][2]string{{"fileId", strconv.FormatInt(two.FileID, 10)}}, nil)
		if err != nil {
			return err
		}
		var dl2 api.DownloadResponse
		_ = json.Unmarshal(d2body, &dl2)
		if dl2.FileURL == "" {
			p.note("full download skipped: download URL missing (Code %d %q)", dl2.Code, dl2.Message)
		} else {
			st, h, fb, err := p.c.RawURL(p.ctx, "GET", dl2.FileURL, nil, "", nil)
			if err != nil {
				return fmt.Errorf("download-full: %w", err)
			}
			match := bytes.Equal(fb, twoMiB)
			// The body itself is not saved: only status, headers, length and match.
			if err := p.save("download-full", map[string]any{"method": "GET", "note": "body not saved"}, st, h, nil, fmt.Sprintf("body length: %d, bytes match: %v", len(fb), match)); err != nil {
				return err
			}
			p.note("Full GET of the 2 MiB file -> HTTP %d, %d bytes (want %d), content correct: %v", st, len(fb), len(twoMiB), match)
		}
	}
	_, taBody, err := p.call("transfer-after-download", "GET", "/account/transfer", nil, nil)
	if err != nil {
		return err
	}
	var infoB, infoA api.TransferInfo
	errB, errA := json.Unmarshal(tbBody, &infoB), json.Unmarshal(taBody, &infoA)
	if errB != nil || errA != nil {
		p.note("Download quota: could not decode account/transfer (before: %v, after: %v)", errB, errA)
	} else {
		p.note("Download quota: Transfer before %d KiB, after %d KiB, drop %d KiB (a drop of ~2048 means downloads of your own files are charged)", infoB.Transfer, infoA.Transfer, infoB.Transfer-infoA.Transfer)
	}
	// The 1-byte ranged GET the backend reads exact sizes from, on the
	// empty and the 1 MiB file (at most 1 byte of download).
	for _, c := range []struct {
		step string
		id   int64
	}{{"size-range-empty", r0.FileID}, {"size-range-1mib", one.FileID}} {
		if err := p.sizeRange(c.step, l, c.id); err != nil {
			return err
		}
	}

	// 5. renames, move
	fid := one.FileID
	if _, _, err := p.call("rename-file-same-ext", "POST", "/files/changeName", nil, map[string]any{"FileId": fid, "FileName": "renamed.bin"}); err != nil {
		return err
	}
	st, _, err = p.call("rename-file-new-ext", "POST", "/files/changeName", nil, map[string]any{"FileId": fid, "FileName": "renamed.dat"})
	if err != nil {
		return err
	}
	p.note("rename with changed extension -> HTTP %d", st)
	if _, _, err := p.call("move-file", "POST", "/files/move", nil, map[string]any{"SourceFolderId": string(root), "TargetFolderId": string(sub), "Files": []int64{fid}, "Folders": []int64{}}); err != nil {
		return err
	}
	ls, _, err := p.list("list-sub-after-move", sub)
	if err != nil {
		return err
	}
	p.note("after move: sub folder has %d file(s)", len(ls.Files))
	if _, _, err := p.call("rename-folder", "POST", "/folders/changeName", nil, map[string]any{"FolderId": string(sub), "FolderName": "sub2"}); err != nil {
		return err
	}

	// 6. delete (Unknown 3)
	if _, _, err := p.call("delete-file", "POST", "/files/delete", nil, map[string]any{"Files": []int64{fid}, "Folders": []int64{}}); err != nil {
		return err
	}
	lr2, _, err := p.list("list-root-after-delete", "0")
	if err != nil {
		return err
	}
	trash := false
	for _, f := range lr2.Folders {
		n := strings.ToLower(f.Name)
		if strings.Contains(n, "trash") || strings.Contains(n, "kosz") || strings.Contains(n, "recycle") || strings.Contains(n, "bin") {
			trash = true
			p.note("Unknown 3: root folder that may be a trash: %q", f.Name)
		}
	}
	if !trash {
		p.note("Unknown 3: no trash-like folder in root after delete (delete looks permanent); check raw files to be sure")
	}

	// 7. account
	if _, _, err := p.call("account-info", "GET", "/account/info", nil, nil); err != nil {
		return err
	}
	_, tb, err := p.call("account-transfer", "GET", "/account/transfer", nil, nil)
	if err != nil {
		return err
	}
	var tm map[string]any
	_ = json.Unmarshal(tb, &tm)
	p.note("account/transfer keys (About fields): %v", keys(tm))

	// 8. Unknown 2: how a bad Api-Key is rejected. cleanup logs in again.
	p.c.SetAPIKey("invalid-key")
	p.badKey = true
	st, _, err = p.call("bad-api-key", "GET", "/account/info", nil, nil)
	if err != nil {
		return err
	}
	p.note("Unknown 2: request with an invalid Api-Key -> HTTP %d (a real expiry can't be probed quickly; re-run later with a stored key if needed)", st)
	return nil
}

// sizeRange GETs "Range: bytes=0-0" of the listed file id, with a fresh
// download URL, and records the status and headers (not the body).
func (p *probe) sizeRange(step string, l api.FolderListing, id int64) error {
	var file *api.File
	for i, f := range l.Files {
		if id != 0 && f.FileID == id {
			file = &l.Files[i]
			break
		}
	}
	if file == nil {
		p.note("%s skipped: FileId %d is not listed", step, id)
		return nil
	}
	_, body, err := p.call(step+"-url", "GET", "/files/download", [][2]string{{"fileId", strconv.FormatInt(file.FileID, 10)}}, nil)
	if err != nil {
		return err
	}
	var dl api.DownloadResponse
	_ = json.Unmarshal(body, &dl)
	if dl.FileURL == "" {
		p.note("%s skipped: download URL missing (Code %d %q)", step, dl.Code, dl.Message)
		return nil
	}
	st, h, rb, err := p.c.RawURL(p.ctx, "GET", dl.FileURL, map[string]string{"Range": "bytes=0-0"}, "", nil)
	if err != nil {
		return fmt.Errorf("%s: %w", step, err)
	}
	if err := p.save(step, map[string]any{"Range": "bytes=0-0", "note": "body not saved"}, st, h, nil, fmt.Sprintf("body length: %d", len(rb))); err != nil {
		return err
	}
	p.note("Range GET bytes=0-0 of %s.%s (id %d) -> HTTP %d, Content-Range %q, Content-Length %q", file.FileName, file.FileType, file.FileID, st, h.Get("Content-Range"), h.Get("Content-Length"))
	return nil
}

func idInt(id api.ID) (int64, error) {
	n, err := id.Int64()
	if err != nil {
		return 0, fmt.Errorf("folder id %q is not an integer: %w", id, err)
	}
	return n, nil
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
