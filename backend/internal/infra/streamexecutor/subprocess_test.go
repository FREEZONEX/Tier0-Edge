package streamexecutor

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// Keep Unix socket paths below the OS limit, including Windows' longer temp root.
func subprocessPaths(t *testing.T) (string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "t0-exec-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	name := "stream-executor"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return dir, filepath.Join(dir, name)
}

// Dedicated KVM runs stage a verified production binary before starting tests.
func buildSubprocess(t *testing.T, binary string) string {
	t.Helper()
	if staged := os.Getenv("TEST_STREAM_EXECUTOR_BINARY"); staged != "" {
		require.True(t, filepath.IsAbs(staged))
		info, err := os.Stat(staged)
		require.NoError(t, err)
		require.False(t, info.IsDir())
		return staged
	}
	out, err := exec.Command("go", "build", "-buildvcs=false", "-o", binary, "../../../cmd/stream-executor").CombinedOutput()
	require.NoError(t, err, string(out))
	return binary
}
