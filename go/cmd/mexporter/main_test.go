package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mexporter/internal/config"
	"mexporter/internal/exporter"
	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
	"mexporter/internal/session"
	"mexporter/internal/util"
)

func TestParseFlags(t *testing.T) {
	fl, err := parseFlags([]string{"-folders", "1, 2,2", "-workers", "6", "-limit", "9", "-v"})
	if err != nil {
		t.Fatal(err)
	}
	if fl.folderIDs != "1, 2,2" || fl.workers != 6 || fl.limit != 9 || !fl.verbose {
		t.Fatalf("flags = %+v", fl)
	}
}

func TestParseFlagsRejectsUnknown(t *testing.T) {
	if _, err := parseFlags([]string{"-bogus"}); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestSplitIDs(t *testing.T) {
	got := splitIDs("0, 2,,2 ,3")
	want := []string{"0", "2", "3"}
	if len(got) != len(want) {
		t.Fatalf("ids = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids = %v", got)
		}
	}
}

func TestApplyFlags(t *testing.T) {
	cfg := config.Default()
	applyFlags(&cfg, cliFlags{outDir: "data", workers: 8, delay: 200 * time.Millisecond})
	if cfg.OutDir != "data" || cfg.Workers != 8 || cfg.DelayMS != 200 {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestChooseFoldersPersistsSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mexporter.json")
	cfg := config.Default()
	nodes := []*layout.Node{
		{Folder: mailapi.Folder{ID: "0", Name: "Inbox"}, Path: "Inbox"},
		{Folder: mailapi.Folder{ID: "2", Name: "child"}, Path: "Inbox/child"},
	}
	ids, err := chooseFolders(nodes, cfg, cliFlags{configPath: path, folderIDs: "0,2"}, "user@mail_ru_hosted_domain")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Fatalf("ids = %v", ids)
	}
	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Email != "user@mail_ru_hosted_domain" || len(saved.Folders) != 2 || saved.Folders[0] != "0" {
		t.Fatalf("saved = %+v", saved)
	}
}

func TestExitFor(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{nil, exitFail},
		{fmt.Errorf("wrapped: %w", mailapi.ErrAuth), exitAuth},
		{context.Canceled, exitCanceled},
		{errors.New("other"), exitFail},
	}
	for _, tt := range tests {
		if got := exitFor(tt.err); got != tt.want {
			t.Fatalf("exitFor(%v) = %d, want %d", tt.err, got, tt.want)
		}
	}
}

func TestHasAuthHint(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("load folders: %w", mailapi.ErrAuth), false},
		{fmt.Errorf("%w; run -refresh-session to renew", mailapi.ErrAuth), true},
		{fmt.Errorf("%w; run -init-session -force", mailapi.ErrAuth), true},
		{fmt.Errorf("refresh session: the fetched token was rejected: %w", mailapi.ErrAuth), true},
		{errors.New("plain"), false},
	}
	for _, tt := range tests {
		if got := hasAuthHint(tt.err); got != tt.want {
			t.Errorf("hasAuthHint(%v) = %t, want %t", tt.err, got, tt.want)
		}
	}
}

func TestFailMapsAuthToExitCode(t *testing.T) {
	if code := fail(fmt.Errorf("load folders: %w", mailapi.ErrAuth)); code != exitAuth {
		t.Fatalf("fail(...) = %d, want %d", code, exitAuth)
	}
}

func TestGateSession(t *testing.T) {
	newServer := func(status int, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/threads/status/smart" {
				t.Errorf("unexpected path %s", r.URL.Path)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}
	s := session.Session{
		Email:   "user@example.test",
		Token:   "web-token",
		Cookies: []session.Cookie{{Name: "s", Value: "1", Domain: ".mail.ru"}},
	}

	t.Run("accepted", func(t *testing.T) {
		srv := newServer(http.StatusOK, `{"status":200,"email":"user@example.test","body":{}}`)
		defer srv.Close()
		if err := gateSession(cliFlags{baseURL: srv.URL + "/api/v1"}, s); err != nil {
			t.Fatalf("gateSession: %v", err)
		}
	})
	t.Run("rejected blocks save", func(t *testing.T) {
		srv := newServer(http.StatusForbidden, `{"status":403,"body":{}}`)
		defer srv.Close()
		err := gateSession(cliFlags{baseURL: srv.URL + "/api/v1"}, s)
		if !errors.Is(err, mailapi.ErrAuth) {
			t.Fatalf("err = %v, want ErrAuth", err)
		}
	})
	t.Run("plain 403 does not block save", func(t *testing.T) {
		srv := newServer(http.StatusForbidden, `forbidden`)
		defer srv.Close()
		if err := gateSession(cliFlags{baseURL: srv.URL + "/api/v1"}, s); err != nil {
			t.Fatalf("gateSession: %v", err)
		}
	})
	t.Run("non-auth failure does not block save", func(t *testing.T) {
		srv := newServer(http.StatusNotFound, `nope`)
		defer srv.Close()
		if err := gateSession(cliFlags{baseURL: srv.URL + "/api/v1"}, s); err != nil {
			t.Fatalf("gateSession: %v", err)
		}
	})
}

func TestRunRejectsBadFlag(t *testing.T) {
	if got := run([]string{"-bogus"}); got != exitFail {
		t.Fatalf("exit = %d", got)
	}
}

func TestHumanBytes(t *testing.T) {
	tests := map[int64]string{
		0:       "0 B",
		512:     "512 B",
		1536:    "1.50 KB",
		1 << 20: "1.00 MB",
	}
	for in, want := range tests {
		if got := util.HumanBytes(in); got != want {
			t.Fatalf("humanBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	return string(raw)
}

func testNodes() []*layout.Node {
	return []*layout.Node{
		{Folder: mailapi.Folder{ID: "0", Name: "Inbox", MessagesTotal: 1}, Path: "Inbox"},
		{Folder: mailapi.Folder{ID: "2", Name: "child", MessagesTotal: 0}, Path: "Inbox/child"},
	}
}

func TestValidateFolderIDs(t *testing.T) {
	valid, unknown := validateFolderIDs(testNodes(), []string{"0", "2", "2", "9", ""})
	if len(valid) != 2 || valid[0] != "0" || valid[1] != "2" {
		t.Fatalf("valid = %v", valid)
	}
	if len(unknown) != 1 || unknown[0] != "9" {
		t.Fatalf("unknown = %v", unknown)
	}
}

func TestChooseFoldersRejectsUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mexporter.json")
	_, err := chooseFolders(testNodes(), config.Default(), cliFlags{configPath: path, folderIDs: "0,9"}, "user")
	if err == nil || !strings.Contains(err.Error(), "unknown folder") {
		t.Fatalf("err = %v", err)
	}
}

func TestChooseFoldersNoTUIFiltersUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mexporter.json")
	cfg := config.Default()
	cfg.Folders = []string{"0", "9"}
	ids, err := chooseFolders(testNodes(), cfg, cliFlags{configPath: path, noTUI: true}, "user")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "0" {
		t.Fatalf("ids = %v", ids)
	}
}

func TestAcquireLock(t *testing.T) {
	dir := t.TempDir()
	release, err := acquireLock(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLock(dir, false); err == nil {
		t.Fatal("second lock must fail")
	}
	release()
	if _, err := os.Stat(filepath.Join(dir, ".mexporter.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock still exists: %v", err)
	}
}

func TestAcquireLockForceAndStale(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".mexporter.lock")
	if err := os.WriteFile(path, []byte("token=old\npid=1\nstarted=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLock(dir, false); err == nil {
		t.Fatal("fresh lock must block")
	}
	release, err := acquireLock(dir, true)
	if err != nil {
		t.Fatalf("force lock: %v", err)
	}
	release()

	// Age alone is not evidence that the owner is gone: without -force the
	// lock must still block, even if its mtime is old.
	if err := os.WriteFile(path, []byte("token=old\npid=1\nstarted=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLock(dir, false); err == nil {
		t.Fatal("old lock without -force must block")
	}
	release, err = acquireLock(dir, true)
	if err != nil {
		t.Fatalf("force stale lock: %v", err)
	}

	// Release must not remove a lock that another process has taken over.
	if err := os.WriteFile(path, []byte("token=other\npid=2\nstarted=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("foreign lock was removed: %v", err)
	}
}

func TestParseLockPID(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".mexporter.lock")
	if err := os.WriteFile(path, []byte("token=abc\npid=4242\nstarted=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pid, err := parseLockPID(path)
	if err != nil || pid != 4242 {
		t.Fatalf("pid = %d, err = %v, want 4242", pid, err)
	}
	if err := os.WriteFile(path, []byte("token=abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseLockPID(path); err == nil {
		t.Fatal("expected error for lock without pid")
	}
}

func writeVerifyJournal(t *testing.T, accountDir, email string, entries []journal.Entry) {
	t.Helper()
	j, err := journal.Open(accountDir, email)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := j.Record(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRunVerifyReportsMismatch(t *testing.T) {
	out := t.TempDir()
	cfgPath := filepath.Join(out, "mexporter.json")
	cfg := config.Default()
	cfg.Email = "user"
	cfg.OutDir = out
	cfg.Folders = []string{"0"}
	if err := config.Save(cfgPath, cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	accountDir := filepath.Join(out, "user")
	if err := os.MkdirAll(filepath.Join(accountDir, "Inbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte("Delivered-To: user@example.com\r\nSubject: ok\r\n\r\nbody\r\n")
	if err := os.WriteFile(filepath.Join(accountDir, "Inbox", "m1.eml"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	writeVerifyJournal(t, accountDir, "user", []journal.Entry{{
		Folder: "Inbox", FolderID: "0", MessageID: "m1", Status: journal.StatusDownloaded,
		Dest: "Inbox/m1.eml", Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]),
	}})
	if got := runVerify(cliFlags{configPath: cfgPath, verifyHash: true}); got != exitOK {
		t.Fatalf("clean verify exit = %d", got)
	}

	if err := os.WriteFile(filepath.Join(accountDir, "Inbox", "m1.eml"), []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := runVerify(cliFlags{configPath: cfgPath}); got != exitFail {
		t.Fatalf("size mismatch exit = %d", got)
	}

	if err := os.WriteFile(filepath.Join(accountDir, "Inbox", "m1.eml"), data[:len(data)-1], 0o644); err != nil {
		t.Fatal(err)
	}
	// Restore the expected size but change content for the hash check.
	padded := append([]byte{}, data...)
	padded[len(padded)-1] = 'x'
	if err := os.WriteFile(filepath.Join(accountDir, "Inbox", "m1.eml"), padded, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := runVerify(cliFlags{configPath: cfgPath, verifyHash: true}); got != exitFail {
		t.Fatalf("hash mismatch exit = %d", got)
	}

	if err := os.Remove(filepath.Join(accountDir, "Inbox", "m1.eml")); err != nil {
		t.Fatal(err)
	}
	if got := runVerify(cliFlags{configPath: cfgPath}); got != exitFail {
		t.Fatalf("missing file exit = %d", got)
	}
}

func TestPromptSessionFromPastedJSON(t *testing.T) {
	in := strings.NewReader(`
{"email":"user@mail_ru_hosted_domain","access_token":"t","cookies":[{"name":"s","value":"1","domain":".mail.ru"}]}
.
`)
	out := io.Discard
	s, err := promptSession(in, out)
	if err != nil {
		t.Fatal(err)
	}
	if s.Email != "user@mail_ru_hosted_domain" || len(s.Cookies) != 1 {
		t.Fatalf("session = %+v", s)
	}
}

func TestBootstrapSessionRefusesExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	if err := session.Save(path, session.Session{
		Email: "user", AccessToken: "t", Cookies: []session.Cookie{{Name: "s", Value: "1", Domain: ".mail.ru"}},
	}); err != nil {
		t.Fatal(err)
	}
	err := bootstrapSession(cliFlags{sessionPath: path})
	if err == nil || !strings.Contains(err.Error(), "-force") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunRefreshSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/inbox/" && r.URL.Query().Get("wv") == "1":
			_, _ = w.Write([]byte(`<script id="sota.config" type="application/json">` +
				`{"userConfig":{"authCSRFToken":"csrf","api":[{"method":"/api/v1/user/short","data":{"status":"200","email":"refreshed@example.test","body":{"token":"web-token"}}}]}}` +
				`</script>`))
		case r.URL.Path == "/api/v1/threads/status/smart":
			if got := r.URL.Query().Get("token"); got != "web-token" {
				t.Errorf("token = %q", got)
			}
			_, _ = w.Write([]byte(`{"status":200,"email":"refreshed@example.test","body":{}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "session.json")
	if err := session.Save(path, session.Session{
		Email: "old@example.test", Token: "stale",
		Cookies: []session.Cookie{{Name: "s", Value: "1", Domain: ".mail.ru"}},
	}); err != nil {
		t.Fatal(err)
	}
	if code := runRefreshSession(cliFlags{sessionPath: path, baseURL: srv.URL + "/api/v1"}); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	got, err := session.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Token != "web-token" || got.Email != "refreshed@example.test" {
		t.Fatalf("session = %+v", got)
	}
}

func TestPrintTreeAndSummaryJSON(t *testing.T) {
	got := captureStdout(t, func() { printTreeJSON(testNodes()) })
	if !strings.Contains(got, `"id": "0"`) || !strings.Contains(got, `"path": "Inbox/child"`) {
		t.Fatalf("tree json = %s", got)
	}
	got = captureStdout(t, func() {
		printSummaryJSON(exporterSummaryForTest(), filepath.Join("out", "user"))
	})
	if !strings.Contains(got, `"account_dir"`) || !strings.Contains(got, `"failed_folders"`) {
		t.Fatalf("summary json = %s", got)
	}
}

func exporterSummaryForTest() exporter.Summary {
	return exporter.Summary{
		Found: 2, Downloaded: 2, Failed: 1, Skipped: 3,
		ThreadsFailed: 1, ThreadsPartial: 2, FailedFolders: 4, Partial: true, Bytes: 10,
	}
}

func TestRunListJSONWithBaseURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/threads/status/smart" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("limit") != "1" {
			t.Errorf("not a folder query: %v", r.URL.Query())
		}
		_, _ = w.Write([]byte(`{"status":"ok","body":{"folders":[{"id":0,"name":"Inbox","messages_total":1}]}}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	sessPath := filepath.Join(dir, "session.json")
	if err := session.Save(sessPath, session.Session{
		Email: "user", AccessToken: "t", Cookies: []session.Cookie{{Name: "s", Value: "1", Domain: ".mail.ru"}},
	}); err != nil {
		t.Fatal(err)
	}
	got := captureStdout(t, func() {
		code := run([]string{"-session", sessPath, "-base-url", srv.URL + "/api/v1", "-list", "-json"})
		if code != exitOK {
			t.Errorf("exit = %d", code)
		}
	})
	if !strings.Contains(got, `"path": "Inbox"`) {
		t.Fatalf("list json = %s", got)
	}
}

// A dry-run must not create the output directory, lock, manifest or journal.
func TestRunDryRunWritesNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") == "1" {
			_, _ = w.Write([]byte(`{"status":"ok","body":{"folders":[{"id":0,"name":"Inbox","messages_total":1}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","body":{"threads":[],"threads_total":0}}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	sessPath := filepath.Join(dir, "session.json")
	if err := session.Save(sessPath, session.Session{
		Email: "user", AccessToken: "t", Cookies: []session.Cookie{{Name: "s", Value: "1", Domain: ".mail.ru"}},
	}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "mexporter.json")
	cfg := config.Default()
	cfg.Email = "user"
	cfg.OutDir = filepath.Join(dir, "out")
	cfg.Folders = []string{"0"}
	cfg.Workers = 1
	cfg.DelayMS = 1
	if err := config.Save(cfgPath, cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"-session", sessPath, "-config", cfgPath, "-base-url", srv.URL + "/api/v1",
		"-no-tui", "-dry-run", "-json",
	}
	if code := run(args); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "out")); !os.IsNotExist(err) {
		t.Fatalf("dry run created output dir (stat err = %v)", err)
	}
}

func TestRunPartialExportFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") == "1" {
			_, _ = w.Write([]byte(`{"status":"ok","body":{"folders":[{"id":0,"name":"Inbox","messages_total":1}]}}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("list failed"))
	}))
	defer srv.Close()

	runCase := func(t *testing.T, allowPartial bool) int {
		t.Helper()
		dir := t.TempDir()
		sessPath := filepath.Join(dir, "session.json")
		if err := session.Save(sessPath, session.Session{
			Email: "user", AccessToken: "t", Cookies: []session.Cookie{{Name: "s", Value: "1", Domain: ".mail.ru"}},
		}); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(dir, "mexporter.json")
		cfg := config.Default()
		cfg.Email = "user"
		cfg.OutDir = filepath.Join(dir, "out")
		cfg.Folders = []string{"0"}
		cfg.Workers = 1
		cfg.DelayMS = 1
		if err := config.Save(cfgPath, cfg, time.Now()); err != nil {
			t.Fatal(err)
		}
		args := []string{
			"-session", sessPath, "-config", cfgPath, "-base-url", srv.URL + "/api/v1",
			"-no-tui", "-workers", "1", "-allow-partial",
		}
		if !allowPartial {
			args = args[:len(args)-1]
		}
		return run(args)
	}

	if got := runCase(t, false); got != exitFail {
		t.Fatalf("partial exit = %d", got)
	}
	if got := runCase(t, true); got != exitOK {
		t.Fatalf("allow-partial exit = %d", got)
	}
}

func TestParseFlagsOutputAlias(t *testing.T) {
	fl, err := parseFlags([]string{"-output", "out"})
	if err != nil {
		t.Fatal(err)
	}
	if fl.outDir != "out" {
		t.Fatalf("outDir = %q", fl.outDir)
	}
	if _, err := parseFlags([]string{"-out", "a", "-output", "b"}); err == nil {
		t.Fatal("conflicting aliases must fail")
	}
	cfg := config.Default()
	applyFlags(&cfg, cliFlags{output: "out2"})
	if cfg.OutDir != "out2" {
		t.Fatalf("cfg.OutDir = %q", cfg.OutDir)
	}
}

func TestCookieHeaderForBase(t *testing.T) {
	s := session.Session{Cookies: []session.Cookie{
		{Name: "domain", Value: "d", Domain: ".mail.ru"},
		{Name: "hostonly", Value: "h"},
		{Name: "other", Value: "o", Domain: ".example.com"},
	}}
	if got := cookieHeaderForBase(s, "https://e.mail.ru/api/v1"); got != "domain=d; hostonly=h" {
		t.Fatalf("mail host = %q", got)
	}
	if got := cookieHeaderForBase(s, "https://api.example.com"); got != "other=o" {
		t.Fatalf("foreign host = %q", got)
	}
	if got := cookieHeaderForBase(s, "%"); got != "domain=d; hostonly=h" {
		t.Fatalf("invalid URL fallback = %q", got)
	}
}

func TestRunVersion(t *testing.T) {
	out := captureStdout(t, func() {
		if code := run([]string{"-version"}); code != exitOK {
			t.Fatalf("exit = %d", code)
		}
	})
	if !strings.Contains(out, "mexporter "+Version) {
		t.Fatalf("version output = %q", out)
	}
}

func TestPrintTreeText(t *testing.T) {
	out := captureStdout(t, func() { printTree(testNodes()) })
	if !strings.Contains(out, "MESSAGES") || !strings.Contains(out, "Inbox/child") {
		t.Fatalf("tree = %q", out)
	}
}

func TestEarliestExpiry(t *testing.T) {
	now := time.Date(2026, time.November, 30, 12, 0, 0, 0, time.Local)
	s := session.Session{Cookies: []session.Cookie{
		{Name: "mail", Value: "1", Domain: ".mail.ru", Expires: float64(now.Add(48 * time.Hour).Unix())},
		{Name: "foreign", Value: "2", Domain: ".example.com", Expires: float64(now.Unix())},
	}}
	if got := earliestExpiry(s); got != now.Add(48*time.Hour).Format("2006-01-02") {
		t.Fatalf("earliest expiry = %q", got)
	}
	if got := earliestExpiry(session.Session{}); got != "-" {
		t.Fatalf("empty expiry = %q", got)
	}
}

func TestQuietSuppressesInfoButNotFatal(t *testing.T) {
	prev := logQuiet
	defer func() { logQuiet = prev }()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = old }()
	logQuiet = true
	logf("hidden info")
	errorf("visible fatal")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stderr = old
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	if strings.Contains(out, "hidden info") || !strings.Contains(out, "visible fatal") {
		t.Fatalf("stderr = %q", out)
	}
}

func TestApplyEnvOverrides(t *testing.T) {
	t.Setenv("MEXPORTER_OUT", "env-out")
	t.Setenv("MEXPORTER_WORKERS", "7")
	t.Setenv("MEXPORTER_LIMIT", "9")
	t.Setenv("MEXPORTER_DELAY", "250ms")
	t.Setenv("MEXPORTER_FOLDERS", "0,2")
	fl, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	if fl.outDir != "env-out" || fl.workers != 7 || fl.limit != 9 || fl.delay != 250*time.Millisecond || fl.folderIDs != "0,2" {
		t.Fatalf("flags = %+v", fl)
	}
}

func TestApplyEnvOverridesFlagWins(t *testing.T) {
	t.Setenv("MEXPORTER_WORKERS", "7")
	fl, err := parseFlags([]string{"-workers", "3"})
	if err != nil {
		t.Fatal(err)
	}
	if fl.workers != 3 {
		t.Fatalf("workers = %d, want explicit flag", fl.workers)
	}
}

func TestApplyEnvOverridesBadInt(t *testing.T) {
	t.Setenv("MEXPORTER_WORKERS", "not-a-number")
	if _, err := parseFlags(nil); err == nil {
		t.Fatal("expected error for invalid env integer")
	}
}

func TestParseTimeFlag(t *testing.T) {
	if got, err := parseTimeFlag(""); err != nil || got != 0 {
		t.Fatalf("empty = %d, %v", got, err)
	}
	got, err := parseTimeFlag("2026-11-19T10:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := time.Parse(time.RFC3339, "2026-11-19T10:00:00Z")
	if got != want.Unix() {
		t.Fatalf("got %d, want %d", got, want.Unix())
	}
	if _, err := parseTimeFlag("bogus"); err == nil {
		t.Fatal("expected error for invalid time")
	}
}

func TestRunToMbox(t *testing.T) {
	dir := t.TempDir()
	accountDir := filepath.Join(dir, "user")
	if err := os.MkdirAll(filepath.Join(accountDir, "Inbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte("Delivered-To: user@example.com\r\nSubject: ok\r\n\r\nbody\r\n")
	if err := os.WriteFile(filepath.Join(accountDir, "Inbox", "m1.eml"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(accountDir, "user")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Record(context.Background(), journal.Entry{
		Folder: "Inbox", FolderID: "0", MessageID: "m1", Status: journal.StatusDownloaded,
		Dest: "Inbox/m1.eml", Size: int64(len(data)), Date: "2026-11-19T10:00:00Z", Sender: "a@b.c",
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "mexporter.json")
	cfg := config.Default()
	cfg.Email = "user"
	cfg.OutDir = dir
	if err := config.Save(cfgPath, cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	if code := runToMbox(cliFlags{configPath: cfgPath}); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	raw, err := os.ReadFile(filepath.Join(accountDir, "Inbox.mbox"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "From a@b.c ") || !strings.Contains(string(raw), "Subject: ok") {
		t.Fatalf("mbox = %q", string(raw))
	}
}
