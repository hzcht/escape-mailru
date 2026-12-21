package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"mexporter/internal/mailapi"
	"mexporter/internal/session"
)

// statusReport is the machine-readable output of -status.
type statusReport struct {
	SessionPath    string `json:"session_path"`
	Email          string `json:"email"`
	Cookies        int    `json:"cookies"`
	EarliestExpiry string `json:"earliest_expiry,omitempty"`
	ExpiryWarning  string `json:"expiry_warning,omitempty"`
	HasToken       bool   `json:"has_token"`
	HasAccessToken bool   `json:"has_access_token"`
	APIReachable   bool   `json:"api_reachable"`
	APIEmail       string `json:"api_email,omitempty"`
	APIError       string `json:"api_error,omitempty"`
}

// runStatus checks the stored session and probes the API without exporting
// anything. Authentication failures exit with the session exit code.
func runStatus(fl cliFlags) int {
	sess, err := session.Load(fl.sessionPath)
	if err != nil {
		return fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	probeCtx, cancel := context.WithTimeout(ctx, sessionVerifyTimeout)
	defer cancel()
	cli := mailapi.New(mailapi.Options{
		Email:        sess.Email,
		LegacyToken:  sess.AccessToken,
		Token:        sess.Token,
		CookieHeader: cookieHeaderForBase(sess, fl.baseURL),
		BaseURL:      fl.baseURL,
	})
	apiEmail, probeErr := cli.Probe(probeCtx)
	rep := statusReport{
		SessionPath:    fl.sessionPath,
		Email:          sess.Email,
		Cookies:        len(sess.Cookies),
		EarliestExpiry: expiryRFC3339(sess),
		ExpiryWarning:  session.ExpiryWarning(sess, time.Now()),
		HasToken:       sess.Token != "",
		HasAccessToken: sess.AccessToken != "",
		APIReachable:   probeErr == nil,
		APIEmail:       apiEmail,
	}
	if probeErr != nil {
		rep.APIError = probeErr.Error()
	}
	if fl.jsonOut {
		raw, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return fail(err)
		}
		fmt.Println(string(raw))
	} else {
		logf("status: session=%s account=%s", rep.SessionPath, rep.Email)
		logf("session: cookies=%d (earliest expiry=%s), token=%s, access_token=%s",
			rep.Cookies, expiryOrDash(rep.EarliestExpiry), yesNo(sess.Token), yesNo(sess.AccessToken))
		if rep.ExpiryWarning != "" {
			logf("session warning: %s", rep.ExpiryWarning)
		}
		if probeErr == nil {
			if rep.APIEmail != "" && rep.APIEmail != rep.Email {
				logf("api: ok (resolved account=%s)", rep.APIEmail)
			} else {
				logf("api: ok")
			}
		}
	}
	if probeErr != nil {
		return fail(fmt.Errorf("api check: %w", probeErr))
	}
	return exitOK
}

// expiryRFC3339 formats the earliest mail-cookie expiry, or "" when unknown.
func expiryRFC3339(s session.Session) string {
	if at, ok := session.EarliestExpiry(s); ok {
		return at.Format(time.RFC3339)
	}
	return ""
}

// expiryOrDash renders an empty expiry as "-".
func expiryOrDash(v string) string {
	if v == "" {
		return "-"
	}
	return v
}
