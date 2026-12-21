package appinstall

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"backend/internal/appgateway"
	"backend/internal/config"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDeploymentAccessNormalization(t *testing.T) {
	c, err := normalizeConfiguration(&DeploymentConfiguration{Name: "App", AccessMode: "subdomain", Domains: []string{" SECOND.Example.test ", "first.example.test"}}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"second.example.test", "first.example.test"}, c.Domains)
	for _, domain := range []string{"https://example.test", "example.test:443", "*.example.test", "example.test/", "example.test.", "localhost", "127.0.0.1", "bad..test", "-bad.test"} {
		t.Run(domain, func(t *testing.T) {
			_, err := normalizeConfiguration(&DeploymentConfiguration{Name: "App", AccessMode: "subdomain", Domains: []string{domain}}, nil)
			require.Error(t, err)
		})
	}
	_, err = normalizeConfiguration(&DeploymentConfiguration{Name: "App", AccessMode: "subdomain", Domains: []string{"one.test", "ONE.test"}}, nil)
	require.Error(t, err)
	_, err = normalizeConfiguration(&DeploymentConfiguration{Name: "App", AccessMode: "port", Port: 65536}, nil)
	require.Error(t, err)
	path, err := normalizeConfiguration(&DeploymentConfiguration{Name: "App", AccessMode: "path", Port: 32000, Domains: []string{"unused.invalid/"}}, nil)
	require.NoError(t, err)
	require.Zero(t, path.Port)
	require.Empty(t, path.Domains)
	previous := &DeploymentConfiguration{Name: "App", AccessMode: "subdomain", Domains: []string{"generated.example.test"}, GeneratedDomains: true}
	public := maskedConfiguration(previous)
	require.False(t, public.GeneratedDomains)
	unchanged, err := normalizeConfiguration(public, previous)
	require.NoError(t, err)
	require.True(t, unchanged.GeneratedDomains)
	public.Domains = []string{"custom.example.test"}
	changed, err := normalizeConfiguration(public, previous)
	require.NoError(t, err)
	require.False(t, changed.GeneratedDomains)
	public.Domains = nil
	automatic, err := normalizeConfiguration(public, previous)
	require.NoError(t, err)
	require.True(t, automatic.GeneratedDomains)
}

func TestNativeGeneratedDomainReconciliation(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	gateway := appgateway.NewGateway(config.Config{AppGateway: config.AppGatewayConfig{Enabled: true, DefaultAccessMode: "subdomain", SubdomainSuffix: "new.example.test", ExternalHost: "portal.example.test", Scheme: "http", PortRangeStart: 32000, PortRangeEnd: 32019}})
	gateway.BindNativeHandler(func(http.ResponseWriter, *http.Request, string) {})
	root := filepath.Join(t.TempDir(), "apps")
	require.NoError(t, os.Mkdir(root, 0700))
	service, err := New(ctx, Options{Root: root, ConfigurationKey: strings.Repeat("native-access-key-", 3), AccessGateway: gateway, Repository: repo.NewAppInstallationRepo(store), Validate: func(context.Context, string) error { return nil }})
	require.NoError(t, err)
	defer service.Close()
	id := uuid.NewString()
	defaults := &DeploymentConfiguration{Name: "Generated", AccessMode: "path"}
	service.initialAccess(id, defaults)
	require.Equal(t, "subdomain", defaults.AccessMode)
	require.True(t, defaults.GeneratedDomains)
	require.Equal(t, strings.ReplaceAll(id, "-", "")+".new.example.test", defaults.Domains[0])
	install := func(id, domain string, generated bool) repo.AppInstallation {
		settings := &DeploymentConfiguration{Name: "App", AccessMode: "subdomain", Domains: []string{domain}, GeneratedDomains: generated, Environment: []EnvironmentVariable{}, Volumes: []Volume{}}
		ref, err := service.saveConfiguration(id, settings)
		require.NoError(t, err)
		manifest, err := json.Marshal(Bundle{Name: "Original package", ConfigurationRef: ref})
		require.NoError(t, err)
		r, err := service.options.Repository.Begin(ctx, id, "initial")
		require.NoError(t, err)
		require.NoError(t, service.options.Repository.Commit(ctx, id, "initial", r.Revision, "release", manifest, "digest", "App", "1", []repo.AppGatewayRoute{{OwnerKind: "native", AppID: id, AccessMode: "subdomain", Domain: domain}}))
		r, err = service.options.Repository.Get(ctx, id)
		require.NoError(t, err)
		return r
	}
	old := install(id, "generated.old.example.test", true)
	require.NoError(t, service.reconcileGeneratedAccess(ctx, old, ""))
	retained, err := service.options.Repository.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, old.Revision, retained.Revision)
	require.Equal(t, old.Manifest, retained.Manifest)
	retainedRoutes, err := repo.NewAppGatewayRouteRepo(store).ListNative(ctx, id)
	require.NoError(t, err)
	require.Len(t, retainedRoutes, 1)
	require.Equal(t, "generated.old.example.test", retainedRoutes[0].Domain)
	require.NoError(t, service.reconcileGeneratedAccess(ctx, old, "new.example.test"))
	current, err := service.options.Repository.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, old.Revision+1, current.Revision)
	var bundle Bundle
	require.NoError(t, json.Unmarshal(current.Manifest, &bundle))
	require.NoError(t, service.loadConfiguration(&bundle, id))
	require.True(t, bundle.Configuration.GeneratedDomains)
	require.Equal(t, defaults.Domains, bundle.Configuration.Domains)
	native, err := repo.NewAppGatewayRouteRepo(store).ListNative(ctx, id)
	require.NoError(t, err)
	require.Len(t, native, 1)
	require.Equal(t, defaults.Domains[0], native[0].Domain)
	customID := uuid.NewString()
	custom := install(customID, "customer.old.example.test", false)
	require.NoError(t, service.reconcileGeneratedAccess(ctx, custom, "new.example.test"))
	same, err := service.options.Repository.Get(ctx, customID)
	require.NoError(t, err)
	require.Equal(t, custom.Revision, same.Revision)
	require.Equal(t, custom.Manifest, same.Manifest)
	urls, err := service.EntryURLs(ctx, id, "")
	require.NoError(t, err)
	require.Equal(t, "http://"+defaults.Domains[0]+"/", urls[0])
}

func TestNativePathModeAndDisabledPortMigration(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	disabled := false
	gateway := appgateway.NewGatewayInstance(config.Config{AppGateway: config.AppGatewayConfig{
		Enabled:           true,
		DefaultAccessMode: "path",
		PortModeEnabled:   &disabled,
		ExternalHost:      "192.0.2.24",
		ExternalPort:      18443,
		Scheme:            "https",
		PortRangeStart:    30000,
		PortRangeEnd:      30099,
	}})
	gateway.BindNativeHandler(func(http.ResponseWriter, *http.Request, string) {})

	root := filepath.Join(t.TempDir(), "apps")
	require.NoError(t, os.Mkdir(root, 0700))
	service, err := New(ctx, Options{
		Root:             root,
		ConfigurationKey: strings.Repeat("k3s-path-access-key-", 2),
		AccessGateway:    gateway,
		Repository:       repo.NewAppInstallationRepo(store),
		Validate:         func(context.Context, string) error { return nil },
	})
	require.NoError(t, err)
	defer service.Close()

	// Capabilities hide "port" and advertise "path" as defaultMode.
	caps := service.accessCapabilities()
	require.Equal(t, true, caps["enabled"])
	require.Equal(t, []string{"path", "subdomain"}, caps["modes"])
	require.Equal(t, "path", caps["defaultMode"])
	require.Equal(t, 0, caps["portRangeStart"])
	require.Equal(t, 0, caps["portRangeEnd"])

	// initialAccess selects "path" even when ExternalHost is configured.
	id := uuid.NewString()
	initial := &DeploymentConfiguration{Name: "K3s App"}
	service.initialAccess(id, initial)
	require.Equal(t, "path", initial.AccessMode)
	require.Zero(t, initial.Port)

	// Explicitly submitting accessMode="port" is rejected.
	err = service.validateAccess(ctx, id, &DeploymentConfiguration{Name: "K3s App", AccessMode: "port"})
	require.ErrorContains(t, err, "dedicated port access mode is disabled")

	// Path mode validation succeeds and EntryURLs resolves against platform main origin.
	require.NoError(t, service.validateAccess(ctx, id, initial))

	// Simulate a persisted legacy K3s installation that had accessMode="port" + port route.
	legacyID := uuid.NewString()
	legacyConfig := &DeploymentConfiguration{
		Name:        "Legacy Port App",
		AccessMode:  "port",
		Port:        30003,
		Environment: []EnvironmentVariable{},
		Volumes:     []Volume{},
	}
	ref, err := service.saveConfiguration(legacyID, legacyConfig)
	require.NoError(t, err)
	manifest, err := json.Marshal(Bundle{Name: "Legacy Port App", ConfigurationRef: ref})
	require.NoError(t, err)
	row, err := service.options.Repository.Begin(ctx, legacyID, "legacy-install")
	require.NoError(t, err)
	require.NoError(t, service.options.Repository.Commit(
		ctx, legacyID, "legacy-install", row.Revision, "release", manifest, "digest", "Legacy Port App", "1",
		[]repo.AppGatewayRoute{{OwnerKind: "native", AppID: legacyID, AccessMode: "port", Port: 30003}},
	))
	persisted, err := service.options.Repository.Get(ctx, legacyID)
	require.NoError(t, err)

	// Reconciling on upgrade migrates the persisted port instance cleanly back to path mode.
	require.NoError(t, service.reconcileGeneratedAccess(ctx, persisted, ""))
	migrated, err := service.options.Repository.Get(ctx, legacyID)
	require.NoError(t, err)
	require.Equal(t, persisted.Revision+1, migrated.Revision)

	var updatedBundle Bundle
	require.NoError(t, json.Unmarshal(migrated.Manifest, &updatedBundle))
	require.NoError(t, service.loadConfiguration(&updatedBundle, legacyID))
	require.Equal(t, "path", updatedBundle.Configuration.AccessMode)
	require.Zero(t, updatedBundle.Configuration.Port)

	routes, err := repo.NewAppGatewayRouteRepo(store).ListNative(ctx, legacyID)
	require.NoError(t, err)
	require.Empty(t, routes)

	urls, err := service.EntryURLs(ctx, legacyID, "https://192.0.2.24:18443")
	require.NoError(t, err)
	require.Equal(t, []string{"https://192.0.2.24:18443/apps/" + legacyID + "/"}, urls)
}

func TestRestoreMigratesPersistedPortPrebuiltAppAndRelocatesIdempotently(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	disabled := false
	gateway := appgateway.NewGatewayInstance(config.Config{AppGateway: config.AppGatewayConfig{
		Enabled:           true,
		DefaultAccessMode: "path",
		PortModeEnabled:   &disabled,
		ExternalHost:      "192.0.2.24",
		ExternalPort:      18443,
		Scheme:            "https",
	}})
	gateway.BindNativeHandler(func(http.ResponseWriter, *http.Request, string) {})

	// Fake "node" executable implemented via python3 stdlib HTTP server so the
	// test runs deterministically without depending on a host Node binary.
	probeFile := filepath.Join(t.TempDir(), "basepath.txt")
	fakeNode := filepath.Join(t.TempDir(), "fake-node")
	script := `#!/usr/bin/env python3
import http.server, os, pathlib, sys
pathlib.Path(os.environ["PROBE_FILE"]).write_text(os.environ.get("APP_BASE_PATH", ""))
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"ok")
    def log_message(self, *args):
        pass
server = http.server.HTTPServer(("127.0.0.1", int(os.environ["PORT"])), Handler)
server.serve_forever()
`
	require.NoError(t, os.WriteFile(fakeNode, []byte(script), 0o700))

	root := filepath.Join(t.TempDir(), "apps")
	require.NoError(t, os.Mkdir(root, 0o700))
	service, err := New(ctx, Options{
		Root:             root,
		ConfigurationKey: strings.Repeat("k3s-restore-key-", 3),
		AccessGateway:    gateway,
		Tools:            Tools{Node: fakeNode},
		Repository:       repo.NewAppInstallationRepo(store),
		Validate:         func(context.Context, string) error { return nil },
		Environment: func(context.Context, string) (map[string]string, error) {
			return map[string]string{"PROBE_FILE": probeFile}, nil
		},
	})
	require.NoError(t, err)
	defer service.Close()

	appID := uuid.NewString()
	releaseID := uuid.NewString()
	releaseDir, err := service.releasePath(appID, releaseID)
	require.NoError(t, err)
	metaDir, err := service.relocateDir(appID, releaseID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(releaseDir, "dist", "assets"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, appID, "logs"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(releaseDir, "server.mjs"), []byte("// entry"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(releaseDir, "dist", "index.html"), []byte(`<link href="/__TIER0_BASE__/assets/app.css"><script src="/__TIER0_BASE__/assets/app.js"></script>`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(releaseDir, "dist", "assets", "app.js"), []byte(`fetch("/__TIER0_BASE__/api/items")`), 0o600))

	// Simulate the release initially deployed under dedicated "port" mode (relocated to "").
	portConfig := &DeploymentConfiguration{
		Name:        "Prebuilt Port App",
		AccessMode:  "port",
		Port:        30003,
		Environment: []EnvironmentVariable{},
		Volumes:     []Volume{},
	}
	bundle := Bundle{
		Name: "Prebuilt Port App",
		Runtime: RuntimeManifest{
			ArtifactMode:   "prebuilt",
			SourceDir:      ".",
			Entry:          "server.mjs",
			HealthPath:     "/health",
			BasePathToken:  "/__TIER0_BASE__",
			StaticPrefixes: []string{"/assets/"},
		},
		Configuration: portConfig,
	}
	require.NoError(t, relocatePrebuiltBasePath(ctx, releaseDir, metaDir, bundle, appID))
	htmlBefore, err := os.ReadFile(filepath.Join(releaseDir, "dist", "index.html"))
	require.NoError(t, err)
	require.Equal(t, `<link href="/assets/app.css"><script src="/assets/app.js"></script>`, string(htmlBefore))

	ref, err := service.saveConfiguration(appID, portConfig)
	require.NoError(t, err)
	bundle.ConfigurationRef = ref
	manifest, err := json.Marshal(bundle)
	require.NoError(t, err)
	row, err := service.options.Repository.Begin(ctx, appID, "legacy-prebuilt-install")
	require.NoError(t, err)
	require.NoError(t, service.options.Repository.Commit(
		ctx, appID, "legacy-prebuilt-install", row.Revision, releaseID, manifest, "digest", "Prebuilt Port App", "1",
		[]repo.AppGatewayRoute{{OwnerKind: "native", AppID: appID, AccessMode: "port", Port: 30003}},
	))

	// First Restore(): migrates port -> path, relocates dist/ from "" to "/apps/<appID>", and starts the process.
	require.NoError(t, service.Restore(ctx))
	afterFirst, err := service.options.Repository.Get(ctx, appID)
	require.NoError(t, err)
	require.Equal(t, "running", afterFirst.Status)
	require.False(t, service.ServesAtRoot(appID))

	wantHTML := `<link href="/apps/` + appID + `/assets/app.css"><script src="/apps/` + appID + `/assets/app.js"></script>`
	wantJS := `fetch("/apps/` + appID + `/api/items")`
	gotHTML, err := os.ReadFile(filepath.Join(releaseDir, "dist", "index.html"))
	require.NoError(t, err)
	require.Equal(t, wantHTML, string(gotHTML))
	gotJS, err := os.ReadFile(filepath.Join(releaseDir, "dist", "assets", "app.js"))
	require.NoError(t, err)
	require.Equal(t, wantJS, string(gotJS))
	probed, err := os.ReadFile(probeFile)
	require.NoError(t, err)
	require.Equal(t, "/apps/"+appID, string(probed))

	routes, err := repo.NewAppGatewayRouteRepo(store).ListNative(ctx, appID)
	require.NoError(t, err)
	require.Empty(t, routes)

	// Second Restore() after Stop() + desired_state=running: idempotent, no double relocation, no extra revision bump.
	require.NoError(t, service.Stop(ctx, appID))
	require.NoError(t, service.options.Repository.SetState(ctx, appID, "running", "stopped", ""))
	require.NoError(t, service.Restore(ctx))

	afterSecond, err := service.options.Repository.Get(ctx, appID)
	require.NoError(t, err)
	require.Equal(t, afterFirst.Revision, afterSecond.Revision, "second Restore must not bump revision again")
	require.Equal(t, "running", afterSecond.Status)
	require.False(t, service.ServesAtRoot(appID))

	gotHTML2, err := os.ReadFile(filepath.Join(releaseDir, "dist", "index.html"))
	require.NoError(t, err)
	require.Equal(t, wantHTML, string(gotHTML2), "relocated HTML must remain identical and not double-prefixed")
	gotJS2, err := os.ReadFile(filepath.Join(releaseDir, "dist", "assets", "app.js"))
	require.NoError(t, err)
	require.Equal(t, wantJS, string(gotJS2), "relocated JS must remain identical and not double-prefixed")
}
