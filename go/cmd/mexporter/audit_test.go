package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mexporter/internal/config"
	"mexporter/internal/journal"
)

func auditTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("limit") == "1":
			_, _ = w.Write([]byte(`{"status":"ok","body":{"folders":[{"id":0,"name":"Inbox","messages_total":1}]}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok","body":{"threads":[{"id":"t1","length":1,"last":"m1","folder":"0","subject":"hi","date":1}],"threads_total":1}}`))
		}
	}))
}

func auditTestConfig(t *testing.T) (string, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	sessPath := saveTestSession(t, dir)
	cfgPath := filepath.Join(dir, "mexporter.json")
	outDir := filepath.Join(dir, "out")
	cfg := config.Default()
	cfg.Email = "user"
	cfg.OutDir = outDir
	cfg.Folders = []string{"0"}
	cfg.Workers = 1
	if err := config.Save(cfgPath, cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	return dir, sessPath, cfgPath, outDir
}

func TestRunAuditReportsMissing(t *testing.T) {
	srv := auditTestServer(t)
	defer srv.Close()
	_, sessPath, cfgPath, _ := auditTestConfig(t)

	args := []string{
		"-session", sessPath, "-config", cfgPath, "-base-url", srv.URL + "/api/v1",
		"-audit", "-json", "-q",
	}
	var code int
	got := captureStdout(t, func() { code = run(args) })
	if code != exitFail {
		t.Fatalf("exit = %d, want %d", code, exitFail)
	}
	if !strings.Contains(got, `"missing": 1`) || !strings.Contains(got, `"complete": false`) {
		t.Fatalf("audit json = %s", got)
	}
}

func TestRunAuditReportsCompleteBackup(t *testing.T) {
	srv := auditTestServer(t)
	defer srv.Close()
	_, sessPath, cfgPath, outDir := auditTestConfig(t)

	accountDir := filepath.Join(outDir, "user")
	data := []byte("Delivered-To: user\r\nSubject: hi\r\n\r\nbody\r\n")
	if err := os.MkdirAll(filepath.Join(accountDir, "Inbox"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(accountDir, "Inbox", "m1.eml"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	writeVerifyJournal(t, accountDir, "user", []journal.Entry{{
		Folder: "Inbox", FolderID: "0", MessageID: "m1", Status: journal.StatusDownloaded,
		Dest: "Inbox/m1.eml", Size: int64(len(data)),
	}})

	args := []string{
		"-session", sessPath, "-config", cfgPath, "-base-url", srv.URL + "/api/v1",
		"-audit", "-json", "-q",
	}
	var code int
	got := captureStdout(t, func() { code = run(args) })
	if code != exitOK {
		t.Fatalf("exit = %d, want %d (json=%s)", code, exitOK, got)
	}
	if !strings.Contains(got, `"complete": true`) || !strings.Contains(got, `"present": 1`) {
		t.Fatalf("audit json = %s", got)
	}
}

func TestAuditFolderIDs(t *testing.T) {
	nodes := testNodes()
	ids, err := auditFolderIDs(nodes, config.Config{}, cliFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != "0" || ids[1] != "2" {
		t.Fatalf("all folders ids = %v", ids)
	}
	ids, err = auditFolderIDs(nodes, config.Config{Folders: []string{"2"}}, cliFlags{})
	if err != nil || len(ids) != 1 || ids[0] != "2" {
		t.Fatalf("config ids = %v, err = %v", ids, err)
	}
	ids, err = auditFolderIDs(nodes, config.Config{Folders: []string{"2"}}, cliFlags{folderIDs: "0"})
	if err != nil || len(ids) != 1 || ids[0] != "0" {
		t.Fatalf("flag ids = %v, err = %v", ids, err)
	}
	if _, err := auditFolderIDs(nodes, config.Config{}, cliFlags{folderIDs: "9"}); err == nil {
		t.Fatal("unknown folder id must fail")
	}
	if _, err := auditFolderIDs(nil, config.Config{}, cliFlags{}); err == nil {
		t.Fatal("empty tree must fail")
	}
}
