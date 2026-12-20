package mbox

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestWriteMboxrdEscaping(t *testing.T) {
	var buf bytes.Buffer
	raw := []byte("From: a@b.c\r\nSubject: hi\r\n\r\nFrom line one\n>From already\nbody\n")
	when := time.Date(2026, 11, 19, 10, 30, 0, 0, time.UTC)
	if err := Write(&buf, "sender@example.test", when, raw); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "From sender@example.test Thu Nov 19 10:30:00 2026\n") {
		t.Fatalf("missing envelope: %q", out)
	}
	if !strings.Contains(out, "\n>From line one\n") {
		t.Fatalf("missing escape: %q", out)
	}
	// mboxrd escapes an original ">From " too, so readers can restore it.
	if !strings.Contains(out, "\n>>From already\n") {
		t.Fatalf("already-escaped line must get one extra escape: %q", out)
	}
	if strings.Contains(out, "\n>>>From") {
		t.Fatalf("double escape: %q", out)
	}
}

func TestWriteEmptySender(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, "", time.Now(), []byte("body\n")); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(buf.String(), "From unknown ") {
		t.Fatalf("envelope = %q", buf.String())
	}
}

func TestWriteAddsBlankLineWhenRawHasNoTrailingNewline(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, "s", time.Unix(0, 0), []byte("body")); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(buf.String(), "body\n\n") {
		t.Fatalf("missing blank separator: %q", buf.String())
	}
}

func TestWriteSanitizesSenderAndUsesUTC(t *testing.T) {
	var buf bytes.Buffer
	when := time.Date(2026, 11, 19, 10, 30, 0, 0, time.FixedZone("X", 3600))
	if err := Write(&buf, "a@example.test\r\nFrom fake", when, []byte("body\n")); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, "From fake\n") && !strings.HasPrefix(out, "From a@example.test From fake") {
		t.Fatalf("sender injection: %q", out)
	}
	if strings.Contains(out, "\nFrom fake") {
		t.Fatalf("sender injection: %q", out)
	}
	if !strings.HasPrefix(out, "From a@example.test From fake Thu Nov 19 09:30:00 2026\n") {
		t.Fatalf("UTC envelope = %q", out)
	}
}

func TestWritePreservesCRLF(t *testing.T) {
	var buf bytes.Buffer
	raw := []byte("Subject: x\r\n\r\nline1\r\nline2\r\n")
	if err := Write(&buf, "s", time.Now(), raw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "line1\r\nline2\r\n") {
		t.Fatalf("CRLF not preserved: %q", buf.String())
	}
}

func TestWriteReaderMatchesWrite(t *testing.T) {
	raw := []byte("Subject: x\n\nFrom line\n>From quoted\nbody")
	when := time.Date(2026, 11, 19, 10, 30, 0, 0, time.UTC)
	var want, got bytes.Buffer
	if err := Write(&want, "sender@example.test", when, raw); err != nil {
		t.Fatal(err)
	}
	if err := WriteReader(&got, "sender@example.test", when, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Fatalf("WriteReader = %q, want %q", got.String(), want.String())
	}
}

func TestWriteReaderEmptyMessage(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteReader(&buf, "s", time.Unix(0, 0), bytes.NewReader(nil)); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(buf.String(), "\n\n") {
		t.Fatalf("missing blank separator: %q", buf.String())
	}
}

type failingReader struct {
	data []byte
	sent bool
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.sent {
		return 0, errors.New("read failed")
	}
	r.sent = true
	n := copy(p, r.data)
	return n, nil
}

func TestWriteReaderPropagatesReadError(t *testing.T) {
	var buf bytes.Buffer
	err := WriteReader(&buf, "s", time.Now(), &failingReader{data: []byte("Subject: x\n\n")})
	if err == nil || !strings.Contains(err.Error(), "read failed") {
		t.Fatalf("err = %v", err)
	}
}
