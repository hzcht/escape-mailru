// Package capture reads a mail.ru session out of a debuggable browser: it
// watches the browser's own API traffic and validates candidate credentials
// against the mail API before returning them.
package capture

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"mexporter/internal/cdp"

	"mexporter/internal/session"
)

// ErrUnavailable marks a failure that must fall back to manual import. The
// wrapped text explains the reason to the user.
var ErrUnavailable = errors.New("automatic session capture is unavailable")

// Options configures one capture attempt.
type Options struct {
	// LoginURL is opened in the debuggable browser.
	LoginURL string
	// BaseURL is the mail API endpoint; empty means the production one.
	BaseURL string
	// In supplies the user's answers, Out receives prompts.
	In  *bufio.Reader
	Out io.Writer
	// Logger receives diagnostics; nil discards them.
	Logger *slog.Logger
}

const (
	targetTimeout        = 20 * time.Second
	enableTimeout        = 15 * time.Second
	authWaitTimeout      = 120 * time.Second
	pollInterval         = 250 * time.Millisecond
	validateInterval     = 5 * time.Second
	heartbeatInterval    = 30 * time.Second
	sessionVerifyTimeout = 30 * time.Second
	defaultAPIBase       = "https://e.mail.ru/api/v1/"
)

// capturedAuth collects credentials from DevTools network events.
//
// The mail API carries access_token, email and csrf_token in the query string
// of every request, so watching request URLs is enough; nothing has to be read
// out of the browser profile.
//
// A page also issues requests with a guest token (the "anonym." prefix) before
// the user signs in, and the signed-in mailbox uses a different token. Tokens
// are therefore collected instead of remembered first-wins, and the caller
// checks them against the API rather than trusting whichever arrived first.
func Capture(ctx context.Context, opts Options) (session.Session, error) {
	if opts.In == nil {
		opts.In = bufio.NewReader(strings.NewReader(""))
	}
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if err := ctx.Err(); err != nil {
		return session.Session{}, err
	}
	// unavailable reports a failed capture step. A canceled parent context is
	// returned as-is, so the caller aborts instead of falling back to manual
	// import after Ctrl+C.
	unavailable := func(err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w (%v)", ErrUnavailable, err)
	}
	browser, err := cdp.Launch(cdp.LaunchOptions{LoginURL: opts.LoginURL})
	if err != nil {
		return session.Session{}, unavailable(err)
	}
	defer func() { _ = browser.Close() }()

	tctx, tcancel := context.WithTimeout(ctx, targetTimeout)
	wsURL, err := browser.Target(tctx)
	tcancel()
	if err != nil {
		return session.Session{}, unavailable(err)
	}

	dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
	conn, err := cdp.Dial(dctx, wsURL)
	dcancel()
	if err != nil {
		return session.Session{}, unavailable(err)
	}
	defer func() { _ = conn.Close() }()

	auth := newCapturedAuth(opts.BaseURL, opts.Logger)
	conn.SetEventHandler(auth.handle)

	// Sign-in can finish in a new tab; watch every page, not just this one.
	watch := startTargetWatcher(browser, wsURL, auth)
	defer watch.stop()

	// Network must be enabled before the user signs in, otherwise the request
	// that carries the access token has already happened.
	ectx, ecancel := context.WithTimeout(ctx, enableTimeout)
	err = conn.Call(ectx, "Network.enable", nil, nil)
	ecancel()
	if err != nil {
		return session.Session{}, unavailable(err)
	}

	_, _ = fmt.Fprintln(opts.Out, "A browser window with the login page is open.")
	_, _ = fmt.Fprintln(opts.Out, "Sign in to the mailbox, then return here and press Enter.")
	if _, err := opts.In.ReadString('\n'); err != nil && !errors.Is(err, io.EOF) {
		return session.Session{}, fmt.Errorf("read sign-in confirmation: %w", err)
	}
	_, _ = fmt.Fprintf(opts.Out, "Waiting up to %s for the signed-in mailbox traffic...\n", authWaitTimeout)
	return finishCapture(ctx, conn, auth, opts.BaseURL, opts.In, opts.Out)
}

// finishCapture waits for a token, collects cookies and tests the collected
// tokens against the mail API, retrying while the browser finishes signing in.
// The e-mail address is asked for only when it never showed up in the traffic,
// so the common case needs no typing at all.
func finishCapture(ctx context.Context, conn *cdp.Conn, auth *capturedAuth, baseURL string, r *bufio.Reader, out io.Writer) (session.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, authWaitTimeout)
	defer cancel()

	deadline := time.Now().Add(authWaitTimeout)
	mailbox := ""
	askedMailbox := false
	lastAttempt := time.Time{}
	lastWebAttempt := time.Time{}
	lastSignature := ""
	lastWebErr := ""
	lastHeartbeat := time.Now()
	var lastErr error

	for {
		if time.Now().After(deadline) {
			return session.Session{}, captureFailure(lastErr, auth)
		}
		// The web UI bootstrap token works with cookies alone and needs no
		// sniffing, so try it first and independently of captured tokens.
		if time.Since(lastWebAttempt) >= validateInterval {
			lastWebAttempt = time.Now()
			captured, err := verifyWebCaptured(ctx, conn, baseURL)
			if err == nil {
				auth.logf("capture: session verified via web bootstrap")
				return captured, nil
			}
			if msg := err.Error(); msg != lastWebErr {
				lastWebErr = msg
				auth.logf("capture: web session check failed: %v (retrying)", err)
			}
			lastErr = err
		}
		// Rank the candidates once per poll; both the mailbox prompt and the
		// signature check below use the same snapshot.
		tokens := auth.tokens()
		if len(tokens) > 0 && !askedMailbox {
			mailbox = auth.mailbox()
			if mailbox == "" {
				_, _ = fmt.Fprint(out, "Mailbox e-mail (not seen in browser traffic): ")
				line, err := r.ReadString('\n')
				if err != nil && !errors.Is(err, io.EOF) {
					return session.Session{}, fmt.Errorf("read e-mail: %w", err)
				}
				mailbox = strings.TrimSpace(line)
			}
			askedMailbox = true
		}
		// A new token is worth an immediate retry; otherwise wait before
		// repeating a check the API has already rejected.
		signature := ""
		if askedMailbox && mailbox != "" {
			signature = strings.Join(tokens, "\x00")
		}
		if signature != "" && (signature != lastSignature || time.Since(lastAttempt) >= validateInterval) {
			fresh := signature != lastSignature
			lastSignature = signature
			lastAttempt = time.Now()
			captured, err := verifyCaptured(ctx, conn, tokens, auth.csrf(), mailbox, baseURL)
			if err == nil {
				auth.logf("capture: session verified via sniffed token (%s)", auth.hostSource(captured.AccessToken))
				return captured, nil
			}
			lastErr = err
			if fresh {
				auth.logf("capture: token candidate rejected (%v), still waiting for the signed-in one", err)
			}
		}
		if time.Since(lastHeartbeat) >= heartbeatInterval {
			lastHeartbeat = time.Now()
			auth.logf("capture: still waiting for the signed-in mailbox (%s left)", time.Until(deadline).Round(time.Second))
		}
		select {
		case <-ctx.Done():
			// Ctrl+C is not a capture failure: report the cancellation so the
			// caller exits instead of falling back to manual import.
			if errors.Is(ctx.Err(), context.Canceled) {
				return session.Session{}, context.Canceled
			}
			return session.Session{}, captureFailure(lastErr, auth)
		case <-time.After(pollInterval):
		}
	}
}

// captureFailure explains why the browser session could not be captured and
// keeps the error recognizable so the caller can fall back to manual import.
func captureFailure(last error, auth *capturedAuth) error {
	if last != nil {
		return fmt.Errorf("%w (no captured token was accepted by the API: %v; tokens came from %s)",
			ErrUnavailable, last, auth.hostSummary())
	}
	return fmt.Errorf("%w (timed out after %s waiting for the browser to authenticate; tokens came from %s)",
		ErrUnavailable, authWaitTimeout, auth.hostSummary())
}

// verifyWebCaptured builds a session from the browser cookies and the token
// the mail UI embeds into its inbox page. This is the normal path: the API
// authorizes cookie-based sessions with that token, not with access_token.
