package appinstall

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAppLogWriterTrimsLegacyActiveLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "release.log")
	content := bytes.Repeat([]byte("0123456789"), 25)
	require.NoError(t, os.WriteFile(path, content, 0600))
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, old, old))

	writer, err := openAppLogWriter(path, 100, 2, 24*time.Hour)
	require.NoError(t, err)
	defer writer.Close()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content[len(content)-100:], data)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.WithinDuration(t, old, info.ModTime(), time.Second)
	_, err = os.Stat(path + ".1")
	require.True(t, os.IsNotExist(err))
}

func TestAppLogWriterRotatesAndBoundsBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "release.log")
	writer, err := openAppLogWriter(path, 10, 2, 24*time.Hour)
	require.NoError(t, err)
	defer writer.Close()

	for _, value := range []string{"0123456789", "abcdefghij", "ABCDEFGHIJ"} {
		n, err := writer.Write([]byte(value))
		require.NoError(t, err)
		require.Equal(t, len(value), n)
	}
	active, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "ABCDEFGHIJ", string(active))
	first, err := os.ReadFile(path + ".1")
	require.NoError(t, err)
	require.Equal(t, "abcdefghij", string(first))
	second, err := os.ReadFile(path + ".2")
	require.NoError(t, err)
	require.Equal(t, "0123456789", string(second))
	_, err = os.Stat(path + ".3")
	require.True(t, os.IsNotExist(err))
}

func TestAppLogWriterSplitsLargeWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "release.log")
	writer, err := openAppLogWriter(path, 5, 3, 24*time.Hour)
	require.NoError(t, err)
	defer writer.Close()

	n, err := writer.Write([]byte("0123456789AB"))
	require.NoError(t, err)
	require.Equal(t, 12, n)
	active, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "AB", string(active))
	for index, want := range map[string]string{"1": "56789", "2": "01234"} {
		data, err := os.ReadFile(path + "." + index)
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
}

func TestAppLogWriterMaintainsBackupAgeAndSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "release.log")
	now := time.Now()
	write := func(name, content string, mod time.Time) {
		t.Helper()
		filename := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(filename, []byte(content), 0600))
		require.NoError(t, os.Chtimes(filename, mod, mod))
	}
	write("release.log", "active", now.Add(-48*time.Hour))
	write("release.log.1", "old", now.Add(-2*time.Hour))
	write("release.log.2", "new", now.Add(-time.Minute))
	write("release.log.3", "oversized", now)

	writer := &appLogWriter{path: path, maxBytes: 5, backups: 3, keepAge: time.Hour}
	require.NoError(t, writer.maintain(now))
	_, err := os.Stat(path + ".1")
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(path + ".2")
	require.NoError(t, err)
	_, err = os.Stat(path + ".3")
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(path)
	require.NoError(t, err)
}

func TestCleanupAppLogsRemovesOldReleases(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"current.log", "current.log.1", "current.configuration",
		"old.log", "old.log.2", "old.configuration",
		"notes.txt", "current.log.invalid",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "old.log.d"), 0700))

	require.NoError(t, cleanupAppLogs(dir, "current", ""))
	for _, name := range []string{"current.log", "current.log.1", "current.configuration", "notes.txt", "current.log.invalid"} {
		_, err := os.Stat(filepath.Join(dir, name))
		require.NoError(t, err, name)
	}
	for _, name := range []string{"old.log", "old.log.2", "old.configuration"} {
		_, err := os.Stat(filepath.Join(dir, name))
		require.True(t, os.IsNotExist(err), name)
	}
	_, err := os.Stat(filepath.Join(dir, "old.log.d"))
	require.NoError(t, err)
	require.NoError(t, cleanupAppLogs(filepath.Join(dir, "missing"), "current"))
}

func TestServiceCleanupReleaseLogsValidatesIdentity(t *testing.T) {
	root := t.TempDir()
	service := &Service{options: Options{Root: root}}
	id := uuid.NewString()
	logs := filepath.Join(root, id, "logs")
	require.NoError(t, os.MkdirAll(logs, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(logs, "current.log"), []byte("current"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(logs, "old.log"), []byte("old"), 0600))

	service.cleanupReleaseLogs("../outside", "current")
	service.cleanupReleaseLogs(id, "current")
	_, err := os.Stat(filepath.Join(logs, "current.log"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(logs, "old.log"))
	require.True(t, os.IsNotExist(err))
}
