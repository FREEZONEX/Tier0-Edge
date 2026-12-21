package project

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 覆盖应用镜像准备路径：本地优先、缺失时拉取、拉取失败不回退旧 Harbor。

func installFakeDocker(t *testing.T, localImages []string, pullSucceeds bool) string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "docker.log")
	pullExit := "1"
	if pullSucceeds {
		pullExit = "0"
	}
	script := `#!/bin/sh
set -eu
cmd="$1"
shift
case "$cmd" in
  image)
    image="$4"
    case ",${FAKE_DOCKER_LOCAL_IMAGES:-}," in
      *",$image,"*) printf 'sha256:local\n'; exit 0 ;;
    esac
    exit 1
    ;;
  pull)
    printf 'pull %s\n' "$1" >> "$FAKE_DOCKER_LOG"
    exit "${FAKE_DOCKER_PULL_EXIT:-1}"
    ;;
  *)
    exit 1
    ;;
esac
`
	dockerPath := filepath.Join(dir, "docker")
	require.NoError(t, os.WriteFile(dockerPath, []byte(script), 0o755))
	t.Setenv("PATH", dir)
	t.Setenv("FAKE_DOCKER_LOG", logPath)
	t.Setenv("FAKE_DOCKER_LOCAL_IMAGES", strings.Join(localImages, ","))
	t.Setenv("FAKE_DOCKER_PULL_EXIT", pullExit)
	return logPath
}

func readFakeDockerCalls(t *testing.T, logPath string) string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	return string(data)
}

func TestDockerPullImage_LocalFirstSkipsNetwork(t *testing.T) {
	logPath := installFakeDocker(t, []string{"node:22-alpine"}, true)
	require.NoError(t, dockerPullImage(context.Background(), "node:22-alpine"))
	require.Empty(t, readFakeDockerCalls(t, logPath))
}

func TestDockerPullImage_PullsWhenMissing(t *testing.T) {
	logPath := installFakeDocker(t, nil, true)
	require.NoError(t, dockerPullImage(context.Background(), "node:22-alpine"))
	require.Equal(t, "pull node:22-alpine\n", readFakeDockerCalls(t, logPath))
}

func TestDockerPullImage_PullFailureDoesNotFallbackToHarbor(t *testing.T) {
	logPath := installFakeDocker(t, nil, false)
	err := dockerPullImage(context.Background(), "node:22-alpine")
	require.ErrorContains(t, err, "docker pull node:22-alpine failed")
	require.NotContains(t, err.Error(), "harbor")
	require.Equal(t, "pull node:22-alpine\n", readFakeDockerCalls(t, logPath))
}
