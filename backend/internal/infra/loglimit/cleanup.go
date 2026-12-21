package loglimit

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/sysx"
)

// StartCleanup expires rotated runtime files even when traffic is too low to
// trigger another size rotation. Legacy daily backups also retain their expiry.
// The current files and all non-go-zero files are left to their owners.
func StartCleanup(c logx.LogConf) func() {
	if c.Mode != "file" && c.Mode != "volume" {
		return func() {}
	}
	if c.Mode == "volume" {
		c.Path = filepath.Join(c.Path, c.ServiceName, sysx.Hostname())
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			if err := cleanup(c); err != nil {
				logx.Errorf("runtime log backup cleanup failed: %v", err)
			}
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { close(stop); <-done }
}

func cleanup(c logx.LogConf) error {
	if c.KeepDays <= 0 || c.MaxSize <= 0 || c.MaxBackups <= 0 {
		return errors.New("runtime log cleanup requires positive retention, size and backup limits")
	}
	entries, err := os.ReadDir(c.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	type backup struct {
		name      string
		timestamp time.Time
		size      int64
	}
	var result error
	now := time.Now()
	cutoff := now.AddDate(0, 0, -c.KeepDays)
	for _, stream := range []string{"access", "error", "severe", "slow", "stat"} {
		var backups []backup
		for _, entry := range entries {
			_, ok := backupTime(stream, entry.Name(), c.FileTimeFormat)
			if !ok || !entry.Type().IsRegular() {
				continue
			}
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				result = errors.Join(result, err)
				continue
			}
			if c.Compress && !strings.HasSuffix(entry.Name(), ".gz") && info.ModTime().After(now.Add(-time.Hour)) {
				continue
			}
			// go-zero writes .gz alongside the original, then removes the original.
			// Do not count or delete either half while compression may be running.
			// The grace period also lets abandoned pairs be collected after a crash.
			counterpart := entry.Name() + ".gz"
			if strings.HasSuffix(entry.Name(), ".gz") {
				counterpart = strings.TrimSuffix(entry.Name(), ".gz")
			}
			if other, err := os.Lstat(filepath.Join(c.Path, counterpart)); err == nil && other.Mode().IsRegular() {
				if info.ModTime().After(now.Add(-time.Hour)) || other.ModTime().After(now.Add(-time.Hour)) {
					continue
				}
				// A stale pair may contain an incomplete gzip file left by a crash.
				// Preserve the complete original instead of preferring the newer .gz.
				if strings.HasSuffix(entry.Name(), ".gz") {
					if err := os.Remove(filepath.Join(c.Path, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
						result = errors.Join(result, err)
					}
					continue
				}
			}
			// File names use the opening time; a long-lived file can contain much
			// newer entries. Retention follows the final write/compression time.
			backups = append(backups, backup{entry.Name(), info.ModTime(), info.Size()})
		}
		sort.Slice(backups, func(i, j int) bool {
			if backups[i].timestamp.Equal(backups[j].timestamp) {
				return backups[i].name < backups[j].name
			}
			return backups[i].timestamp.After(backups[j].timestamp)
		})
		var bytes int64
		retained := 0
		budget := float64(c.MaxSize) * 1024 * 1024 * float64(c.MaxBackups)
		for _, file := range backups {
			// One budget covers both legacy daily and size backups, compressed or plain.
			if file.timestamp.Before(cutoff) || retained >= c.MaxBackups || float64(bytes)+float64(file.size) > budget {
				if err := os.Remove(filepath.Join(c.Path, file.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					result = errors.Join(result, err)
				}
				continue
			}
			retained++
			bytes += file.size
		}
	}
	return result
}

// Only recognize exact go-zero backup names. Never remove the current file,
// arbitrary files sharing its prefix, directories, or symbolic links.
func backupTime(stream, name, layout string) (time.Time, bool) {
	name = strings.TrimSuffix(name, ".gz")
	if suffix, ok := strings.CutPrefix(name, stream+".log."); ok {
		timestamp, err := time.ParseInLocation(time.DateOnly, suffix, time.Local)
		if err == nil {
			return timestamp, true
		}
	}
	if suffix, ok := strings.CutPrefix(name, stream+"."); ok && strings.HasSuffix(suffix, ".log") {
		if layout == "" {
			layout = time.RFC3339
		}
		value := strings.TrimSuffix(suffix, ".log")
		timestamp, err := time.ParseInLocation(layout, value, time.Local)
		if err != nil && layout != time.RFC3339 {
			// Keep recognizing backups written before a custom layout was enabled.
			timestamp, err = time.Parse(time.RFC3339, value)
		}
		return timestamp, err == nil
	}
	return time.Time{}, false
}
