// Package journal is the crash-safe export log used for resume and reporting.
//
// REQ-EXPORT-003: every completed or failed message is appended to JSONL before
// the next download; a JSON snapshot is written periodically.
package journal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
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
	// snapshotEvery is the minimum number of new entries between snapshots; it
	// grows with the journal so a large export does not rewrite the whole
	// snapshot hundreds of times.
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
	// JSONLSize is the log size covered by Entries. When the log still has
	// exactly this size on open, replaying it is unnecessary.
	JSONLSize int64 `json:"jsonl_size,omitempty"`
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
	entries  map[string]Entry
	jsonl    *os.File
	writer   *bufio.Writer
	unsaved  int
	lastSnap time.Time
	closed   bool

	// Group commit: Record flushes its line and takes a sequence number under
	// mu, then waits until an fsync has covered that sequence. One syncer
	// serves every record that flushed before it, so concurrent workers share
	// one fsync instead of paying one each.
	syncMu     sync.Mutex
	flushSeq   uint64        // protected by syncMu
	durableSeq uint64        // protected by syncMu
	syncing    bool          // protected by syncMu
	syncWait   chan struct{} // protected by syncMu; closed when a sync cycle ends

	saveMu  sync.Mutex // Serializes snapshot writers.
	closeMu sync.Mutex // Makes Close idempotent.
}

// Open loads an existing journal and opens the JSONL for appending.
func Open(dir, email string) (*Journal, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("REQ-EXPORT-003: create journal dir: %w", err)
	}
	j := &Journal{dir: dir, email: email, started: time.Now(), entries: map[string]Entry{}}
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
	j := &Journal{dir: dir, email: email, started: time.Now(), entries: map[string]Entry{}}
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
	snapSize, snapErr := j.loadSnapshot()
	f, err := os.Open(filepath.Join(j.dir, jsonlName))
	if err != nil {
		if os.IsNotExist(err) {
			return snapErr
		}
		return fmt.Errorf("REQ-EXPORT-003: open jsonl: %w", err)
	}
	defer func() { _ = f.Close() }() // NOERR: read-only close.
	// The snapshot records the log size it covers; when the log has not grown
	// since, replaying it would only re-parse every line.
	if info, statErr := f.Stat(); statErr == nil && snapSize > 0 && info.Size() == snapSize {
		return nil
	}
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

func (j *Journal) loadSnapshot() (int64, error) {
	raw, err := os.ReadFile(filepath.Join(j.dir, snapshotName))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("REQ-EXPORT-003: read snapshot: %w", err)
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return 0, fmt.Errorf("REQ-EXPORT-003: parse snapshot: %w", err)
	}
	for i := range snap.Entries {
		if e := snap.Entries[i]; e.MessageID != "" {
			j.entries[e.MessageID] = e
		}
	}
	return snap.JSONLSize, nil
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
			j.entries[e.MessageID] = e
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
	return e, true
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

// Record stores an entry and appends it to the log. The line is fsynced before
// Record returns, so a reported success cannot be lost on a crash. Concurrent
// records batch into one fsync: each takes a flush sequence number and waits
// until a sync covers it.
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
	j.syncMu.Lock()
	j.flushSeq++
	mySeq := j.flushSeq
	j.syncMu.Unlock()

	j.entries[e.MessageID] = e
	j.unsaved++
	// Scale the interval with the journal: a fixed 2000 entries would rewrite
	// the whole snapshot hundreds of times during a large export.
	every := snapshotEvery
	if n := len(j.entries) / 10; n > every {
		every = n
	}
	needSave := j.unsaved >= every || time.Since(j.lastSnap) >= snapshotPeriod
	if needSave {
		j.unsaved = 0
		j.lastSnap = time.Now()
	}
	j.mu.Unlock()

	if err := j.makeDurable(ctx, mySeq); err != nil {
		return err
	}
	if needSave {
		return j.save(ctx)
	}
	return nil
}

// makeDurable waits until an fsync started after seq has completed. One
// goroutine syncs for everyone who flushed before it; the rest wait for that
// cycle and retry only if their own write was flushed too late.
func (j *Journal) makeDurable(ctx context.Context, seq uint64) error {
	for {
		j.syncMu.Lock()
		if j.durableSeq >= seq {
			j.syncMu.Unlock()
			return nil
		}
		if j.syncing {
			ch := j.syncWait
			j.syncMu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		target := j.flushSeq
		ch := make(chan struct{})
		j.syncing = true
		j.syncWait = ch
		j.syncMu.Unlock()

		err := j.jsonl.Sync()

		j.syncMu.Lock()
		if err == nil {
			j.durableSeq = target
		}
		j.syncing = false
		close(ch)
		j.syncMu.Unlock()
		if err != nil {
			return fmt.Errorf("REQ-EXPORT-003: sync jsonl: %w", err)
		}
	}
}

// snapshotData copies the index into a snapshot. Serialization and the stats
// pass happen outside the index lock.
func (j *Journal) snapshotData() Snapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	snap := Snapshot{
		Version:   1,
		Email:     j.email,
		StartedAt: j.started.Format(time.RFC3339),
		UpdatedAt: time.Now().Format(time.RFC3339),
		Entries:   make([]Entry, 0, len(j.entries)),
	}
	for _, e := range j.entries {
		snap.Entries = append(snap.Entries, e)
	}
	// Captured under the same lock as the entries: every line included above is
	// already flushed, so this size is exactly what the snapshot covers.
	if j.jsonl != nil {
		if info, err := j.jsonl.Stat(); err == nil {
			snap.JSONLSize = info.Size()
		}
	}
	return snap
}

// snapshotStats recounts the snapshot counters.
func snapshotStats(snap *Snapshot) {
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
}

// save writes a snapshot without holding the index lock while serializing or
// writing the whole map.
func (j *Journal) save(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	j.saveMu.Lock()
	defer j.saveMu.Unlock()

	snap := j.snapshotData()
	snapshotStats(&snap)
	// Entries stay in map order: the snapshot is a read cache regenerated from
	// the JSONL, so sorting it on every save only adds O(n log n).
	raw, err := json.Marshal(&snap)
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
		out = append(out, e)
	}
	sort.Slice(out, func(a, b int) bool {
		return out[a].MessageID < out[b].MessageID
	})
	return out
}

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
