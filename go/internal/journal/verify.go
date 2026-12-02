package journal

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// VerifyIssue describes one downloaded entry that does not match its file.
type VerifyIssue struct {
	MessageID string `json:"message_id"`
	Dest      string `json:"dest"`
	Kind      string `json:"kind"`
	Detail    string `json:"detail"`
}

// VerifyReport summarizes an offline check of downloaded journal entries.
type VerifyReport struct {
	Total        int           `json:"total"`
	OK           int           `json:"ok"`
	Missing      int           `json:"missing"`
	SizeMismatch int           `json:"size_mismatch"`
	HashMismatch int           `json:"hash_mismatch"`
	NoHash       int           `json:"no_hash"`
	Unsafe       int           `json:"unsafe"`
	Unreadable   int           `json:"unreadable"`
	Issues       []VerifyIssue `json:"issues"`
	Truncated    bool          `json:"truncated"`
}

const verifyIssueLimit = 100

// verifyResult is the outcome of one entry, collected before the report is
// assembled in journal order.
type verifyResult struct {
	ok           bool
	missing      int
	sizeMismatch int
	hashMismatch int
	noHash       int
	unsafe       int
	unreadable   int
	issues       []VerifyIssue
}

// Verify checks downloaded entries against files below accountDir. With full
// set, it also compares SHA-256 for entries written by newer versions.
//
// Entries are checked by a small worker pool; hashing a large mailbox is I/O
// bound. The report is assembled afterwards in journal order, so the output
// stays deterministic.
func (j *Journal) Verify(accountDir string, full bool) (VerifyReport, error) {
	abs, err := filepath.Abs(accountDir)
	if err != nil {
		return VerifyReport{}, fmt.Errorf("REQ-EXPORT-003: resolve account dir: %w", err)
	}
	entries := j.Entries()
	// Filter in place: Entries already returned a private copy, so a second
	// slice would double peak memory on large journals.
	work := entries[:0]
	for _, e := range entries {
		if e.Status == StatusDownloaded {
			work = append(work, e)
		}
	}
	results := make([]verifyResult, len(work))
	workers := verifyWorkers(len(work))
	if workers <= 1 {
		for i := range work {
			results[i] = verifyEntry(abs, work[i], full)
		}
	} else {
		var wg sync.WaitGroup
		indexes := make(chan int)
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() { // Lifecycle: exits when indexes closes; joined by wg.Wait.
				defer wg.Done()
				for i := range indexes {
					results[i] = verifyEntry(abs, work[i], full)
				}
			}()
		}
		for i := range work {
			indexes <- i
		}
		close(indexes)
		wg.Wait()
	}
	rep := VerifyReport{Total: len(work)}
	for _, r := range results {
		rep.Missing += r.missing
		rep.SizeMismatch += r.sizeMismatch
		rep.HashMismatch += r.hashMismatch
		rep.NoHash += r.noHash
		rep.Unsafe += r.unsafe
		rep.Unreadable += r.unreadable
		if r.ok {
			rep.OK++
		}
		for _, issue := range r.issues {
			if len(rep.Issues) >= verifyIssueLimit {
				rep.Truncated = true
				break
			}
			rep.Issues = append(rep.Issues, issue)
		}
	}
	return rep, nil
}

// verifyWorkers bounds the parallelism; more than a few readers only thrash
// the disk.
func verifyWorkers(n int) int {
	if n < 2 {
		return 1
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers > n {
		workers = n
	}
	return workers
}

// verifyEntry checks one downloaded journal entry against its file.
func verifyEntry(abs string, e Entry, full bool) verifyResult {
	var res verifyResult
	addIssue := func(kind, detail string) {
		res.issues = append(res.issues, VerifyIssue{
			MessageID: e.MessageID,
			Dest:      e.Dest,
			Kind:      kind,
			Detail:    detail,
		})
	}
	dest := strings.TrimSpace(e.Dest)
	if dest == "" {
		res.missing++
		addIssue("missing-path", "")
		return res
	}
	clean := filepath.Clean(filepath.FromSlash(dest))
	if filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" ||
		clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		res.unsafe++
		addIssue("unsafe-path", dest)
		return res
	}
	path := filepath.Join(abs, clean)
	rel, relErr := filepath.Rel(abs, path)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		res.unsafe++
		addIssue("unsafe-path", dest)
		return res
	}
	st, statErr := os.Stat(path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			res.missing++
		} else {
			res.unreadable++
		}
		addIssue("stat", statErr.Error())
		return res
	}
	if st.IsDir() {
		res.unreadable++
		addIssue("not-file", dest)
		return res
	}
	bad := false
	if e.Size > 0 && st.Size() != e.Size {
		bad = true
		res.sizeMismatch++
		addIssue("size", fmt.Sprintf("file=%d journal=%d", st.Size(), e.Size))
	} else if e.Size == 0 && st.Size() == 0 {
		bad = true
		res.sizeMismatch++
		addIssue("empty", "")
	}
	if full {
		if e.SHA256 == "" {
			res.noHash++
		} else {
			got, readErr := sha256File(path)
			if readErr != nil {
				bad = true
				res.unreadable++
				addIssue("read", readErr.Error())
			} else if !strings.EqualFold(got, e.SHA256) {
				bad = true
				res.hashMismatch++
				addIssue("hash", fmt.Sprintf("file=%s journal=%s", got, e.SHA256))
			}
		}
	}
	res.ok = !bad
	return res
}

// sha256File streams a file through SHA-256 without loading it into memory.
func sha256File(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- verifyEntry proved path stays below the account dir.
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Close writes the final snapshot, then flushes and closes the log.
// It is idempotent and always releases the file even when the snapshot fails.
