package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"mexporter/internal/session"
)

func saveTestSession(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "session.json")
	if err := session.Save(path, session.Session{
		Email: "user",
		Token: "t",
		Cookies: []session.Cookie{
			{Name: "s", Value: "1", Domain: ".mail.ru"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunStatusOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/threads/status/smart" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"status":200,"email":"user","body":{}}`))
	}))
	defer srv.Close()
	sessPath := saveTestSession(t, t.TempDir())

	var code int
	got := captureStdout(t, func() {
		code = run([]string{"-session", sessPath, "-base-url", srv.URL + "/api/v1", "-status", "-json", "-q"})
	})
	if code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(got, `"api_reachable": true`) || !strings.Contains(got, `"email": "user"`) {
		t.Fatalf("status json = %s", got)
	}
}

func TestRunStatusAuthFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status":401,"body":{}}`))
	}))
	defer srv.Close()
	sessPath := saveTestSession(t, t.TempDir())
	if code := run([]string{"-session", sessPath, "-base-url", srv.URL + "/api/v1", "-status", "-q"}); code != exitAuth {
		t.Fatalf("exit = %d, want %d", code, exitAuth)
	}
}

func TestRunStatusMissingSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	if code := run([]string{"-session", path, "-status", "-q"}); code != exitFail {
		t.Fatalf("exit = %d, want %d", code, exitFail)
	}
}
