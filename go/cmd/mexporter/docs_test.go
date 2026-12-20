package main

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// repoFile reads a file from the repository root. Tests run in the package
// directory, so the root is three levels up from go/cmd/mexporter.
func repoFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(raw)
}

// TestReadmeDocumentsFlags keeps the flag table in README.md in sync with the
// real command line surface in both directions: every defined flag must be
// named there, and the documented flag table must not list removed flags.
func TestReadmeDocumentsFlags(t *testing.T) {
	readme := repoFile(t, "README.md")
	defined := make(map[string]bool)
	var fl cliFlags
	newFlagSet(&fl).VisitAll(func(f *flag.Flag) {
		defined[f.Name] = true
		if !strings.Contains(readme, "`-"+f.Name+"`") {
			t.Errorf("flag -%s is missing from README.md", f.Name)
		}
	})
	documented := make(map[string]bool)
	for _, m := range readmeFlagRow.FindAllStringSubmatch(readme, -1) {
		name := strings.TrimPrefix(m[1], "-")
		documented[name] = true
		if !defined[name] {
			t.Errorf("README.md documents unknown flag -%s", name)
		}
	}
	if len(documented) < 20 {
		t.Fatalf("found only %d documented flags; the README table parser is probably broken", len(documented))
	}
}

var (
	readmeFlagRow = regexp.MustCompile("(?m)^\\|\\s*`(-[a-z0-9][a-z0-9-]*)`")
	pyLongOption  = regexp.MustCompile(`"(--[a-z][a-z-]*)"`)
	mdLongOption  = regexp.MustCompile("`(--[a-z][a-z-]*)`")
)

// TestScriptsReadmeDocumentsArguments keeps scripts/README.md in sync with the
// Python scripts in both directions.
func TestScriptsReadmeDocumentsArguments(t *testing.T) {
	script := repoFile(t, filepath.Join("scripts", "migrate_to_imap.py"))
	checkScript := repoFile(t, filepath.Join("scripts", "check_commit_msg.py"))
	doc := repoFile(t, filepath.Join("scripts", "README.md"))
	seen := make(map[string]bool)
	for _, m := range pyLongOption.FindAllStringSubmatch(script, -1) {
		if seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		if !strings.Contains(doc, "`"+m[1]+"`") {
			t.Errorf("argument %s is missing from scripts/README.md", m[1])
		}
	}
	// Guard against a regex that silently matches nothing.
	if len(seen) < 10 {
		t.Fatalf("found only %d long options in the script; the parser regex is probably broken", len(seen))
	}
	documented := make(map[string]bool)
	for _, m := range mdLongOption.FindAllStringSubmatch(doc, -1) {
		documented[m[1]] = true
		quoted := `"` + m[1] + `"`
		if !strings.Contains(script, quoted) && !strings.Contains(checkScript, quoted) {
			t.Errorf("scripts/README.md documents unknown argument %s", m[1])
		}
	}
	if len(documented) < 10 {
		t.Fatalf("found only %d documented long options; the scripts/README parser is probably broken", len(documented))
	}
}
