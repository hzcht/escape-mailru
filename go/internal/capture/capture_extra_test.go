package capture

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"mexporter/internal/cdp"
)

// fakeConn implements devtoolsConn for tests. call decides how each CDP
// command is answered; nil means success with an empty result.
type fakeConn struct {
	mu      sync.Mutex
	calls   []string
	call    func(method string, out any) error
	handler func(method string, params json.RawMessage)
	closed  bool
}

func (f *fakeConn) Call(_ context.Context, method string, _ any, out any) error {
	f.mu.Lock()
	f.calls = append(f.calls, method)
	fn := f.call
	f.mu.Unlock()
	if fn != nil {
		return fn(method, out)
	}
	return nil
}

func (f *fakeConn) SetEventHandler(h func(method string, params json.RawMessage)) {
	f.mu.Lock()
	f.handler = h
	f.mu.Unlock()
}

func (f *fakeConn) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func cookiesResult(cookies []devtoolsCookie) func(string, any) error {
	return func(method string, out any) error {
		if method == "Network.getAllCookies" || method == "Storage.getCookies" {
			raw, _ := json.Marshal(struct {
				Cookies []devtoolsCookie `json:"cookies"`
			}{Cookies: cookies})
			return json.Unmarshal(raw, out)
		}
		return nil
	}
}

func TestBrowserCookiesFallsBackToStorage(t *testing.T) {
	firstErr := errors.New("no such method")
	conn := &fakeConn{call: func(method string, out any) error {
		if method == "Network.getAllCookies" {
			return firstErr
		}
		return cookiesResult([]devtoolsCookie{
			{Name: "s", Value: "1", Domain: ".mail.ru", Path: "/"},
		})(method, out)
	}}
	got, err := browserCookies(context.Background(), conn)
	if err != nil || len(got) != 1 || got[0].Name != "s" {
		t.Fatalf("cookies = %+v, err = %v", got, err)
	}
}

func TestBrowserCookiesErrors(t *testing.T) {
	conn := &fakeConn{call: func(string, any) error { return errors.New("closed") }}
	if _, err := browserCookies(context.Background(), conn); err == nil {
		t.Fatal("expected error when both cookie methods fail")
	}
	conn = &fakeConn{call: cookiesResult([]devtoolsCookie{{Name: "x", Domain: ".example.com"}})}
	if _, err := browserCookies(context.Background(), conn); err == nil || !strings.Contains(err.Error(), "no mail.ru") {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyCaptured(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("access_token") == "good" {
			_, _ = fmt.Fprint(w, `{"status":"ok","email":"canonical@mail.ru","body":{}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":"401","body":{}}`)
	}))
	defer server.Close()
	conn := &fakeConn{call: func(method string, out any) error {
		return cookiesResult([]devtoolsCookie{
			{Name: "s", Value: "1", Domain: ".mail.ru", Path: "/"},
		})(method, out)
	}}
	got, err := verifyCaptured(context.Background(), conn, []string{"bad", "good"}, "csrf", "u@mail.ru", server.URL+"/api/v1/")
	if err != nil {
		t.Fatal(err)
	}
	if got.Email != "canonical@mail.ru" || got.AccessToken != "good" || got.Token != "" || got.CSRFToken != "csrf" {
		t.Fatalf("session = %+v", got)
	}
}

func TestVerifyCapturedAllTokensRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"401","body":{}}`)
	}))
	defer server.Close()
	conn := &fakeConn{call: cookiesResult([]devtoolsCookie{
		{Name: "s", Value: "1", Domain: ".mail.ru", Path: "/"},
	})}
	if _, err := verifyCaptured(context.Background(), conn, []string{"bad"}, "", "u@mail.ru", server.URL+"/api/v1/"); err == nil {
		t.Fatal("expected rejection")
	}
	if _, err := verifyCaptured(context.Background(), conn, nil, "", "u@mail.ru", server.URL+"/api/v1/"); err == nil || !strings.Contains(err.Error(), "no usable access token") {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyCapturedInvalidMailbox(t *testing.T) {
	conn := &fakeConn{call: cookiesResult([]devtoolsCookie{
		{Name: "s", Value: "1", Domain: ".mail.ru", Path: "/"},
	})}
	if _, err := verifyCaptured(context.Background(), conn, []string{"tok"}, "", "", ""); err == nil {
		t.Fatal("empty mailbox should fail validation")
	}
}

// bootstrapServer serves a fake mail UI bootstrap and a working API probe.
func bootstrapServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	page := `<html><script id="sota.config">{"userConfig":{"authCSRFToken":"c","api":[{"method":"/api/v1/user/short","data":{"status":"ok","email":"bootstrap@mail.ru","body":{"token":"` + token + `"}}}]}}</script></html>`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/inbox/" {
			_, _ = io.WriteString(w, page)
			return
		}
		if r.URL.Path == "/api/v1/threads/status/smart" {
			if r.URL.Query().Get("token") == token {
				_, _ = fmt.Fprint(w, `{"status":"ok","email":"probe@mail.ru","body":{}}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"status":"401","body":{}}`)
			return
		}
		http.NotFound(w, r)
	}))
}

func TestVerifyWebCaptured(t *testing.T) {
	server := bootstrapServer(t, "web-token")
	defer server.Close()
	conn := &fakeConn{call: cookiesResult([]devtoolsCookie{
		{Name: "s", Value: "1", Domain: ".mail.ru", Path: "/"},
	})}
	got, err := verifyWebCaptured(context.Background(), conn, server.URL+"/api/v1/")
	if err != nil {
		t.Fatal(err)
	}
	if got.Token != "web-token" || got.Email != "probe@mail.ru" {
		t.Fatalf("session = %+v", got)
	}
}

func TestFinishCaptureSucceedsViaWebBootstrap(t *testing.T) {
	server := bootstrapServer(t, "web-token")
	defer server.Close()
	conn := &fakeConn{call: cookiesResult([]devtoolsCookie{
		{Name: "s", Value: "1", Domain: ".mail.ru", Path: "/"},
	})}
	auth := newCapturedAuth(server.URL+"/api/v1/", nil)
	var out strings.Builder
	got, err := finishCapture(context.Background(), conn, auth, server.URL+"/api/v1/",
		bufio.NewReader(strings.NewReader("")), &out)
	if err != nil {
		t.Fatal(err)
	}
	if got.Token != "web-token" {
		t.Fatalf("session = %+v", got)
	}
}

func TestFinishCaptureReturnsOnCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conn := &fakeConn{call: cookiesResult(nil)}
	auth := newCapturedAuth("", nil)
	_, err := finishCapture(ctx, conn, auth, "", bufio.NewReader(strings.NewReader("")), io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestFinishCaptureTokenPathPromptsForMailbox(t *testing.T) {
	// The web bootstrap is unavailable, so the sniffed legacy token path runs
	// and the mailbox is typed by the user.
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/inbox/" {
			http.Error(w, "no bootstrap", http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("access_token") == "sniffed" {
			_, _ = fmt.Fprint(w, `{"status":"ok","email":"sniffed@mail.ru","body":{}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":"401","body":{}}`)
	}))
	defer apiServer.Close()
	conn := &fakeConn{call: cookiesResult([]devtoolsCookie{
		{Name: "s", Value: "1", Domain: ".mail.ru", Path: "/"},
	})}
	auth := newCapturedAuth(apiServer.URL+"/api/v1/", nil)
	auth.observe(apiServer.URL + "/api/v1/threads/status/smart?access_token=sniffed")
	got, err := finishCapture(context.Background(), conn, auth, apiServer.URL+"/api/v1/",
		bufio.NewReader(strings.NewReader("typed@mail.ru\n")), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "sniffed" || got.Email != "sniffed@mail.ru" {
		t.Fatalf("session = %+v", got)
	}
}

func TestCaptureFailureMessages(t *testing.T) {
	auth := newCapturedAuth("", nil)
	auth.observe("https://e.mail.ru/api/v1/x?access_token=t")
	if err := captureFailure(errors.New("rejected"), auth); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "no captured token") {
		t.Fatalf("err = %v", err)
	}
	if err := captureFailure(nil, auth); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
}

func TestCapturedAuthHelpers(t *testing.T) {
	var logOut strings.Builder
	log := slog.New(slog.NewTextHandler(&logOut, nil))
	auth := newCapturedAuth("https://e.mail.ru/api/v1/", log)
	if auth.apiRequest(":::bad") || auth.apiRequest("https://other.test/api/v1/") {
		t.Fatal("unexpected API match")
	}
	if !auth.apiRequest("https://e.mail.ru/api/v1/threads") || !auth.apiRequest("https://e.mail.ru/api/v1") {
		t.Fatal("API request should match base URL")
	}
	auth.observe("https://e.mail.ru/api/v1/x?access_token=one&email=u@mail.ru&csrf_token=c")
	auth.observe("")
	if host := auth.hostSource("one"); host != "e.mail.ru/api/v1/x" {
		t.Fatalf("hostSource = %q", host)
	}
	if host := auth.hostSource("missing"); host != "unknown source" {
		t.Fatalf("hostSource missing = %q", host)
	}
	if summary := auth.hostSummary(); summary != "e.mail.ru/api/v1/x" {
		t.Fatalf("hostSummary = %q", summary)
	}
	if !strings.Contains(logOut.String(), "access token candidate") {
		t.Fatalf("log = %q", logOut.String())
	}
	if got := guestToken(" ANONYM.guest"); !got {
		t.Fatal("guestToken should be case-insensitive")
	}
	empty := newCapturedAuth("", nil)
	if empty.hostSummary() != "none" {
		t.Fatalf("empty hostSummary = %q", empty.hostSummary())
	}
	if base := newCapturedAuth(":::bad", nil); base.base != nil {
		t.Fatal("invalid base URL should be ignored")
	}
}

type fakeTargets struct {
	targets []cdp.PageTarget
	err     error
}

func (f fakeTargets) PageTargets(context.Context) ([]cdp.PageTarget, error) {
	return f.targets, f.err
}

func TestTargetWatcherAttachesAndStops(t *testing.T) {
	conn := &fakeConn{}
	dials := 0
	w := newTargetWatcher(
		fakeTargets{targets: []cdp.PageTarget{{WebSocketDebuggerURL: "ws://127.0.0.1/1"}}},
		"ws://127.0.0.1/primary",
		newCapturedAuth("", nil),
		func(context.Context, string) (devtoolsConn, error) {
			dials++
			return conn, nil
		},
		5*time.Millisecond,
	)
	deadline := time.Now().Add(time.Second)
	for {
		w.mu.Lock()
		n := len(w.conns)
		w.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watcher did not attach the new target")
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.stop()
	if !conn.closed {
		t.Fatal("stop should close attached connections")
	}
	if dials != 1 {
		t.Fatalf("dials = %d, want 1", dials)
	}
	// Attaching again after stop must be a no-op.
	w.attach(cdp.PageTarget{WebSocketDebuggerURL: "ws://127.0.0.1/2"})
	if dials != 1 {
		t.Fatalf("dial after stop: %d", dials)
	}
}

func TestTargetWatcherDialAndEnableErrors(t *testing.T) {
	w := newTargetWatcher(fakeTargets{}, "", newCapturedAuth("", nil), func(context.Context, string) (devtoolsConn, error) {
		return nil, errors.New("dial failed")
	}, time.Hour)
	w.attach(cdp.PageTarget{WebSocketDebuggerURL: "ws://127.0.0.1/1"})
	w.stop()

	bad := &fakeConn{call: func(string, any) error { return errors.New("enable failed") }}
	w = newTargetWatcher(fakeTargets{}, "", newCapturedAuth("", nil), func(context.Context, string) (devtoolsConn, error) {
		return bad, nil
	}, time.Hour)
	w.attach(cdp.PageTarget{WebSocketDebuggerURL: "ws://127.0.0.1/2"})
	w.stop()
	if !bad.closed {
		t.Fatal("failed Network.enable should close the connection")
	}
}

func TestTargetWatcherListErrorContinues(t *testing.T) {
	w := newTargetWatcher(fakeTargets{err: errors.New("boom")}, "", newCapturedAuth("", nil),
		func(context.Context, string) (devtoolsConn, error) { return &fakeConn{}, nil }, 5*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	w.stop()
}
