package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"mexporter/internal/config"
	"mexporter/internal/exporter"
	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
)

// runAudit checks that every message the API reports in the selected folders
// is recorded in the journal and present on disk, without downloading or
// writing anything.
func runAudit(ctx context.Context, cli *mailapi.Client, nodes []*layout.Node, cfg config.Config, email string, fl cliFlags) int {
	ids, err := auditFolderIDs(nodes, cfg, fl)
	if err != nil {
		return fail(err)
	}
	accountDir := filepath.Join(cfg.OutDir, layout.SanitizeName(email, 80))
	var j *journal.Journal
	if journalExists(accountDir) {
		j, err = journal.OpenReadOnly(accountDir, email)
		if err != nil {
			return fail(err)
		}
	}
	svc := exporter.New(cli, j, exporter.Options{
		AccountDir: accountDir,
		Folders:    ids,
		Workers:    cfg.Workers,
		PageSize:   fl.pageSize,
		Logger:     logger,
	})
	rep, err := svc.Audit(ctx, nodes)
	if err != nil {
		if errors.Is(err, mailapi.ErrAuth) {
			return fail(err)
		}
		if !errors.Is(err, context.Canceled) {
			logf("audit stopped: %v", err)
		}
		return exitFor(err)
	}
	if fl.jsonOut {
		out := struct {
			AccountDir string `json:"account_dir"`
			exporter.AuditReport
		}{AccountDir: accountDir, AuditReport: rep}
		raw, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return fail(err)
		}
		fmt.Println(string(raw))
	} else {
		logf("audit: server=%d present=%d missing=%d failed=%d complete=%t",
			rep.Server, rep.Present, rep.Missing, rep.Failed, rep.Complete)
		for _, f := range rep.Folders {
			if f.Server == 0 && f.Error == "" && f.ThreadsFailed == 0 && f.ThreadsPartial == 0 && !f.Truncated {
				continue
			}
			logf("%s: server=%d present=%d missing=%d failed=%d threads_fail=%d threads_partial=%d partial=%t",
				f.Path, f.Server, f.Present, f.Missing, f.Failed,
				f.ThreadsFailed, f.ThreadsPartial, f.Truncated || f.Error != "")
			if f.Error != "" {
				logf("  error: %s", f.Error)
			}
			if len(f.MissingSample) > 0 {
				more := ""
				if f.Missing > len(f.MissingSample) {
					more = fmt.Sprintf(" (+%d more)", f.Missing-len(f.MissingSample))
				}
				logf("  missing: %s%s", strings.Join(f.MissingSample, ", "), more)
			}
		}
	}
	if !rep.Complete {
		return exitFail
	}
	return exitOK
}

// auditFolderIDs selects folders for -audit without the TUI and without saving
// config: -folders, then configured folders, then every folder in the tree.
func auditFolderIDs(nodes []*layout.Node, cfg config.Config, fl cliFlags) ([]string, error) {
	if fl.folderIDs != "" {
		ids := splitIDs(fl.folderIDs)
		valid, unknown := validateFolderIDs(nodes, ids)
		if len(unknown) > 0 {
			return nil, fmt.Errorf("unknown folder id(s): %s", strings.Join(unknown, ", "))
		}
		if len(valid) == 0 {
			return nil, errors.New("no folders selected for audit")
		}
		return valid, nil
	}
	if len(cfg.Folders) > 0 {
		valid, unknown := validateFolderIDs(nodes, cfg.Folders)
		for _, id := range unknown {
			logf("ignoring unknown configured folder id %q", id)
		}
		if len(valid) > 0 {
			return valid, nil
		}
	}
	if len(nodes) == 0 {
		return nil, errors.New("no folders to audit")
	}
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if id := n.ID.String(); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("no folders to audit")
	}
	return ids, nil
}
