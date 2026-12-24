package appinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/asset"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNativeAppsRejectNonNativeReleases(t *testing.T) {
	for _, runtime := range []RuntimeManifest{
		{Driver: "docker", Entry: "server.mjs"},
		{Image: "node:22", Entry: "server.mjs"},
	} {
		bundle := Bundle{Name: "App", Runtime: runtime}
		manifest, err := json.Marshal(bundle)
		require.NoError(t, err)
		filename := writeBundleZip(t, map[string]string{
			"meta.json":    string(manifest),
			"package.json": "{}",
			"server.mjs":   "",
		})
		_, err = InspectBundle(filename)
		require.ErrorContains(t, err, "only native Node.js")
		// Restarting a saved release must not run a container workload on the host.
		process, _, err := StartCandidate(t.Context(), Tools{}, t.TempDir(), bundle, uuid.NewString(), nil, nil)
		require.ErrorContains(t, err, "only native Node.js")
		require.Nil(t, process)
	}
}

func TestNativeHelloBundleRunsViaLoopback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js executable required for the native App smoke test")
	}
	files := map[string]string{}
	for _, name := range []string{"meta.json", "package.json", "server.mjs", "index.html"} {
		contents, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "runtime", "native-app-examples", "hello", name))
		require.NoError(t, err)
		files["hello/"+name] = string(contents)
	}
	files["hello/kiosk.json"] = `{"schemaVersion":1,"views":[{"key":"hello","entryPath":"/","readPaths":["/api/info","/events"]}]}`
	store, _ := testkit.NewTestDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	id := uuid.NewString()
	service, err := New(ctx, Options{
		Root:       filepath.Join(t.TempDir(), "apps"),
		Tools:      Tools{Node: node},
		Repository: repo.NewAppInstallationRepo(store),
		Validate: func(_ context.Context, got string) error {
			if got != id {
				return repo.ErrNotFound
			}
			return nil
		},
	})
	require.NoError(t, err)
	defer service.Close()

	archive := writeBundleZip(t, files)
	raw, err := os.ReadFile(archive)
	require.NoError(t, err)
	assets, err := asset.New(ctx, asset.Config{FileRoot: t.TempDir()})
	require.NoError(t, err)
	session := contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "session"})
	item, err := assets.UploadContent(session, asset.UploadContentCommand{
		FileName: "hello.zip", ContentType: "application/zip", Size: int64(len(raw)), UserID: 1, Reader: bytes.NewReader(raw),
	})
	require.NoError(t, err)
	management := &Management{runtime: service, assets: assets, root: t.TempDir()}
	preview, err := management.Preview(session, item["filePath"].(string))
	require.NoError(t, err)
	require.Equal(t, &BundleKiosk{SchemaVersion: 1, Views: []KioskView{
		{Key: "hello", EntryPath: "/", ReadPaths: []string{"/api/info", "/events"}},
	}}, preview.Kiosk)

	installation, err := service.Install(ctx, id, archive)
	require.NoError(t, err)
	require.Equal(t, "running", installation.Status)
	require.NoError(t, service.Stop(ctx, id))
	_, _, err = service.Upstream(id)
	require.Error(t, err)
	require.NoError(t, service.Start(ctx, id))

	saved, err := service.options.Repository.Get(ctx, id)
	require.NoError(t, err)
	bundle, err := management.installedBundle(saved)
	require.NoError(t, err)
	require.Equal(t, preview.Kiosk, bundle.Kiosk)

	upstream, _, err := service.Upstream(id)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", upstream.Hostname())
	upstream.Path = "/apps/" + id + "/api/info"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.String(), nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var info struct{ AppID, BasePath string }
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&info))
	require.Equal(t, id, info.AppID)
	require.Equal(t, "/apps/"+id, info.BasePath)

	upstream.Path = info.BasePath + "/"
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, upstream.String(), nil)
	require.NoError(t, err)
	page, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer page.Body.Close()
	require.Equal(t, http.StatusOK, page.StatusCode)
	require.Equal(t, "text/html; charset=utf-8", page.Header.Get("Content-Type"))
	body, err := io.ReadAll(page.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "<title>Native Hello</title>")
	require.Contains(t, string(body), "./api/info")
	require.Contains(t, string(body), "./events")

	// Removing the declaration on upgrade must not retain the old views.
	delete(files, "hello/kiosk.json")
	_, err = service.Install(ctx, id, writeBundleZip(t, files))
	require.NoError(t, err)
	saved, err = service.options.Repository.Get(ctx, id)
	require.NoError(t, err)
	require.NotContains(t, string(saved.Manifest), `"kiosk"`)

	require.NoError(t, service.Uninstall(ctx, id))
	_, _, err = service.Upstream(id)
	require.Error(t, err)
}
