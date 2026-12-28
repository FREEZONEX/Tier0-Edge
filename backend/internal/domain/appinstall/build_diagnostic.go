package appinstall

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
)

// Release logs can be hundreds of MB. Keep a bounded suffix, including lines
// split between stdout/stderr writes, for the install job's short error field.
const buildLogTailBytes = 64 << 10

type buildLogTail []byte

func (t *buildLogTail) Write(p []byte) (int, error) {
	n := len(p)
	if n >= buildLogTailBytes {
		*t = append((*t)[:0], p[n-buildLogTailBytes:]...)
	} else {
		*t = append(*t, p...)
		*t = (*t)[max(0, len(*t)-buildLogTailBytes):]
	}
	return n, nil
}

var (
	buildControlCodes = regexp.MustCompile(`\x1b\[[0-9;]*m|[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]`)
	missingModule     = regexp.MustCompile("(?i)(?:cannot find (?:module|package)|failed to resolve import|could not resolve(?: entry module)?|can't resolve) ['\x60\"][^'\x60\"\\r\\n]+['\x60\"]")
	missingCommand    = regexp.MustCompile(`(?i)\S+: (?:command )?not found$`)
	buildErrorLine    = regexp.MustCompile(`(?i)(^|[[:space:]])([[:alnum:]_]*error( TS[0-9]+| \[ERR_[A-Z_]+\])?:|build failed:|fatal:|ERR_PNPM_[A-Z_]+)`)
	npmErrorCode      = regexp.MustCompile(`(?i)^npm (ERR!|error) code [a-z0-9_]+`)
)

func (t buildLogTail) diagnostic(secrets []string) string {
	var cause, code string
	for line := range strings.Lines(buildControlCodes.ReplaceAllString(string(t), "")) {
		line = strings.TrimSpace(line)
		if module := missingModule.FindString(line); module != "" {
			cause = module
			break
		}
		if command := missingCommand.FindString(line); command != "" {
			cause = command
			break
		}
		if code == "" {
			code = npmErrorCode.FindString(line)
		}
		if cause == "" && buildErrorLine.MatchString(line) {
			cause = line
		}
	}
	if cause == "" {
		cause = code
	}
	// Removing terminal escapes can join fragments of a configured secret.
	for _, secret := range secrets {
		cause = strings.ReplaceAll(cause, secret, "[redacted]")
	}
	const maxReason = 360
	if r := []rune(cause); len(r) > maxReason {
		return string(r[:maxReason]) + "…"
	}
	return strings.ToValidUTF8(cause, "�")
}

// Native loaders may report their relative fallback file, e.g.
// ../lightningcss.linux-x64-musl.node, instead of the npm package name.
var missingBinding = regexp.MustCompile(`Cannot find module ['"]\.\.?/([a-z0-9][a-z0-9_-]*)\.([a-z0-9]+-[a-z0-9]+(?:-[a-z0-9]+)?)\.node['"]`)

func missingLockedBinding(directory string, buildErr error) bool {
	match := missingBinding.FindStringSubmatch(buildErr.Error())
	if match == nil {
		return false
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return false
	}
	defer root.Close()
	// npm gives shrinkwrap precedence over package-lock.json.
	if _, err := root.Lstat("npm-shrinkwrap.json"); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	path := "node_modules/" + match[1] + "-" + match[2]
	if _, err := root.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	const maxLockBytes = 8 << 20
	raw, _, err := readFileInRootBounded(root, "package-lock.json", maxLockBytes)
	if err != nil {
		return false
	}
	var lock struct {
		Packages map[string]struct {
			Optional  bool   `json:"optional"`
			Integrity string `json:"integrity"`
		} `json:"packages"`
	}
	if json.Unmarshal(raw, &lock) != nil {
		return false
	}
	pkg := lock.Packages[path]
	return pkg.Optional && pkg.Integrity != ""
}
