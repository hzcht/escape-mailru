package exporter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
)

const (
	httpEmlOne   = "Delivered-To: user@example.com\r\nSubject: one\r\n\r\nbody one\r\n"
	httpEmlTwo   = "Delivered-To: user@example.com\r\nSubject: two\r\n\r\nbody two\r\n"
	httpEmlThree = "Delivered-To: user@example.com\r\nSubject: three\r\n\r\nbody three\r\n"
)

// httpMail serves the subset of the mail API that the exporter uses.
type httpMail struct {
	mu           sync.Mutex
	threads      []mailapi.Thread
	messages     map[string][]mailapi.Message
	eml          map[string]string
	requireToken string
	downloads    int
	expansions   int
	listCalls    int
	failListOnce bool
	htmlDownload bool
	lastQuery    string
}

func newHTTPMail() *httpMail {
	return &httpMail{
		threads: []mailapi.Thread{
			{ID: "t1", Length: 2, Last: "m2", Folder: "0", Subject: "thread", Date: 100},
			{ID: "t2", Length: 1, Last: "m3", Folder: "0", Subject: "single", Date: 300},
		},
		messages: map[string][]mailapi.Message{
			"t1": {
				{ID: "m1", Subject: "one", Date: 100, Folder: "0"},
				{ID: "m2", Subject: "two", Date: 200, Folder: "0"},
			},
		},
		eml: map[string]string{
			"m1": httpEmlOne,
			"m2": httpEmlTwo,
			"m3": httpEmlThree,
		},
		requireToken: "web-token",
	}
}

func (h *httpMail) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch r.URL.Path {
	case "/threads/status/smart":
		h.mu.Lock()
		h.listCalls++
		h.lastQuery = r.URL.RawQuery
		limited := h.failListOnce
		h.failListOnce = false
		h.mu.Unlock()
		if limited {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if q.Get("token") != h.requireToken || q.Get("email") != "user@example.com" {
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		if got := q.Get("sort"); got != `{"type":"date","order":"asc"}` {
			http.Error(w, "unexpected order: "+got, http.StatusBadRequest)
			return
		}
		var body mailapi.ListBody
		if q.Get("offset") == "0" {
			body.Threads = h.threads
			body.ThreadsTotal = len(h.threads)
		}
		writeEnvelope(w, body)
	case "/threads/thread":
		h.mu.Lock()
		h.expansions++
		h.mu.Unlock()
		writeEnvelope(w, map[string]any{"messages": h.messages[q.Get("id")]})
	case "/messages/message/download":
		h.mu.Lock()
		h.downloads++
		html := h.htmlDownload
		h.mu.Unlock()
		if html {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!doctype html><html><body>sign in</body></html>"))
			return
		}
		data, ok := h.eml[q.Get("id")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(data))
	default:
		http.NotFound(w, r)
	}
}

func writeEnvelope(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "body": body})
}

func newHTTPClient(t *testing.T, url string) *mailapi.Client {
	t.Helper()
	return mailapi.New(mailapi.Options{
		Email:             "user@example.com",
		Token:             "web-token",
		CookieHeader:      "sid=test",
		BaseURL:           url,
		RetryFirstBackoff: time.Millisecond,
	})
}

func TestHTTPExportAndResume(t *testing.T) {
	account := t.TempDir()
	fake := newHTTPMail()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	client := newHTTPClient(t, srv.URL)
	ctx := context.Background()
	nodes := []*layout.Node{node("0", "Inbox", 3)}

	j, err := journal.Open(filepath.Join(account, "journal"), "user@example.com")
	if err != nil {
		t.Fatal(err)
	}
	sum, err := New(client, j, Options{
		AccountDir: account, Workers: 2, PageSize: 2, RetryFirstBackoff: time.Millisecond,
	}).Run(ctx, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Found != 3 || sum.Downloaded != 3 || sum.Failed != 0 {
		t.Fatalf("summary = %+v", sum)
	}

	files, err := filepath.Glob(filepath.Join(account, "Inbox", "*.eml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("files = %v", files)
	}
	got := map[string]bool{}
	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		got[string(raw)] = true
	}
	for id, want := range fake.eml {
		if !got[want] {
			t.Fatalf("message %s bytes changed or missing", id)
		}
	}

	fake.mu.Lock()
	query := fake.lastQuery
	downloads := fake.downloads
	expansions := fake.expansions
	fake.mu.Unlock()
	if !strings.Contains(query, "token=web-token") || !strings.Contains(query, "email=user%40example.com") {
		t.Fatalf("list query lacks credentials: %s", query)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	// Resume: nothing is downloaded or expanded again.
	j2, err := journal.Open(filepath.Join(account, "journal"), "user@example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j2.Close() }()
	sum2, err := New(client, j2, Options{
		AccountDir: account, Workers: 2, PageSize: 2, RetryFirstBackoff: time.Millisecond,
	}).Run(ctx, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if sum2.Downloaded != 0 || sum2.Skipped != 3 {
		t.Fatalf("resume summary = %+v", sum2)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.downloads != downloads {
		t.Fatalf("resume downloaded %d more files", fake.downloads-downloads)
	}
	if fake.expansions != expansions {
		t.Fatalf("resume expanded the thread again: %d -> %d", expansions, fake.expansions)
	}
}

func TestHTTPAuthStopsRunWithoutJournaling(t *testing.T) {
	account := t.TempDir()
	fake := newHTTPMail()
	fake.requireToken = "rotated-token"
	srv := httptest.NewServer(fake)
	defer srv.Close()

	j, err := journal.Open(filepath.Join(account, "journal"), "user@example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	s := New(newHTTPClient(t, srv.URL), j, Options{AccountDir: account, Workers: 1, PageSize: 2})
	if _, err := s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 3)}); !errors.Is(err, mailapi.ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
	if entries := j.Entries(); len(entries) != 0 {
		t.Fatalf("auth failure was journaled: %+v", entries)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.downloads != 0 {
		t.Fatalf("downloads after auth failure = %d", fake.downloads)
	}
}

func TestHTTPRateLimitIsRetried(t *testing.T) {
	account := t.TempDir()
	fake := newHTTPMail()
	fake.failListOnce = true
	srv := httptest.NewServer(fake)
	defer srv.Close()

	j, err := journal.Open(filepath.Join(account, "journal"), "user@example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	sum, err := New(newHTTPClient(t, srv.URL), j, Options{
		AccountDir: account, Workers: 1, PageSize: 2, RetryFirstBackoff: time.Millisecond,
	}).Run(context.Background(), []*layout.Node{node("0", "Inbox", 3)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Downloaded != 3 {
		t.Fatalf("summary = %+v", sum)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.listCalls < 2 {
		t.Fatalf("list calls = %d, want a retry", fake.listCalls)
	}
}

func TestHTTPNonEmlPayloadFailsDownloads(t *testing.T) {
	account := t.TempDir()
	fake := newHTTPMail()
	fake.htmlDownload = true
	srv := httptest.NewServer(fake)
	defer srv.Close()

	j, err := journal.Open(filepath.Join(account, "journal"), "user@example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	sum, err := New(newHTTPClient(t, srv.URL), j, Options{
		AccountDir: account, Workers: 1, PageSize: 2, RetryFirstBackoff: time.Millisecond,
	}).Run(context.Background(), []*layout.Node{node("0", "Inbox", 3)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Downloaded != 0 || sum.Failed != 3 {
		t.Fatalf("summary = %+v", sum)
	}
	if files, _ := filepath.Glob(filepath.Join(account, "Inbox", "*.eml")); len(files) != 0 {
		t.Fatalf("non-eml payload was written: %v", files)
	}
	for _, e := range j.Entries() {
		if e.Status != journal.StatusFailed {
			t.Fatalf("journal entry = %+v", e)
		}
	}
}
