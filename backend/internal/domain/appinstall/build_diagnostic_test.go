package appinstall

// 构建失败只回传失败命令的诊断，保留原错误链、日志和配置密钥遮盖。
import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"backend/internal/appruntime"
	"github.com/stretchr/testify/require"
)

func TestPrepareBuildFailureReportsFailedCommand(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "npm-cli.js")
	require.NoError(t, os.WriteFile(cli, nil, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"dependencies":{"local":"file:local"}}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{}"), 0600))
	secret := "configured-secret-value"
	b := Bundle{
		Runtime: RuntimeManifest{PackageManager: "npm", BuildScript: "build"},
		Configuration: &DeploymentConfiguration{Environment: []EnvironmentVariable{
			{Key: "PRIVATE", Scope: "build", Secret: true, Value: &secret},
		}},
	}
	var log bytes.Buffer
	exit := errors.New("exit status 1")
	tools := Tools{NPMCLI: cli, Run: func(_ context.Context, spec appruntime.Spec) error {
		if spec.Arguments[1] == "ci" {
			_, _ = io.WriteString(spec.Log, "optional dependency: Cannot find module 'unrelated'\n")
			return nil
		}
		require.Equal(t, []string{cli, "run", "build"}, spec.Arguments)
		for _, piece := range []string{"Error: configured-sec", "ret-value\n", "\x1b[31mError: Cannot find mod", "ule '../lightningcss.linux-x64-musl.node'\x1b[0m\n", "Require stack:\n- /private/build.js\nnpm error code 1\n"} {
			_, err := io.WriteString(spec.Log, piece)
			require.NoError(t, err)
		}
		return exit
	}}
	err := Prepare(t.Context(), tools, dir, b, "fixture", &log)
	require.ErrorIs(t, err, exit)
	require.EqualError(t, err, "npm run build: Cannot find module '../lightningcss.linux-x64-musl.node' (exit status 1)")
	require.Contains(t, log.String(), "unrelated")
	require.Contains(t, log.String(), "/private/build.js")
	require.Contains(t, log.String(), "[redacted]")
	require.NotContains(t, log.String(), secret)
}

func TestAppBuildDiagnostic(t *testing.T) {
	for _, tc := range []struct{ name, output, want string }{
		{"Vite", `Rollup failed to resolve import "chart.js" from "/tmp/src.ts"`, `failed to resolve import "chart.js"`},
		{"pnpm", " ERR_PNPM_OUTDATED_LOCKFILE lockfile is not up to date\n", "ERR_PNPM_OUTDATED_LOCKFILE lockfile is not up to date"},
		{"npm", "npm error code ERESOLVE\nnpm error A complete log can be found in /private/log", "npm error code ERESOLVE"},
		{"TypeScript", "page.tsx(10,7): error TS2322: wrong type\n", "page.tsx(10,7): error TS2322: wrong type"},
		{"entry", `Could not resolve entry module "index.html".`, `Could not resolve entry module "index.html"`},
		{"shell", "sh: 1: vite: not found\n", "vite: not found"},
		{"shell command", "sh: tsc: command not found\n", "tsc: command not found"},
		{"empty", "", ""},
		{"noise", "npm WARN deprecated\n    at /local/path:2\n", ""},
		{"control", "Error: build\x00 interrupted", "Error: build interrupted"},
		{"long log", strings.Repeat("x", buildLogTailBytes+1) + "\nError: failed to compile", "Error: failed to compile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tail buildLogTail
			_, err := io.WriteString(&tail, tc.output)
			require.NoError(t, err)
			require.LessOrEqual(t, len(tail), buildLogTailBytes)
			require.Equal(t, tc.want, tail.diagnostic(nil))
		})
	}
}

func TestBuildCommandFailurePreservesContainerStatusAndRedaction(t *testing.T) {
	exit := errors.New("App container exited with status 1")
	tools := Tools{Run: func(_ context.Context, spec appruntime.Spec) error {
		_, _ = io.WriteString(spec.Log, "Error: invalid configuration for "+spec.Environment["PRIVATE"]+"\n")
		return exit
	}}
	spec := appruntime.Spec{Environment: map[string]string{"PRIVATE": "fixture-private-value"}}
	err := tools.run(t.Context(), spec, "npm ci", []string{spec.Environment["PRIVATE"]})
	require.ErrorIs(t, err, exit)
	require.EqualError(t, err, "npm ci: Error: invalid configuration for [redacted] (App container exited with status 1)")
}

func TestBuildDiagnosticAfterTerminalFormatting(t *testing.T) {
	tail := buildLogTail("Error: fixture-\x1b[31msecret\x1b[0m " + strings.Repeat("错", 400))
	reason := tail.diagnostic([]string{"fixture-secret"})
	require.True(t, strings.HasPrefix(reason, "Error: [redacted] "))
	require.True(t, strings.HasSuffix(reason, "错…"))
	require.Len(t, []rune(reason), 361)
}

func TestBuildFailureWithoutDiagnostic(t *testing.T) {
	exit := errors.New("exit status 42")
	tools := Tools{Run: func(_ context.Context, spec appruntime.Spec) error {
		_, _ = io.WriteString(spec.Log, "unrelated process output")
		return exit
	}}
	err := tools.run(t.Context(), appruntime.Spec{}, "npm prune", nil)
	require.ErrorIs(t, err, exit)
	require.EqualError(t, err, "npm prune: exit status 42")
}

func TestPrepareRetriesMissingLockedBindingOnce(t *testing.T) {
	const failure = "Error: Cannot find module '../lightningcss.linux-x64-musl.node'"
	const lock = `{"packages":{"node_modules/lightningcss-linux-x64-musl":{"optional":true,"integrity":"sha512-test"}}}`
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"recovered", []string{"ci", "run", "ci", "run", "prune"}},
		{"still missing", []string{"ci", "run", "ci", "run"}},
		{"retry install failed", []string{"ci", "run", "ci"}},
		{"already installed", []string{"ci", "run"}},
		{"ordinary error", []string{"ci", "run"}},
		{"no lock", []string{"install", "run"}},
		{"not optional", []string{"ci", "run"}},
		{"not pinned", []string{"ci", "run"}},
		{"shrinkwrap wins", []string{"ci", "run"}},
		{"canceled", []string{"ci", "run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(file, data string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(data), 0600))
			}
			write("npm-cli.js", "")
			write("package.json", `{"dependencies":{"lightningcss":"1.32.0"}}`)
			switch tc.name {
			case "no lock":
			case "not optional":
				write("package-lock.json", strings.ReplaceAll(lock, "true", "false"))
			case "not pinned":
				write("package-lock.json", strings.ReplaceAll(lock, "sha512-test", ""))
			default:
				write("package-lock.json", lock)
			}
			if tc.name == "already installed" {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "node_modules", "lightningcss-linux-x64-musl"), 0700))
			}
			if tc.name == "shrinkwrap wins" {
				write("npm-shrinkwrap.json", "{}")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls []string
			var log bytes.Buffer
			exit := errors.New("exit status 1")
			installErr := errors.New("npm unavailable")
			tools := Tools{NPMCLI: filepath.Join(dir, "npm-cli.js"), Run: func(_ context.Context, spec appruntime.Spec) error {
				command := spec.Arguments[1]
				calls = append(calls, command)
				if command == "ci" || command == "install" {
					require.Equal(t, "development", spec.Environment["NODE_ENV"])
					require.Equal(t, []string{command, "--no-audit", "--no-fund", "--include=dev"}, spec.Arguments[1:])
					if tc.name == "retry install failed" && len(calls) > 1 {
						return installErr
					}
					return nil
				}
				require.Equal(t, "production", spec.Environment["NODE_ENV"])
				if command == "prune" || (tc.name == "recovered" && len(calls) > 2) {
					return nil
				}
				if tc.name == "canceled" {
					cancel()
				}
				if tc.name == "ordinary error" {
					_, _ = io.WriteString(spec.Log, "error TS2322: invalid type")
				} else {
					_, _ = io.WriteString(spec.Log, failure)
				}
				return exit
			}}
			bundle := Bundle{Runtime: RuntimeManifest{PackageManager: "npm", BuildScript: "build", PruneProduction: true}}
			err := Prepare(ctx, tools, dir, bundle, "fixture", &log)
			require.Equal(t, tc.want, calls)
			require.Equal(t, len(tc.want) > 2, strings.Contains(log.String(), "Retrying npm ci"))
			switch tc.name {
			case "recovered":
				require.NoError(t, err)
			case "retry install failed":
				require.ErrorIs(t, err, installErr)
			default:
				require.ErrorIs(t, err, exit)
				if tc.name == "still missing" {
					require.ErrorContains(t, err, "lightningcss.linux-x64-musl.node")
				}
			}
		})
	}
}
