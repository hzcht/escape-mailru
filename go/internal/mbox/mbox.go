// Package mbox writes downloaded .eml files into the mboxrd mailbox format.
package mbox

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"time"
)

// Write appends one message in mboxrd format: a "From " envelope line, the raw
// message bytes, escaping mbox From lines, and a trailing blank line. All bytes
// except mbox escaping and newline separation are preserved; CRLF stays CRLF.
func Write(w io.Writer, sender string, when time.Time, raw []byte) error {
	from := sanitizeSender(sender)
	if from == "" {
		from = "unknown"
	}
	ts := when.UTC().Format("Mon Jan _2 15:04:05 2006")
	if _, err := fmt.Fprintf(w, "From %s %s\n", from, ts); err != nil {
		return err
	}
	if err := writeEscaped(w, raw); err != nil {
		return err
	}
	// mboxrd requires a blank line between messages. If raw does not end with
	// a newline, add one to terminate it before the separator.
	separator := "\n"
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		separator = "\n\n"
	}
	if _, err := io.WriteString(w, separator); err != nil {
		return err
	}
	return nil
}

func sanitizeSender(sender string) string {
	var b strings.Builder
	for _, r := range sender {
		switch r {
		case '\r', '\n', 0:
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// writeEscaped writes raw with mboxrd From escaping applied line by line.
func writeEscaped(w io.Writer, raw []byte) error {
	rest := raw
	for len(rest) > 0 {
		i := bytes.IndexByte(rest, '\n')
		var line []byte
		if i < 0 {
			line = rest
			rest = nil
		} else {
			line = rest[:i+1] // include the newline
			rest = rest[i+1:]
		}
		if hasFromPrefix(line) {
			if _, err := w.Write([]byte(">")); err != nil {
				return err
			}
		}
		if _, err := w.Write(line); err != nil {
			return err
		}
	}
	return nil
}

func hasFromPrefix(line []byte) bool {
	i := 0
	for i < len(line) && line[i] == '>' {
		i++
	}
	return bytes.HasPrefix(line[i:], []byte("From "))
}
