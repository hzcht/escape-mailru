package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mexporter/internal/config"
	"mexporter/internal/exporter"
	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
	"mexporter/internal/session"
	"mexporter/internal/tui"
	"mexporter/internal/util"
)

// Version is set at build time via -ldflags.
var Version = "dev"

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
	if fl.status {
		return runStatus(fl)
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
	if fl.audit {
		return runAudit(ctx, cli, nodes, cfg, sess.Email, fl)
	}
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

// loadNodes fetches the folder tree and flattens it in display order.
func loadNodes(ctx context.Context, cli *mailapi.Client) ([]*layout.Node, error) {
	folders, err := cli.Folders(ctx)
	if err != nil {
		return nil, fmt.Errorf("load folders: %w", err)
	}
	roots, _ := layout.BuildTree(folders)
	return layout.Flatten(roots), nil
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
