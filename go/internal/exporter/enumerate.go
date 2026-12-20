package exporter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"mexporter/internal/fsutil"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
)

type enumStats struct {
	ThreadsFailed  int
	ThreadsPartial int
	Truncated      bool
}

// enumerateFolder walks all pages and streams unique messages to emit.
func (s *Service) enumerateFolder(ctx context.Context, node *layout.Node, emit func(job) error) (enumStats, error) {
	var stats enumStats
	folderID := node.ID.String()
	seenThreads := make(map[string]struct{})
	stale := 0
	// Keep enumeration strictly ascending. Incremental runs filter messages
	// already covered by Since in matchesFilter; pagination never reverses.
	order := mailapi.OrderAsc
	for offset := 0; offset <= s.opts.MaxEnumerationOffset; {
		body, err := s.api.ListPage(ctx, folderID, offset, s.opts.PageSize, order)
		if err != nil {
			return stats, fmt.Errorf("REQ-EXPORT-001: list %q offset %d: %w", node.Path, offset, err)
		}
		if len(body.Threads) == 0 && len(body.Pinned.Messages) == 0 {
			break
		}

		newThreads := 0
		// Pinned rows sit above the sorted stream; handle them first so an
		// incremental early stop below cannot skip them.
		batch := make([]mailapi.Thread, 0, len(body.Pinned.Messages)+len(body.Threads))
		if offset == 0 {
			for _, t := range body.Pinned.Messages {
				if t.ID == "" {
					continue
				}
				if _, ok := seenThreads[t.ID]; ok {
					continue
				}
				seenThreads[t.ID] = struct{}{}
				newThreads++
				batch = append(batch, t)
			}
		}

		for _, t := range body.Threads {
			if t.ID == "" {
				continue // Collector pseudo-row for a whole folder.
			}
			// Keep scanning in ascending order; message-level Since filtering
			// happens after thread expansion.
			if _, ok := seenThreads[t.ID]; ok {
				continue
			}
			seenThreads[t.ID] = struct{}{}
			newThreads++
			batch = append(batch, t)
		}

		if err := s.handleThreads(ctx, batch, node, folderID, emit, &stats); err != nil {
			if errors.Is(err, errLimitReached) {
				return stats, nil
			}
			return stats, err
		}

		stale = nextStale(stale, newThreads)
		if stale >= maxStalePages {
			stats.Truncated = true
			s.logf("folder %q: pagination made no progress at offset %d", node.Path, offset)
			break
		}
		// A pinned-only page does not advance the regular offset.
		if len(body.Threads) == 0 {
			break
		}
		offset += len(body.Threads)
		if body.ThreadsTotal > 0 && offset >= body.ThreadsTotal {
			break
		}
		if offset > s.opts.MaxEnumerationOffset {
			stats.Truncated = true
			s.logf("folder %q: reached the enumeration offset limit at %d", node.Path, offset)
			break
		}
		if len(body.Threads) < s.opts.PageSize && len(body.Pinned.Messages) == 0 {
			break
		}
		if err := fsutil.SleepCtx(ctx, pagePause); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

// threadExpansion is the outcome of expanding one thread row.
type threadExpansion struct {
	msgs    []mailapi.Message
	failed  bool
	partial bool
}

// maxThreadWorkers caps concurrent thread expansions: the API is shared and
// more parallel requests only add rate-limit pressure.
const maxThreadWorkers = 4

// threadWorkers is the expansion width for this run.
func (s *Service) threadWorkers() int {
	n := s.opts.Workers
	if n > maxThreadWorkers {
		n = maxThreadWorkers
	}
	if n < 1 {
		n = 1
	}
	return n
}

// handleThreads expands a page of threads and emits their messages in page
// order. Expansion is network-bound, so a small pool runs it while the
// download workers are idle.
func (s *Service) handleThreads(ctx context.Context, threads []mailapi.Thread, node *layout.Node, folderID string, emit func(job) error, stats *enumStats) error {
	if len(threads) == 0 {
		return nil
	}
	expansions, err := s.expandThreads(ctx, threads)
	if err != nil {
		return err
	}
	for i, t := range threads {
		exp := expansions[i]
		if exp.failed {
			stats.ThreadsFailed++
			s.logf("thread %s: expansion failed; it will be retried on the next run", t.ID)
			continue
		}
		if exp.partial {
			stats.ThreadsPartial++
			s.logf("thread %s: expanded %d of %d messages; exporting what the API returned", t.ID, len(exp.msgs), t.Length)
		}
		if err := s.emitMessages(exp.msgs, node, folderID, emit); err != nil {
			return err
		}
	}
	return nil
}

// expandThreads resolves a batch of threads concurrently. Results keep the
// input order, so pagination stays ascending regardless of completion order.
func (s *Service) expandThreads(ctx context.Context, threads []mailapi.Thread) ([]threadExpansion, error) {
	results := make([]threadExpansion, len(threads))
	workers := s.threadWorkers()
	if workers > len(threads) {
		workers = len(threads)
	}
	if workers <= 1 {
		for i, t := range threads {
			msgs, failed, partial, err := s.resolveThread(ctx, t)
			if err != nil {
				return nil, err
			}
			results[i] = threadExpansion{msgs: msgs, failed: failed, partial: partial}
		}
		return results, nil
	}

	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
	)
	abort := make(chan struct{})
	fail := func(err error) {
		once.Do(func() {
			firstErr = err
			close(abort)
		})
	}
	next := make(chan int)
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() { // Lifecycle: exits when next closes; joined by wg.Wait.
			defer wg.Done()
			for i := range next {
				select {
				case <-abort:
					continue
				default:
				}
				msgs, failed, partial, err := s.resolveThread(ctx, threads[i])
				if err != nil {
					fail(err)
					continue
				}
				results[i] = threadExpansion{msgs: msgs, failed: failed, partial: partial}
			}
		}()
	}
feed:
	for i := range threads {
		select {
		case next <- i:
		case <-abort:
			break feed
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// emitMessages filters one expanded thread and sends its messages to the pool.
func (s *Service) emitMessages(msgs []mailapi.Message, node *layout.Node, folderID string, emit func(job) error) error {
	for _, m := range msgs {
		if m.ID == "" {
			continue
		}
		if _, ok := s.seen[m.ID]; ok {
			continue
		}
		if !s.matchesFilter(m) {
			continue
		}
		s.seen[m.ID] = struct{}{}
		msgFolderID := m.Folder.String()
		if msgFolderID == "" {
			msgFolderID = folderID
		}
		if err := emit(job{
			messageID:  m.ID,
			folderID:   msgFolderID,
			folderPath: node.Path,
			subject:    m.Subject,
			sender:     m.Correspondents.Sender(),
			dateUnix:   m.Date,
		}); err != nil {
			return err
		}
	}
	return nil
}

// matchesFilter applies the run's date and text filters to one message.
func (s *Service) matchesFilter(m mailapi.Message) bool {
	if s.opts.Since > 0 && m.Date < s.opts.Since {
		return false
	}
	if s.opts.Until > 0 && m.Date > s.opts.Until {
		return false
	}
	if s.opts.From != "" && !matchesSender(m.Correspondents, s.opts.From) {
		return false
	}
	if s.opts.Subject != "" && !strings.Contains(strings.ToLower(m.Subject), strings.ToLower(s.opts.Subject)) {
		return false
	}
	return true
}

// matchesSender reports whether any sender matches want (case-insensitive
// substring against name or address).
func matchesSender(c mailapi.Correspondents, want string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	for _, from := range c.From {
		if strings.Contains(strings.ToLower(from.Email), want) || strings.Contains(strings.ToLower(from.Name), want) {
			return true
		}
	}
	return false
}

// nextStale increments the stale counter when a page adds no threads.
func nextStale(stale, newThreads int) int {
	if newThreads == 0 {
		return stale + 1
	}
	return 0
}

// resolveThread expands multi-message threads. A failed thread is reported
// instead of silently falling back to its newest message.
func (s *Service) resolveThread(ctx context.Context, t mailapi.Thread) ([]mailapi.Message, bool, bool, error) {
	last := threadLast(t)
	if t.Length <= 1 {
		msgs := fallbackMessage(t, last)
		if len(msgs) == 0 {
			return nil, true, false, nil
		}
		return msgs, false, false, nil
	}
	if msgs, ok := s.cache.lookup(t); ok {
		if s.opts.Verbose {
			s.logf("thread %s: reused cached expansion (%d messages)", t.ID, len(msgs))
		}
		return msgs, false, false, nil
	}
	msgs, err := s.api.ThreadMessages(ctx, t.ID)
	if err != nil {
		if errors.Is(err, mailapi.ErrAuth) || errors.Is(err, context.Canceled) {
			return nil, false, false, err
		}
		s.logf("thread %s: expand failed: %v", t.ID, err)
		return nil, true, false, nil
	}
	if len(msgs) == 0 {
		s.logf("thread %s: expand returned no messages", t.ID)
		return nil, true, false, nil
	}
	partial := t.Length > 0 && len(msgs) < t.Length
	s.cache.store(t, msgs, partial)
	return msgs, false, partial, nil
}

// fallbackMessage builds a synthetic message from the thread row.
func fallbackMessage(t mailapi.Thread, id string) []mailapi.Message {
	if id == "" {
		return nil
	}
	return []mailapi.Message{{
		ID:             id,
		Subject:        t.Subject,
		Date:           t.Date,
		Folder:         t.Folder,
		Correspondents: t.Correspondents,
	}}
}
