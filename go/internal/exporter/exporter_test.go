package exporter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mexporter/internal/fsutil"
	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
)

const validEml = "Delivered-To: user@mail_ru_hosted_domain\r\nSubject: test\r\n\r\n" + "body-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\r\n"

type fakeAPI struct {
	pages       map[string]map[int][]mailapi.Thread
	pinned      map[string][]mailapi.Thread
	threads     map[string][]mailapi.Message
	threadErr   map[string]error
	data        map[string][]byte
	downloadErr map[string]error
	listErr     map[string]error

	mu          sync.Mutex
	expanded    int
	inflight    int
	maxInflight int
	expandDelay time.Duration
}

func newFake() *fakeAPI {
	return &fakeAPI{
		pages:       map[string]map[int][]mailapi.Thread{},
		pinned:      map[string][]mailapi.Thread{},
		threads:     map[string][]mailapi.Message{},
		threadErr:   map[string]error{},
		data:        map[string][]byte{},
		downloadErr: map[string]error{},
		listErr:     map[string]error{},
	}
}

func (f *fakeAPI) ListPage(_ context.Context, folderID string, offset, _ int, _ mailapi.Order) (*mailapi.ListBody, error) {
	if err := f.listErr[folderID]; err != nil {
		return nil, err
	}
	body := &mailapi.ListBody{Threads: f.pages[folderID][offset]}
	if offset == 0 {
		body.Pinned.Messages = f.pinned[folderID]
	}
	return body, nil
}

func (f *fakeAPI) ThreadMessages(_ context.Context, threadID string) ([]mailapi.Message, error) {
	f.mu.Lock()
	f.expanded++
	f.inflight++
	if f.inflight > f.maxInflight {
		f.maxInflight = f.inflight
	}
	delay := f.expandDelay
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	f.mu.Lock()
	f.inflight--
	f.mu.Unlock()
	if err := f.threadErr[threadID]; err != nil {
		return nil, err
	}
	return f.threads[threadID], nil
}

func (f *fakeAPI) DownloadTo(_ context.Context, messageID, _ string, w io.Writer) (int64, string, error) {
	if err := f.downloadErr[messageID]; err != nil {
		return 0, "", err
	}
	data, ok := f.data[messageID]
	if !ok {
		return 0, "", errors.New("missing fake data")
	}
	n, err := w.Write(data)
	if err != nil {
		return 0, "", err
	}
	sum := sha256.Sum256(data)
	return int64(n), hex.EncodeToString(sum[:]), nil
}

func node(id, path string, total int) *layout.Node {
	return &layout.Node{
		Folder: mailapi.Folder{ID: mailapi.ID(id), Name: path, MessagesTotal: total},
		Path:   path,
	}
}

func twoMessages() *fakeAPI {
	f := newFake()
	f.pages["0"] = map[int][]mailapi.Thread{
		0: {
			{ID: "t1", Length: 1, Last: "m1", Folder: "0", Subject: "one", Date: 100},
			{ID: "t2", Length: 1, Last: "m2", Folder: "0", Subject: "two", Date: 200},
		},
	}
	f.data["m1"] = []byte(validEml)
	f.data["m2"] = []byte(validEml)
	return f
}

func TestRunDownloadsAndResumes(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "user@mail_ru_hosted_domain")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	f := twoMessages()
	s := New(f, j, Options{AccountDir: account, Workers: 2, PageSize: 2, Delay: 0})
	nodes := []*layout.Node{node("0", "Inbox", 2)}
	sum, err := s.Run(context.Background(), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Found != 2 || sum.Downloaded != 2 || sum.Failed != 0 || sum.Bytes != int64(2*len(validEml)) {
		t.Fatalf("summary = %+v", sum)
	}
	files, err := filepath.Glob(filepath.Join(account, "Inbox", "*.eml"))
	if err != nil || len(files) != 2 {
		t.Fatalf("files = %v err=%v", files, err)
	}
	if got := j.Stats(); got.Downloaded != 2 {
		t.Fatalf("journal = %+v", got)
	}

	s2 := New(f, j, Options{AccountDir: account, Workers: 2, PageSize: 2})
	sum, err = s2.Run(context.Background(), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Found != 2 || sum.Skipped != 2 || sum.Downloaded != 0 {
		t.Fatalf("resume summary = %+v", sum)
	}

	// -redownload / IgnoreJournal must fetch everything again without
	// deleting or resetting the journal.
	s3 := New(f, j, Options{AccountDir: account, Workers: 2, PageSize: 2, IgnoreJournal: true})
	sum, err = s3.Run(context.Background(), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Found != 2 || sum.Skipped != 0 || sum.Downloaded != 2 {
		t.Fatalf("redownload summary = %+v", sum)
	}
}

func TestRunDryRun(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	s := New(twoMessages(), j, Options{AccountDir: account, Workers: 1, PageSize: 2, DryRun: true})
	sum, err := s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 2)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Found != 2 || sum.Downloaded != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	if files, _ := filepath.Glob(filepath.Join(account, "Inbox", "*.eml")); len(files) != 0 {
		t.Fatalf("dry run wrote %d files", len(files))
	}
	// Dry-run must not create folders, manifests or journal files either:
	// the only entry allowed under the account dir is the journal dir this
	// test itself opened.
	entries, err := os.ReadDir(account)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "journal" {
			t.Fatalf("dry run created %q", e.Name())
		}
	}
}

func TestMultiThreadExpansionAndFallback(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	f := newFake()
	f.pages["0"] = map[int][]mailapi.Thread{
		0: {
			{ID: "2:abc:0", Length: 2, Last: "m2", Folder: "0", Subject: "thread"},
			{ID: "2:def:0", Length: 2, Last: "m4", Folder: "0", Subject: "broken"},
		},
	}
	f.threads["2:abc:0"] = []mailapi.Message{{ID: "m1"}, {ID: "m2"}}
	f.threadErr["2:def:0"] = &mailapi.APIError{Status: 400}
	f.data["m1"] = []byte(validEml)
	f.data["m2"] = []byte(validEml)
	f.data["m4"] = []byte(validEml)
	s := New(f, j, Options{AccountDir: account, Workers: 1, PageSize: 2})
	sum, err := s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 3)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Found != 2 || sum.Downloaded != 2 || sum.ThreadsFailed != 1 || !sum.Partial {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestLimitStopsDownloads(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	f := twoMessages()
	s := New(f, j, Options{AccountDir: account, Workers: 1, PageSize: 2, Limit: 1})
	sum, err := s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 2)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Downloaded != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	if _, ok := j.Status("m2"); ok {
		t.Fatal("limit must stop further downloads")
	}
}

func TestAuthErrorStopsRun(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	f := twoMessages()
	f.downloadErr["m1"] = mailapi.ErrAuth
	s := New(f, j, Options{AccountDir: account, Workers: 1, PageSize: 2})
	_, err = s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 2)})
	if !errors.Is(err, mailapi.ErrAuth) {
		t.Fatalf("err = %v", err)
	}
}

func TestFolderListErrorContinues(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	f := twoMessages()
	f.listErr["1"] = &mailapi.APIError{Status: 400}
	s := New(f, j, Options{AccountDir: account, Workers: 1, PageSize: 2, DryRun: true})
	nodes := []*layout.Node{node("1", "Broken", 1), node("0", "Inbox", 2)}
	sum, err := s.Run(context.Background(), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Found != 2 || sum.FailedFolders != 1 || !sum.Partial {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestWriteManifest(t *testing.T) {
	dir := t.TempDir()
	nodes := []*layout.Node{node("0", "Inbox", 5), node("2", "Inbox/booking", 0)}
	if err := WriteManifest(dir, nodes); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "folders.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recs []manifestRecord
	if err := json.Unmarshal(raw, &recs); err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[1].Path != "Inbox/booking" || recs[0].Messages != 5 {
		t.Fatalf("records = %+v", recs)
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("abcdef", 4); got != "abc…" {
		t.Fatalf("truncate = %q", got)
	}
	if got := truncateRunes("abc", 4); got != "abc" {
		t.Fatalf("short = %q", got)
	}
	if got := truncateRunes("abc", 0); got != "" {
		t.Fatalf("zero = %q", got)
	}
	if got := truncateRunes(longRussian(), 5); !strings.HasSuffix(got, "…") {
		t.Fatalf("russian = %q", got)
	}
}

func longRussian() string { return strings.Repeat("я", 20) }

func TestFormatDate(t *testing.T) {
	if got := formatDate(0); got != "" {
		t.Fatalf("zero = %q", got)
	}
	if got := formatDate(1700000000); !strings.Contains(got, "T") {
		t.Fatalf("date = %q", got)
	}
}

func TestNewDefaultsAndSelection(t *testing.T) {
	s := New(newFake(), nil, Options{})
	if s.opts.Workers != 1 || s.opts.PageSize != 50 {
		t.Fatalf("defaults = %+v", s.opts)
	}
	if s.selectedSet() != nil {
		t.Fatal("empty selection must mean all folders")
	}
	s.opts.Folders = []string{"", "2", "3"}
	set := s.selectedSet()
	if len(set) != 2 || !set["2"] || !set["3"] {
		t.Fatalf("selection = %v", set)
	}
}

func TestLogf(t *testing.T) {
	New(newFake(), nil, Options{}).logf("no logger %d", 1)
	var buf bytes.Buffer
	s := New(newFake(), nil, Options{Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	s.logf("value=%d", 7)
	if !strings.Contains(buf.String(), "value=7") {
		t.Fatalf("log = %q", buf.String())
	}
}

func TestSummaryPartialFromFolder(t *testing.T) {
	s := New(newFake(), nil, Options{})
	if sum := s.summary([]FolderSummary{{Partial: true}}); !sum.Partial {
		t.Fatalf("truncated folder must mark the run partial: %+v", sum)
	}
}

func TestRecordFailureThroughRun(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	f := twoMessages()
	f.downloadErr["m1"] = context.Canceled
	f.downloadErr["m2"] = context.Canceled
	s := New(f, j, Options{AccountDir: account, Workers: 1, PageSize: 2})
	sum, err := s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 2)})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if sum.Failed != 0 || sum.Downloaded != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	if got := j.Stats(); got.Failed != 0 {
		t.Fatalf("journal = %+v", got)
	}
}

func TestFetchReturnsRateLimit(t *testing.T) {
	f := newFake()
	f.downloadErr["m1"] = mailapi.ErrRateLimited
	s := New(f, nil, Options{})
	dest := filepath.Join(t.TempDir(), "m1.eml")
	if _, _, err := s.fetch(context.Background(), job{messageID: "m1"}, dest); !errors.Is(err, mailapi.ErrRateLimited) {
		t.Fatalf("err = %v", err)
	}
}

func TestDownloadJobWriteError(t *testing.T) {
	f := newFake()
	f.data["m1"] = []byte(validEml)
	account := t.TempDir()
	blocker := filepath.Join(account, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(f, nil, Options{AccountDir: blocker})
	rel, size, sum, err := s.downloadJob(context.Background(), job{messageID: "m1", folderPath: "missing"})
	if err == nil || size != 0 || sum != "" || rel != "" {
		t.Fatalf("rel=%q size=%d sum=%q err=%v", rel, size, sum, err)
	}
}

func TestWriteFileAtomicMissingDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "x.eml")
	if err := fsutil.WriteFileAtomic(path, []byte("data"), 0o644); err == nil {
		t.Fatal("expected error")
	}
}

func TestProgressLoop(t *testing.T) {
	var buf bytes.Buffer
	s := New(newFake(), nil, Options{Progress: &buf, ProgressInterval: 5 * time.Millisecond})
	s.downloaded.Store(3)
	s.failed.Store(1)
	s.skipped.Store(2)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.progressLoop(context.Background(), stop)
	}()
	time.Sleep(25 * time.Millisecond)
	close(stop)
	<-done
	if !strings.Contains(buf.String(), "ok=3 fail=1 skip=2") {
		t.Fatalf("progress = %q", buf.String())
	}
}

func TestVerboseLogsDownloads(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	var buf bytes.Buffer
	logf := slog.New(slog.NewTextHandler(&buf, nil))
	s := New(twoMessages(), j, Options{AccountDir: account, Workers: 1, PageSize: 2, Verbose: true, Logger: logf})
	if _, err := s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 2)}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "OK m1") || !strings.Contains(buf.String(), "OK m2") {
		t.Fatalf("log = %q", buf.String())
	}
}

func TestRunCanceledContext(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = New(twoMessages(), j, Options{AccountDir: account}).Run(ctx, []*layout.Node{node("0", "Inbox", 2)})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestPauseRateLimitIsBoundedAndCancelable(t *testing.T) {
	s := New(newFake(), nil, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.pauseRateLimit(ctx, time.Hour)
	wait := time.Until(s.rateUntil)
	if wait < 4*time.Minute || wait > 5*time.Minute {
		t.Fatalf("pause = %s, want at most 5m", wait)
	}
}

func TestRecordReportsJournalError(t *testing.T) {
	j, err := journal.Open(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	s := New(newFake(), j, Options{})
	jctx := context.Background()
	if err := s.recordSuccess(jctx, job{messageID: "m1"}, "m1.eml", 1, "sum"); !errors.Is(err, journal.ErrClosed) {
		t.Fatalf("recordSuccess err = %v", err)
	}
	if err := s.recordFailure(jctx, job{messageID: "m2"}, "m2.eml", errors.New("boom")); !errors.Is(err, journal.ErrClosed) {
		t.Fatalf("recordFailure err = %v", err)
	}
}

func TestMatchesFilter(t *testing.T) {
	s := New(newFake(), nil, Options{Since: 100, Until: 300, From: "alice", Subject: "report"})
	mk := func(date int64, name, email, subj string) mailapi.Message {
		return mailapi.Message{
			ID: "m", Date: date, Subject: subj,
			Correspondents: mailapi.Correspondents{From: []mailapi.Correspondent{{Name: name, Email: email}}},
		}
	}
	if !s.matchesFilter(mk(200, "Alice", "alice@example.test", "Quarterly report")) {
		t.Fatal("matching message rejected")
	}
	if s.matchesFilter(mk(50, "Alice", "alice@example.test", "report")) {
		t.Fatal("too-old message accepted")
	}
	if s.matchesFilter(mk(400, "Alice", "alice@example.test", "report")) {
		t.Fatal("too-new message accepted")
	}
	if s.matchesFilter(mk(200, "Bob", "bob@example.test", "report")) {
		t.Fatal("wrong sender accepted")
	}
	if s.matchesFilter(mk(200, "Alice", "alice@example.test", "other")) {
		t.Fatal("wrong subject accepted")
	}
}

func TestIncrementalStopsAtOldThread(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	f := newFake()
	f.pages["0"] = map[int][]mailapi.Thread{
		0: {{ID: "t1", Length: 1, Last: "m1", Folder: "0", Subject: "new", Date: 200}},
		1: {{ID: "t2", Length: 1, Last: "m2", Folder: "0", Subject: "old", Date: 100}},
	}
	f.data["m1"] = []byte(validEml)
	f.data["m2"] = []byte(validEml)
	s := New(f, j, Options{AccountDir: account, Workers: 1, PageSize: 1, Incremental: true, Since: 150})
	sum, err := s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 2)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Found != 1 || sum.Downloaded != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	if _, ok := j.Status("m2"); ok {
		t.Fatal("old message must not be downloaded")
	}
}

func TestFormatETA(t *testing.T) {
	if got := formatETA(0, 10); got != "-" {
		t.Fatalf("zero remaining = %q", got)
	}
	if got := formatETA(10, 0); got != "-" {
		t.Fatalf("zero rate = %q", got)
	}
	if got := formatETA(30, 1); got != "30s" {
		t.Fatalf("seconds = %q", got)
	}
	if got := formatETA(120, 1); got != "2m00s" {
		t.Fatalf("minutes = %q", got)
	}
	if got := formatETA(7200, 1); got != "2h00m" {
		t.Fatalf("hours = %q", got)
	}
}
