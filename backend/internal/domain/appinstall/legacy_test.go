package appinstall

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"backend/internal/appruntime"
	"github.com/stretchr/testify/require"
)

func TestInspectBundleStructuredPortableBuildCommands(t *testing.T) {
	cases := []struct {
		name           string
		buildArgs      string
		scriptsJSON    string
		wantManager    string
		wantBuild      string
		wantPrune      bool
		metaRuntimeRaw string
	}{
		{
			name:        "npm ci + npm run build + npm prune --omit=dev",
			buildArgs:   `['sh', '-c', 'npm ci && npm run build && npm prune --omit=dev']`,
			scriptsJSON: `{"build":"vite build"}`,
			wantManager: "npm",
			wantBuild:   "build",
			wantPrune:   true,
		},
		{
			name:        "v62 source bundle npm ci + npm run build:deploy + npm prune --omit=dev",
			buildArgs:   `['sh', '-c', 'npm ci && npm run build:deploy && npm prune --omit=dev']`,
			scriptsJSON: `{"build":"vite build","build:deploy":"vite build --mode deploy"}`,
			wantManager: "npm",
			wantBuild:   "build:deploy",
			wantPrune:   true,
		},
		{
			name:        "npm install + npm run build:deploy without prune",
			buildArgs:   `['sh', '-c', 'npm install && npm run build:deploy']`,
			scriptsJSON: `{"build:deploy":"vite build"}`,
			wantManager: "npm",
			wantBuild:   "build:deploy",
			wantPrune:   false,
		},
		{
			name:        "npm ci + npm run build_prod + npm prune --production with extra whitespace",
			buildArgs:   `['sh', '-c', '  npm ci   &&   npm run build_prod   &&   npm prune --production  ']`,
			scriptsJSON: `{"build_prod":"vite build"}`,
			wantManager: "npm",
			wantBuild:   "build_prod",
			wantPrune:   true,
		},
		{
			name:        "pnpm frozen-lockfile + build:deploy + prune --prod",
			buildArgs:   `['sh', '-c', 'pnpm install --frozen-lockfile && pnpm run build:deploy && pnpm prune --prod']`,
			scriptsJSON: `{"build:deploy":"vite build"}`,
			wantManager: "pnpm",
			wantBuild:   "build:deploy",
			wantPrune:   true,
		},
		{
			name:        "pnpm install + build without prune",
			buildArgs:   `['sh', '-c', 'pnpm install && pnpm run build']`,
			scriptsJSON: `{"build":"vite build"}`,
			wantManager: "pnpm",
			wantBuild:   "build",
			wantPrune:   false,
		},
		{
			name:        "direct npm run build:deploy",
			buildArgs:   `['npm', 'run', 'build:deploy']`,
			scriptsJSON: `{"build:deploy":"vite build"}`,
			wantManager: "npm",
			wantBuild:   "build:deploy",
			wantPrune:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			zipPath := writeBundleZip(t, map[string]string{
				"meta.json":     `{"name":"Portable Build App","appId":"cloud-app-1"}`,
				"artifact.toml": "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[services.production.build]\nargs=" + tc.buildArgs + "\n",
				"package.json":  `{"name":"portable-app","scripts":` + tc.scriptsJSON + `}`,
				"server.mjs":    "console.log('ready');",
			})
			b, err := InspectBundle(zipPath)
			require.NoError(t, err)
			require.Equal(t, tc.wantManager, b.Runtime.PackageManager)
			require.Equal(t, tc.wantBuild, b.Runtime.BuildScript)
			require.Equal(t, tc.wantPrune, b.Runtime.PruneProduction)
			require.Equal(t, "server.mjs", b.Runtime.Entry)
		})
	}
}

func TestInspectBundleMetaRuntimePrecedenceOverArtifactToml(t *testing.T) {
	t.Run("explicit meta.json buildScript and entry take precedence over artifact.toml", func(t *testing.T) {
		zipPath := writeBundleZip(t, map[string]string{
			"meta.json": `{
				"name": "Meta Priority App",
				"appId": "meta-priority-1",
				"runtime": {
					"entry": "custom-server.mjs",
					"buildScript": "build:custom",
					"pruneProduction": false
				}
			}`,
			"artifact.toml":     "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[services.production.build]\nargs=['sh','-c','npm ci && npm run build:deploy && npm prune --omit=dev']\n",
			"package.json":      `{"name":"meta-priority","scripts":{"build:custom":"vite build","build:deploy":"vite build"}}`,
			"custom-server.mjs": "console.log('custom');",
			"server.mjs":        "console.log('legacy');",
		})
		b, err := InspectBundle(zipPath)
		require.NoError(t, err)
		require.Equal(t, "custom-server.mjs", b.Runtime.Entry)
		require.Equal(t, "build:custom", b.Runtime.BuildScript)
		require.False(t, b.Runtime.PruneProduction)
	})

	t.Run("explicit meta.json startScript takes precedence over artifact.toml run args", func(t *testing.T) {
		zipPath := writeBundleZip(t, map[string]string{
			"meta.json": `{
				"name": "Meta Start App",
				"runtime": {
					"startScript": "serve"
				}
			}`,
			"artifact.toml": "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[services.production.build]\nargs=['sh','-c','npm ci && npm run build:deploy && npm prune --omit=dev']\n",
			"package.json":  `{"name":"meta-start","scripts":{"serve":"node server.mjs","build:deploy":"vite build"}}`,
			"server.mjs":    "console.log('ready');",
		})
		b, err := InspectBundle(zipPath)
		require.NoError(t, err)
		require.Equal(t, "", b.Runtime.Entry)
		require.Equal(t, "serve", b.Runtime.StartScript)
		require.Equal(t, "build:deploy", b.Runtime.BuildScript)
		require.True(t, b.Runtime.PruneProduction)
	})

	t.Run("explicit meta.json pruneProduction false is preserved even when buildScript falls back to artifact.toml", func(t *testing.T) {
		zipPath := writeBundleZip(t, map[string]string{
			"meta.json": `{
				"name": "No Prune App",
				"runtime": {
					"pruneProduction": false
				}
			}`,
			"artifact.toml": "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[services.production.build]\nargs=['sh','-c','npm ci && npm run build:deploy && npm prune --omit=dev']\n",
			"package.json":  `{"name":"no-prune","scripts":{"build:deploy":"vite build"}}`,
			"server.mjs":    "console.log('ready');",
		})
		b, err := InspectBundle(zipPath)
		require.NoError(t, err)
		require.Equal(t, "server.mjs", b.Runtime.Entry)
		require.Equal(t, "build:deploy", b.Runtime.BuildScript)
		require.Equal(t, "npm", b.Runtime.PackageManager)
		require.False(t, b.Runtime.PruneProduction, "explicit meta.json pruneProduction=false must not be overwritten by artifact.toml")
	})

	t.Run("meta.json packageManager mismatch with artifact.toml build chain is rejected", func(t *testing.T) {
		zipPath := writeBundleZip(t, map[string]string{
			"meta.json": `{
				"name": "Mismatch App",
				"runtime": {
					"entry": "server.mjs",
					"packageManager": "pnpm"
				}
			}`,
			"artifact.toml": "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[services.production.build]\nargs=['sh','-c','npm ci && npm run build:deploy']\n",
			"package.json":  `{"name":"mismatch","scripts":{"build:deploy":"vite build"}}`,
			"server.mjs":    "console.log('ready');",
		})
		_, err := InspectBundle(zipPath)
		require.Error(t, err)
		require.Contains(t, err.Error(), "different build and run package managers")
	})
}

func TestInspectBundleRejectsMaliciousAndNonPortableBuildCommands(t *testing.T) {
	cases := []struct {
		name      string
		runArgs   string
		buildArgs string
	}{
		{
			name:      "semicolon command injection",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && npm run build; rm -rf /']`,
		},
		{
			name:      "subshell command substitution",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && npm run $(whoami)']`,
		},
		{
			name:      "backtick command substitution",
			runArgs:   `['node','server.mjs']`,
			buildArgs: "['sh','-c','npm ci && npm run build && `id`']",
		},
		{
			name:      "pipe injection",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && npm run build | cat']`,
		},
		{
			name:      "redirection injection",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && npm run build > /tmp/pwn']`,
		},
		{
			name:      "newline injection",
			runArgs:   `['node','server.mjs']`,
			buildArgs: "['sh','-c',\"npm ci && npm run build\\nrm -rf /\"]",
		},
		{
			name:      "single ampersand background execution",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci & npm run build']`,
		},
		{
			name:      "triple ampersand syntax abuse",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci &&& npm run build']`,
		},
		{
			name:      "invalid script name with path traversal",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && npm run ../evil']`,
		},
		{
			name:      "invalid script name starting with dash",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && npm run -build']`,
		},
		{
			name:      "cross package manager install and build",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && pnpm run build']`,
		},
		{
			name:      "cross package manager build and prune",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && npm run build && pnpm prune --prod']`,
		},
		{
			name:      "pnpm install with npm prune",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','pnpm install --frozen-lockfile && pnpm run build && npm prune --omit=dev']`,
		},
		{
			name:      "run and build package manager mismatch",
			runArgs:   `['pnpm','start']`,
			buildArgs: `['sh','-c','npm ci && npm run build']`,
		},
		{
			name:      "arbitrary third step",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && npm run build && echo done']`,
		},
		{
			name:      "extra fourth step",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm ci && npm run build && npm prune --omit=dev && npm run build']`,
		},
		{
			name:      "non-portable install step",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','curl http://evil.invalid && npm run build']`,
		},
		{
			name:      "missing install step in shell chain",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','npm run build && npm prune --omit=dev']`,
		},
		{
			name:      "empty shell command",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c','']`,
		},
		{
			name:      "quoted argument injection",
			runArgs:   `['node','server.mjs']`,
			buildArgs: `['sh','-c',"npm ci && npm run 'build'"]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			zipPath := writeBundleZip(t, map[string]string{
				"meta.json":     `{"name":"Malicious App"}`,
				"artifact.toml": "[[services]]\n[services.production.run]\nargs=" + tc.runArgs + "\n[services.production.build]\nargs=" + tc.buildArgs + "\n",
				"package.json":  `{"name":"malicious-app","scripts":{"start":"node server.mjs","build":"vite build"}}`,
				"server.mjs":    "console.log('ready');",
			})
			_, err := InspectBundle(zipPath)
			require.Error(t, err, "expected non-portable or malicious build command to be rejected")
		})
	}
}

func TestPreparePruneMatchesConfiguredPackageManager(t *testing.T) {
	release := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(release, "package.json"), []byte(`{"name":"pnpm-app","dependencies":{"react":"^19.0.0"},"scripts":{"build:deploy":"vite build"}}`), 0o600))
	fakeBinDir := t.TempDir()
	fakeNPM := filepath.Join(fakeBinDir, "npm-cli.js")
	fakePNPM := filepath.Join(fakeBinDir, "pnpm.cjs")
	require.NoError(t, os.WriteFile(fakeNPM, []byte(""), 0o600))
	require.NoError(t, os.WriteFile(fakePNPM, []byte(""), 0o600))

	var invocations [][]string
	tools := Tools{
		Node:    "/usr/bin/node",
		NPMCLI:  fakeNPM,
		PNPMCLI: fakePNPM,
		Run: func(_ context.Context, spec appruntime.Spec) error {
			invocations = append(invocations, append([]string(nil), spec.Arguments...))
			return nil
		},
	}
	b := Bundle{
		Runtime: RuntimeManifest{
			SourceDir:       ".",
			PackageManager:  "pnpm",
			BuildScript:     "build:deploy",
			PruneProduction: true,
		},
	}
	require.NoError(t, Prepare(context.Background(), tools, release, b, "app-1", nil))
	require.Equal(t, [][]string{
		{fakePNPM, "install", "--frozen-lockfile"},
		{fakePNPM, "run", "build:deploy"},
		{fakePNPM, "prune", "--prod"},
	}, invocations)
}
