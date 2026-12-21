package appinstall

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// cleanupAppLogs removes logs, rotated backups and configuration references for
// releases that are no longer current. Keep contains the release IDs still
// referenced by the installation row. Unknown files and directories are left
// untouched.
func cleanupAppLogs(directory string, keep ...string) error {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	retained := make(map[string]bool, len(keep))
	for _, release := range keep {
		if release != "" {
			retained[release] = true
		}
	}
	var result error
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		release, ok := appLogRelease(entry.Name())
		if !ok || retained[release] {
			continue
		}
		if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

// appLogRelease extracts the owning release from the exact file shapes created
// by App logs: <release>.log, <release>.log.<backup>, <release>.configuration.
func appLogRelease(name string) (string, bool) {
	if release, ok := strings.CutSuffix(name, ".log"); ok && validLogRelease(release) {
		return release, true
	}
	if release, ok := strings.CutSuffix(name, ".configuration"); ok && validLogRelease(release) {
		return release, true
	}
	if release, suffix, ok := strings.Cut(name, ".log."); ok && validLogRelease(release) && validBackupIndex(suffix) {
		return release, true
	}
	return "", false
}

func validLogRelease(release string) bool {
	return release != "" && !strings.HasPrefix(release, ".") && !strings.ContainsAny(release, `/\`)
}

func validBackupIndex(index string) bool {
	if index == "" {
		return false
	}
	for _, r := range index {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
