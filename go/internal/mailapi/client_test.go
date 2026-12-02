package mailapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testServer(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return New(Options{
		Email:             "user@mail_ru_hosted_domain",
		LegacyToken:       "token",
		CookieHeader:      "s=1; t=2",
		UserAgent:         "test-agent",
		BaseURL:           srv.URL + "/api/v1",
		RetryFirstBackoff: time.Millisecond,
	})
}

func TestIDUnmarshal(t *testing.T) {
	tests := []struct {
		in      string
		want    ID
		wantErr bool
	}{
		{`"42"`, "42", false},
		{`42`, "42", false},
		{`null`, "", false},
		{`""`, "", false},
		{`true`, "", true},
		{`-1`, "", true},
	}
	for _, tt := range tests {
		var v struct {
			ID ID `json:"id"`
		}
		err := json.Unmarshal([]byte(`{"id":`+tt.in+`}`), &v)
		if (err != nil) != tt.wantErr {
			t.Fatalf("%s: err=%v wantErr=%v", tt.in, err, tt.wantErr)
		}
		if !tt.wantErr && v.ID != tt.want {
			t.Fatalf("%s: id=%q want %q", tt.in, v.ID, tt.want)
		}
	}
}

func TestSender(t *testing.T) {
	if got := (Correspondents{}).Sender(); got != "" {
		t.Fatalf("empty sender = %q", got)
	}
	if got := (Correspondents{From: []Correspondent{{Name: "Name", Email: "a@b"}}}).Sender(); got != "Name" {
		t.Fatalf("name sender = %q", got)
	}
	if got := (Correspondents{From: []Correspondent{{Email: "a@b"}}}).Sender(); got != "a@b" {
		t.Fatalf("email sender = %q", got)
	}
}

func TestFoldersAndHeaders(t *testing.T) {
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/threads/status/smart" {
			t.Errorf("path = %s", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("folder") != "0" || q.Get("limit") != "1" || q.Get("access_token") != "token" || q.Get("email") != "user@mail_ru_hosted_domain" {
			t.Errorf("query = %v", q)
		}
		if q.Get("htmlencoded") != "false" || q.Get("_") == "" {
			t.Errorf("common params = %v", q)
		}
		if r.Header.Get("Cookie") != "s=1; t=2" || r.Header.Get("User-Agent") != "test-agent" {
			t.Errorf("headers = %v", r.Header)
		}
		_, _ = w.Write([]byte(`{"status":200,"body":{"folders":[{"id":0,"name":"Inbox"},{"id":"2","name":"child","parent":0}]}}`))
	})
	folders, err := client.Folders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 2 || folders[0].ID != "0" || folders[1].Parent != "0" {
		t.Fatalf("folders = %+v", folders)
	}
}

func TestProbe(t *testing.T) {
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/threads/status/smart" || r.URL.Query().Get("limit") != "1" {
			t.Errorf("request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"status":200,"email":" canonical@example.test ","body":{}}`))
	})
	email, err := client.Probe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if email != "canonical@example.test" {
		t.Fatalf("email = %q", email)
	}
}

func TestProbeRejectsExpiredSession(t *testing.T) {
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":403,"email":"user@mail_ru_hosted_domain","body":"token"}`))
	})
	if _, err := client.Probe(context.Background()); !errors.Is(err, ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestFoldersErrors(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ok","body":{}}`))
		})
		if _, err := c.Folders(context.Background()); err == nil {
			t.Fatal("expected empty error")
		}
	})
	t.Run("bad json", func(t *testing.T) {
		c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{`))
		})
		if _, err := c.Folders(context.Background()); err == nil {
			t.Fatal("expected decode error")
		}
	})
	t.Run("auth envelope", func(t *testing.T) {
		c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"status":"403","body":{}}`))
		})
		if _, err := c.Folders(context.Background()); !errors.Is(err, ErrAuth) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestListPageOrder(t *testing.T) {
	var gotSort string
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotSort = r.URL.Query().Get("sort")
		_, _ = w.Write([]byte(`{"status":"ok","body":{"threads":[{"id":"2:x:0","length":1,"last":"m1"}]}}`))
	})
	body, err := client.ListPage(context.Background(), "0", 50, 50, OrderAsc)
	if err != nil {
		t.Fatal(err)
	}
	if len(body.Threads) != 1 || body.Threads[0].Last != "m1" {
		t.Fatalf("body = %+v", body)
	}
	if !strings.Contains(gotSort, `"order":"asc"`) {
		t.Fatalf("sort = %s", gotSort)
	}
}

func TestThreadMessages(t *testing.T) {
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/threads/thread" || r.URL.Query().Get("id") != "2:x:0" {
			t.Errorf("request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"status":"ok","body":{"messages":[{"id":"m1"},{"id":"m2"}]}}`))
	})
	msgs, err := client.ThreadMessages(context.Background(), "2:x:0")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].ID != "m2" {
		t.Fatalf("messages = %+v", msgs)
	}
}

func TestDownloadTo(t *testing.T) {
	eml := []byte("Delivered-To: user@mail_ru_hosted_domain\r\nSubject: test\r\n\r\nbody\r\n" + strings.Repeat("x", 120))
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/messages/message/download" {
			t.Errorf("path = %s", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("id") != "m1" || q.Get("folder_id") != "0" {
			t.Errorf("query = %v", q)
		}
		_, _ = w.Write(eml)
	})
	var buf bytes.Buffer
	n, sum, err := client.DownloadTo(context.Background(), "m1", "0", &buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), eml) {
		t.Fatal("download bytes changed")
	}
	if n != int64(len(eml)) {
		t.Fatalf("size = %d, want %d", n, len(eml))
	}
	want := sha256.Sum256(eml)
	if sum != hex.EncodeToString(want[:]) {
		t.Fatalf("sha256 = %s, want %x", sum, want)
	}
}

func TestDownloadToRejectsNonEML(t *testing.T) {
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<!doctype html><html><body>sign in</body></html>"))
	})
	var buf bytes.Buffer
	if _, _, err := client.DownloadTo(context.Background(), "m1", "0", &buf); !errors.Is(err, ErrNotEML) {
		t.Fatalf("err = %v, want ErrNotEML", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("rejected payload was written: %q", buf.String())
	}
}

func TestDownloadToEnvelopeError(t *testing.T) {
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":403,"body":{}}`))
	})
	if _, _, err := client.DownloadTo(context.Background(), "m1", "0", &bytes.Buffer{}); !errors.Is(err, ErrAuth) {
		t.Fatalf("err = %v", err)
	}
}

func TestHTTPStatusClassification(t *testing.T) {
	tests := []struct {
		name string
		code int
		body string
		want error
	}{
		{"unauthorized", http.StatusUnauthorized, "", ErrAuth},
		{"forbidden plain", http.StatusForbidden, "forbidden", &APIError{Status: http.StatusForbidden}},
		{"forbidden auth envelope", http.StatusForbidden, `{"status":403,"body":{}}`, ErrAuth},
		{"rate limited", http.StatusTooManyRequests, "", ErrRateLimited},
		{"unavailable", http.StatusServiceUnavailable, "", ErrRateLimited},
		{"server error", http.StatusInternalServerError, "", &APIError{Status: http.StatusInternalServerError}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.code)
				_, _ = w.Write([]byte(tt.body))
			})
			_, err := client.Folders(context.Background())
			if tt.want == ErrAuth || tt.want == ErrRateLimited {
				if !errors.Is(err, tt.want) {
					t.Fatalf("%d: err = %v", tt.code, err)
				}
				return
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != tt.code {
				t.Fatalf("%d: err = %v", tt.code, err)
			}
		})
	}
}

func TestErrorDoesNotLeakToken(t *testing.T) {
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("hijack unsupported")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		// NOERR: closing the socket without a response triggers the transport error.
		_ = conn.Close()
	})
	_, err := client.Folders(context.Background())
	if err == nil {
		t.Fatal("expected transport error")
	}
	if strings.Contains(err.Error(), "token=") {
		t.Fatalf("error leaks the token query: %v", err)
	}
}

func TestRetryTransientHTTP(t *testing.T) {
	var attempts atomic.Int32
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","body":{"folders":[{"id":0,"name":"Inbox"}]}}`))
	})
	folders, err := client.Folders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 1 || attempts.Load() != 3 {
		t.Fatalf("folders=%+v attempts=%d", folders, attempts.Load())
	}
}

func TestRetryRateLimitHeader(t *testing.T) {
	var attempts atomic.Int32
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","body":{"folders":[{"id":0,"name":"Inbox"}]}}`))
	})
	if _, err := client.Folders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d", attempts.Load())
	}
}

func TestRetryAfterParsing(t *testing.T) {
	seconds := &http.Response{Header: http.Header{"Retry-After": {"7"}}}
	if got := retryAfter(seconds); got != 7*time.Second {
		t.Fatalf("seconds = %s", got)
	}
	when := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	date := &http.Response{Header: http.Header{"Retry-After": {when}}}
	if got := retryAfter(date); got < 25*time.Second || got > 31*time.Second {
		t.Fatalf("date = %s", got)
	}
	empty := &http.Response{Header: http.Header{}}
	if got := retryAfter(empty); got != 0 {
		t.Fatalf("empty = %s", got)
	}
}

func TestRetryPauseIsCapped(t *testing.T) {
	if got := retryPause(&RateLimitError{RetryAfter: 999 * time.Hour}, time.Second); got != maxRetryPause {
		t.Fatalf("capped pause = %s, want %s", got, maxRetryPause)
	}
	if got := retryPause(errors.New("boom"), 2*time.Second); got != 2*time.Second {
		t.Fatalf("backoff pause = %s, want 2s", got)
	}
	if got := retryPause(&RateLimitError{RetryAfter: 3 * time.Second}, time.Second); got != 3*time.Second {
		t.Fatalf("retry-after pause = %s, want 3s", got)
	}
	j := jitter(time.Second)
	if j < 800*time.Millisecond || j > 1200*time.Millisecond {
		t.Fatalf("jitter(%s) = %s, want within ±20%%", time.Second, j)
	}
}

func TestNoRetryPermanent4xx(t *testing.T) {
	var attempts atomic.Int32
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("missing"))
	})
	_, err := client.Folders(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || !strings.Contains(apiErr.Body, "missing") {
		t.Fatalf("err = %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d", attempts.Load())
	}
}

func TestLookalikeJSONAndCanceledContext(t *testing.T) {
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","body":{}}`))
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Folders(ctx); err == nil {
		t.Fatal("expected canceled error")
	}
}

func TestBuildURL(t *testing.T) {
	c := New(Options{Email: "e", LegacyToken: "t", BaseURL: "https://example.test/api/"})
	raw := c.buildURL("x", url.Values{"a": {"b"}})
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/api/x" || u.Query().Get("a") != "b" || u.Query().Get("access_token") != "t" {
		t.Fatalf("url = %s", raw)
	}
}

func TestBuildURLPrefersWebToken(t *testing.T) {
	c := New(Options{Email: "e", LegacyToken: "a", Token: "w", BaseURL: "https://example.test/api/"})
	u, err := url.Parse(c.buildURL("x", nil))
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("token") != "w" {
		t.Fatalf("token = %q", u.Query().Get("token"))
	}
	if u.Query().Has("access_token") {
		t.Fatalf("access_token must not be sent next to token: %s", u.RawQuery)
	}
}

func TestFetchWebToken(t *testing.T) {
	const page = `<html><head><script nonce="x" type="application/json" id="sota.config" crossorigin="anonymous">
{"userConfig":{"authCSRFToken":"csrf","api":[{"method":"/api/v1/user/short","data":{"status":"200","email":"user@example.test","body":{"token":"web-token"}}},{"method":"/api/v1/helpers","data":{"status":"200","body":[{"index":5}]}}]}}
</script></head></html>`
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/inbox/" || r.URL.Query().Get("wv") != "1" {
			t.Errorf("request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		if r.Header.Get("Cookie") != "s=1; t=2" {
			t.Errorf("cookie = %q", r.Header.Get("Cookie"))
		}
		_, _ = w.Write([]byte(page))
	})
	token, email, err := client.FetchWebToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "web-token" || email != "user@example.test" {
		t.Fatalf("token = %q, email = %q", token, email)
	}
}

func TestFetchWebTokenRetriesTransientStatus(t *testing.T) {
	var attempts atomic.Int32
	client := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`<script id="sota.config">` +
			`{"userConfig":{"api":[{"method":"/api/v1/user/short","data":{"status":"200","email":"u@example.test","body":{"token":"web-token"}}}]}}` +
			`</script>`))
	})
	token, _, err := client.FetchWebToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "web-token" || attempts.Load() != 2 {
		t.Fatalf("token = %q, attempts = %d", token, attempts.Load())
	}
}

func TestFetchWebTokenErrors(t *testing.T) {
	t.Run("no bootstrap", func(t *testing.T) {
		c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`<html></html>`))
		})
		if _, _, err := c.FetchWebToken(context.Background()); err == nil {
			t.Fatal("expected missing bootstrap error")
		}
	})
	t.Run("no token", func(t *testing.T) {
		c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`<script id="sota.config" type="application/json">{"userConfig":{"api":[{"method":"/api/v1/user/short","data":{"status":"200","body":{}}}]}}</script>`))
		})
		if _, _, err := c.FetchWebToken(context.Background()); err == nil {
			t.Fatal("expected missing token error")
		}
	})
	t.Run("signed out", func(t *testing.T) {
		c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
		if _, _, err := c.FetchWebToken(context.Background()); !errors.Is(err, ErrAuth) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestLooksLikeEml(t *testing.T) {
	tests := []struct {
		data []byte
		want bool
	}{
		{[]byte("short"), false},
		{[]byte("Delivered-To: x\r\n\r\n"), true},
		{[]byte("Return-Path: <x>\r\nSubject: hi\r\n\r\nbody"), true},
		{[]byte("From: x\n\nbody"), true},
		{[]byte("Subject: folded\r\n\tcontinuation\r\n\r\nbody"), true},
		{[]byte("junk\r\nReceived: x\r\n\r\nbody"), false},
		{[]byte("No colon here\r\n\r\nbody"), false},
		{[]byte("From: x\r\nno blank line"), false},
		{[]byte(strings.Repeat("a", 300)), false},
	}
	for _, tt := range tests {
		if got := LooksLikeEml(tt.data); got != tt.want {
			t.Fatalf("LooksLikeEml(%q) = %v, want %v", tt.data, got, tt.want)
		}
	}
}

func TestAPIErrorString(t *testing.T) {
	err := &APIError{Status: 500, Body: "bad"}
	if !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("error = %q", err.Error())
	}
}

func TestClassifyEnvelope(t *testing.T) {
	tests := []struct {
		status flexString
		kind   string
	}{
		{"", "ok"},
		{"ok", "ok"},
		{"200", "ok"},
		{"401", "auth"},
		{"403", "auth"},
		{"429", "rate"},
		{"503", "rate"},
		{"500", "api"},
		{"oops", "api"},
	}
	for _, tt := range tests {
		err := classifyEnvelope(tt.status)
		switch tt.kind {
		case "ok":
			if err != nil {
				t.Fatalf("%q: err = %v", tt.status, err)
			}
		case "auth":
			if !errors.Is(err, ErrAuth) {
				t.Fatalf("%q: err = %v", tt.status, err)
			}
		case "rate":
			var limited *RateLimitError
			if !errors.As(err, &limited) {
				t.Fatalf("%q: err = %v", tt.status, err)
			}
		case "api":
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status < 400 {
				t.Fatalf("%q: err = %v", tt.status, err)
			}
		}
	}
}

func TestJitter(t *testing.T) {
	if got := jitter(0); got != 0 {
		t.Fatalf("jitter(0) = %s", got)
	}
	if got := jitter(time.Nanosecond); got != time.Nanosecond {
		t.Fatalf("jitter(1ns) = %s", got)
	}
	const pause = time.Second
	for i := 0; i < 20; i++ {
		if got := jitter(pause); got < 800*time.Millisecond || got > 1200*time.Millisecond {
			t.Fatalf("jitter(1s) = %s", got)
		}
	}
}
