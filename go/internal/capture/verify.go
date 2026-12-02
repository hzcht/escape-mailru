package capture

import (
	"context"
	"errors"
	"time"

	"mexporter/internal/cdp"
	"mexporter/internal/mailapi"
	"mexporter/internal/session"
)

func verifyWebCaptured(ctx context.Context, conn *cdp.Conn, baseURL string) (session.Session, error) {
	cookies, err := browserCookies(ctx, conn)
	if err != nil {
		return session.Session{}, err
	}
	candidate := session.Session{Cookies: cookies}
	cookieHeader := candidate.CookieHeader(time.Now())
	ui := mailapi.New(mailapi.Options{CookieHeader: cookieHeader, BaseURL: baseURL})
	token, email, err := ui.FetchWebToken(ctx)
	if err != nil {
		return session.Session{}, err
	}
	candidate.Email = email
	candidate.Token = token
	if err := session.Validate(candidate, time.Now()); err != nil {
		return session.Session{}, err
	}
	verify := mailapi.New(mailapi.Options{
		Email:        candidate.Email,
		Token:        candidate.Token,
		CookieHeader: cookieHeader,
		BaseURL:      baseURL,
	})
	resolved, err := verify.Probe(ctx)
	if err != nil {
		return session.Session{}, err
	}
	if resolved != "" {
		candidate.Email = resolved
	}
	return candidate, nil
}

// verifyCaptured tests every collected token with the browser's current
// cookies. The API's answer is authoritative: a session is returned only when
// it can actually list folders, and its canonical address is used when the API
// reports one.
func verifyCaptured(ctx context.Context, conn *cdp.Conn, tokens []string, csrf, mailbox, baseURL string) (session.Session, error) {
	cookies, err := browserCookies(ctx, conn)
	if err != nil {
		return session.Session{}, err
	}
	var lastErr error
	for _, token := range tokens {
		candidate := session.Session{
			Email:       mailbox,
			AccessToken: token,
			CSRFToken:   csrf,
			Cookies:     cookies,
		}
		if err := session.Validate(candidate, time.Now()); err != nil {
			lastErr = err
			continue
		}
		cli := mailapi.New(mailapi.Options{
			Email:        mailbox,
			LegacyToken:  token,
			CookieHeader: candidate.CookieHeader(time.Now()),
			BaseURL:      baseURL,
		})
		resolved, err := cli.Probe(ctx)
		if err != nil {
			lastErr = err
			continue
		}
		if resolved != "" {
			candidate.Email = resolved
		}
		return candidate, nil
	}
	if lastErr == nil {
		lastErr = errors.New("the browser reported no usable access token")
	}
	return session.Session{}, lastErr
}

// targetWatcher attaches to every page target the browser opens, because a
// sign-in can finish in a new tab while the tab that was launched stays signed
// out. Without this the only tokens seen belong to the guest page.
