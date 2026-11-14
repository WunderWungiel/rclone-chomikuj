package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func readFixture(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func mustFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIDDecode(t *testing.T) {
	for _, in := range []string{`123`, `"123"`} {
		var id ID
		if err := json.Unmarshal([]byte(in), &id); err != nil {
			t.Fatal(err)
		}
		if id != "123" {
			t.Errorf("%s: got %q", in, id)
		}
	}
	var id ID
	if err := json.Unmarshal([]byte(`null`), &id); err != nil || id != "" {
		t.Errorf("null: %q %v", id, err)
	}
	if err := json.Unmarshal([]byte(`{}`), &id); err == nil {
		t.Error("expected error for object")
	}
	b, _ := json.Marshal(ID("5"))
	if string(b) != `"5"` {
		t.Errorf("marshal: %s", b)
	}
}

func TestFileFlexibleNumbers(t *testing.T) {
	var f File
	if err := json.Unmarshal([]byte(`{"FileId":"42","FileName":"a","FileType":"txt","Size":"7"}`), &f); err != nil {
		t.Fatal(err)
	}
	if f.FileID != 42 || f.Size != 7 {
		t.Errorf("%+v", f)
	}
	if err := json.Unmarshal([]byte(`{"FileId":42,"Size":7}`), &f); err != nil || f.FileID != 42 || f.Size != 7 {
		t.Errorf("%+v %v", f, err)
	}
}

func TestDecodeFixtures(t *testing.T) {
	var l FolderListing
	readFixture(t, "folders_root.json", &l)
	if len(l.Folders) == 0 || l.Folders[0].ID == "" || l.Folders[0].Name == "" {
		t.Errorf("folders: %+v", l.Folders)
	}
	if len(l.Files) != 0 || l.IsNextPageAvailable {
		t.Errorf("root: %+v", l)
	}
	// real listing of the probe folder: one sub-folder and five files
	var lf FolderListing
	readFixture(t, "folders_files.json", &lf)
	if len(lf.Folders) != 1 || lf.Folders[0].ID != "7" || lf.Folders[0].Name != "sub" {
		t.Errorf("folders_files folders: %+v", lf.Folders)
	}
	byName := map[string]File{}
	for _, f := range lf.Files {
		byName[f.FileName+"."+f.FileType] = f
	}
	// Size is in KiB, rounded down: 1 MiB lists as 1024, 1000 bytes as 0
	if f := byName["one.bin"]; f.FileID != 10857117389 || f.Size != 1024 {
		t.Errorf("one.bin: %+v", f)
	}
	if f := byName["one(2).bin"]; f.Size != 0 {
		t.Errorf("one(2).bin (1000 bytes): %+v", f)
	}
	// "dot." was stored without its trailing period and with no FileType
	if f := byName["dot."]; f.FileName != "dot" || f.FileType != "" {
		t.Errorf("dot: %+v", f)
	}
	// changeName sets FileName literally and keeps FileType
	var lr2 FolderListing
	readFixture(t, "folders_after_rename.json", &lr2)
	if len(lr2.Files) != 1 || lr2.Files[0].FileName != "renamed.dat" || lr2.Files[0].FileType != "bin" || lr2.ParentName == "" {
		t.Errorf("after rename: %+v", lr2)
	}
	var l2 FolderListing
	readFixture(t, "folders_page2.json", &l2)
	if l2.IsNextPageAvailable || len(l2.Files) == 0 {
		t.Errorf("page2: %+v", l2)
	}
	var l3 FolderListing
	readFixture(t, "folders_empty.json", &l3)
	if len(l3.Folders) != 0 || len(l3.Files) != 0 || l3.IsNextPageAvailable {
		t.Errorf("empty: %+v", l3)
	}
	var cf CreateFolderResponse
	readFixture(t, "folder_create.json", &cf)
	if cf.FolderID == "" {
		t.Error("FolderId")
	}
	var d DownloadResponse
	readFixture(t, "download.json", &d)
	if d.FileURL == "" || d.Code != 0 {
		t.Errorf("download: %+v", d)
	}
	var d2 DownloadResponse
	readFixture(t, "download_604.json", &d2)
	if d2.Code != 604 || d2.Message == "" {
		t.Errorf("download_604: %+v", d2)
	}
	var p PartialUploadResponse
	readFixture(t, "partial_upload.json", &p)
	if p.URL == "" || p.UploadCompleted {
		t.Errorf("partial: %+v", p)
	}
	var p2 PartialUploadResponse
	readFixture(t, "partial_upload_completed.json", &p2)
	if !p2.UploadCompleted {
		t.Errorf("completed: %+v", p2)
	}
	var lr LoginResponse
	readFixture(t, "login.json", &lr)
	if lr.APIKey == "" || lr.AccountID.String() == "" || lr.AccountName == "" {
		t.Errorf("login: %+v", lr)
	}
	var fin UploadChunkResponse
	readFixture(t, "upload_chunk_final.json", &fin)
	if !fin.IsSuccess || fin.FileID == 0 {
		t.Errorf("final chunk: %+v", fin)
	}
	var ti TransferInfo
	readFixture(t, "account_transfer.json", &ti)
	if ti.Transfer != 51200 || ti.HasUnlimitedTransfer || ti.BalanceInfo == "" {
		t.Errorf("transfer: %+v", ti)
	}
	if e := ParseError(401, mustFixture(t, "error_401.json")); e.Code != 0 || e.Message != "Unauthorized" {
		t.Errorf("401: %+v", e)
	}
}
