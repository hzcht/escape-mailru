package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// logger is the process logger. run replaces it once the flags are known so
// that -q can raise the threshold to Error.
var logger = newLogger(os.Stderr, false)

// newLogger builds a CLI logger. Quiet keeps only errors, because a fatal
// diagnostic must never be suppressed.
func newLogger(w io.Writer, quiet bool) *slog.Logger {
	level := slog.LevelInfo
	if quiet {
		level = slog.LevelError
	}
	return slog.New(&cliHandler{w: w, level: level, mu: &sync.Mutex{}})
}

// cliHandler renders records as "15:04:05 message key=value" without level or
// source tags, which keeps the CLI output stable for scripts and humans.
type cliHandler struct {
	w     io.Writer
	level slog.Level
	mu    *sync.Mutex
	attrs []slog.Attr
}

func (h *cliHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

func (h *cliHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Time.Format("15:04:05"))
	b.WriteByte(' ')
	b.WriteString(r.Message)
	writeAttrs := func(attrs []slog.Attr) {
		for _, a := range attrs {
			if a.Equal(slog.Attr{}) {
				continue
			}
			b.WriteByte(' ')
			b.WriteString(a.Key)
			b.WriteByte('=')
			b.WriteString(formatLogValue(a.Value))
		}
	}
	writeAttrs(h.attrs)
	r.Attrs(func(a slog.Attr) bool {
		writeAttrs([]slog.Attr{a})
		return true
	})
	b.WriteByte('\n')
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

func (h *cliHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := &cliHandler{w: h.w, level: h.level, mu: h.mu}
	clone.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	return clone
}

// WithGroup is a no-op: the CLI output is flat on purpose.
func (h *cliHandler) WithGroup(string) slog.Handler { return h }

// formatLogValue quotes values that would otherwise blur the key=value layout.
func formatLogValue(v slog.Value) string {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindString:
		s := v.String()
		if s == "" || strings.ContainsAny(s, " \t\n\"=") {
			return strconv.Quote(s)
		}
		return s
	case slog.KindTime:
		return v.Time().Format(time.RFC3339)
	default:
		return v.String()
	}
}

// logf writes an informational line to stderr.
func logf(format string, args ...any) {
	logger.Info(fmt.Sprintf(format, args...))
}

// errorf writes a line even with -q: fatal diagnostics must never be
// suppressed.
func errorf(format string, args ...any) {
	logger.Error(fmt.Sprintf(format, args...))
}
