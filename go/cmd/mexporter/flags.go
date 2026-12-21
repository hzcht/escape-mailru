package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"mexporter/internal/config"
)

type cliFlags struct {
	sessionPath    string
	configPath     string
	outDir         string
	folderIDs      string
	workers        int
	limit          int
	pageSize       int
	delay          time.Duration
	listOnly       bool
	status         bool
	audit          bool
	dryRun         bool
	verbose        bool
	quiet          bool
	noTUI          bool
	initSession    bool
	refreshSession bool
	loginURL       string
	baseURL        string
	verify         bool
	verifyHash     bool
	jsonOut        bool
	allowPartial   bool
	force          bool
	redownload     bool
	output         string
	version        bool
	since          string
	until          string
	from           string
	subject        string
	incremental    bool
	toMbox         bool
}

// parseFlags defines the command line surface.
func parseFlags(args []string) (cliFlags, error) {
	var fl cliFlags
	fs := newFlagSet(&fl)
	if err := fs.Parse(args); err != nil {
		return cliFlags{}, err
	}
	if fl.output != "" && fl.outDir != "" && fl.output != fl.outDir {
		return cliFlags{}, errors.New("-out and -output are aliases; pass only one")
	}
	if fl.output != "" {
		fl.outDir = fl.output
	}
	if err := applyEnvOverrides(&fl, fs); err != nil {
		return cliFlags{}, err
	}
	return fl, nil
}

// applyEnvOverrides fills flags that were not set on the command line from
// environment variables. Explicit flags always win; env beats the built-in
// defaults so the tool is usable from CI and containers.
func applyEnvOverrides(fl *cliFlags, fs *flag.FlagSet) error {
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	if !set["out"] && !set["output"] {
		if v := os.Getenv("MEXPORTER_OUT"); v != "" {
			fl.outDir = v
		}
	}
	if !set["folders"] {
		if v := os.Getenv("MEXPORTER_FOLDERS"); v != "" {
			fl.folderIDs = v
		}
	}
	if !set["delay"] {
		if v := os.Getenv("MEXPORTER_DELAY"); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				return fmt.Errorf("MEXPORTER_DELAY=%q: invalid duration", v)
			}
			fl.delay = d
		}
	}
	for _, kv := range []struct {
		name string
		env  string
		dst  *int
	}{
		{"workers", "MEXPORTER_WORKERS", &fl.workers},
		{"limit", "MEXPORTER_LIMIT", &fl.limit},
		{"page-size", "MEXPORTER_PAGE_SIZE", &fl.pageSize},
	} {
		if set[kv.name] {
			continue
		}
		v := os.Getenv(kv.env)
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%s=%q: invalid integer", kv.env, v)
		}
		*kv.dst = n
	}
	return nil
}

// newFlagSet defines every command line flag. Parsing is separate so that
// documentation tests can enumerate the surface without running the CLI.
func newFlagSet(fl *cliFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("mexporter", flag.ContinueOnError)
	fs.StringVar(&fl.sessionPath, "session", "session/session.json", "session file with cookies and a web or legacy token")
	fs.StringVar(&fl.configPath, "config", "mexporter.json", "config file with the folder selection")
	fs.StringVar(&fl.outDir, "out", "", "output root (default: config or mail-export)")
	fs.StringVar(&fl.folderIDs, "folders", "", "comma-separated folder ids; skips the TUI")
	fs.IntVar(&fl.workers, "workers", 0, "parallel downloads (default: config)")
	fs.IntVar(&fl.limit, "limit", 0, "max messages in this run (0 = no limit)")
	fs.IntVar(&fl.pageSize, "page-size", 50, "threads per API page")
	fs.DurationVar(&fl.delay, "delay", 0, "pause per worker (default: config)")
	fs.BoolVar(&fl.listOnly, "list", false, "print the folder tree and exit")
	fs.BoolVar(&fl.status, "status", false, "check the session and API access, print status and exit")
	fs.BoolVar(&fl.audit, "audit", false, "check that every server message is in the journal and on disk without downloading")
	fs.BoolVar(&fl.dryRun, "dry-run", false, "enumerate messages without downloading")
	fs.BoolVar(&fl.verbose, "v", false, "log every downloaded message")
	fs.BoolVar(&fl.quiet, "q", false, "suppress informational log output (fatal errors are still printed)")
	fs.BoolVar(&fl.noTUI, "no-tui", false, "use config folders without the selector")
	fs.BoolVar(&fl.initSession, "init-session", false, "create or replace the session file via browser capture (manual JSON import as fallback)")
	fs.BoolVar(&fl.refreshSession, "refresh-session", false, "refresh the web-session token from the mail UI using the stored cookies")
	fs.BoolVar(&fl.redownload, "redownload", false, "redownload all messages regardless of journal")
	fs.StringVar(&fl.since, "since", "", "export messages dated at or after this RFC3339 time")
	fs.StringVar(&fl.until, "until", "", "export messages dated at or before this RFC3339 time")
	fs.StringVar(&fl.from, "from", "", "export messages from a sender matching this substring")
	fs.StringVar(&fl.subject, "subject", "", "export messages whose subject matches this substring")
	fs.BoolVar(&fl.incremental, "incremental", false, "export only messages newer than the journal's latest date")
	fs.BoolVar(&fl.toMbox, "to-mbox", false, "convert downloaded .eml files into per-folder .mbox files and exit")
	fs.StringVar(&fl.output, "output", "", "alias for -out")
	fs.StringVar(&fl.loginURL, "login-url", "https://e.mail.ru/", "URL to open in browser during -init-session")
	fs.StringVar(&fl.baseURL, "base-url", "", "mail API base URL (default: https://e.mail.ru/api/v1/)")
	fs.BoolVar(&fl.verify, "verify", false, "check the journal against existing files and exit")
	fs.BoolVar(&fl.verifyHash, "verify-hash", false, "verify file SHA-256 too (implies -verify)")
	fs.BoolVar(&fl.jsonOut, "json", false, "write machine-readable JSON to stdout")
	fs.BoolVar(&fl.allowPartial, "allow-partial", false, "exit 0 even when some folders or threads failed")
	fs.BoolVar(&fl.force, "force", false, "replace an existing session or stale lock")
	fs.BoolVar(&fl.version, "version", false, "print version and exit")
	return fs
}

// applyFlags lets explicit flags override persisted defaults.
func applyFlags(cfg *config.Config, fl cliFlags) {
	if fl.output != "" {
		cfg.OutDir = fl.output
	}
	if fl.outDir != "" {
		cfg.OutDir = fl.outDir
	}
	if fl.workers > 0 {
		cfg.Workers = fl.workers
	}
	if fl.delay > 0 {
		cfg.DelayMS = int(fl.delay / time.Millisecond)
	}
	cfg.Normalize()
}
