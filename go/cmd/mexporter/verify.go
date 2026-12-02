package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mexporter/internal/config"

	"mexporter/internal/journal"
	"mexporter/internal/layout"

	"mexporter/internal/session"
)

// runVerify checks the journal against files without contacting the API.
func runVerify(fl cliFlags) int {
	cfg, err := config.Load(fl.configPath)
	if err != nil {
		return fail(err)
	}
	applyFlags(&cfg, fl)
	email := cfg.Email
	if email == "" {
		sess, loadErr := session.Load(fl.sessionPath)
		if loadErr != nil {
			return fail(fmt.Errorf("verify needs an account: set email in config or provide a session file: %w", loadErr))
		}
		email = sess.Email
	}
	accountDir := filepath.Join(cfg.OutDir, layout.SanitizeName(email, 80))
	if _, err := os.Stat(accountDir); err != nil {
		return fail(fmt.Errorf("verify: account directory: %w", err))
	}
	if !journalExists(accountDir) {
		return fail(fmt.Errorf("verify: no journal in %s", accountDir))
	}
	j, err := journal.OpenReadOnly(accountDir, email)
	if err != nil {
		return fail(err)
	}
	rep, err := j.Verify(accountDir, fl.verifyHash)
	if err != nil {
		return fail(err)
	}
	if fl.jsonOut {
		raw, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return fail(err)
		}
		fmt.Println(string(raw))
	} else {
		logf("verify: total=%d ok=%d missing=%d size=%d hash=%d no-hash=%d unsafe=%d unreadable=%d",
			rep.Total, rep.OK, rep.Missing, rep.SizeMismatch, rep.HashMismatch, rep.NoHash, rep.Unsafe, rep.Unreadable)
		for _, issue := range rep.Issues {
			logf("  %s %s: %s %s", issue.MessageID, issue.Kind, issue.Dest, issue.Detail)
		}
		if rep.Truncated {
			logf("  issue list truncated; fix the first problems and rerun")
		}
	}
	if rep.Missing+rep.SizeMismatch+rep.HashMismatch+rep.Unsafe+rep.Unreadable > 0 {
		return exitFail
	}
	return exitOK
}

func journalExists(accountDir string) bool {
	for _, name := range []string{"export-log.jsonl", "export-log.json"} {
		if _, err := os.Stat(filepath.Join(accountDir, name)); err == nil {
			return true
		}
	}
	return false
}

// parseTimeFlag parses an RFC3339 time flag into unix seconds. An empty value
// means "no bound".
func parseTimeFlag(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0, fmt.Errorf("invalid time %q: %w", s, err)
	}
	return t.Unix(), nil
}

// journalMaxDate returns the latest downloaded message date from the journal,
// or 0 when the journal is absent or has no dated entries.
func journalMaxDate(accountDir, email string) int64 {
	j, err := journal.OpenReadOnly(accountDir, email)
	if err != nil {
		return 0
	}
	if max, ok := j.MaxDateUnix(); ok {
		return max
	}
	return 0
}
