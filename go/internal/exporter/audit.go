package exporter

import (
	"context"
	"errors"

	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
)

// auditMissingSample caps the number of missing message ids listed per folder.
const auditMissingSample = 10

// AuditFolder reports how many messages the server lists for one folder and how
// many of them are recorded in the journal and present on disk.
type AuditFolder struct {
	FolderID       string   `json:"folder_id"`
	Path           string   `json:"path"`
	Server         int      `json:"server"`
	Present        int      `json:"present"`
	Missing        int      `json:"missing"`
	Failed         int      `json:"failed"`
	ThreadsFailed  int      `json:"threads_failed,omitempty"`
	ThreadsPartial int      `json:"threads_partial,omitempty"`
	Truncated      bool     `json:"truncated,omitempty"`
	Error          string   `json:"error,omitempty"`
	MissingSample  []string `json:"missing_sample,omitempty"`
}

// AuditReport summarizes a backup completeness check. Complete is false when
// any message is missing or the enumeration itself was partial.
type AuditReport struct {
	Server        int           `json:"server"`
	Present       int           `json:"present"`
	Missing       int           `json:"missing"`
	Failed        int           `json:"failed"`
	FailedFolders int           `json:"failed_folders"`
	Complete      bool          `json:"complete"`
	Folders       []AuditFolder `json:"folders"`
}

// Audit enumerates the selected folders through the API without downloading
// anything and checks every message against the journal and existing files.
// Date and text filters are ignored: a completeness check compares the whole
// folder. A nil journal is allowed and reports every server message as missing.
func (s *Service) Audit(ctx context.Context, nodes []*layout.Node) (AuditReport, error) {
	// Audit never writes files, manifests, journal entries or the thread cache.
	s.opts.DryRun = true
	s.opts.Since, s.opts.Until, s.opts.From, s.opts.Subject = 0, 0, "", ""

	selected := s.selectedSet()
	rep := AuditReport{}
	for _, node := range nodes {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if len(selected) > 0 && !selected[node.ID.String()] {
			continue
		}
		fs, err := s.auditFolder(ctx, node)
		rep.Folders = append(rep.Folders, fs)
		rep.Server += fs.Server
		rep.Present += fs.Present
		rep.Missing += fs.Missing
		rep.Failed += fs.Failed
		if err != nil {
			if errors.Is(err, mailapi.ErrAuth) || errors.Is(err, context.Canceled) {
				rep.FailedFolders++
				return rep, err
			}
			rep.FailedFolders++
			rep.Folders[len(rep.Folders)-1].Error = err.Error()
			s.logf("folder %q: %v", node.Path, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return rep, err
	}
	rep.Complete = rep.Missing == 0 && rep.Failed == 0 && rep.FailedFolders == 0
	if rep.Complete {
		for _, f := range rep.Folders {
			if f.ThreadsFailed > 0 || f.ThreadsPartial > 0 || f.Truncated {
				rep.Complete = false
				break
			}
		}
	}
	return rep, nil
}

// auditFolder checks one folder using the same ascending enumeration as an
// export, without writing or downloading anything.
func (s *Service) auditFolder(ctx context.Context, node *layout.Node) (AuditFolder, error) {
	out := AuditFolder{FolderID: node.ID.String(), Path: node.Path}
	pending := newPendingCache(s.opts.AccountDir, s.journal, false)
	stats, enumErr := s.enumerateFolder(ctx, node, func(j job) error {
		out.Server++
		if pending.exists(j) {
			out.Present++
			return nil
		}
		out.Missing++
		if s.journal != nil {
			if e, ok := s.journal.Status(j.messageID); ok && e.Status == journal.StatusFailed {
				out.Failed++
			}
		}
		if len(out.MissingSample) < auditMissingSample {
			out.MissingSample = append(out.MissingSample, j.messageID)
		}
		return nil
	})
	out.ThreadsFailed = stats.ThreadsFailed
	out.ThreadsPartial = stats.ThreadsPartial
	out.Truncated = stats.Truncated
	if enumErr != nil && !errors.Is(enumErr, errLimitReached) {
		return out, enumErr
	}
	return out, nil
}
