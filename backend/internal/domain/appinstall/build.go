package appinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"backend/internal/appruntime"
)

type Tools struct {
	Run func(context.Context, appruntime.Spec) error

	Node    string
	NPMCLI  string
	PNPMCLI string
}

func (t Tools) run(ctx context.Context, spec appruntime.Spec, command string, secrets []string) error {
	run := t.Run
	if run == nil {
		run = appruntime.Run
	}
	// Capture only this command, after the same redaction as the release log.
	// An earlier successful install may have logged optional dependency errors.
	var tail buildLogTail
	if spec.Log == nil {
		spec.Log = io.Discard
	}
	output := newRedactingWriter(io.MultiWriter(spec.Log, &tail), secrets)
	spec.Log = output
	err := run(ctx, spec)
	flushErr := output.Flush()
	if err == nil {
		return flushErr
	}
	if ctx.Err() == nil {
		if reason := tail.diagnostic(secrets); reason != "" {
			return fmt.Errorf("%s: %s (%w)", command, reason, err)
		}
	}
	return fmt.Errorf("%s: %w", command, err)
}

func (t Tools) scriptArguments(manager, script string) ([]string, error) {
	cli := t.NPMCLI
	if manager == "pnpm" {
		cli = t.PNPMCLI
	}
	if cli == "" || !filepath.IsAbs(cli) {
		return nil, errors.New("bundled App package manager unavailable")
	}
	if info, err := os.Stat(cli); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("bundled App package manager unavailable")
	}
	return []string{cli, "run", script}, nil
}

// Prepare runs dependency/build phases in the extracted candidate directory.
// It never writes platform DB/schema/Role/UNS resources or stops an old release.
func Prepare(ctx context.Context, tools Tools, release string, b Bundle, appID string, log io.Writer) error {
	if err := b.Runtime.validateNative(); err != nil {
		return err
	}
	directory := filepath.Join(release, filepath.FromSlash(b.Runtime.SourceDir))
	raw, err := os.ReadFile(filepath.Join(directory, "package.json"))
	if err != nil {
		return err
	}
	var pkg struct {
		Dependencies         map[string]any `json:"dependencies"`
		DevDependencies      map[string]any `json:"devDependencies"`
		OptionalDependencies map[string]any `json:"optionalDependencies"`
	}
	if json.Unmarshal(raw, &pkg) != nil {
		return errors.New("invalid App dependencies")
	}
	if b.Runtime.isPrebuilt() {
		if err := ValidateRuntimeTarget(b.Runtime.Target, detectRuntimeEnvironment(tools.Node)); err != nil {
			return err
		}
		if len(pkg.Dependencies) > 0 {
			info, err := os.Stat(filepath.Join(directory, "node_modules"))
			if err != nil || !info.IsDir() {
				return errors.New("prebuilt App requires node_modules in the App source directory")
			}
		}
		if err := verifyExtractedPrebuiltPaths(directory, b); err != nil {
			return err
		}
		if err := relocatePrebuiltBasePath(ctx, release, relocateMetaDirForRelease(release), b, appID); err != nil {
			return err
		}
		if log != nil {
			_, _ = io.WriteString(log, "Using prebuilt offline runtime bundle; install and build skipped.\n")
		}
		return nil
	}
	// Frontend frameworks also need the public prefix at build time. Build
	// scripts receive routing identity only, never the App's OpenAPI credential.
	// Keep the integrity-checked npm cache across candidate releases of this
	// App. Failed builds and reinstallations can reuse downloaded dependencies.
	cache := filepath.Join(filepath.Dir(filepath.Dir(release)), ".npm-cache")
	spec := appruntime.Spec{Node: tools.Node, Directory: directory, Log: log, Environment: map[string]string{"NODE_ENV": "development", "npm_config_cache": cache, "CI": "true", "APP_ID": appID, "APP_BASE_PATH": "/apps/" + appID}}
	for key, value := range b.Configuration.EnvironmentValues("build") {
		spec.Environment[key] = value
	}
	spec.Environment["VITE_BASE_PATH"] = "/apps/" + appID
	spec.Environment["NEXT_PUBLIC_BASE_PATH"] = "/apps/" + appID
	secrets := configurationSecrets(b.Configuration, nil)
	var ciArgs []string
	if b.Runtime.DependencyMode == "bundled" {
		// Validate the supplied tree without installing, downloading or deleting it.
		// Missing dependencies must fail closed; never fall back to online install.
		spec.Environment["npm_config_offline"] = "true"
		if len(pkg.Dependencies)+len(pkg.DevDependencies)+len(pkg.OptionalDependencies) > 0 {
			info, err := os.Stat(filepath.Join(directory, "node_modules"))
			if err != nil || !info.IsDir() {
				return errors.New("bundled dependencies require node_modules in the App source directory")
			}
			args, err := tools.scriptArguments("npm", "start")
			if err != nil {
				return err
			}
			spec.Arguments = []string{args[0], "ls", "--all", "--offline", "--include=dev"}
			if err = tools.run(ctx, spec, "npm ls", secrets); err != nil {
				return fmt.Errorf("bundled dependency tree is incomplete or incompatible: %w", err)
			}
		}
		if log != nil {
			_, _ = io.WriteString(log, "Using bundled node_modules; dependency installation skipped (offline).\n")
		}
	} else if len(pkg.Dependencies)+len(pkg.DevDependencies)+len(pkg.OptionalDependencies) > 0 {
		args, err := tools.scriptArguments(b.Runtime.PackageManager, "start")
		if err != nil {
			return err
		}
		cli := args[0]
		if b.Runtime.PackageManager == "pnpm" {
			spec.Arguments = []string{cli, "install", "--frozen-lockfile"}
		} else {
			action := "install"
			if _, err := os.Stat(filepath.Join(directory, "package-lock.json")); err == nil {
				action = "ci"
			}
			spec.Arguments = []string{cli, action, "--no-audit", "--no-fund", "--include=dev"}
		}
		if err = tools.run(ctx, spec, b.Runtime.PackageManager+" "+spec.Arguments[1], secrets); err != nil {
			return err
		}
		if b.Runtime.PackageManager == "npm" && spec.Arguments[1] == "ci" {
			ciArgs = spec.Arguments
		}
	}
	if b.Runtime.BuildScript != "" {
		args, err := tools.scriptArguments(b.Runtime.PackageManager, b.Runtime.BuildScript)
		if err != nil {
			return err
		}
		build := func() error {
			// Build with the same production JSX runtime as the serving process.
			spec.Environment["NODE_ENV"] = "production"
			spec.Arguments = args
			return tools.run(ctx, spec, b.Runtime.PackageManager+" run "+b.Runtime.BuildScript, secrets)
		}
		if buildErr := build(); buildErr != nil {
			// npm ci can exit successfully after dropping an optional native
			// dependency. Retry only when the build actually needs that binding.
			if ciArgs == nil || ctx.Err() != nil || !missingLockedBinding(directory, buildErr) {
				return buildErr
			}
			if log != nil {
				_, _ = io.WriteString(log, "Missing locked native dependency. Retrying npm ci and build once.\n")
			}
			spec.Environment["NODE_ENV"] = "development"
			spec.Arguments = ciArgs
			if err := tools.run(ctx, spec, "npm ci", secrets); err != nil {
				return err
			}
			if err := build(); err != nil {
				return err
			}
		}
	}
	if b.Runtime.PruneProduction {
		if b.Runtime.PackageManager == "pnpm" {
			args, err := tools.scriptArguments("pnpm", "start")
			if err != nil {
				return err
			}
			spec.Arguments = []string{args[0], "prune", "--prod"}
		} else {
			args, err := tools.scriptArguments("npm", "start")
			if err != nil {
				return err
			}
			spec.Arguments = []string{args[0], "prune", "--omit=dev", "--no-audit", "--no-fund"}
		}
		if err := tools.run(ctx, spec, b.Runtime.PackageManager+" prune", secrets); err != nil {
			return err
		}
	}
	return nil
}

func nativeStartEnvironment(b Bundle, appID string, port int, environment map[string]string) map[string]string {
	env := b.Configuration.EnvironmentValues("runtime")
	for k, v := range environment {
		env[k] = v
	}
	basePath := effectiveBasePath(b, appID)
	env["HOST"] = "127.0.0.1"
	env["HOSTNAME"] = "127.0.0.1"
	env["PORT"] = strconv.Itoa(port)
	env["APP_BASE_PATH"] = basePath
	env["VITE_BASE_PATH"] = basePath
	env["NEXT_PUBLIC_BASE_PATH"] = basePath
	env["APP_ID"] = appID
	env["TIER0_APP_ID"] = appID
	env["TIER0_RUNTIME"] = "deployed"
	if b.Runtime.DependencyMode == "bundled" || b.Runtime.isPrebuilt() {
		env["npm_config_offline"] = "true"
	}
	return env
}

func StartCandidate(ctx context.Context, tools Tools, release string, b Bundle, appID string, environment map[string]string, log io.Writer) (*appruntime.Process, int, error) {
	if err := b.Runtime.validateNative(); err != nil {
		return nil, 0, err
	}
	port, err := appruntime.AllocatePort()
	if err != nil {
		return nil, 0, err
	}
	env := nativeStartEnvironment(b, appID, port, environment)
	spec := appruntime.Spec{Node: tools.Node, Directory: filepath.Join(release, filepath.FromSlash(b.Runtime.SourceDir)), Environment: env, Log: log}
	if b.Runtime.Entry != "" {
		spec.Arguments = []string{b.Runtime.Entry}
	} else {
		spec.Arguments, err = tools.scriptArguments(b.Runtime.PackageManager, b.Runtime.StartScript)
		if err != nil {
			return nil, 0, err
		}
	}
	p, err := appruntime.Start(spec)
	if err != nil {
		return nil, 0, err
	}
	if err = p.WaitHealthy(ctx, port, b.Runtime.HealthPath); err != nil {
		_ = p.Stop()
		return nil, 0, err
	}
	return p, port, nil
}
