package exporter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	rel, size, sum, err := s.downloadJob(ctx, j)
	if err != nil {
		var limited *mailapi.RateLimitError
		if errors.As(err, &limited) {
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
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return "", 0, "", fmt.Errorf("REQ-EXPORT-001: create folder dir: %w", err)
	}
	rel, err := filepath.Rel(s.opts.AccountDir, dest)
	if err != nil {
		return "", 0, "", fmt.Errorf("REQ-EXPORT-005: relative path: %w", err)
	}
	rel = filepath.ToSlash(rel)
	data, err := s.fetch(ctx, j)
	if err != nil {
		return rel, 0, "", err
	}
	if err := fsutil.WriteFileAtomic(dest, data, 0o644); err != nil {
		return rel, 0, "", fmt.Errorf("REQ-EXPORT-002: write %s: %w", rel, err)
	}
	st, err := os.Stat(dest)
	if err != nil {
		return rel, 0, "", fmt.Errorf("REQ-EXPORT-002: stat %s: %w", rel, err)
	}
	if st.Size() != int64(len(data)) {
		return rel, 0, "", fmt.Errorf("REQ-EXPORT-002: %s size %d, want %d", rel, st.Size(), len(data))
	}
	sum := sha256.Sum256(data)
	return rel, int64(len(data)), hex.EncodeToString(sum[:]), nil
}

// fetch downloads raw bytes and retries only when the server returned
// something that is not an .eml. Transport retries belong to mailapi.
func (s *Service) fetch(ctx context.Context, j job) ([]byte, error) {
	backoff := s.opts.RetryFirstBackoff
	if backoff <= 0 {
		backoff = defaultRetryBackoff
	}
	var last error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		raw, err := s.api.DownloadRaw(ctx, j.messageID, j.folderID)
		if err != nil {
			return nil, err
		}
		if mailapi.LooksLikeEml(raw) {
			return raw, nil
		}
		last = fmt.Errorf("response is not a valid eml (%d bytes)", len(raw))
		if attempt == maxAttempts {
			break
		}
		if err := fsutil.SleepCtx(ctx, backoff); err != nil {
			return nil, err
		}
		backoff *= backoffFactor
	}
	return nil, last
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

// cleanupPartFiles removes stale temporary files left by an interrupted write.
func cleanupPartFiles(root string) {
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".part-") {
			_ = os.Remove(path) // #nosec G122 -- path is the WalkDir entry itself; only stale .part-* files match.
		}
		return nil
	})
}
