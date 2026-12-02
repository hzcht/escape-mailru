// Command mexporter exports Mail.ru mailboxes to .eml files.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"mexporter/internal/capture"
	"mexporter/internal/config"
	"mexporter/internal/exporter"
	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
	"mexporter/internal/mbox"
	"mexporter/internal/session"
	"mexporter/internal/tui"
	"mexporter/internal/util"
)

// Version is set at build time via -ldflags.
var Version = "dev"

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

const (
	exitOK       = 0
	exitFail     = 1
	exitAuth     = 2
	exitCanceled = 130

	// sessionVerifyTimeout bounds the API check before a fresh session is saved.
	sessionVerifyTimeout = 30 * time.Second
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run wires the process and maps errors to exit codes.
func run(args []string) int {
	prevLogger := logger
	defer func() { logger = prevLogger }()
	fl, err := parseFlags(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		errorf("FATAL: %v", err)
		return exitFail
	}
	logger = newLogger(os.Stderr, fl.quiet)
	if fl.version {
		fmt.Println("mexporter", Version)
		return exitOK
	}
	if fl.initSession {
		if err := bootstrapSession(fl); err != nil {
			return fail(err)
		}
	}
	if fl.refreshSession {
		return runRefreshSession(fl)
	}
	if fl.verifyHash {
		fl.verify = true
	}
	if fl.verify {
		return runVerify(fl)
	}
	if fl.toMbox {
		return runToMbox(fl)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sess, err := session.Load(fl.sessionPath)
	if err != nil {
		return fail(err)
	}
	logf("session: account=%s, cookies=%d (earliest expiry=%s), token=%s, access_token=%s",
		sess.Email, len(sess.Cookies), earliestExpiry(sess), yesNo(sess.Token), yesNo(sess.AccessToken))
	if warning := session.ExpiryWarning(sess, time.Now()); warning != "" {
		logf("session warning: %s", warning)
	}
	cli := mailapi.New(mailapi.Options{
		Email:        sess.Email,
		LegacyToken:  sess.AccessToken,
		Token:        sess.Token,
		CookieHeader: cookieHeaderForBase(sess, fl.baseURL),
		BaseURL:      fl.baseURL,
	})
	nodes, err := loadNodes(ctx, cli)
	if err != nil {
		return fail(err)
	}
	if fl.listOnly {
		if fl.jsonOut {
			printTreeJSON(nodes)
		} else {
			printTree(nodes)
		}
		return exitOK
	}

	cfg, err := config.Load(fl.configPath)
	if err != nil {
		return fail(err)
	}
	applyFlags(&cfg, fl)
	ids, err := chooseFolders(nodes, cfg, fl, sess.Email)
	if err != nil {
		if errors.Is(err, tui.ErrCanceled) {
			logf("selection canceled")
			return exitCanceled
		}
		return fail(err)
	}
	return execute(ctx, cli, nodes, ids, cfg, sess.Email, fl)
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
	fs.BoolVar(&fl.dryRun, "dry-run", false, "enumerate messages without downloading")
	fs.BoolVar(&fl.verbose, "v", false, "log every downloaded message")
	fs.BoolVar(&fl.quiet, "q", false, "suppress informational log output (fatal errors are still printed)")
	fs.BoolVar(&fl.noTUI, "no-tui", false, "use config folders without the selector")
	fs.BoolVar(&fl.initSession, "init-session", false, "create or replace the session file via guided manual login/import")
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

// loadNodes fetches the folder tree and flattens it in display order.
func loadNodes(ctx context.Context, cli *mailapi.Client) ([]*layout.Node, error) {
	folders, err := cli.Folders(ctx)
	if err != nil {
		return nil, fmt.Errorf("load folders: %w", err)
	}
	roots, _ := layout.BuildTree(folders)
	return layout.Flatten(roots), nil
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

// chooseFolders returns a selection and persists it before the export starts.
func chooseFolders(nodes []*layout.Node, cfg config.Config, fl cliFlags, email string) ([]string, error) {
	var ids []string
	switch {
	case fl.folderIDs != "":
		ids = splitIDs(fl.folderIDs)
		valid, unknown := validateFolderIDs(nodes, ids)
		if len(unknown) > 0 {
			return nil, fmt.Errorf("unknown folder id(s): %s", strings.Join(unknown, ", "))
		}
		ids = valid
	case fl.noTUI:
		valid, unknown := validateFolderIDs(nodes, cfg.Folders)
		for _, id := range unknown {
			logf("ignoring unknown configured folder id %q", id)
		}
		if len(valid) == 0 {
			return nil, errors.New("config has no known folder ids; run the selector or pass -folders")
		}
		return valid, nil
	default:
		selected, err := tui.Run(nodes, cfg.Folders, email)
		if err != nil {
			return nil, err
		}
		ids = selected
		valid, unknown := validateFolderIDs(nodes, ids)
		if len(unknown) > 0 {
			return nil, fmt.Errorf("selector returned unknown folder id(s): %s", strings.Join(unknown, ", "))
		}
		ids = valid
	}
	if len(ids) == 0 {
		return nil, errors.New("no folders selected")
	}
	cfg.Folders = ids
	cfg.Email = email
	if err := config.Save(fl.configPath, cfg, time.Now()); err != nil {
		return nil, fmt.Errorf("save selection: %w", err)
	}
	return ids, nil
}

// validateFolderIDs keeps known ids in input order and reports unknown ones.
func validateFolderIDs(nodes []*layout.Node, ids []string) (valid, unknown []string) {
	known := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		known[n.ID.String()] = true
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if known[id] {
			valid = append(valid, id)
		} else {
			unknown = append(unknown, id)
		}
	}
	return valid, unknown
}

// splitIDs parses a comma-separated folder list.
func splitIDs(raw string) []string {
	var ids []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

// execute opens the journal and runs the exporter.
func execute(ctx context.Context, cli *mailapi.Client, nodes []*layout.Node, ids []string, cfg config.Config, email string, fl cliFlags) (code int) {
	if len(ids) == 0 {
		logf("no folders selected: pass -folders or run the selector")
		return exitFail
	}
	accountDir := filepath.Join(cfg.OutDir, layout.SanitizeName(email, 80))
	since, err := parseTimeFlag(fl.since)
	if err != nil {
		return fail(err)
	}
	until, err := parseTimeFlag(fl.until)
	if err != nil {
		return fail(err)
	}
	if fl.incremental {
		if max := journalMaxDate(accountDir, email); max > since {
			since = max
		}
	}
	opts := exporter.Options{
		AccountDir:    accountDir,
		Folders:       ids,
		Workers:       cfg.Workers,
		Delay:         time.Duration(cfg.DelayMS) * time.Millisecond,
		Limit:         fl.limit,
		PageSize:      fl.pageSize,
		DryRun:        fl.dryRun,
		Verbose:       fl.verbose,
		IgnoreJournal: fl.redownload,
		Since:         since,
		Until:         until,
		From:          fl.from,
		Subject:       fl.subject,
		Incremental:   fl.incremental,
		Logger:        logger,
	}
	if !fl.quiet {
		opts.Progress = os.Stderr
	}

	// Dry-run must not create directories, locks, manifests or a journal.
	if fl.dryRun {
		logf("dry-run mode: enumerating messages without writing anything")
		svc := exporter.New(cli, nil, opts)
		summary, err := svc.Run(ctx, nodes)
		if err != nil {
			logf("dry-run stopped: %v", err)
			return exitFor(err)
		}
		if fl.jsonOut {
			printSummaryJSON(summary, accountDir)
		} else {
			printSummary(summary, accountDir)
		}
		if summary.Partial && !fl.allowPartial {
			return exitFail
		}
		return exitOK
	}

	if err := os.MkdirAll(accountDir, 0o750); err != nil {
		return fail(fmt.Errorf("create output dir: %w", err))
	}
	release, err := acquireLock(accountDir, fl.force)
	if err != nil {
		return fail(err)
	}
	defer release()
	if err := exporter.WriteManifest(accountDir, nodes); err != nil {
		return fail(err)
	}
	j, err := journal.Open(accountDir, email)
	if err != nil {
		return fail(err)
	}
	defer func() {
		if cerr := j.Close(); cerr != nil {
			logf("journal close: %v", cerr)
			if code == exitOK {
				code = exitFail
			}
		}
	}()

	svc := exporter.New(cli, j, opts)
	summary, err := svc.Run(ctx, nodes)
	if err != nil {
		logf("export stopped: %v", err)
		return exitFor(err)
	}
	if fl.jsonOut {
		printSummaryJSON(summary, accountDir)
	} else {
		printSummary(summary, accountDir)
	}
	if summary.Partial && !fl.allowPartial {
		logf("export is partial: %d failed folder(s), %d failed thread(s), %d partial thread(s)",
			summary.FailedFolders, summary.ThreadsFailed, summary.ThreadsPartial)
		logf("fix the cause and rerun, or pass -allow-partial to accept a partial result")
		return exitFail
	}
	return exitOK
}

// fail logs an error and maps it to an exit code. Authentication failures
// get an actionable hint unless the error already carries one.
func fail(err error) int {
	if errors.Is(err, mailapi.ErrAuth) && !hasAuthHint(err) {
		err = fmt.Errorf("%w; run -refresh-session to renew the web-session token, or -init-session -force if the cookies expired", err)
	}
	errorf("FATAL: %v", err)
	return exitFor(err)
}

// hasAuthHint reports whether err already tells the user how to recover.
func hasAuthHint(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "-refresh-session") ||
		strings.Contains(msg, "-init-session") ||
		strings.Contains(msg, "refresh session")
}

// exitFor maps an error to the documented process status.
func exitFor(err error) int {
	switch {
	case errors.Is(err, mailapi.ErrAuth):
		return exitAuth
	case errors.Is(err, context.Canceled):
		return exitCanceled
	default:
		return exitFail
	}
}

// printSummary reports totals and per-folder counters.
func printSummary(s exporter.Summary, accountDir string) {
	logf("done: found=%d downloaded=%d failed=%d skipped=%d", s.Found, s.Downloaded, s.Failed, s.Skipped)
	logf("threads: failed=%d partial=%d | failed folders=%d | partial=%t",
		s.ThreadsFailed, s.ThreadsPartial, s.FailedFolders, s.Partial)
	logf("total size: %s", util.HumanBytes(s.Bytes))
	for _, f := range s.PerFolder {
		if f.Found == 0 && f.Downloaded == 0 && f.Failed == 0 &&
			f.ThreadsFailed == 0 && f.ThreadsPartial == 0 && !f.Partial {
			continue
		}
		logf("%s: found=%d ok=%d fail=%d skip=%d threads_fail=%d threads_partial=%d partial=%t",
			f.Path, f.Found, f.Downloaded, f.Failed, f.Skipped,
			f.ThreadsFailed, f.ThreadsPartial, f.Partial)
	}
	logf("journal: %s", filepath.Join(accountDir, "export-log.jsonl"))
}

// printSummaryJSON writes the run summary to stdout for scripts.
func printSummaryJSON(s exporter.Summary, accountDir string) {
	out := struct {
		AccountDir string `json:"account_dir"`
		exporter.Summary
	}{AccountDir: accountDir, Summary: s}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		logf("encode summary: %v", err)
		return
	}
	fmt.Println(string(raw))
}

// printTreeJSON writes the folder tree to stdout for scripts.
func printTreeJSON(nodes []*layout.Node) {
	type row struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Parent   string `json:"parent"`
		Path     string `json:"path"`
		Messages int    `json:"messages"`
	}
	rows := make([]row, 0, len(nodes))
	for _, n := range nodes {
		rows = append(rows, row{
			ID:       n.ID.String(),
			Name:     n.Name,
			Parent:   n.Parent.String(),
			Path:     n.Path,
			Messages: n.MessagesTotal,
		})
	}
	raw, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		logf("encode tree: %v", err)
		return
	}
	fmt.Println(string(raw))
}

// printTree writes the folder table to stdout.
func printTree(nodes []*layout.Node) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tMESSAGES\tPATH")
	for _, n := range nodes {
		_, _ = fmt.Fprintf(w, "%s\t%d\t%s\n", n.ID, n.MessagesTotal, n.Path)
	}
	if err := w.Flush(); err != nil {
		logf("print tree: %v", err)
	}
}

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

// runToMbox converts downloaded .eml files into per-folder .mbox files without
// contacting the API. It reads the journal and the files already on disk.
func runToMbox(fl cliFlags) int {
	cfg, err := config.Load(fl.configPath)
	if err != nil {
		return fail(err)
	}
	applyFlags(&cfg, fl)
	email := cfg.Email
	if email == "" {
		sess, loadErr := session.Load(fl.sessionPath)
		if loadErr != nil {
			return fail(fmt.Errorf("to-mbox needs an account: set email in config or provide a session file: %w", loadErr))
		}
		email = sess.Email
	}
	accountDir := filepath.Join(cfg.OutDir, layout.SanitizeName(email, 80))
	j, err := journal.OpenReadOnly(accountDir, email)
	if err != nil {
		return fail(err)
	}
	release, err := acquireLock(accountDir, fl.force)
	if err != nil {
		return fail(err)
	}
	defer release()

	selectedFolders := map[string]bool{}
	for _, id := range cfg.Folders {
		selectedFolders[strings.ToLower(strings.TrimSpace(id))] = true
	}

	byFolder := make(map[string][]journal.Entry)
	for _, e := range j.Entries() {
		if e.Status != journal.StatusDownloaded || e.Dest == "" {
			continue
		}
		if len(selectedFolders) > 0 {
			folderID := e.FolderID
			if folderID == "" {
				folderID = e.Folder
			}
			if !selectedFolders[strings.ToLower(folderID)] && !selectedFolders[strings.ToLower(e.Folder)] {
				continue
			}
		}
		byFolder[e.Folder] = append(byFolder[e.Folder], e)
	}
	if len(byFolder) == 0 {
		logf("to-mbox: no downloaded messages in the journal")
		return exitOK
	}
	folders := make([]string, 0, len(byFolder))
	for f := range byFolder {
		folders = append(folders, f)
	}
	sort.Strings(folders)
	total := 0
	usedNames := map[string]bool{}
	for _, folder := range folders {
		list := byFolder[folder]
		sort.SliceStable(list, func(a, b int) bool {
			ta, tb := entryTime(list[a]), entryTime(list[b])
			if !ta.Equal(tb) {
				return ta.Before(tb)
			}
			if list[a].MessageID != list[b].MessageID {
				return list[a].MessageID < list[b].MessageID
			}
			return list[a].Dest < list[b].Dest
		})
		dest := filepath.Join(accountDir, uniqueMboxName(folder, usedNames))
		if err := writeMbox(accountDir, dest, list); err != nil {
			return fail(fmt.Errorf("to-mbox %s: %w", folder, err))
		}
		total += len(list)
		logf("to-mbox: %s -> %s (%d messages)", folder, dest, len(list))
	}
	logf("to-mbox: wrote %d messages into %d mailbox(es)", total, len(folders))
	return exitOK
}

func uniqueMboxName(folder string, used map[string]bool) string {
	base := layout.SanitizeName(folder, 70)
	if base == "" {
		base = "folder"
	}
	for i := 1; ; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		name += ".mbox"
		key := strings.ToLower(name)
		if !used[key] {
			used[key] = true
			return name
		}
	}
}

func entryTime(e journal.Entry) time.Time {
	if e.Date != "" {
		if t, err := time.Parse(time.RFC3339, e.Date); err == nil {
			return t.UTC()
		}
	}
	return time.Unix(0, 0).UTC()
}

// writeMbox writes one folder's messages into an mbox file atomically.
func writeMbox(accountDir, dest string, entries []journal.Entry) error {
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".mbox-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		_ = tmp.Close()
		if !ok {
			_ = os.Remove(name)
		}
	}()
	w := bufio.NewWriter(tmp)
	for _, e := range entries {
		src, err := safeJournalDest(accountDir, e.Dest)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(src) // #nosec G304 -- safeJournalDest proved src stays below the account dir.
		if err != nil {
			return fmt.Errorf("read %s: %w", e.Dest, err)
		}
		if e.Size > 0 && int64(len(raw)) != e.Size {
			return fmt.Errorf("size mismatch for %s: journal=%d file=%d", e.Dest, e.Size, len(raw))
		}
		if e.SHA256 != "" {
			sum := sha256.Sum256(raw)
			got := hex.EncodeToString(sum[:])
			if !strings.EqualFold(got, e.SHA256) {
				return fmt.Errorf("sha256 mismatch for %s: journal=%s file=%s", e.Dest, e.SHA256, got)
			}
		}
		if err := mbox.Write(w, e.Sender, entryTime(e), raw); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, dest); err != nil {
		return err
	}
	ok = true
	syncMboxDir(filepath.Dir(dest))
	return nil
}

func safeJournalDest(accountDir, dest string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(dest))
	if !filepath.IsLocal(clean) {
		return "", fmt.Errorf("unsafe journal dest %q", dest)
	}
	return filepath.Join(accountDir, clean), nil
}

func syncMboxDir(dir string) {
	f, err := os.Open(dir) // #nosec G304 -- dir is the output directory being fsynced.
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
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

// acquireLock prevents two exporters from writing the same account directory.
// The lock carries an owner token, so a release can never remove a lock that
// was taken over by -force. Age alone is not treated as staleness: only an
// explicit -force overrides a lock.
func acquireLock(accountDir string, force bool) (func(), error) {
	path := filepath.Join(accountDir, ".mexporter.lock")
	token, err := lockToken()
	if err != nil {
		return nil, fmt.Errorf("create export lock token: %w", err)
	}
	content := fmt.Sprintf("token=%s\npid=%d\nstarted=%s\n", token, os.Getpid(), time.Now().Format(time.RFC3339))

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- path is the lock file for this output dir.
	if err == nil {
		if _, werr := f.WriteString(content); werr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return nil, fmt.Errorf("write export lock: %w", werr)
		}
		if cerr := f.Close(); cerr != nil {
			_ = os.Remove(path)
			return nil, fmt.Errorf("close export lock: %w", cerr)
		}
		return func() { releaseLock(path, token) }, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create export lock: %w", err)
	}
	if !force {
		lockPID, _ := parseLockPID(path)
		msg := fmt.Sprintf("another exporter is using %s; wait for it to finish or pass -force", accountDir)
		if lockPID > 0 {
			msg = fmt.Sprintf("another exporter (PID %d) is using %s; wait for it or pass -force", lockPID, accountDir)
		}
		return nil, errors.New(msg)
	}
	logf("removing export lock %s because -force was passed", path)
	if rmErr := os.Remove(path); rmErr != nil {
		return nil, fmt.Errorf("remove export lock: %w", rmErr)
	}
	return acquireLock(accountDir, false)
}

// releaseLock removes the lock only when this process still owns it.
func releaseLock(path, token string) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is the lock file for this output dir.
	if err != nil {
		return
	}
	if strings.Contains(string(raw), "token="+token+"\n") {
		_ = os.Remove(path)
	}
}

func lockToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// parseLockPID reads the pid from a lock file.
func parseLockPID(path string) (int, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is the lock file for this output dir.
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		var pid int
		if _, err := fmt.Sscanf(line, "pid=%d", &pid); err == nil {
			return pid, nil
		}
	}
	return 0, errors.New("pid not found in lock file")
}
