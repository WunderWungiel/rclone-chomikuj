// Command chomikuj-probe is a one-off tool that exercises the Chomikuj mobile
// API against a real (throwaway!) account and records every raw response in
// testdata-raw/ so the API types and fixtures can be written from real data.
//
// Usage:
//
//	CHOMIKUJ_LOGIN=user CHOMIKUJ_PASSWORD=pass go run ./cmd/chomikuj-probe
//
// Everything happens inside a fresh rclone-probe-<timestamp> folder, which is
// deleted at the end. The raw output contains your ApiKey, AccountId and file
// URLs: sanitize before copying anything into backend/chomikuj/testdata/.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/textproto"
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
	chunkSize = 524288
	outDir    = "testdata-raw"
)

type probe struct {
	ctx     context.Context
	c       *chomikuj.ProbeClient
	n       int
	summary []string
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
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		fatal(err)
	}
	ctx := context.Background()
	c, err := chomikuj.NewProbeClient(ctx, login, pass)
	if err != nil {
		fatal(err)
	}
	p := &probe{ctx: ctx, c: c}
	p.run()
	fmt.Println("\n=== Summary (raw responses are in " + outDir + "/) ===")
	for _, s := range p.summary {
		fmt.Println("-", s)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func (p *probe) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	fmt.Println("  *", s)
	p.summary = append(p.summary, s)
}

// save writes one record to testdata-raw/NN-step.json
func (p *probe) save(step string, req any, status int, h http.Header, body []byte, extra string) {
	p.n++
	r := record{Step: step, Request: req, Status: status, Extra: extra, Headers: map[string]string{}}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Cf-Mitigated", "Retry-After", "Location"} {
		if v := h.Get(k); v != "" {
			r.Headers[k] = v
		}
	}
	if json.Valid(body) {
		r.Body = body
	} else {
		r.BodyRaw = string(body)
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	name := filepath.Join(outDir, fmt.Sprintf("%02d-%s.json", p.n, step))
	if err := os.WriteFile(name, b, 0o600); err != nil {
		fatal(err)
	}
	fmt.Printf("%02d %-28s HTTP %d (%d bytes)\n", p.n, step, status, len(body))
}

// call makes a signed API call and records it
func (p *probe) call(step, method, path string, query [][2]string, in any) (int, []byte) {
	status, h, body, err := p.c.Raw(p.ctx, method, apiPrefix+path, query, in)
	if err != nil {
		fatal(fmt.Errorf("%s: %w", step, err))
	}
	p.save(step, map[string]any{"method": method, "path": apiPrefix + path, "query": query, "body": in}, status, h, body, "")
	return status, body
}

func (p *probe) list(step string, folder api.ID) (api.FolderListing, map[string]any) {
	var all api.FolderListing
	var firstRaw map[string]any
	for page := 1; page < 50; page++ {
		_, body := p.call(fmt.Sprintf("%s-p%d", step, page), "GET", "/folders",
			[][2]string{{"Parent", string(folder)}, {"page", strconv.Itoa(page)}}, nil)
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
	return all, firstRaw
}

func (p *probe) findFile(l api.FolderListing, base string) *api.File {
	for i, f := range l.Files {
		if strings.HasPrefix(f.FileName, base) {
			return &l.Files[i]
		}
	}
	return nil
}

func (p *probe) mkdir(step string, parent api.ID, name string) api.ID {
	_, body := p.call(step, "POST", "/folders/create", nil, map[string]any{"FolderName": name, "ParentId": string(parent)})
	var r api.CreateFolderResponse
	_ = json.Unmarshal(body, &r)
	if r.FolderID != "" {
		return r.FolderID
	}
	p.note("folders/create returned no FolderId; re-listing parent to find %q", name)
	l, _ := p.list(step+"-relist", parent)
	for _, f := range l.Folders {
		if f.Name == name {
			return f.ID
		}
	}
	fatal(fmt.Errorf("could not create/find folder %q", name))
	return ""
}

// upload does partialUpload + chunk loop, recording everything
func (p *probe) upload(step string, folder api.ID, name string, data []byte) api.PartialUploadResponse {
	req := api.PartialUploadRequest{Name: name, Size: int64(len(data)), FolderID: folder,
		Hash: strconv.FormatUint(uint64(crc32.ChecksumIEEE(data)), 16)}
	_, body := p.call(step+"-partial", "POST", "/files/upload/partialUpload", nil, req)
	var resp api.PartialUploadResponse
	if err := json.Unmarshal(body, &resp); err != nil || (resp.URL == "" && !resp.UploadCompleted) {
		p.note("%s: partialUpload gave no Url and not completed (see raw)", step)
		return resp
	}
	if resp.UploadCompleted {
		p.note("%s: partialUpload said UploadCompleted immediately (dedup/zero-byte?) Chunk=%d", step, resp.Chunk)
		return resp
	}
	start := int(resp.Chunk)
	for i := 0; ; i++ {
		end := min(start+chunkSize, len(data))
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		hdr := textproto.MIMEHeader{}
		hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files[]"; filename="%s"`, safeName(name)))
		hdr.Set("Content-Type", "application/octet-stream")
		part, _ := mw.CreatePart(hdr)
		_, _ = part.Write(data[start:end])
		_ = mw.Close()
		status, h, rb, err := p.c.RawURL(p.ctx, "POST", resp.URL,
			map[string]string{"File-Range": fmt.Sprintf("%d-%d", start, end)}, mw.FormDataContentType(), &buf)
		if err != nil {
			fatal(fmt.Errorf("%s chunk: %w", step, err))
		}
		p.save(fmt.Sprintf("%s-chunk%d", step, i), map[string]any{"url": "<upload url>", "File-Range": fmt.Sprintf("%d-%d", start, end)}, status, h, rb, "")
		if status != 206 && status != 200 {
			p.note("%s: chunk %d returned HTTP %d", step, i, status)
			break
		}
		if status == 200 || end >= len(data) {
			break
		}
		start = end
	}
	return resp
}

func safeName(s string) string {
	return strings.NewReplacer("?", "_", "*", "_", ":", "_", "<", "_", ">", "_", "/", "_", `"`, "_", `\`, "_").Replace(s)
}

func (p *probe) run() {
	// 1. login (raw capture) and root listing
	status, h, body, err := p.c.Raw(p.ctx, "POST", apiPrefix+"/account/login", nil, map[string]string{"AccountName": os.Getenv("CHOMIKUJ_LOGIN"), "Password": os.Getenv("CHOMIKUJ_PASSWORD")})
	if err != nil {
		fatal(err)
	}
	p.save("login", "(credentials omitted)", status, h, body, "")
	var lr map[string]any
	_ = json.Unmarshal(body, &lr)
	p.note("login response keys: %v; AccountId JSON type: %T", keys(lr), lr["AccountId"])
	p.list("list-root", "0")

	// 2. work inside a fresh folder; always try to clean it up
	probeName := fmt.Sprintf("rclone-probe-%d", time.Now().Unix())
	root := p.mkdir("create-probe-folder", "0", probeName)
	defer func() {
		p.call("cleanup-delete-probe-folder", "POST", "/files/delete", nil, map[string]any{"Files": []int64{}, "Folders": []int64{idInt(root)}})
		p.list("cleanup-list-root", "0")
	}()
	sub := p.mkdir("create-subfolder", root, "sub")

	// 3. uploads (Unknowns 4, 5)
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	oneMiB := make([]byte, 1<<20)
	rng.Read(oneMiB)
	p.upload("upload-empty", root, "empty.bin", nil)
	p.upload("upload-1mib", root, "one.bin", oneMiB)
	r2 := p.upload("upload-1mib-dup", root, "one.bin", oneMiB)
	if r2.UploadCompleted {
		p.note("Unknown 4: second upload of same name+CRC32 returned UploadCompleted immediately (dedup)")
	}
	huge := api.PartialUploadRequest{Name: "huge.bin", Size: 1 << 42, FolderID: root, Hash: "0"}
	st, _ := p.call("partial-huge-size", "POST", "/files/upload/partialUpload", nil, huge)
	p.note("Unknown 7: partialUpload with Size=4TiB -> HTTP %d (read the message in the raw file for any size limit)", st)

	l, rawListing := p.list("list-probe-folder", root)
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
	p.note("Unknown 4: files in folder after 2x upload of one.bin: %d: %v", len(l.Files), names)
	one := p.findFile(l, "one")
	if p.findFile(l, "empty") != nil {
		p.note("Unknown 5: zero-byte upload produced a listed file")
	} else {
		p.note("Unknown 5: zero-byte upload produced NO listed file")
	}
	if one == nil {
		p.note("cannot continue file steps: one.bin not listed")
		return
	}

	// 4. download (Unknowns 6) with before/after transfer info
	_, _ = p.call("transfer-before-download", "GET", "/account/transfer", nil, nil)
	_, dbody := p.call("download-url", "GET", "/files/download", [][2]string{{"fileId", strconv.FormatInt(one.FileID, 10)}}, nil)
	var dl api.DownloadResponse
	_ = json.Unmarshal(dbody, &dl)
	if dl.FileURL != "" {
		st, h, rb, err := p.c.RawURL(p.ctx, "GET", dl.FileURL, map[string]string{"Range": "bytes=10-19"}, "", nil)
		if err != nil {
			fatal(err)
		}
		match := len(rb) == 10 && bytes.Equal(rb, oneMiB[10:20])
		p.save("download-range", map[string]any{"Range": "bytes=10-19"}, st, h, []byte(strconv.Quote("base64:"+base64.StdEncoding.EncodeToString(rb))), fmt.Sprintf("bytes match: %v", match))
		p.note("Range GET bytes=10-19 -> HTTP %d, %d bytes, content correct: %v", st, len(rb), match)
	} else {
		p.note("download URL missing (Code %d %q)", dl.Code, dl.Message)
	}
	_, _ = p.call("transfer-after-download", "GET", "/account/transfer", nil, nil)
	p.note("Unknown 6: compare transfer-before-download and transfer-after-download raw files for a change")

	// 5. renames, move
	fid := one.FileID
	p.call("rename-file-same-ext", "POST", "/files/changeName", nil, map[string]any{"FileId": fid, "FileName": "renamed.bin"})
	st, _ = p.call("rename-file-new-ext", "POST", "/files/changeName", nil, map[string]any{"FileId": fid, "FileName": "renamed.dat"})
	p.note("rename with changed extension -> HTTP %d", st)
	p.call("move-file", "POST", "/files/move", nil, map[string]any{"SourceFolderId": string(root), "TargetFolderId": string(sub), "Files": []int64{fid}, "Folders": []int64{}})
	ls, _ := p.list("list-sub-after-move", sub)
	p.note("after move: sub folder has %d file(s)", len(ls.Files))
	p.call("rename-folder", "POST", "/folders/changeName", nil, map[string]any{"FolderId": string(sub), "FolderName": "sub2"})

	// 6. delete (Unknown 3)
	p.call("delete-file", "POST", "/files/delete", nil, map[string]any{"Files": []int64{fid}, "Folders": []int64{}})
	lr2, _ := p.list("list-root-after-delete", "0")
	trash := false
	for _, f := range lr2.Folders {
		n := strings.ToLower(string(f.Name))
		if strings.Contains(n, "trash") || strings.Contains(n, "kosz") || strings.Contains(n, "recycle") || strings.Contains(n, "bin") {
			trash = true
			p.note("Unknown 3: root folder that may be a trash: %q", f.Name)
		}
	}
	if !trash {
		p.note("Unknown 3: no trash-like folder in root after delete (delete looks permanent); check raw files to be sure")
	}

	// 7. account
	p.call("account-info", "GET", "/account/info", nil, nil)
	_, tb := p.call("account-transfer", "GET", "/account/transfer", nil, nil)
	var tm map[string]any
	_ = json.Unmarshal(tb, &tm)
	p.note("account/transfer keys (About fields): %v", keys(tm))

	// 8. Unknown 2: how a bad Api-Key is rejected
	p.c.SetAPIKey("invalid-key")
	st, _ = p.call("bad-api-key", "GET", "/account/info", nil, nil)
	p.note("Unknown 2: request with an invalid Api-Key -> HTTP %d (a real expiry can't be probed quickly; re-run later with a stored key if needed)", st)
	// log back in so the deferred cleanup works
	_, _, lb, err := p.c.Raw(p.ctx, "POST", apiPrefix+"/account/login", nil, map[string]string{"AccountName": os.Getenv("CHOMIKUJ_LOGIN"), "Password": os.Getenv("CHOMIKUJ_PASSWORD")})
	if err == nil {
		var l2 api.LoginResponse
		if json.Unmarshal(lb, &l2) == nil {
			p.c.SetAPIKey(l2.APIKey)
		}
	}
}

func idInt(id api.ID) int64 {
	n, err := id.Int64()
	if err != nil {
		fatal(fmt.Errorf("folder id %q is not an integer: %w", id, err))
	}
	return n
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
