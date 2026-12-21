package appinstall

import (
	"errors"
	"strings"
)

// Only portable Node invocation metadata is translated. Container images,
// environments, ports, databases, roles and resource imports are never applied.
type legacyArtifact struct {
	Name   string `toml:"name"`
	Static struct {
		URLPrefixes []string `toml:"url_prefixes"`
	} `toml:"static"`
	Services []struct {
		Production struct {
			Run struct {
				Args []string `toml:"args"`
			} `toml:"run"`
			Build struct {
				Args []string `toml:"args"`
			} `toml:"build"`
			Health struct {
				Startup struct {
					Path string `toml:"path"`
				} `toml:"startup"`
			} `toml:"health"`
		} `toml:"production"`
	} `toml:"services"`
}

func (a legacyArtifact) apply(b *Bundle) error {
	if b.Name == "" {
		b.Name = a.Name
	}
	if len(a.Services) == 0 {
		return nil
	}
	if len(a.Services) != 1 {
		return errors.New("native App requires one portable Node service; multi-service artifact is unsupported")
	}
	p := a.Services[0].Production
	for _, prefix := range a.Static.URLPrefixes {
		if prefix == "/" || !strings.HasPrefix(prefix, "/") || strings.HasPrefix(prefix, "//") || !strings.HasSuffix(prefix, "/") || strings.ContainsAny(prefix, "?#\\") || strings.Contains(prefix, "..") {
			return errors.New("artifact static URL prefixes must be absolute directory paths")
		}
	}
	if len(b.Runtime.StaticPrefixes) == 0 && len(a.Static.URLPrefixes) > 0 {
		b.Runtime.StaticPrefixes = a.Static.URLPrefixes
	}
	if b.Runtime.Entry == "" && b.Runtime.StartScript == "" && len(p.Run.Args) > 0 {
		manager, script, entry, err := portableInvocation(p.Run.Args, false)
		if err != nil {
			return err
		}
		if manager != "" {
			if b.Runtime.PackageManager != "" && b.Runtime.PackageManager != manager {
				return errors.New("artifact uses different build and run package managers")
			}
			b.Runtime.PackageManager = manager
		}
		b.Runtime.StartScript = script
		b.Runtime.Entry = entry
	}
	// Prebuilt offline runtime bundles never execute build phases from artifact.toml.
	// When meta.json explicitly declares runtime.buildScript, keep it authoritative.
	if !b.Runtime.isPrebuilt() && b.Runtime.BuildScript == "" && len(p.Build.Args) > 0 {
		manager, script, prune, err := portableBuildInvocation(p.Build.Args)
		if err != nil {
			return err
		}
		if b.Runtime.PackageManager != "" && b.Runtime.PackageManager != manager {
			return errors.New("artifact uses different build and run package managers")
		}
		b.Runtime.PackageManager = manager
		b.Runtime.BuildScript = script
		if prune && !b.Runtime.pruneProductionSet {
			b.Runtime.PruneProduction = true
		}
	}
	if b.Runtime.HealthPath == "" {
		b.Runtime.HealthPath = p.Health.Startup.Path
	}
	return nil
}

func portableBuildInvocation(args []string) (manager, script string, prune bool, err error) {
	if len(args) == 3 && args[0] == "sh" && args[1] == "-c" {
		return parsePortableBuildChain(args[2])
	}
	manager, script, _, err = portableInvocation(args, true)
	return manager, script, false, err
}

// parsePortableBuildChain translates canonical portable build pipelines exported
// in artifact.toml (`<install> && <build> [&& <prune>]`) into structured runtime
// fields without invoking a platform shell. Any shell metacharacter, control
// character, unsupported command, invalid script name, or cross-manager mixing
// is rejected.
func parsePortableBuildChain(command string) (manager, script string, prune bool, err error) {
	reject := func() (string, string, bool, error) {
		return "", "", false, errors.New("artifact command is not a portable Node entry or npm/pnpm run script; declare runtime.entry/buildScript/startScript in meta.json")
	}
	if command == "" {
		return reject()
	}
	for _, r := range command {
		if r < 0x20 || r == 0x7f {
			return reject()
		}
	}
	if strings.ContainsAny(command, ";|$`<>()[]{}\"'\\*?!~#") {
		return reject()
	}
	parts := strings.Split(command, "&&")
	if len(parts) != 2 && len(parts) != 3 {
		return reject()
	}
	steps := make([][]string, len(parts))
	for i, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" || strings.Contains(trimmed, "&") {
			return reject()
		}
		steps[i] = strings.Fields(trimmed)
	}
	installManager, ok := parsePortableInstallStep(steps[0])
	if !ok {
		return reject()
	}
	buildManager, buildScript, ok := parsePortableBuildStep(steps[1])
	if !ok {
		return reject()
	}
	if buildManager != installManager {
		return "", "", false, errors.New("artifact build command mixes different package managers")
	}
	if len(steps) == 3 {
		pruneManager, ok := parsePortablePruneStep(steps[2])
		if !ok {
			return reject()
		}
		if pruneManager != installManager {
			return "", "", false, errors.New("artifact build command mixes different package managers")
		}
		prune = true
	}
	return installManager, buildScript, prune, nil
}

func parsePortableInstallStep(tokens []string) (string, bool) {
	switch len(tokens) {
	case 2:
		if tokens[0] == "npm" && (tokens[1] == "ci" || tokens[1] == "install") {
			return "npm", true
		}
		if tokens[0] == "pnpm" && tokens[1] == "install" {
			return "pnpm", true
		}
	case 3:
		if tokens[0] == "pnpm" && tokens[1] == "install" && tokens[2] == "--frozen-lockfile" {
			return "pnpm", true
		}
	}
	return "", false
}

func parsePortableBuildStep(tokens []string) (manager, script string, ok bool) {
	if len(tokens) == 3 && (tokens[0] == "npm" || tokens[0] == "pnpm") && tokens[1] == "run" && packageScriptName.MatchString(tokens[2]) {
		return tokens[0], tokens[2], true
	}
	return "", "", false
}

func parsePortablePruneStep(tokens []string) (string, bool) {
	if len(tokens) != 3 || tokens[1] != "prune" {
		return "", false
	}
	switch tokens[0] {
	case "npm":
		if tokens[2] == "--omit=dev" || tokens[2] == "--production" {
			return "npm", true
		}
	case "pnpm":
		if tokens[2] == "--prod" || tokens[2] == "--omit=dev" {
			return "pnpm", true
		}
	}
	return "", false
}

func portableInvocation(args []string, build bool) (manager, script, entry string, err error) {
	if len(args) == 2 && args[0] == "node" && !build && !strings.HasPrefix(args[1], "-") {
		if _, e := safeBundlePath(args[1]); e == nil {
			return "", "", args[1], nil
		}
	}
	if len(args) == 3 && (args[0] == "npm" || args[0] == "pnpm") && args[1] == "run" && packageScriptName.MatchString(args[2]) {
		return args[0], args[2], "", nil
	}
	if len(args) == 2 && (args[0] == "npm" || args[0] == "pnpm") && args[1] == "start" && !build {
		return args[0], "start", "", nil
	}
	return "", "", "", errors.New("artifact command is not a portable Node entry or npm/pnpm run script; declare runtime.entry/buildScript/startScript in meta.json")
}
