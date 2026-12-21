package appruntime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func nodeScript(t *testing.T, source string) Spec {
	t.Helper()
	node, err := exec.LookPath("node")
	if errors.Is(err, exec.ErrNotFound) {
		t.Skip("Node.js is required for native App process tests")
	}
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.mjs"), []byte(source), 0600))
	return Spec{Node: node, Directory: dir, Arguments: []string{"server.mjs"}, Log: io.Discard}
}

func TestNodeEntryAndEnvironment(t *testing.T) {
	s := nodeScript(t, `
if (process.env.JWT_SECRET || process.env.NODE_OPTIONS || process.env.PGPASSWORD) process.exit(23);
console.log(process.env.APP_ID, process.env.NODE_ENV, process.argv[2]);
`)
	t.Setenv("JWT_SECRET", "parent-only")
	t.Setenv("PGPASSWORD", "parent-only")
	t.Setenv("NODE_OPTIONS", "--invalid-parent-option")
	var out bytes.Buffer
	s.Log = bufio.NewWriter(&out)
	s.Arguments = append(s.Arguments, "--script-argument")
	s.Environment = map[string]string{"APP_ID": "demo"}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, Run(ctx, s))
	require.Equal(t, "demo production --script-argument\n", out.String())

	for _, arg := range []string{"", "-e", "--eval=42", "--inspect"} {
		s.Arguments = []string{arg}
		_, err := Start(s)
		require.ErrorContains(t, err, "script entry")
	}
	s.Arguments = []string{"server.mjs"}
	s.Environment["NODE_OPTIONS"] = "--inspect"
	_, err := Start(s)
	require.ErrorContains(t, err, "environment key")
}

func TestNodeExitBeforeHealth(t *testing.T) {
	s := nodeScript(t, "process.exit(17)")
	p, err := Start(s)
	require.NoError(t, err)
	defer p.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	port, err := AllocatePort()
	require.NoError(t, err)
	require.ErrorContains(t, p.WaitHealthy(ctx, port, "/"), "exited")
	var exit *exec.ExitError
	require.ErrorAs(t, p.Wait(ctx), &exit)
	require.Equal(t, 17, exit.ExitCode())
}

func TestNodeProcessTree(t *testing.T) {
	for _, mode := range []string{"stop", "parent-exit"} {
		t.Run(mode, func(t *testing.T) {
			s := nodeScript(t, `
import { spawn } from "node:child_process";
import http from "node:http";
if (process.argv[2] === "child") {
  setTimeout(() => process.exit(1), 20000).unref();
  http.createServer((req, res) => {
    res.writeHead(req.url === "/healthz" ? 200 : 503);
    res.end("ready", () => {
      if (process.env.EXIT_PARENT) process.send("done");
    });
  }).listen(Number(process.env.PORT), "127.0.0.1");
} else {
  const child = spawn(process.execPath, ["server.mjs", "child"], {stdio: ["ignore", "inherit", "inherit", "ipc"]});
  child.on("message", () => process.exit(7));
}
`)
			port, err := AllocatePort()
			require.NoError(t, err)
			s.Environment = map[string]string{"PORT": strconv.Itoa(port)}
			if mode == "parent-exit" {
				s.Environment["EXIT_PARENT"] = "1"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			p, err := Start(s)
			require.NoError(t, err)
			defer p.Stop()
			require.Error(t, p.WaitHealthy(ctx, port, "//invalid"))
			require.NoError(t, p.WaitHealthy(ctx, port, "/healthz"))
			if mode == "stop" {
				short, stop := context.WithTimeout(ctx, 450*time.Millisecond)
				defer stop()
				require.ErrorIs(t, p.WaitHealthy(short, port, "/not-ready"), context.DeadlineExceeded)
				require.NoError(t, p.Stop())
			} else {
				var exit *exec.ExitError
				require.ErrorAs(t, p.Wait(ctx), &exit)
				require.Equal(t, 7, exit.ExitCode())
			}
			require.NoError(t, p.Stop())
			select {
			case <-p.Done():
			default:
				t.Fatal("process did not exit")
			}
			require.Eventually(t, func() bool {
				c, err := net.DialTimeout("tcp4", "127.0.0.1:"+strconv.Itoa(port), time.Second)
				if err != nil {
					return true
				}
				c.Close()
				return false
			}, 3*time.Second, 50*time.Millisecond)
		})
	}
}
