package cnc

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFOCASHelperABI(t *testing.T) {
	cc, e := exec.LookPath("cc")
	if e != nil {
		t.Skip("requires a C compiler for the synthetic FOCAS ABI")
	}
	dir := t.TempDir()
	helper := filepath.Join(dir, "reader")
	marker := filepath.Join(dir, "released")
	cmd := exec.Command(cc, "-Wall", "-Werror", "-std=c99", "-Itestdata/focas", "focas-helper/reader.c", "-o", helper)
	out, e := cmd.CombinedOutput()
	require.NoError(t, e, "%s", out)
	t.Setenv("TIER0_FOCAS_READER", helper)
	t.Setenv("TIER0_FIXTURE_RELEASE", marker)
	for _, op := range []string{"status", "program"} {
		v, e := focas(context.Background(), "127.0.0.1:8193", op)
		require.NoError(t, e)
		if op == "status" {
			require.Equal(t, 3, v.(map[string]int)["run"])
		} else {
			require.Equal(t, 9007, v.(map[string]int)["current"])
		}
	}
	t.Setenv("TIER0_FIXTURE_FAIL", "1")
	_, e = focas(context.Background(), "127.0.0.1:8193", "status")
	require.Error(t, e)
	lines, e := os.ReadFile(marker)
	require.NoError(t, e)
	require.Equal(t, "released\nreleased\nreleased\n", string(lines))
}
