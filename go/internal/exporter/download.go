package exporter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mexporter/internal/fsutil"
	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
)

type downloadResult struct {
	downloaded int
	failed     int
	bytes      int64
}

// worker downloads one message and updates counters and the journal.
func (s *Service) worker(ctx context.Context, j job, res *downloadResult, mu *sync.Mutex, fail func(error)) {
	if ctx.Err() != nil {
		return
	}
	if err := s.waitRateLimit(ctx); err != nil {
		return
	}
	if err := s.limiter.acquire(ctx); err != nil {
		return
	}
	rel, size, sum, err := s.downloadJob(ctx, j)
	s.limiter.release()
	if err != nil {
		var limited *mailapi.RateLimitError
		if errors.As(err, &limited) {
			if limit, changed := s.limiter.onRateLimit(); changed {
				s.logf("rate limited: download concurrency reduced to %d", limit)
			}
			s.pauseRateLimit(ctx, limited.RetryAfter)
		}
		// Cancellation and auth failures are run-level events, not message
		// failures: do not journal them as broken downloads.
		if errors.Is(err, mailapi.ErrAuth) || errors.Is(err, context.Canceled) {
			fail(err)
			return
		}
		if jerr := s.recordFailure(ctx, j, rel, err); jerr != nil {
			fail(fmt.Errorf("%w: %v", ErrJournal, jerr))
			return
		}
		mu.Lock()
		res.failed++
		mu.Unlock()
		s.failed.Add(1)
		s.logf("FAILED %s: %v", j.messageID, err)
	} else {
		if limit, changed := s.limiter.onSuccess(); changed {
			s.logf("download concurrency restored to %d", limit)
		}
		if jerr := s.recordSuccess(ctx, j, rel, size, sum); jerr != nil {
			fail(fmt.Errorf("%w: %v", ErrJournal, jerr))
			return
		}
		mu.Lock()
		res.downloaded++
		res.bytes += size
		mu.Unlock()
		s.downloaded.Add(1)
		s.bytes.Add(size)
		if s.opts.Verbose {
			s.logf("OK %s (%d bytes)", j.messageID, size)
		}
	}
	if err := fsutil.SleepCtx(ctx, s.opts.Delay); err != nil {
		return
	}
}

// downloadJob fetches and atomically stores one .eml file.
func (s *Service) downloadJob(ctx context.Context, j job) (string, int64, string, error) {
	dir := filepath.Join(s.opts.AccountDir, filepath.FromSlash(j.folderPath))
	const maxPath = 250 // Windows MAX_PATH margin; long-path support is not assumed.
	maxName := maxPath - len(dir) - 1
	if maxName < 40 {
		return "", 0, "", fmt.Errorf("REQ-EXPORT-005: output path too long: %s", dir)
	}
	name := layout.SafeFilenameLimit(j.dateUnix, j.subject, j.messageID, maxName)
	dest := filepath.Join(dir, name)
	if err := s.ensureDir(filepath.Dir(dest)); err != nil {
		return "", 0, "", fmt.Errorf("REQ-EXPORT-001: create folder dir: %w", err)
	}
	rel, err := filepath.Rel(s.opts.AccountDir, dest)
	if err != nil {
		return "", 0, "", fmt.Errorf("REQ-EXPORT-005: relative path: %w", err)
	}
	rel = filepath.ToSlash(rel)
	size, sum, err := s.fetch(ctx, j, dest)
	if err != nil {
		return rel, 0, "", err
	}
	return rel, size, sum, nil
}

// fetch streams one message into dest, retrying only when the server returned
// something that is not an .eml. Transport retries belong to mailapi.
func (s *Service) fetch(ctx context.Context, j job, dest string) (int64, string, error) {
	backoff := s.opts.RetryFirstBackoff
	if backoff <= 0 {
		backoff = defaultRetryBackoff
	}
	var last error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		var size int64
		var sum string
		err := fsutil.WriteStreamAtomic(dest, 0o644, func(w io.Writer) error {
			var werr error
			size, sum, werr = s.api.DownloadTo(ctx, j.messageID, j.folderID, w)
			return werr
		})
		if err == nil {
			return size, sum, nil
		}
		if errors.Is(err, mailapi.ErrAuth) || errors.Is(err, context.Canceled) || errors.Is(err, mailapi.ErrTooLarge) {
			return 0, "", err
		}
		if !errors.Is(err, mailapi.ErrNotEML) {
			return 0, "", err
		}
		last = err
		if attempt == maxAttempts {
			break
		}
		if err := fsutil.SleepCtx(ctx, backoff); err != nil {
			return 0, "", err
		}
		backoff *= backoffFactor
	}
	return 0, "", last
}

// recordSuccess appends a downloaded entry.
func (s *Service) recordSuccess(ctx context.Context, j job, rel string, size int64, sum string) error {
	return s.record(ctx, journal.Entry{
		Folder:    j.folderPath,
		FolderID:  j.folderID,
		MessageID: j.messageID,
		Date:      formatDate(j.dateUnix),
		Subject:   j.subject,
		Sender:    j.sender,
		Dest:      rel,
		Status:    journal.StatusDownloaded,
		Size:      size,
		SHA256:    sum,
	})
}

// recordFailure appends a failed entry with the error text.
func (s *Service) recordFailure(ctx context.Context, j job, rel string, cause error) error {
	return s.record(ctx, journal.Entry{
		Folder:    j.folderPath,
		FolderID:  j.folderID,
		MessageID: j.messageID,
		Date:      formatDate(j.dateUnix),
		Subject:   j.subject,
		Sender:    j.sender,
		Dest:      rel,
		Status:    journal.StatusFailed,
		Error:     cause.Error(),
	})
}

// record writes one journal entry even if the run context was canceled. A
// failure is returned to the caller: reporting success without a journal
// record would break resume and the source-of-truth invariant.
func (s *Service) record(ctx context.Context, e journal.Entry) error {
	if s.journal == nil {
		return nil
	}
	jctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), journalWriteTimeout)
	defer cancel()
	if err := s.journal.Record(jctx, e); err != nil {
		s.logf("journal: %v", err)
		return err
	}
	return nil
}

// formatDate renders a unix timestamp for the journal.
func formatDate(ts int64) string {
	if ts <= 0 {
		return ""
	}
	return time.Unix(ts, 0).Format(time.RFC3339)
}

// Atomic writes and directory syncs live in internal/fsutil.

// ensureDir creates dir once per run. A folder can hold thousands of files, and
// MkdirAll would cost a syscall chain per message.
func (s *Service) ensureDir(dir string) error {
	s.dirMu.Lock()
	if _, ok := s.dirs[dir]; ok {
		s.dirMu.Unlock()
		return nil
	}
	s.dirMu.Unlock()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	s.dirMu.Lock()
	if s.dirs == nil {
		s.dirs = map[string]struct{}{}
	}
	s.dirs[dir] = struct{}{}
	s.dirMu.Unlock()
	return nil
}

// cleanupPartFiles removes stale temporary files left by an interrupted write
// from one directory. Temp files are created next to their destination, so a
// non-recursive sweep is enough; walking the whole account tree would cost more
// than the export itself on large mailboxes.
func cleanupPartFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		if strings.HasPrefix(ent.Name(), ".part-") {
			_ = os.Remove(filepath.Join(dir, ent.Name())) // #nosec G122 -- entry comes from ReadDir on the application-owned dir.
		}
	}
}
