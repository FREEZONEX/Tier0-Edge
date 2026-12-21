package appinstall

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"backend/internal/appruntime"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func writeBundleZip(t *testing.T, files map[string]string, dirs ...string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "bundle.zip")
	f, err := os.Create(name)
	require.NoError(t, err)
	w := zip.NewWriter(f)
	for _, dir := range dirs {
		if !strings.HasSuffix(dir, "/") {
			dir += "/"
		}
		_, err := w.Create(dir)
		require.NoError(t, err)
	}
	for path, content := range files {
		entry, err := w.Create(path)
		require.NoError(t, err)
		_, err = entry.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	return name
}

func TestInspectBundlePrebuiltSuccessAndNoBuildFallback(t *testing.T) {
	zipPath := writeBundleZip(t, map[string]string{
		"meta.json": `{
			"name": "Prebuilt App",
			"appId": "cloud-prebuilt-1",
			"runtime": {
				"artifactMode": "prebuilt",
				"sourceDir": ".",
				"entry": "server.mjs",
				"healthPath": "/api/health",
				"packageManager": "npm",
				"dependencyMode": "bundled",
				"pruneProduction": false,
				"staticPrefixes": ["/assets/"],
				"basePathToken": "/__TIER0_BASE__",
				"prebuiltPaths": ["dist/server/server.js", "dist/client"],
				"target": {
					"platform": "any",
					"nodeMajor": 22,
					"hasNativeAddons": false
				}
			}
		}`,
		// Legacy artifact.toml without [static] and with build:deploy must be ignored for prebuilt.
		"artifact.toml": "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[services.production.build]\nargs=['sh','-c','npm ci && npm run build:deploy && npm prune --omit=dev']\n",
		"package.json": `{
			"name": "prebuilt-app",
			"scripts": {"build": "vite build", "build:deploy": "vite build"},
			"dependencies": {"react": "^19.0.0"}
		}`,
		"server.mjs":            "console.log('ready');",
		"dist/server/server.js": "export default {};",
		"dist/client/index.js":  "console.log('/__TIER0_BASE__/assets/app.js');",
	})

	b, err := InspectBundle(zipPath)
	require.NoError(t, err)
	require.Equal(t, "prebuilt", b.Runtime.ArtifactMode)
	require.Equal(t, "", b.Runtime.BuildScript, "prebuilt must not fall back to scripts.build")
	require.False(t, b.Runtime.PruneProduction, "prebuilt must not enable pruneProduction from artifact.toml")
	require.Equal(t, []string{"/assets/"}, b.Runtime.StaticPrefixes, "empty [static] in artifact.toml must not overwrite meta.json staticPrefixes")
	require.Equal(t, "/__TIER0_BASE__", b.Runtime.BasePathToken)
	require.Equal(t, []string{"dist/server/server.js", "dist/client"}, b.Runtime.PrebuiltPaths)
	require.Equal(t, "server.mjs", b.Runtime.Entry)
	require.Equal(t, "/api/health", b.Runtime.HealthPath)
	require.NotNil(t, b.Runtime.Target)
	require.Equal(t, "any", b.Runtime.Target.Platform)
	require.False(t, b.Runtime.Target.HasNativeAddons)
}

func TestInspectBundleLegacyStaticPrefixesNotOverwritten(t *testing.T) {
	// Source mode with meta.json staticPrefixes and artifact.toml without [static].
	zipPath := writeBundleZip(t, map[string]string{
		"meta.json": `{
			"name": "Source App",
			"appId": "cloud-source-1",
			"runtime": {
				"entry": "server.mjs",
				"staticPrefixes": ["/assets/", "/chunks/"]
			}
		}`,
		"artifact.toml": "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[services.production.build]\nargs=['npm','run','build']\n",
		"package.json":  `{"name":"source-app","scripts":{"build":"vite build"}}`,
		"server.mjs":    "console.log('source');",
	})
	b, err := InspectBundle(zipPath)
	require.NoError(t, err)
	require.Equal(t, []string{"/assets/", "/chunks/"}, b.Runtime.StaticPrefixes)
	require.Equal(t, "build", b.Runtime.BuildScript)

	// Source mode without meta.json staticPrefixes still falls back to artifact.toml [static].
	fallbackZip := writeBundleZip(t, map[string]string{
		"meta.json":     `{"name":"Legacy App","appId":"cloud-legacy-1"}`,
		"artifact.toml": "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[static]\nurl_prefixes=['/static/']\n",
		"package.json":  `{"name":"legacy-app","scripts":{"build":"vite build"}}`,
		"server.mjs":    "console.log('legacy');",
	})
	b, err = InspectBundle(fallbackZip)
	require.NoError(t, err)
	require.Equal(t, []string{"/static/"}, b.Runtime.StaticPrefixes)
	require.Equal(t, "build", b.Runtime.BuildScript)
}

func TestInspectBundlePrebuiltValidationFailures(t *testing.T) {
	t.Run("unsupported artifact mode", func(t *testing.T) {
		p := writeBundleZip(t, map[string]string{
			"meta.json":    `{"name":"Bad Mode","runtime":{"artifactMode":"binary","entry":"server.mjs"}}`,
			"package.json": `{"name":"bad-mode"}`,
			"server.mjs":   "",
		})
		_, err := InspectBundle(p)
		require.Error(t, err)
		require.Contains(t, err.Error(), "artifact mode")
	})

	t.Run("missing entry file", func(t *testing.T) {
		p := writeBundleZip(t, map[string]string{
			"meta.json":             `{"name":"No Entry","runtime":{"artifactMode":"prebuilt","entry":"server.mjs","prebuiltPaths":["dist/server/server.js"]}}`,
			"package.json":          `{"name":"no-entry"}`,
			"dist/server/server.js": "",
		})
		_, err := InspectBundle(p)
		require.Error(t, err)
		require.Contains(t, err.Error(), "entry file is missing")
	})

	t.Run("missing prebuilt path file", func(t *testing.T) {
		p := writeBundleZip(t, map[string]string{
			"meta.json":    `{"name":"No Dist","runtime":{"artifactMode":"prebuilt","entry":"server.mjs","prebuiltPaths":["dist/server/server.js","dist/client"]}}`,
			"package.json": `{"name":"no-dist"}`,
			"server.mjs":   "",
		})
		_, err := InspectBundle(p)
		require.Error(t, err)
		require.Contains(t, err.Error(), "dist/server/server.js")
	})

	t.Run("empty prebuilt directory rejected", func(t *testing.T) {
		p := writeBundleZip(t, map[string]string{
			"meta.json":             `{"name":"Empty Client","runtime":{"artifactMode":"prebuilt","entry":"server.mjs","prebuiltPaths":["dist/server/server.js","dist/client"]}}`,
			"package.json":          `{"name":"empty-client"}`,
			"server.mjs":            "",
			"dist/server/server.js": "",
		}, "dist/client/")
		_, err := InspectBundle(p)
		require.Error(t, err)
		require.Contains(t, err.Error(), "dist/client")
	})

	t.Run("reserved .tier0-relocate path in zip rejected", func(t *testing.T) {
		for _, poisonedPath := range []string{
			".tier0-relocate/state.json",
			".TIER0-RELOCATE/state.json",
			"dist/.tier0-relocate/templates/app.js",
		} {
			p := writeBundleZip(t, map[string]string{
				"meta.json":      `{"name":"Poisoned","runtime":{"artifactMode":"prebuilt","entry":"server.mjs","prebuiltPaths":["dist/server.js"]}}`,
				"package.json":   `{"name":"poisoned"}`,
				"server.mjs":     "",
				"dist/server.js": "",
				poisonedPath:     `{"basePathToken":"/__TIER0_BASE__","appliedPrefix":"/pwn"}`,
			})
			_, err := InspectBundle(p)
			require.Error(t, err, "path=%s", poisonedPath)
			require.Contains(t, err.Error(), "reserved Tier0 metadata path")

			_, err = ExtractBundle(context.Background(), p, filepath.Join(t.TempDir(), "stage"))
			require.Error(t, err, "ExtractBundle must also reject path=%s", poisonedPath)
			require.Contains(t, err.Error(), "reserved Tier0 metadata path")
		}
	})

	t.Run("invalid basePathToken rejected", func(t *testing.T) {
		badTokens := []string{
			"/",
			"__TIER0_BASE__",
			"/__TIER0_BASE__/",
			"//__TIER0_BASE__",
			"/__TIER0__/../etc",
			"/__TIER0__ BASE__",
			"/__TIER0__\tBASE__",
			"/__TIER0__\nBASE__",
			"/__TIER0__?q=1",
			"/__TIER0__#frag",
			"/" + strings.Repeat("a", maxBasePathTokenLen),
		}
		for _, token := range badTokens {
			require.Error(t, validateBasePathToken(token), "token=%q", token)
		}
		require.NoError(t, validateBasePathToken(""))
		require.NoError(t, validateBasePathToken("/__TIER0_BASE__"))
		require.NoError(t, validateBasePathToken("/__tier0/base-v2"))
	})
}

func TestInspectBundleMaxBundleFiles100kAndSymlinkRejection(t *testing.T) {
	require.Equal(t, 100000, maxBundleFiles)

	// Verify bundles exceeding the old 50,000 limit succeed under the 100,000 limit.
	zipPath := filepath.Join(t.TempDir(), "large-entry-count.zip")
	file, err := os.Create(zipPath)
	require.NoError(t, err)
	w := zip.NewWriter(file)
	writeEntry := func(name, body string) {
		e, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		require.NoError(t, err)
		if body != "" {
			_, err = e.Write([]byte(body))
			require.NoError(t, err)
		}
	}
	writeEntry("meta.json", `{"name":"Big Prebuilt","runtime":{"artifactMode":"prebuilt","entry":"server.mjs","prebuiltPaths":["dist/server.js"]}}`)
	writeEntry("package.json", `{"name":"big-prebuilt"}`)
	writeEntry("server.mjs", "console.log('ok');")
	writeEntry("dist/server.js", "export default {};")
	for i := 0; i < 50005; i++ {
		writeEntry(fmt.Sprintf("node_modules/pkg-%03d/f-%05d.js", i/1000, i), "")
	}
	require.NoError(t, w.Close())
	require.NoError(t, file.Close())

	b, err := InspectBundle(zipPath)
	require.NoError(t, err)
	require.Equal(t, "prebuilt", b.Runtime.ArtifactMode)

	// Symlinks must remain strictly forbidden.
	symlinkZip := filepath.Join(t.TempDir(), "symlink.zip")
	sf, err := os.Create(symlinkZip)
	require.NoError(t, err)
	sw := zip.NewWriter(sf)
	header := &zip.FileHeader{Name: "node_modules/.bin/vite"}
	header.SetMode(os.ModeSymlink | 0777)
	entry, err := sw.CreateHeader(header)
	require.NoError(t, err)
	_, err = entry.Write([]byte("../vite/bin/vite.js"))
	require.NoError(t, err)
	require.NoError(t, sw.Close())
	require.NoError(t, sf.Close())

	_, err = InspectBundle(symlinkZip)
	require.Error(t, err)
	require.Contains(t, err.Error(), "links and special files are forbidden")
}

func TestValidateRuntimeTargetNativeAddonsAndHeterogeneousEnvs(t *testing.T) {
	dockerAMD64 := RuntimeEnvironment{OS: "linux", Arch: "amd64", Libc: "musl", NodeMajor: 22}
	dockerARM64 := RuntimeEnvironment{OS: "linux", Arch: "arm64", Libc: "musl", NodeMajor: 22}
	glibcAMD64 := RuntimeEnvironment{OS: "linux", Arch: "amd64", Libc: "glibc", NodeMajor: 22}
	windowsAMD64 := RuntimeEnvironment{OS: "windows", Arch: "amd64", NodeMajor: 22}

	// Pure JS bundles pass across every OS/arch/libc.
	pureJS := &RuntimeTarget{Platform: "any", NodeMajor: 22, HasNativeAddons: false}
	for _, env := range []RuntimeEnvironment{dockerAMD64, dockerARM64, glibcAMD64, windowsAMD64} {
		require.NoError(t, ValidateRuntimeTarget(pureJS, env))
	}
	pureWithTarget := &RuntimeTarget{OS: "linux", Arch: "amd64", Libc: "glibc", NodeMajor: 22, HasNativeAddons: false}
	require.NoError(t, ValidateRuntimeTarget(pureWithTarget, dockerARM64))
	require.NoError(t, ValidateRuntimeTarget(pureWithTarget, windowsAMD64))

	// Native addon bundle built on Cloud Ubuntu (linux/amd64/glibc/node22).
	native := &RuntimeTarget{
		OS:              "linux",
		Arch:            "amd64",
		Libc:            "glibc",
		NodeMajor:       22,
		HasNativeAddons: true,
		NativeModules:   []string{"sharp", "better-sqlite3"},
	}
	require.NoError(t, ValidateRuntimeTarget(native, glibcAMD64))

	err := ValidateRuntimeTarget(native, dockerAMD64)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sharp")
	require.Contains(t, err.Error(), "better-sqlite3")
	require.Contains(t, err.Error(), "libc=glibc")

	err = ValidateRuntimeTarget(native, dockerARM64)
	require.Error(t, err)
	require.Contains(t, err.Error(), "arch=amd64")
	require.Contains(t, err.Error(), "libc=glibc")

	err = ValidateRuntimeTarget(native, windowsAMD64)
	require.Error(t, err)
	require.Contains(t, err.Error(), "os=linux")

	err = ValidateRuntimeTarget(native, RuntimeEnvironment{OS: "linux", Arch: "amd64", Libc: "glibc", NodeMajor: 20})
	require.Error(t, err)
	require.Contains(t, err.Error(), "nodeMajor=22")

	// HasNativeAddons=true with missing target metadata fails closed even if Platform="any".
	err = ValidateRuntimeTarget(&RuntimeTarget{Platform: "any", HasNativeAddons: true, NativeModules: []string{"bcrypt"}}, dockerAMD64)
	require.Error(t, err)
	require.Contains(t, err.Error(), "bcrypt")

	// P1-2: InspectBundle and ExtractBundle perform format-only target checks so
	// a Docker musl bundle is NOT falsely rejected on a glibc host before reaching
	// the Service/Management layer that holds the true RuntimeEnvironment.
	muslZip := writeBundleZip(t, map[string]string{
		"meta.json": fmt.Sprintf(`{
			"name": "Musl Native Addon App",
			"runtime": {
				"artifactMode": "prebuilt",
				"entry": "server.mjs",
				"prebuiltPaths": ["dist/server.js"],
				"target": {
					"os": "linux",
					"arch": %q,
					"libc": "musl",
					"nodeMajor": 22,
					"hasNativeAddons": true,
					"nativeModules": ["sharp"]
				}
			}
		}`, normalizeArch(runtime.GOARCH)),
		"package.json":   `{"name":"musl-native-app"}`,
		"server.mjs":     "",
		"dist/server.js": "",
	})
	_, err = InspectBundle(muslZip)
	require.NoError(t, err, "InspectBundle must not hardcode host env and falsely reject a valid Docker musl bundle")
	_, err = ExtractBundle(context.Background(), muslZip, filepath.Join(t.TempDir(), "stage"))
	require.NoError(t, err, "ExtractBundle must not hardcode host env and falsely reject a valid Docker musl bundle")

	// InspectBundleForEnv validates against the explicit caller-supplied RuntimeEnvironment.
	_, err = InspectBundleForEnv(muslZip, RuntimeEnvironment{OS: "linux", Arch: normalizeArch(runtime.GOARCH), Libc: "musl", NodeMajor: 22})
	require.NoError(t, err)
	_, err = InspectBundleForEnv(muslZip, RuntimeEnvironment{OS: "linux", Arch: normalizeArch(runtime.GOARCH), Libc: "glibc", NodeMajor: 22})
	require.Error(t, err)
	require.Contains(t, err.Error(), "sharp")
}

func TestPrepareRespectsDockerMuslAndCustomToolsNode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-specific shell node stub test")
	}
	fakeNode20 := filepath.Join(t.TempDir(), "node20")
	require.NoError(t, os.WriteFile(fakeNode20, []byte("#!/bin/sh\necho v20.11.0\n"), 0700))
	fakeNode22 := filepath.Join(t.TempDir(), "node22")
	require.NoError(t, os.WriteFile(fakeNode22, []byte("#!/bin/sh\necho v22.14.0\n"), 0700))

	makeRelease := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		rel := filepath.Join(root, uuid.NewString(), "releases", uuid.NewString())
		require.NoError(t, os.MkdirAll(filepath.Join(rel, "dist"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(rel, "package.json"), []byte(`{"name":"a"}`), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(rel, "server.mjs"), []byte(""), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(rel, "dist", "server.js"), []byte(""), 0600))
		return rel
	}

	// Docker mode uses musl libc regardless of host libc (typically glibc).
	dockerBundle := Bundle{
		Name: "Docker Musl App",
		Runtime: RuntimeManifest{
			Driver:        "docker",
			ArtifactMode:  "prebuilt",
			SourceDir:     ".",
			Entry:         "server.mjs",
			PrebuiltPaths: []string{"dist/server.js"},
			Target: &RuntimeTarget{
				OS:              "linux",
				Arch:            normalizeArch(runtime.GOARCH),
				Libc:            "musl",
				NodeMajor:       22,
				HasNativeAddons: true,
				NativeModules:   []string{"sharp"},
			},
		},
	}
	require.NoError(t, Prepare(context.Background(), Tools{Node: fakeNode22}, makeRelease(t), dockerBundle, uuid.NewString(), nil))

	dockerGlibcBundle := dockerBundle
	dockerGlibcBundle.Runtime.Target = &RuntimeTarget{
		OS:              "linux",
		Arch:            normalizeArch(runtime.GOARCH),
		Libc:            "glibc",
		NodeMajor:       22,
		HasNativeAddons: true,
		NativeModules:   []string{"sharp"},
	}
	err := Prepare(context.Background(), Tools{Node: fakeNode22}, makeRelease(t), dockerGlibcBundle, uuid.NewString(), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "libc=glibc")

	// Native mode probes the configured tools.Node binary (node20 vs node22).
	hostLibc := detectHostLibc()
	nativeNode20Bundle := Bundle{
		Name: "Host Node20 App",
		Runtime: RuntimeManifest{
			ArtifactMode:  "prebuilt",
			SourceDir:     ".",
			Entry:         "server.mjs",
			PrebuiltPaths: []string{"dist/server.js"},
			Target: &RuntimeTarget{
				OS:              "linux",
				Arch:            normalizeArch(runtime.GOARCH),
				Libc:            hostLibc,
				NodeMajor:       20,
				HasNativeAddons: true,
				NativeModules:   []string{"better-sqlite3"},
			},
		},
	}
	require.NoError(t, Prepare(context.Background(), Tools{Node: fakeNode20}, makeRelease(t), nativeNode20Bundle, uuid.NewString(), nil))
	err = Prepare(context.Background(), Tools{Node: fakeNode22}, makeRelease(t), nativeNode20Bundle, uuid.NewString(), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "nodeMajor=20")
	require.Contains(t, err.Error(), "better-sqlite3")
}

func TestPreparePrebuiltSkipsInstallBuildPruneAndStoresControlPlaneOutsideRelease(t *testing.T) {
	appRoot := t.TempDir()
	appID := uuid.NewString()
	releaseID := uuid.NewString()
	release := filepath.Join(appRoot, appID, "releases", releaseID)
	require.NoError(t, os.MkdirAll(filepath.Join(release, "node_modules", "react"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(release, "dist", "server"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(release, "dist", "client"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(release, "package.json"), []byte(`{
		"name": "prebuilt-app",
		"scripts": {"build": "vite build"},
		"dependencies": {"react": "^19.0.0"},
		"devDependencies": {"vite": "^8.0.0"}
	}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(release, "server.mjs"), []byte("console.log('hi');"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(release, "dist", "server", "server.js"), []byte(`const base="/__TIER0_BASE__/api";`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(release, "dist", "client", "index.html"), []byte(`<script src="/__TIER0_BASE__/assets/app.js"></script>`), 0600))

	bundle := Bundle{
		Name: "Prebuilt App",
		Runtime: RuntimeManifest{
			ArtifactMode:    "prebuilt",
			SourceDir:       ".",
			Entry:           "server.mjs",
			DependencyMode:  "bundled",
			BuildScript:     "",
			PruneProduction: true, // Even if true, prebuilt must skip prune.
			BasePathToken:   "/__TIER0_BASE__",
			PrebuiltPaths:   []string{"dist/server/server.js", "dist/client"},
			Target:          &RuntimeTarget{Platform: "any", NodeMajor: 22, HasNativeAddons: false},
		},
		Configuration: &DeploymentConfiguration{Name: "Prebuilt App", AccessMode: "path"},
	}

	called := false
	tools := Tools{
		Run: func(_ context.Context, spec appruntime.Spec) error {
			called = true
			t.Fatalf("prebuilt Prepare must not execute node/npm commands, got %v", spec.Arguments)
			return nil
		},
	}

	var logs bytes.Buffer
	err := Prepare(context.Background(), tools, release, bundle, appID, &logs)
	require.NoError(t, err)
	require.False(t, called)
	require.Contains(t, logs.String(), "Using prebuilt offline runtime bundle; install and build skipped.")

	// Control-plane state and templates must live OUTSIDE the container-mounted release directory.
	_, err = os.Lstat(filepath.Join(release, relocateMetadataDirName))
	require.True(t, os.IsNotExist(err), "release directory must never contain .tier0-relocate")
	expectedMetaDir := filepath.Join(appRoot, appID, "relocate", releaseID)
	require.FileExists(t, filepath.Join(expectedMetaDir, relocateStateFileName))
	require.FileExists(t, filepath.Join(expectedMetaDir, relocateTemplatesDirName, "server", "server.js"))

	serverJS, err := os.ReadFile(filepath.Join(release, "dist", "server", "server.js"))
	require.NoError(t, err)
	require.Equal(t, `const base="/apps/`+appID+`/api";`, string(serverJS))

	indexHTML, err := os.ReadFile(filepath.Join(release, "dist", "client", "index.html"))
	require.NoError(t, err)
	require.Equal(t, `<script src="/apps/`+appID+`/assets/app.js"></script>`, string(indexHTML))

	// Missing node_modules when package.json declares dependencies must fail.
	missingNM := filepath.Join(t.TempDir(), appID, "releases", uuid.NewString())
	require.NoError(t, os.MkdirAll(filepath.Join(missingNM, "dist", "server"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(missingNM, "dist", "client"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(missingNM, "package.json"), []byte(`{"name":"a","dependencies":{"react":"^19.0.0"}}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(missingNM, "server.mjs"), []byte(""), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(missingNM, "dist", "server", "server.js"), []byte(""), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(missingNM, "dist", "client", "a.js"), []byte(""), 0600))
	err = Prepare(context.Background(), tools, missingNM, bundle, appID, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "node_modules")

	// Zero dependencies without node_modules succeeds.
	require.NoError(t, os.WriteFile(filepath.Join(missingNM, "package.json"), []byte(`{"name":"a"}`), 0600))
	require.NoError(t, Prepare(context.Background(), tools, missingNM, bundle, appID, nil))
}

func TestRelocatePrebuiltBasePathModesSwitchingAndSymlinkEscapeDefense(t *testing.T) {
	appRoot := t.TempDir()
	appID := uuid.NewString()
	releaseID := uuid.NewString()
	release := filepath.Join(appRoot, appID, "releases", releaseID)
	metaDir := filepath.Join(appRoot, appID, "relocate", releaseID)
	distDir := filepath.Join(release, "dist")
	require.NoError(t, os.MkdirAll(filepath.Join(distDir, "assets"), 0700))

	originals := map[string]string{
		"index.html":        `<link href="/__TIER0_BASE__/assets/app.css"><script src="/__TIER0_BASE__/assets/app.mjs"></script>`,
		"assets/app.js":     `fetch("/__TIER0_BASE__/api/items")`,
		"assets/app.mjs":    `import("/__TIER0_BASE__/assets/chunk.js")`,
		"server.cjs":        `module.exports = { route: "/__TIER0_BASE__/api/items", asset: "/__TIER0_BASE__/assets/app.js" };`,
		"assets/app.css":    `body{background:url("/__TIER0_BASE__/assets/bg.png")}`,
		"manifest.json":     `{"start_url":"/__TIER0_BASE__/"}`,
		"assets/untouched":  `/__TIER0_BASE__/should-stay-for-non-text-ext`,
		"assets/binary.png": "\x89PNG/__TIER0_BASE__",
	}
	for rel, content := range originals {
		require.NoError(t, os.WriteFile(filepath.Join(distDir, filepath.FromSlash(rel)), []byte(content), 0600))
	}

	bundle := Bundle{
		Runtime: RuntimeManifest{
			ArtifactMode:  "prebuilt",
			SourceDir:     ".",
			BasePathToken: "/__TIER0_BASE__",
		},
		Configuration: &DeploymentConfiguration{AccessMode: "path"},
	}

	// 1. Path mode -> "/apps/<appID>".
	require.NoError(t, relocatePrebuiltBasePath(context.Background(), release, metaDir, bundle, appID))
	for _, rel := range []string{"index.html", "assets/app.js", "assets/app.mjs", "server.cjs", "assets/app.css", "manifest.json"} {
		got, err := os.ReadFile(filepath.Join(distDir, filepath.FromSlash(rel)))
		require.NoError(t, err)
		require.Equal(t, strings.ReplaceAll(originals[rel], "/__TIER0_BASE__", "/apps/"+appID), string(got), rel)
	}
	for _, rel := range []string{"assets/untouched", "assets/binary.png"} {
		got, err := os.ReadFile(filepath.Join(distDir, filepath.FromSlash(rel)))
		require.NoError(t, err)
		require.Equal(t, originals[rel], string(got), "non-text asset %s must not be rewritten", rel)
	}

	// 2. Switch to subdomain mode -> "" (reversible via stored templates).
	bundle.Configuration.AccessMode = "subdomain"
	require.Equal(t, "", effectiveBasePath(bundle, appID))
	require.NoError(t, relocatePrebuiltBasePath(context.Background(), release, metaDir, bundle, appID))
	for _, rel := range []string{"index.html", "assets/app.js", "assets/app.mjs", "server.cjs", "assets/app.css", "manifest.json"} {
		got, err := os.ReadFile(filepath.Join(distDir, filepath.FromSlash(rel)))
		require.NoError(t, err)
		require.Equal(t, strings.ReplaceAll(originals[rel], "/__TIER0_BASE__", ""), string(got), rel)
	}

	// 3. Switch back to path mode -> "/apps/<appID>" (proves "" -> "/apps/<id>" reversibility).
	bundle.Configuration.AccessMode = "path"
	require.Equal(t, "/apps/"+appID, effectiveBasePath(bundle, appID))
	require.NoError(t, relocatePrebuiltBasePath(context.Background(), release, metaDir, bundle, appID))
	gotJS, err := os.ReadFile(filepath.Join(distDir, "assets", "app.js"))
	require.NoError(t, err)
	require.Equal(t, `fetch("/apps/`+appID+`/api/items")`, string(gotJS))
	gotCJS, err := os.ReadFile(filepath.Join(distDir, "server.cjs"))
	require.NoError(t, err)
	require.Equal(t, `module.exports = { route: "/apps/`+appID+`/api/items", asset: "/apps/`+appID+`/assets/app.js" };`, string(gotCJS))

	// 4. Switch to port mode -> "".
	bundle.Configuration.AccessMode = "port"
	require.Equal(t, "", effectiveBasePath(bundle, appID))
	require.NoError(t, relocatePrebuiltBasePath(context.Background(), release, metaDir, bundle, appID))
	gotHTML, err := os.ReadFile(filepath.Join(distDir, "index.html"))
	require.NoError(t, err)
	require.Equal(t, `<link href="/assets/app.css"><script src="/assets/app.mjs"></script>`, string(gotHTML))

	// 5. P0-3 Security: replacing intermediate directory dist/assets with an outside
	// symlink before replay must fail closed and NEVER write to the outside directory.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "app.js")
	require.NoError(t, os.WriteFile(outsideFile, []byte("HOST_SECRET_DO_NOT_OVERWRITE"), 0600))
	require.NoError(t, os.RemoveAll(filepath.Join(distDir, "assets")))
	require.NoError(t, os.Symlink(outsideDir, filepath.Join(distDir, "assets")))

	bundle.Configuration.AccessMode = "path"
	err = relocatePrebuiltBasePath(context.Background(), release, metaDir, bundle, appID)
	require.Error(t, err)
	outsideAfter, err := os.ReadFile(outsideFile)
	require.NoError(t, err)
	require.Equal(t, "HOST_SECRET_DO_NOT_OVERWRITE", string(outsideAfter), "outside file must never be overwritten through symlinked parent directory")
	_, err = os.Stat(filepath.Join(outsideDir, "app.mjs"))
	require.True(t, os.IsNotExist(err), "must never create new files inside symlinked outside directory")

	// 6. Security: leaf symlinks inside dist during initial capture must fail closed.
	outsideLeaf := filepath.Join(t.TempDir(), "secret.js")
	require.NoError(t, os.WriteFile(outsideLeaf, []byte(`"/__TIER0_BASE__/secret"`), 0600))
	symlinkRelease := filepath.Join(t.TempDir(), appID, "releases", uuid.NewString())
	symlinkMeta := relocateMetaDirForRelease(symlinkRelease)
	require.NoError(t, os.MkdirAll(filepath.Join(symlinkRelease, "dist"), 0700))
	require.NoError(t, os.Symlink(outsideLeaf, filepath.Join(symlinkRelease, "dist", "escape.js")))
	err = relocatePrebuiltBasePath(context.Background(), symlinkRelease, symlinkMeta, bundle, appID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "symlink")
	outsideContent, err := os.ReadFile(outsideLeaf)
	require.NoError(t, err)
	require.Equal(t, `"/__TIER0_BASE__/secret"`, string(outsideContent))
}

func TestRelocatePrebuiltBasePathDirtyRecoveryAfterMidwayFailure(t *testing.T) {
	appRoot := t.TempDir()
	appID := uuid.NewString()
	releaseID := uuid.NewString()
	release := filepath.Join(appRoot, appID, "releases", releaseID)
	metaDir := filepath.Join(appRoot, appID, "relocate", releaseID)
	distDir := filepath.Join(release, "dist", "assets")
	require.NoError(t, os.MkdirAll(distDir, 0700))

	require.NoError(t, os.WriteFile(filepath.Join(distDir, "a.js"), []byte(`const a="/__TIER0_BASE__/a";`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(distDir, "b.js"), []byte(`const b="/__TIER0_BASE__/b";`), 0600))

	bundle := Bundle{
		Runtime: RuntimeManifest{
			ArtifactMode:  "prebuilt",
			SourceDir:     ".",
			BasePathToken: "/__TIER0_BASE__",
		},
		Configuration: &DeploymentConfiguration{AccessMode: "path"},
	}

	// Step 1: initial path-mode relocation succeeds cleanly.
	require.NoError(t, relocatePrebuiltBasePath(context.Background(), release, metaDir, bundle, appID))
	rawState, err := os.ReadFile(filepath.Join(metaDir, relocateStateFileName))
	require.NoError(t, err)
	var st relocateState
	require.NoError(t, json.Unmarshal(rawState, &st))
	require.False(t, st.Dirty)
	require.True(t, st.TemplatesReady)
	require.Equal(t, "/apps/"+appID, st.AppliedPrefix)

	// Step 2: inject a mid-way failure on b.js (replace b.js with a directory so
	// a.js is rewritten to "" while b.js fails during subdomain switch).
	require.NoError(t, os.Remove(filepath.Join(distDir, "b.js")))
	require.NoError(t, os.Mkdir(filepath.Join(distDir, "b.js"), 0700))

	bundle.Configuration.AccessMode = "subdomain"
	err = relocatePrebuiltBasePath(context.Background(), release, metaDir, bundle, appID)
	require.Error(t, err)

	// Verify state is marked dirty and dist/ is in a half-rewritten state (a.js="").
	rawState, err = os.ReadFile(filepath.Join(metaDir, relocateStateFileName))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawState, &st))
	require.True(t, st.Dirty, "mid-way failure must leave state marked dirty")
	require.True(t, st.TemplatesReady)
	require.Empty(t, st.AppliedPrefix)
	aMid, err := os.ReadFile(filepath.Join(distDir, "a.js"))
	require.NoError(t, err)
	require.Equal(t, `const a="/a";`, string(aMid))

	// Step 3: clear the obstacle and switch BACK to the original "path" mode.
	// Because state is dirty, it must NOT hit the old path cache and MUST replay
	// all files from immutable templates so both a.js and b.js self-heal.
	require.NoError(t, os.Remove(filepath.Join(distDir, "b.js")))
	bundle.Configuration.AccessMode = "path"
	require.NoError(t, relocatePrebuiltBasePath(context.Background(), release, metaDir, bundle, appID))

	aRecovered, err := os.ReadFile(filepath.Join(distDir, "a.js"))
	require.NoError(t, err)
	require.Equal(t, `const a="/apps/`+appID+`/a";`, string(aRecovered))
	bRecovered, err := os.ReadFile(filepath.Join(distDir, "b.js"))
	require.NoError(t, err)
	require.Equal(t, `const b="/apps/`+appID+`/b";`, string(bRecovered))

	rawState, err = os.ReadFile(filepath.Join(metaDir, relocateStateFileName))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawState, &st))
	require.False(t, st.Dirty)
	require.Equal(t, "/apps/"+appID, st.AppliedPrefix)
}

func TestVerifyExtractedPrebuiltPathsScansEntireDirectoryForSymlinks(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "dist", "client", "sub"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.mjs"), []byte("ok"), 0600))
	// Lexicographically first regular file must NOT short-circuit scanning of later entries.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dist", "client", "a-first.js"), []byte("ok"), 0600))
	outside := filepath.Join(t.TempDir(), "outside.js")
	require.NoError(t, os.WriteFile(outside, []byte("secret"), 0600))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "dist", "client", "sub", "z-symlink.js")))

	b := Bundle{
		Runtime: RuntimeManifest{
			ArtifactMode:  "prebuilt",
			Entry:         "server.mjs",
			PrebuiltPaths: []string{"dist/client"},
		},
	}
	err := verifyExtractedPrebuiltPaths(dir, b)
	require.Error(t, err)
	require.Contains(t, err.Error(), "symlink")
}

func TestUninstallRemovesRelocateControlPlaneDirectory(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "apps")
	require.NoError(t, os.Mkdir(root, 0700))
	service, err := New(ctx, Options{
		Root:       root,
		Repository: repo.NewAppInstallationRepo(store),
		Validate:   func(context.Context, string) error { return nil },
	})
	require.NoError(t, err)
	defer service.Close()

	appID := uuid.NewString()
	releaseID := uuid.NewString()
	relPath, err := service.releasePath(appID, releaseID)
	require.NoError(t, err)
	metaDir, err := service.relocateDir(appID, releaseID)
	require.NoError(t, err)
	require.Equal(t, metaDir, relocateMetaDirForRelease(relPath))
	require.False(t, strings.HasPrefix(metaDir, relPath), "relocate metadata must live outside release directory")

	require.NoError(t, os.MkdirAll(filepath.Join(relPath, "dist"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(metaDir, relocateTemplatesDirName), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(metaDir, relocateStateFileName), []byte(`{}`), 0600))

	row, err := service.options.Repository.Begin(ctx, appID, "op-1")
	require.NoError(t, err)
	require.NoError(t, service.options.Repository.Commit(ctx, appID, "op-1", row.Revision, releaseID, []byte(`{"name":"App"}`), "digest", "App", "1", nil))

	require.NoError(t, service.Uninstall(ctx, appID))
	_, err = os.Stat(filepath.Join(root, appID, "releases"))
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(root, appID, "relocate"))
	require.True(t, os.IsNotExist(err), "Uninstall must clean up platform-private relocate directory")
}

func TestServiceServesAtRoot(t *testing.T) {
	s := &Service{states: map[string]*appState{}}
	prebuiltSubdomain := uuid.NewString()
	prebuiltPort := uuid.NewString()
	prebuiltPath := uuid.NewString()
	legacySubdomain := uuid.NewString()

	setRoute := func(id string, r *appRoute) {
		st := &appState{}
		st.route.Store(r)
		s.states[id] = st
	}
	setRoute(prebuiltSubdomain, &appRoute{artifactMode: "prebuilt", accessMode: "subdomain"})
	setRoute(prebuiltPort, &appRoute{artifactMode: "prebuilt", accessMode: "port"})
	setRoute(prebuiltPath, &appRoute{artifactMode: "prebuilt", accessMode: "path"})
	setRoute(legacySubdomain, &appRoute{artifactMode: "", accessMode: "subdomain"})

	require.True(t, s.ServesAtRoot(prebuiltSubdomain))
	require.True(t, s.ServesAtRoot(prebuiltPort))
	require.False(t, s.ServesAtRoot(prebuiltPath))
	require.False(t, s.ServesAtRoot(legacySubdomain))
	require.False(t, s.ServesAtRoot(uuid.NewString()))
}

func TestStartEnvironmentInjectsHostnameMatchingHost(t *testing.T) {
	appID := uuid.NewString()
	prebuiltSubdomain := Bundle{
		Runtime:       RuntimeManifest{ArtifactMode: "prebuilt"},
		Configuration: &DeploymentConfiguration{AccessMode: "subdomain"},
	}
	prebuiltPath := Bundle{
		Runtime:       RuntimeManifest{ArtifactMode: "prebuilt"},
		Configuration: &DeploymentConfiguration{AccessMode: "path"},
	}

	// Docker container startup must override Docker's default HOSTNAME=<container_id>
	// with "0.0.0.0" so offline (--network none) containers never fail DNS with EAI_AGAIN.
	dockerEnv := dockerStartEnvironment(prebuiltSubdomain, appID, "http://172.18.0.2:8080", "ingress-tok", map[string]string{
		"HOSTNAME":       "deadbeef1234",
		"TIER0_API_HOST": "http://127.0.0.1:8080",
	})
	require.Equal(t, "0.0.0.0", dockerEnv["HOST"])
	require.Equal(t, "0.0.0.0", dockerEnv["HOSTNAME"])
	require.Equal(t, "8080", dockerEnv["PORT"])
	require.Equal(t, "", dockerEnv["APP_BASE_PATH"])
	require.Equal(t, "", dockerEnv["VITE_BASE_PATH"])
	require.Equal(t, "", dockerEnv["NEXT_PUBLIC_BASE_PATH"])
	require.Equal(t, "true", dockerEnv["npm_config_offline"])
	require.Equal(t, "http://172.18.0.2:8080", dockerEnv["TIER0_API_HOST"])

	// Native process startup must also pin HOSTNAME to match HOST="127.0.0.1".
	nativeEnv := nativeStartEnvironment(prebuiltPath, appID, 34567, map[string]string{
		"HOSTNAME": "unresolvable-host",
	})
	require.Equal(t, "127.0.0.1", nativeEnv["HOST"])
	require.Equal(t, "127.0.0.1", nativeEnv["HOSTNAME"])
	require.Equal(t, "34567", nativeEnv["PORT"])
	require.Equal(t, "/apps/"+appID, nativeEnv["APP_BASE_PATH"])
	require.Equal(t, "/apps/"+appID, nativeEnv["VITE_BASE_PATH"])
	require.Equal(t, "/apps/"+appID, nativeEnv["NEXT_PUBLIC_BASE_PATH"])
	require.Equal(t, "true", nativeEnv["npm_config_offline"])
}

func TestReadCloudRecordsSupportsLinesOver256KiB(t *testing.T) {
	largeText := strings.Repeat("x", 400<<10) // 400 KiB > old 256 KiB buffer, < 4 MiB limit
	line := fmt.Sprintf("{\"id\":\"rec-large\",\"data\":{\"payload\":%q}}\n", largeText)
	collection := &CloudCollection{
		ExportedCount: 1,
		RecordSchema: &unsmeta.Schema{
			Type: "object",
			Properties: map[string]unsmeta.Schema{
				"payload": {Type: "string"},
			},
			Required: []string{"payload"},
		},
	}
	require.NoError(t, readCloudRecords(strings.NewReader(line), collection))
	require.Len(t, collection.Records, 1)
	require.Equal(t, "rec-large", collection.Records[0].ID)
	require.NotEmpty(t, collection.SnapshotSHA256)
}

func TestResolveStaticPrefixesFallbackForLegacySourceBundles(t *testing.T) {
	t.Run("legacy TanStack Start bundle without [static] derives /assets/ from dist/client/assets", func(t *testing.T) {
		zipPath := writeCloudTestZip(t, map[string]string{
			"artifact.toml": "name = 'QA2793 Legacy'\n[[services]]\n[services.production.run]\nargs = ['node', 'server.mjs']\n[services.production.build]\nargs = ['sh', '-c', 'npm ci && npm run build && npm prune --omit=dev']\n",
			"package.json":  `{"name":"qa2793-legacy","scripts":{"build":"vite build"}}`,
			"server.mjs":    "console.log('ok');",
		})
		bundle, err := InspectBundle(zipPath)
		require.NoError(t, err)
		require.Empty(t, bundle.Runtime.StaticPrefixes)

		release := t.TempDir()
		assetsDir := filepath.Join(release, "dist", "client", "assets")
		require.NoError(t, os.MkdirAll(assetsDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(assetsDir, "globals-lFz_ut8J.css"), []byte("body{}"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(assetsDir, "index-72d7D3ha.js"), []byte("export {}"), 0o600))

		prefixes, err := resolveStaticPrefixes(release, bundle)
		require.NoError(t, err)
		require.Equal(t, []string{"/assets/"}, prefixes)
	})

	t.Run("legacy Vite SPA bundle derives /assets/ from dist/assets with SourceDir", func(t *testing.T) {
		release := t.TempDir()
		assetsDir := filepath.Join(release, "app", "dist", "assets")
		require.NoError(t, os.MkdirAll(assetsDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(assetsDir, "index.js"), []byte("console.log(1)"), 0o600))

		bundle := Bundle{Runtime: RuntimeManifest{SourceDir: "app"}}
		prefixes, err := resolveStaticPrefixes(release, bundle)
		require.NoError(t, err)
		require.Equal(t, []string{"/assets/"}, prefixes)
	})

	t.Run("plain Node app without built assets directories returns nil", func(t *testing.T) {
		release := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(release, "dist", "server"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(release, "dist", "server", "entry.mjs"), []byte("export {}"), 0o600))

		prefixes, err := resolveStaticPrefixes(release, Bundle{})
		require.NoError(t, err)
		require.Nil(t, prefixes)
	})

	t.Run("symlinked assets or intermediate dist directory is safely ignored", func(t *testing.T) {
		outside := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(outside, "client", "assets"), 0o700))

		// Case 1: leaf dist/client/assets is a symlink.
		releaseLeaf := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(releaseLeaf, "dist", "client"), 0o700))
		require.NoError(t, os.Symlink(outside, filepath.Join(releaseLeaf, "dist", "client", "assets")))
		prefixes, err := resolveStaticPrefixes(releaseLeaf, Bundle{})
		require.NoError(t, err)
		require.Nil(t, prefixes)

		// Case 2: leaf dist/assets is a symlink.
		releaseSPA := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(releaseSPA, "dist"), 0o700))
		require.NoError(t, os.Symlink(outside, filepath.Join(releaseSPA, "dist", "assets")))
		prefixes, err = resolveStaticPrefixes(releaseSPA, Bundle{})
		require.NoError(t, err)
		require.Nil(t, prefixes)

		// Case 3: intermediate dist is a symlink.
		releaseMid := t.TempDir()
		require.NoError(t, os.Symlink(outside, filepath.Join(releaseMid, "dist")))
		prefixes, err = resolveStaticPrefixes(releaseMid, Bundle{})
		require.NoError(t, err)
		require.Nil(t, prefixes)

		// Case 4: intermediate dist/client is a symlink pointing to an outside dir containing assets/.
		outsideClient := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(outsideClient, "assets"), 0o700))
		releaseClientMid := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(releaseClientMid, "dist"), 0o700))
		require.NoError(t, os.Symlink(outsideClient, filepath.Join(releaseClientMid, "dist", "client")))
		prefixes, err = resolveStaticPrefixes(releaseClientMid, Bundle{})
		require.NoError(t, err)
		require.Nil(t, prefixes)
	})

	t.Run("tampered or symlinked SourceDir and release root are rejected fail-closed", func(t *testing.T) {
		outside := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(outside, "dist", "client", "assets"), 0o700))

		// Symlinked SourceDir is rejected.
		releaseSymSrc := t.TempDir()
		require.NoError(t, os.Symlink(outside, filepath.Join(releaseSymSrc, "app")))
		_, err := resolveStaticPrefixes(releaseSymSrc, Bundle{Runtime: RuntimeManifest{SourceDir: "app"}})
		require.Error(t, err)

		// Traversal ("..") and absolute SourceDir values are rejected.
		release := t.TempDir()
		for _, badDir := range []string{"../outside", "a/../b", "/etc", `a\b`} {
			_, err = resolveStaticPrefixes(release, Bundle{Runtime: RuntimeManifest{SourceDir: badDir}})
			require.Error(t, err, "bad SourceDir %q must be rejected", badDir)
			_, err = resolveSafeSourceRoot(release, badDir)
			require.Error(t, err, "resolveSafeSourceRoot must reject %q", badDir)
		}

		// Symlinked release root itself is rejected.
		symRoot := filepath.Join(t.TempDir(), "release-link")
		require.NoError(t, os.Symlink(outside, symRoot))
		_, err = resolveStaticPrefixes(symRoot, Bundle{})
		require.Error(t, err)
	})

	t.Run("explicitly declared staticPrefixes are never overwritten", func(t *testing.T) {
		release := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(release, "dist", "client", "assets"), 0o700))

		bundle := Bundle{Runtime: RuntimeManifest{StaticPrefixes: []string{"/static/"}}}
		prefixes, err := resolveStaticPrefixes(release, bundle)
		require.NoError(t, err)
		require.Equal(t, []string{"/static/"}, prefixes)
	})
}
