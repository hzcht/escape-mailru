// Package mbox writes downloaded .eml files into the mboxrd mailbox format.
package mbox

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Write appends one message in mboxrd format. See WriteReader for details.
func Write(w io.Writer, sender string, when time.Time, raw []byte) error {
	return WriteReader(w, sender, when, bytes.NewReader(raw))
}

// WriteReader appends one message in mboxrd format from r without loading the
// whole message into memory: a "From " envelope line, the raw message bytes
// with mbox From lines escaped, and a trailing blank line. All bytes except
// mbox escaping and newline separation are preserved; CRLF stays CRLF.
func WriteReader(w io.Writer, sender string, when time.Time, r io.Reader) error {
	from := sanitizeSender(sender)
	if from == "" {
		from = "unknown"
	}
	ts := when.UTC().Format("Mon Jan _2 15:04:05 2006")
	if _, err := fmt.Fprintf(w, "From %s %s\n", from, ts); err != nil {
		return err
	}
	br := bufio.NewReader(r)
	var last byte
	hasData := false
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			hasData = true
			last = line[len(line)-1]
			if hasFromPrefix(line) {
				if _, werr := w.Write([]byte(">")); werr != nil {
					return werr
				}
			}
			if _, werr := w.Write(line); werr != nil {
				return werr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
	}
	// mboxrd requires a blank line between messages. If the message does not
	// end with a newline, add one to terminate it before the separator.
	separator := "\n"
	if !hasData || last != '\n' {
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

func hasFromPrefix(line []byte) bool {
	i := 0
	for i < len(line) && line[i] == '>' {
		i++
	}
	return bytes.HasPrefix(line[i:], []byte("From "))
}
