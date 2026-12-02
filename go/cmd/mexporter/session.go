package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"mexporter/internal/capture"

	"mexporter/internal/mailapi"

	"mexporter/internal/session"
)

// gateSession checks a fresh session against the API before it is written.
// An explicit rejection blocks the save; any other failure only warns,
// because the capture path has just verified the same session.
func gateSession(fl cliFlags, s session.Session) error {
	ctx, cancel := context.WithTimeout(context.Background(), sessionVerifyTimeout)
	defer cancel()
	cli := mailapi.New(mailapi.Options{
		Email:        s.Email,
		LegacyToken:  s.AccessToken,
		Token:        s.Token,
		CookieHeader: cookieHeaderForBase(s, fl.baseURL),
		BaseURL:      fl.baseURL,
	})
	_, err := cli.Probe(ctx)
	if err == nil {
		return nil
	}
	if errors.Is(err, mailapi.ErrAuth) {
		return fmt.Errorf("the API rejected the session: %w; check the session data or rerun -init-session -force", err)
	}
	logf("session check failed (%v); saving without API verification", err)
	return nil
}

// cookieHeaderForBase sends only cookies that match the API host. An invalid
// or empty base URL keeps the legacy behavior and lets the client report it.
func cookieHeaderForBase(s session.Session, baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" {
		return s.CookieHeader(time.Now())
	}
	return s.CookieHeaderForHost(time.Now(), u.Hostname())
}

// yesNo formats optional secret presence for logs without revealing it.
func yesNo(v string) string {
	if v == "" {
		return "no"
	}
	return "yes"
}

// earliestExpiry formats the soonest mail-cookie expiry, or "-" when unknown.
func earliestExpiry(s session.Session) string {
	if at, ok := session.EarliestExpiry(s); ok {
		return at.Format("2006-01-02")
	}
	return "-"
}

// runRefreshSession updates the web-session token using the stored cookies.
// The mail UI embeds that token into its bootstrap page, so this works without
// opening a browser as long as the cookies are still valid.
func runRefreshSession(fl cliFlags) int {
	sess, err := session.Load(fl.sessionPath)
	if err != nil {
		return fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bootstrap := mailapi.New(mailapi.Options{
		Email:        sess.Email,
		LegacyToken:  sess.AccessToken,
		Token:        sess.Token,
		CookieHeader: cookieHeaderForBase(sess, fl.baseURL),
		BaseURL:      fl.baseURL,
	})
	token, email, err := bootstrap.FetchWebToken(ctx)
	if err != nil {
		return fail(fmt.Errorf("refresh session: %w (the stored cookies may have expired; run -init-session -force)", err))
	}
	if email != "" {
		sess.Email = email
	}
	sess.Token = token

	verify := mailapi.New(mailapi.Options{
		Email:        sess.Email,
		Token:        sess.Token,
		CookieHeader: cookieHeaderForBase(sess, fl.baseURL),
		BaseURL:      fl.baseURL,
	})
	if _, err := verify.Probe(ctx); err != nil {
		return fail(fmt.Errorf("refresh session: the fetched token was rejected: %w", err))
	}
	if err := session.Save(fl.sessionPath, sess); err != nil {
		return fail(err)
	}
	logf("session refreshed: %s (account: %s)", fl.sessionPath, sess.Email)
	return exitOK
}

// bootstrapSession captures the session from a debuggable browser and saves it.
// When the browser cannot be driven automatically it falls back to the manual
// JSON import, so -init-session keeps working without Chrome.
func bootstrapSession(fl cliFlags) error {
	if !fl.force {
		if _, err := os.Stat(fl.sessionPath); err == nil {
			return fmt.Errorf("session file already exists: %s (pass -force to replace it)", fl.sessionPath)
		}
	}
	fmt.Fprintln(os.Stderr, "Session setup (mode 0)")
	fmt.Fprintf(os.Stderr, "Target session file: %s\n", fl.sessionPath)

	r := bufio.NewReader(os.Stdin)
	// Ctrl+C cancels the capture and lets the deferred browser cleanup run.
	// The handler is removed before the manual fallback so its prompts keep the
	// default signal behavior.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	s, err := capture.Capture(ctx, capture.Options{
		LoginURL: fl.loginURL,
		BaseURL:  fl.baseURL,
		In:       r,
		Out:      os.Stderr,
		Logger:   logger,
	})
	stop()
	if err != nil {
		if !errors.Is(err, capture.ErrUnavailable) {
			return err
		}
		logf("automatic capture unavailable: %v", err)
		s, err = manualSession(fl, r)
		if err != nil {
			return err
		}
	}
	if err := gateSession(fl, s); err != nil {
		return err
	}
	if err := session.Save(fl.sessionPath, s); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Session saved: %s (account: %s)\n", fl.sessionPath, s.Email)
	return nil
}

// manualSession opens the login page in the default browser and walks the user
// through importing a session JSON document from a file or pasted input.
func manualSession(fl cliFlags, r *bufio.Reader) (session.Session, error) {
	if fl.loginURL != "" {
		fmt.Fprintf(os.Stderr, "Opening browser: %s\n", fl.loginURL)
		if err := openBrowser(fl.loginURL); err != nil {
			logf("could not open browser automatically: %v", err)
			fmt.Fprintln(os.Stderr, "Open the login URL manually in your browser.")
		}
	}
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "1. Sign in to the mailbox in the browser.")
	fmt.Fprintln(os.Stderr, "2. Export session data as JSON with fields: email, cookies, and token (or access_token for older sessions; add csrf_token if available).")
	fmt.Fprintln(os.Stderr, "3. Save that JSON to a file, or paste it below.")
	fmt.Fprintln(os.Stderr)
	return promptSession(r, os.Stderr)
}

// promptSession reads session JSON from a file path or pasted stdin.
func promptSession(in io.Reader, out io.Writer) (session.Session, error) {
	r := bufio.NewReader(in)
	_, _ = fmt.Fprint(out, "Path to session JSON file (leave empty to paste JSON): ")
	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return session.Session{}, fmt.Errorf("read session input: %w", err)
	}
	path := strings.TrimSpace(line)
	var raw []byte
	if path != "" {
		raw, err = os.ReadFile(path) // #nosec G304 -- path is the operator-supplied session file.
		if err != nil {
			return session.Session{}, fmt.Errorf("read session file: %w", err)
		}
	} else {
		_, _ = fmt.Fprintln(out, "Paste session JSON, then enter a single '.' on a new line:")
		var b strings.Builder
		for {
			l, e := r.ReadString('\n')
			if len(l) > 0 {
				trimmed := strings.TrimRight(l, "\r\n")
				if trimmed == "." {
					break
				}
				b.WriteString(l)
			}
			if e != nil {
				if errors.Is(e, io.EOF) {
					break
				}
				return session.Session{}, fmt.Errorf("read pasted session JSON: %w", e)
			}
		}
		raw = []byte(strings.TrimSpace(b.String()))
	}
	if len(raw) == 0 {
		return session.Session{}, errors.New("session JSON is empty")
	}
	var s session.Session
	if err := json.Unmarshal(raw, &s); err != nil {
		return session.Session{}, fmt.Errorf("parse session JSON: %w", err)
	}
	if err := session.Validate(s, time.Now()); err != nil {
		return session.Session{}, err
	}
	return s, nil
}

// openBrowser tries to open a URL in the default browser.
func openBrowser(url string) error {
	if strings.TrimSpace(url) == "" {
		return errors.New("empty URL")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url) // #nosec G204 -- fixed opener plus the operator-supplied login URL.
	case "darwin":
		cmd = exec.Command("open", url) // #nosec G204 -- fixed opener plus the operator-supplied login URL.
	default:
		cmd = exec.Command("xdg-open", url) // #nosec G204 -- fixed opener plus the operator-supplied login URL.
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap the child on Unix; Windows has no zombie state, but Wait is still
	// the correct way to release process handles.
	go func() { _ = cmd.Wait() }()
	return nil
}
