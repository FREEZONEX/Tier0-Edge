//go:build !windows

package onboard

// Exercise the real Unix listener, filesystem boundary, HTTP limits and secret
// redaction. The fixture exposes no business or network fallback.
import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"backend/internal/domain/cluster"
	"github.com/stretchr/testify/require"
)

type testService struct {
	err   error
	calls int
}

func (s *testService) OnboardIdentity(context.Context) (cluster.OnboardIdentity, error) {
	return cluster.OnboardIdentity{InstallationID: "device"}, s.err
}
func (s *testService) OnboardStatus(context.Context) (*cluster.OnboardStatus, error) {
	return &cluster.OnboardStatus{Phase: "unbound"}, s.err
}
func (s *testService) OnboardConnect(context.Context, cluster.OnboardConnectionRequest) (*cluster.OnboardStatus, error) {
	s.calls++
	return &cluster.OnboardStatus{Phase: "connecting"}, s.err
}

func socketDirectory(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "t0ob-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(directory) })
	require.NoError(t, os.Chmod(directory, 0710))
	return directory
}

func TestUnixBoundaryAndHTTP(t *testing.T) {
	server, err := Start("", "", nil)
	require.NoError(t, err)
	require.Nil(t, server)
	directory := socketDirectory(t)
	socket := filepath.Join(directory, "api.sock")
	service := &testService{}
	server, err = Start(socket, "https://cloud.example", service)
	require.NoError(t, err)
	defer server.Close()
	info, err := os.Stat(socket)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0660), info.Mode().Perm())
	_, err = Start(socket, "https://cloud.example", service)
	require.Error(t, err)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	request := func(method, path, body string) (int, string) {
		req, err := http.NewRequest(method, "http://local"+path, strings.NewReader(body))
		require.NoError(t, err)
		response, err := client.Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
		return response.StatusCode, string(raw)
	}
	code, body := request("GET", "/v1/identity", "")
	require.Equal(t, 200, code)
	require.Contains(t, body, "device")
	code, _ = request("POST", "/v1/connection", `{"accessToken":"test-only","cloudOrigin":"https://cloud.example","workspaceId":"workspace","nodeId":"node"}`)
	require.Equal(t, 202, code)
	require.Equal(t, 1, service.calls)
	for _, body := range []string{`{"unknown":true}`, `{} {}`, strings.Repeat(" ", 16*1024) + `{}`} {
		code, _ = request("POST", "/v1/connection", body)
		require.Equal(t, 400, code)
	}
	require.Equal(t, 1, service.calls)
	for _, path := range []string{"/api/core/fleet/current/connection", "/v1/connection?token=secret"} {
		code, _ = request("POST", path, `{}`)
		require.Contains(t, []int{400, 404}, code)
	}
	service.err = errors.New("remote secret test-only-credential")
	code, body = request("GET", "/v1/status", "")
	require.Equal(t, 503, code)
	require.NotContains(t, body, "test-only-credential")
	var value map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &value))
	require.Equal(t, "ONBOARD_BACKEND_UNAVAILABLE", value["error"].(map[string]any)["code"])
}

func TestUnixRejectsUnsafePaths(t *testing.T) {
	directory := socketDirectory(t)
	socket := filepath.Join(directory, "api.sock")
	for _, mode := range []os.FileMode{0770, 0711, 0777} {
		require.NoError(t, os.Chmod(directory, mode))
		_, _, err := listen(socket)
		require.Error(t, err)
	}
	require.NoError(t, os.Chmod(directory, 0710))
	require.NoError(t, os.WriteFile(socket, []byte("retain"), 0600))
	_, _, err := listen(socket)
	require.Error(t, err)
	raw, err := os.ReadFile(socket)
	require.NoError(t, err)
	require.Equal(t, "retain", string(raw))
	require.NoError(t, os.Remove(socket))
	require.NoError(t, os.Symlink(filepath.Join(directory, "absent"), socket))
	_, _, err = listen(socket)
	require.Error(t, err)
	require.NoError(t, os.Remove(socket))
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	old.SetUnlinkOnClose(false)
	require.NoError(t, old.Close())
	listener, cleanup, err := listen(socket)
	require.NoError(t, err)
	require.NoError(t, listener.Close())
	cleanup()
	_, err = os.Lstat(socket)
	require.True(t, os.IsNotExist(err))
}

// Run in an isolated Linux container with a precreated backend-owned 02710
// directory whose group is deliberately absent from the backend's groups.
func TestUnixSetgidWithoutMembership(t *testing.T) {
	directory := os.Getenv("ONBOARD_TEST_SETGID_DIRECTORY")
	if directory == "" {
		t.Skip("requires isolated Linux group-inheritance fixture")
	}
	info, err := os.Stat(directory)
	require.NoError(t, err)
	parent := info.Sys().(*syscall.Stat_t)
	require.NotEqual(t, os.Getegid(), int(parent.Gid))
	groups, err := os.Getgroups()
	require.NoError(t, err)
	require.NotContains(t, groups, int(parent.Gid))
	socket := filepath.Join(directory, "api.sock")
	server, err := Start(socket, "https://cloud.example", &testService{})
	require.NoError(t, err)
	defer server.Close()
	info, err = os.Stat(socket)
	require.NoError(t, err)
	require.Equal(t, parent.Gid, info.Sys().(*syscall.Stat_t).Gid)
	require.Equal(t, os.FileMode(0660), info.Mode().Perm())
}
