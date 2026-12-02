package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"mexporter/internal/config"

	"mexporter/internal/journal"
	"mexporter/internal/layout"

	"mexporter/internal/mbox"
	"mexporter/internal/session"
)

// runToMbox converts downloaded .eml files into per-folder .mbox files without
// contacting the API. It reads the journal and the files already on disk.
func runToMbox(fl cliFlags) int {
	cfg, err := config.Load(fl.configPath)
	if err != nil {
		return fail(err)
	}
	applyFlags(&cfg, fl)
	email := cfg.Email
	if email == "" {
		sess, loadErr := session.Load(fl.sessionPath)
		if loadErr != nil {
			return fail(fmt.Errorf("to-mbox needs an account: set email in config or provide a session file: %w", loadErr))
		}
		email = sess.Email
	}
	accountDir := filepath.Join(cfg.OutDir, layout.SanitizeName(email, 80))
	j, err := journal.OpenReadOnly(accountDir, email)
	if err != nil {
		return fail(err)
	}
	release, err := acquireLock(accountDir, fl.force)
	if err != nil {
		return fail(err)
	}
	defer release()

	selectedFolders := map[string]bool{}
	for _, id := range cfg.Folders {
		selectedFolders[strings.ToLower(strings.TrimSpace(id))] = true
	}

	byFolder := make(map[string][]journal.Entry)
	for _, e := range j.Entries() {
		if e.Status != journal.StatusDownloaded || e.Dest == "" {
			continue
		}
		if len(selectedFolders) > 0 {
			folderID := e.FolderID
			if folderID == "" {
				folderID = e.Folder
			}
			if !selectedFolders[strings.ToLower(folderID)] && !selectedFolders[strings.ToLower(e.Folder)] {
				continue
			}
		}
		byFolder[e.Folder] = append(byFolder[e.Folder], e)
	}
	if len(byFolder) == 0 {
		logf("to-mbox: no downloaded messages in the journal")
		return exitOK
	}
	folders := make([]string, 0, len(byFolder))
	for f := range byFolder {
		folders = append(folders, f)
	}
	sort.Strings(folders)
	total := 0
	usedNames := map[string]bool{}
	for _, folder := range folders {
		list := byFolder[folder]
		sort.SliceStable(list, func(a, b int) bool {
			ta, tb := entryTime(list[a]), entryTime(list[b])
			if !ta.Equal(tb) {
				return ta.Before(tb)
			}
			if list[a].MessageID != list[b].MessageID {
				return list[a].MessageID < list[b].MessageID
			}
			return list[a].Dest < list[b].Dest
		})
		dest := filepath.Join(accountDir, uniqueMboxName(folder, usedNames))
		if err := writeMbox(accountDir, dest, list); err != nil {
			return fail(fmt.Errorf("to-mbox %s: %w", folder, err))
		}
		total += len(list)
		logf("to-mbox: %s -> %s (%d messages)", folder, dest, len(list))
	}
	logf("to-mbox: wrote %d messages into %d mailbox(es)", total, len(folders))
	return exitOK
}

func uniqueMboxName(folder string, used map[string]bool) string {
	base := layout.SanitizeName(folder, 70)
	if base == "" {
		base = "folder"
	}
	for i := 1; ; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		name += ".mbox"
		key := strings.ToLower(name)
		if !used[key] {
			used[key] = true
			return name
		}
	}
}

func entryTime(e journal.Entry) time.Time {
	if e.Date != "" {
		if t, err := time.Parse(time.RFC3339, e.Date); err == nil {
			return t.UTC()
		}
	}
	return time.Unix(0, 0).UTC()
}

// writeMbox writes one folder's messages into an mbox file atomically.
func writeMbox(accountDir, dest string, entries []journal.Entry) error {
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".mbox-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		_ = tmp.Close()
		if !ok {
			_ = os.Remove(name)
		}
	}()
	w := bufio.NewWriter(tmp)
	for _, e := range entries {
		src, err := safeJournalDest(accountDir, e.Dest)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(src) // #nosec G304 -- safeJournalDest proved src stays below the account dir.
		if err != nil {
			return fmt.Errorf("read %s: %w", e.Dest, err)
		}
		if e.Size > 0 && int64(len(raw)) != e.Size {
			return fmt.Errorf("size mismatch for %s: journal=%d file=%d", e.Dest, e.Size, len(raw))
		}
		if e.SHA256 != "" {
			sum := sha256.Sum256(raw)
			got := hex.EncodeToString(sum[:])
			if !strings.EqualFold(got, e.SHA256) {
				return fmt.Errorf("sha256 mismatch for %s: journal=%s file=%s", e.Dest, e.SHA256, got)
			}
		}
		if err := mbox.Write(w, e.Sender, entryTime(e), raw); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, dest); err != nil {
		return err
	}
	ok = true
	syncMboxDir(filepath.Dir(dest))
	return nil
}

func safeJournalDest(accountDir, dest string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(dest))
	if !filepath.IsLocal(clean) {
		return "", fmt.Errorf("unsafe journal dest %q", dest)
	}
	return filepath.Join(accountDir, clean), nil
}

func syncMboxDir(dir string) {
	f, err := os.Open(dir) // #nosec G304 -- dir is the output directory being fsynced.
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}
