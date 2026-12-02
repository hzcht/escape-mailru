package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// acquireLock prevents two exporters from writing the same account directory.
// The lock carries an owner token, so a release can never remove a lock that
// was taken over by -force. Age alone is not treated as staleness: only an
// explicit -force overrides a lock.
func acquireLock(accountDir string, force bool) (func(), error) {
	path := filepath.Join(accountDir, ".mexporter.lock")
	token, err := lockToken()
	if err != nil {
		return nil, fmt.Errorf("create export lock token: %w", err)
	}
	content := fmt.Sprintf("token=%s\npid=%d\nstarted=%s\n", token, os.Getpid(), time.Now().Format(time.RFC3339))

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- path is the lock file for this output dir.
	if err == nil {
		if _, werr := f.WriteString(content); werr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return nil, fmt.Errorf("write export lock: %w", werr)
		}
		if cerr := f.Close(); cerr != nil {
			_ = os.Remove(path)
			return nil, fmt.Errorf("close export lock: %w", cerr)
		}
		return func() { releaseLock(path, token) }, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create export lock: %w", err)
	}
	if !force {
		lockPID, _ := parseLockPID(path)
		msg := fmt.Sprintf("another exporter is using %s; wait for it to finish or pass -force", accountDir)
		if lockPID > 0 {
			msg = fmt.Sprintf("another exporter (PID %d) is using %s; wait for it or pass -force", lockPID, accountDir)
		}
		return nil, errors.New(msg)
	}
	logf("removing export lock %s because -force was passed", path)
	if rmErr := os.Remove(path); rmErr != nil {
		return nil, fmt.Errorf("remove export lock: %w", rmErr)
	}
	return acquireLock(accountDir, false)
}

// releaseLock removes the lock only when this process still owns it.
func releaseLock(path, token string) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is the lock file for this output dir.
	if err != nil {
		return
	}
	if strings.Contains(string(raw), "token="+token+"\n") {
		_ = os.Remove(path)
	}
}

func lockToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// parseLockPID reads the pid from a lock file.
func parseLockPID(path string) (int, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is the lock file for this output dir.
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		var pid int
		if _, err := fmt.Sscanf(line, "pid=%d", &pid); err == nil {
			return pid, nil
		}
	}
	return 0, errors.New("pid not found in lock file")
}
