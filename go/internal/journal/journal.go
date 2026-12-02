// Package journal is the crash-safe export log used for resume and reporting.
//
// REQ-EXPORT-003: every completed or failed message is appended to JSONL before
// the next download; a JSON snapshot is written periodically.
package journal

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"mexporter/internal/fsutil"
)

// Message statuses.
const (
	StatusPending    = "pending"
	StatusDownloaded = "downloaded"
	StatusFailed     = "failed"
)

const (
	snapshotEvery  = 2000
	snapshotPeriod = 30 * time.Second
	flushSize      = 64 * 1024
	snapshotName   = "export-log.json"
	jsonlName      = "export-log.jsonl"
	closeTimeout   = 5 * time.Second
	tailChunkSize  = 64 * 1024
)

// ErrReadOnly is returned when a journal opened with OpenReadOnly is modified.
var ErrReadOnly = errors.New("journal is read-only")

// ErrClosed is returned when a closed journal is modified.
var ErrClosed = errors.New("journal is closed")

// Entry is one message record.
type Entry struct {
	Folder    string `json:"folder"`
	FolderID  string `json:"folder_id"`
	MessageID string `json:"id"`
	Date      string `json:"date"`
	Subject   string `json:"subject"`
	Sender    string `json:"sender"`
	Dest      string `json:"dest_file"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	Size      int64  `json:"size,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

// Snapshot is the periodic full journal.
type Snapshot struct {
	Version   int     `json:"version"`
	Email     string  `json:"email"`
	StartedAt string  `json:"started_at"`
	UpdatedAt string  `json:"updated_at"`
	Stats     Stats   `json:"stats"`
	Entries   []Entry `json:"entries"`
}

// Stats aggregates journal entries.
type Stats struct {
	Total      int   `json:"total"`
	Downloaded int   `json:"downloaded"`
	Failed     int   `json:"failed"`
	Pending    int   `json:"pending"`
	Bytes      int64 `json:"bytes"`
}

// Journal owns the append-only log and the in-memory index.
type Journal struct {
	mu       sync.Mutex // Protects the fields below.
	dir      string
	email    string
	started  time.Time
	entries  map[string]*Entry
	jsonl    *os.File
	writer   *bufio.Writer
	unsaved  int
	lastSnap time.Time
	closed   bool

	saveMu  sync.Mutex // Serializes snapshot writers.
	closeMu sync.Mutex // Makes Close idempotent.
}

// Open loads an existing journal and opens the JSONL for appending.
func Open(dir, email string) (*Journal, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("REQ-EXPORT-003: create journal dir: %w", err)
	}
	j := &Journal{dir: dir, email: email, started: time.Now(), entries: map[string]*Entry{}}
	if err := j.load(); err != nil {
		return nil, err
	}
	jsonlPath := filepath.Join(dir, jsonlName)
	if err := repairJSONLTail(jsonlPath); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304 -- jsonlPath is inside the journal dir.
	if err != nil {
		return nil, fmt.Errorf("REQ-EXPORT-003: open jsonl: %w", err)
	}
	j.jsonl = f
	j.writer = bufio.NewWriterSize(f, flushSize)
	j.lastSnap = time.Now()
	return j, nil
}

// OpenReadOnly loads the journal without creating or modifying files.
func OpenReadOnly(dir, email string) (*Journal, error) {
	j := &Journal{dir: dir, email: email, started: time.Now(), entries: map[string]*Entry{}}
	if err := j.load(); err != nil {
		return nil, err
	}
	j.lastSnap = time.Now()
	return j, nil
}

// repairJSONLTail makes sure the append-only log ends with a newline. A crash
// during Record can leave a partial last line; appending the next entry to it
// would glue two records together and lose both.
func repairJSONLTail(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- path is the journal file being repaired.
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("REQ-EXPORT-003: open jsonl for repair: %w", err)
	}
	defer func() { _ = f.Close() }() // NOERR: read/write close.

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("REQ-EXPORT-003: stat jsonl: %w", err)
	}
	size := info.Size()
	if size == 0 {
		return nil
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, size-1); err != nil {
		return fmt.Errorf("REQ-EXPORT-003: read jsonl tail: %w", err)
	}
	if last[0] == '\n' {
		return nil
	}

	// Walk backwards to the start of the unterminated line.
	var lineStart int64
	for pos := size; pos > 0; {
		n := int64(tailChunkSize)
		if pos < n {
			n = pos
		}
		start := pos - n
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("REQ-EXPORT-003: scan jsonl tail: %w", err)
		}
		if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
			lineStart = start + int64(i) + 1
			break
		}
		pos = start
	}

	line := make([]byte, size-lineStart)
	if _, err := f.ReadAt(line, lineStart); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("REQ-EXPORT-003: read jsonl line: %w", err)
	}
	var e Entry
	if len(line) > 0 && json.Unmarshal(line, &e) == nil && e.MessageID != "" {
		// The record is complete, only the newline is missing.
		if _, err := f.WriteAt([]byte{'\n'}, size); err != nil {
			return fmt.Errorf("REQ-EXPORT-003: terminate jsonl: %w", err)
		}
		return f.Sync()
	}
	if err := f.Truncate(lineStart); err != nil {
		return fmt.Errorf("REQ-EXPORT-003: truncate torn jsonl: %w", err)
	}
	return f.Sync()
}

// load restores the snapshot first, then replays JSONL over it. JSONL is the
// crash-safe source of truth, but an empty or truncated JSONL must not erase
// entries that are already in the snapshot.
func (j *Journal) load() error {
	snapErr := j.loadSnapshot()
	f, err := os.Open(filepath.Join(j.dir, jsonlName))
	if err != nil {
		if os.IsNotExist(err) {
			return snapErr
		}
		return fmt.Errorf("REQ-EXPORT-003: open jsonl: %w", err)
	}
	defer func() { _ = f.Close() }() // NOERR: read-only close.
	n, err := j.scan(f)
	if err != nil {
		return err
	}
	if n == 0 {
		// A snapshot error is fatal only when JSONL has nothing to replay.
		return snapErr
	}
	return nil
}

func (j *Journal) loadSnapshot() error {
	raw, err := os.ReadFile(filepath.Join(j.dir, snapshotName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("REQ-EXPORT-003: read snapshot: %w", err)
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("REQ-EXPORT-003: parse snapshot: %w", err)
	}
	for i := range snap.Entries {
		e := snap.Entries[i]
		if e.MessageID != "" {
			j.entries[e.MessageID] = &e
		}
	}
	return nil
}

// scan reads the append-only log into the index and returns the number of
// valid entries it saw.
func (j *Journal) scan(f *os.File) (int, error) {
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, flushSize), 4*1024*1024)
	n := 0
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.MessageID != "" {
			cp := e
			j.entries[e.MessageID] = &cp
			n++
		}
	}
	if err := sc.Err(); err != nil {
		return n, fmt.Errorf("REQ-EXPORT-003: scan jsonl: %w", err)
	}
	return n, nil
}

// Status returns the stored entry for a message.
func (j *Journal) Status(messageID string) (Entry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	e, ok := j.entries[messageID]
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

// MaxDateUnix returns the largest message Date among downloaded entries, in
// unix seconds. The boolean is false when no downloaded entry carries a
// parseable date. It powers the incremental export's high-water mark.
func (j *Journal) MaxDateUnix() (int64, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var max int64
	found := false
	for _, e := range j.entries {
		if e.Status != StatusDownloaded || e.Date == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339, e.Date)
		if err != nil {
			continue
		}
		if !found || ts.Unix() > max {
			max = ts.Unix()
			found = true
		}
	}
	return max, found
}

// Record stores an entry and appends it to the log. The JSONL line is written
// and synced before the in-memory index is updated, so a failed write cannot
// leave a false "downloaded" entry behind.
func (j *Journal) Record(ctx context.Context, e Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.UpdatedAt = time.Now().Format(time.RFC3339)
	line, err := json.Marshal(&e)
	if err != nil {
		return fmt.Errorf("REQ-EXPORT-003: encode entry: %w", err)
	}

	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return ErrClosed
	}
	if j.writer == nil {
		j.mu.Unlock()
		return ErrReadOnly
	}
	if _, err := j.writer.Write(append(line, '\n')); err != nil {
		j.mu.Unlock()
		return fmt.Errorf("REQ-EXPORT-003: append jsonl: %w", err)
	}
	if err := j.writer.Flush(); err != nil {
		j.mu.Unlock()
		return fmt.Errorf("REQ-EXPORT-003: flush jsonl: %w", err)
	}
	if err := j.jsonl.Sync(); err != nil {
		j.mu.Unlock()
		return fmt.Errorf("REQ-EXPORT-003: sync jsonl: %w", err)
	}
	cp := e
	j.entries[e.MessageID] = &cp
	j.unsaved++
	needSave := j.unsaved >= snapshotEvery || time.Since(j.lastSnap) >= snapshotPeriod
	if needSave {
		j.unsaved = 0
		j.lastSnap = time.Now()
	}
	j.mu.Unlock()

	if needSave {
		return j.save(ctx)
	}
	return nil
}

// save writes a snapshot without holding the index lock while serializing or
// writing the whole map.
func (j *Journal) save(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	j.saveMu.Lock()
	defer j.saveMu.Unlock()

	j.mu.Lock()
	snap := Snapshot{
		Version:   1,
		Email:     j.email,
		StartedAt: j.started.Format(time.RFC3339),
		UpdatedAt: time.Now().Format(time.RFC3339),
		Entries:   make([]Entry, 0, len(j.entries)),
	}
	for _, e := range j.entries {
		snap.Entries = append(snap.Entries, *e)
	}
	j.mu.Unlock()

	sort.Slice(snap.Entries, func(a, b int) bool {
		return snap.Entries[a].MessageID < snap.Entries[b].MessageID
	})
	for i := range snap.Entries {
		e := &snap.Entries[i]
		switch e.Status {
		case StatusDownloaded:
			snap.Stats.Downloaded++
			snap.Stats.Bytes += e.Size
		case StatusFailed:
			snap.Stats.Failed++
		default:
			snap.Stats.Pending++
		}
	}
	snap.Stats.Total = len(snap.Entries)
	raw, err := json.MarshalIndent(&snap, "", "  ")
	if err != nil {
		return fmt.Errorf("REQ-EXPORT-003: encode snapshot: %w", err)
	}
	return fsutil.WriteFileAtomic(filepath.Join(j.dir, snapshotName), raw, 0o644)
}

// Save writes a full snapshot.
func (j *Journal) Save(ctx context.Context) error {
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return ErrClosed
	}
	j.unsaved = 0
	j.lastSnap = time.Now()
	j.mu.Unlock()
	return j.save(ctx)
}

// Stats recomputes totals from the in-memory index.
func (j *Journal) Stats() Stats {
	j.mu.Lock()
	defer j.mu.Unlock()
	var s Stats
	for _, e := range j.entries {
		s.Total++
		switch e.Status {
		case StatusDownloaded:
			s.Downloaded++
			s.Bytes += e.Size
		case StatusFailed:
			s.Failed++
		default:
			s.Pending++
		}
	}
	return s
}

// Entries returns a deterministic copy of the in-memory index.
func (j *Journal) Entries() []Entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]Entry, 0, len(j.entries))
	for _, e := range j.entries {
		out = append(out, *e)
	}
	sort.Slice(out, func(a, b int) bool {
		return out[a].MessageID < out[b].MessageID
	})
	return out
}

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
func (j *Journal) Close() error {
	j.closeMu.Lock()
	defer j.closeMu.Unlock()

	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return nil
	}
	j.closed = true
	hasWriter := j.writer != nil
	j.mu.Unlock()
	if !hasWriter {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	var errs []error
	if err := j.save(ctx); err != nil {
		errs = append(errs, err)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.writer != nil {
		if err := j.writer.Flush(); err != nil {
			errs = append(errs, fmt.Errorf("REQ-EXPORT-003: final flush: %w", err))
		}
	}
	if j.jsonl != nil {
		if err := j.jsonl.Sync(); err != nil {
			errs = append(errs, fmt.Errorf("REQ-EXPORT-003: final sync: %w", err))
		}
		if err := j.jsonl.Close(); err != nil {
			errs = append(errs, fmt.Errorf("REQ-EXPORT-003: close jsonl: %w", err))
		}
	}
	return errors.Join(errs...)
}
