package appinstall

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	maxBasePathTokenLen      = 128
	maxRelocateFileBytes     = 32 << 20
	defaultDockerNodeMajor   = 22
	relocateMetadataDirName  = ".tier0-relocate"
	relocateStateFileName    = "state.json"
	relocateTemplatesDirName = "templates"
)

// RuntimeTarget describes native binary compatibility constraints for a
// prebuilt offline runtime bundle.
type RuntimeTarget struct {
	Platform        string   `json:"platform,omitempty"`
	OS              string   `json:"os,omitempty"`
	Arch            string   `json:"arch,omitempty"`
	Libc            string   `json:"libc,omitempty"`
	NodeMajor       int      `json:"nodeMajor,omitempty"`
	HasNativeAddons bool     `json:"hasNativeAddons,omitempty"`
	NativeModules   []string `json:"nativeModules,omitempty"`
}

// RuntimeEnvironment describes the execution environment where a native App
// bundle will run.
type RuntimeEnvironment struct {
	OS        string
	Arch      string
	Libc      string
	NodeMajor int
}

type relocateState struct {
	BasePathToken  string `json:"basePathToken"`
	AppliedPrefix  string `json:"appliedPrefix"`
	TemplatesReady bool   `json:"templatesReady"`
	Dirty          bool   `json:"dirty"`
}

var (
	nodeMajorCacheMu sync.Mutex
	nodeMajorCache   = map[string]int{}
)

func (m RuntimeManifest) isPrebuilt() bool {
	return m.ArtifactMode == "prebuilt"
}

func validateBasePathToken(token string) error {
	if token == "" {
		return nil
	}
	if !utf8.ValidString(token) || len(token) < 2 || len(token) > maxBasePathTokenLen {
		return errors.New("invalid App basePathToken")
	}
	if !strings.HasPrefix(token, "/") || strings.HasPrefix(token, "//") || strings.HasSuffix(token, "/") {
		return errors.New("invalid App basePathToken")
	}
	if strings.Contains(token, "..") || strings.ContainsAny(token, "\\?#") {
		return errors.New("invalid App basePathToken")
	}
	for _, r := range token {
		if r < 32 || r == 127 || unicode.IsSpace(r) {
			return errors.New("invalid App basePathToken")
		}
	}
	if path.Clean(token) != token {
		return errors.New("invalid App basePathToken")
	}
	return nil
}

func validateRuntimeTargetFormat(target *RuntimeTarget) error {
	if target == nil {
		return nil
	}
	if target.Platform != "" && !strings.EqualFold(target.Platform, "any") {
		return errors.New("unsupported App runtime target platform")
	}
	if target.NodeMajor < 0 {
		return errors.New("invalid App runtime target nodeMajor")
	}
	return nil
}

func normalizeArch(arch string) string {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "x64", "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "x86", "ia32", "386":
		return "386"
	default:
		return strings.ToLower(strings.TrimSpace(arch))
	}
}

func detectHostLibc() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	if matches, err := filepath.Glob("/lib/ld-musl-*.so*"); err == nil && len(matches) > 0 {
		return "musl"
	}
	if _, err := os.Stat("/etc/alpine-release"); err == nil {
		return "musl"
	}
	for _, pattern := range []string{
		"/lib64/ld-linux-*.so*",
		"/lib/ld-linux-*.so*",
		"/lib/*-linux-gnu/libc.so*",
		"/usr/lib/*-linux-gnu/libc.so*",
	} {
		if matches, err := filepath.Glob(pattern); err == nil && len(matches) > 0 {
			return "glibc"
		}
	}
	return ""
}

func detectNodeMajor(nodeBinary string, fallback int) int {
	binary := strings.TrimSpace(nodeBinary)
	if binary == "" {
		if found, err := exec.LookPath("node"); err == nil {
			binary = found
		}
	}
	if binary == "" {
		return fallback
	}
	nodeMajorCacheMu.Lock()
	if cached, ok := nodeMajorCache[binary]; ok {
		nodeMajorCacheMu.Unlock()
		if cached > 0 {
			return cached
		}
		return fallback
	}
	nodeMajorCacheMu.Unlock()

	major := 0
	if out, err := exec.Command(binary, "-v").Output(); err == nil {
		raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "v"))
		if head, _, _ := strings.Cut(raw, "."); head != "" {
			if parsed, err := strconv.Atoi(head); err == nil && parsed > 0 {
				major = parsed
			}
		}
	}
	nodeMajorCacheMu.Lock()
	nodeMajorCache[binary] = major
	nodeMajorCacheMu.Unlock()
	if major > 0 {
		return major
	}
	return fallback
}

func detectRuntimeEnvironment(dockerMode bool, nodeBinary string) RuntimeEnvironment {
	if dockerMode {
		// Enterprise Docker App containers run on the bundled node:22-alpine image (musl).
		return RuntimeEnvironment{
			OS:        "linux",
			Arch:      normalizeArch(runtime.GOARCH),
			Libc:      "musl",
			NodeMajor: detectNodeMajor(nodeBinary, defaultDockerNodeMajor),
		}
	}
	return RuntimeEnvironment{
		OS:        strings.ToLower(runtime.GOOS),
		Arch:      normalizeArch(runtime.GOARCH),
		Libc:      detectHostLibc(),
		NodeMajor: detectNodeMajor(nodeBinary, 0),
	}
}

// ValidateRuntimeTarget checks whether a prebuilt bundle's native addon target
// is compatible with the execution environment. Pure-JS bundles (HasNativeAddons
// == false) are always cross-platform and allowed.
func ValidateRuntimeTarget(target *RuntimeTarget, env RuntimeEnvironment) error {
	if err := validateRuntimeTargetFormat(target); err != nil {
		return err
	}
	if target == nil || !target.HasNativeAddons {
		return nil
	}
	targetOS := strings.ToLower(strings.TrimSpace(target.OS))
	targetArch := normalizeArch(target.Arch)
	targetLibc := strings.ToLower(strings.TrimSpace(target.Libc))
	envOS := strings.ToLower(strings.TrimSpace(env.OS))
	envArch := normalizeArch(env.Arch)
	envLibc := strings.ToLower(strings.TrimSpace(env.Libc))

	if targetOS == "" && targetArch == "" && targetLibc == "" && target.NodeMajor == 0 {
		return formatIncompatibleNativeTargetError(target, env, []string{"missing target platform metadata"})
	}

	var mismatches []string
	if targetOS != "" && envOS != "" && targetOS != envOS {
		mismatches = append(mismatches, fmt.Sprintf("os=%s (runtime %s)", targetOS, envOS))
	}
	if targetArch != "" && envArch != "" && targetArch != envArch {
		mismatches = append(mismatches, fmt.Sprintf("arch=%s (runtime %s)", targetArch, envArch))
	}
	if targetLibc != "" && envOS == "linux" && envLibc != "" && targetLibc != envLibc {
		mismatches = append(mismatches, fmt.Sprintf("libc=%s (runtime %s)", targetLibc, envLibc))
	}
	if target.NodeMajor > 0 && env.NodeMajor > 0 && target.NodeMajor != env.NodeMajor {
		mismatches = append(mismatches, fmt.Sprintf("nodeMajor=%d (runtime %d)", target.NodeMajor, env.NodeMajor))
	}
	if len(mismatches) > 0 {
		return formatIncompatibleNativeTargetError(target, env, mismatches)
	}
	return nil
}

func formatIncompatibleNativeTargetError(target *RuntimeTarget, env RuntimeEnvironment, mismatches []string) error {
	modules := "unknown"
	if len(target.NativeModules) > 0 {
		modules = strings.Join(target.NativeModules, ", ")
	}
	return fmt.Errorf(
		"prebuilt App contains incompatible native Node addons [%s]: %s (runtime target %s)",
		modules,
		strings.Join(mismatches, "; "),
		formatRuntimeEnvironment(env),
	)
}

func formatRuntimeEnvironment(env RuntimeEnvironment) string {
	parts := []string{}
	if env.OS != "" {
		parts = append(parts, env.OS)
	}
	if env.Arch != "" {
		parts = append(parts, env.Arch)
	}
	if env.Libc != "" {
		parts = append(parts, env.Libc)
	}
	if env.NodeMajor > 0 {
		parts = append(parts, fmt.Sprintf("node%d", env.NodeMajor))
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, "/")
}

func effectiveBasePath(b Bundle, appID string) string {
	if b.Runtime.isPrebuilt() && b.Configuration != nil && (b.Configuration.AccessMode == "subdomain" || b.Configuration.AccessMode == "port") {
		return ""
	}
	return "/apps/" + appID
}

func isRelocatableTextAsset(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".mjs", ".cjs", ".css", ".html", ".json":
		return true
	default:
		return false
	}
}

// relocateMetaDirForRelease maps an extracted release directory to its
// platform-private control-plane relocation directory outside the release tree
// (never bind-mounted into App containers).
func relocateMetaDirForRelease(release string) string {
	clean := filepath.Clean(release)
	parent := filepath.Dir(clean)
	if filepath.Base(parent) == "releases" {
		return filepath.Join(filepath.Dir(parent), "relocate", filepath.Base(clean))
	}
	return filepath.Join(parent, ".tier0-relocate-"+filepath.Base(clean))
}

func randomTempSuffix() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// ensureNoSymlinkDirsInRoot verifies every directory segment in rel is a real
// directory (never a symlink). When createMissing is true, missing directories
// are created with mode 0700 inside root.
func ensureNoSymlinkDirsInRoot(root *os.Root, dirRel string, createMissing bool) error {
	if dirRel == "" || dirRel == "." {
		return nil
	}
	clean, err := safeBundlePath(dirRel)
	if err != nil {
		return err
	}
	parts := strings.Split(clean, "/")
	prefix := ""
	for _, seg := range parts {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = prefix + "/" + seg
		}
		info, err := root.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			if !createMissing {
				return err
			}
			if mkErr := root.Mkdir(prefix, 0700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return mkErr
			}
			info, err = root.Lstat(prefix)
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("forbidden symlink directory: %s", prefix)
		}
		if !info.IsDir() {
			return fmt.Errorf("expected directory at %s", prefix)
		}
	}
	return nil
}

func ensureNoSymlinkFileTargetInRoot(root *os.Root, rel string, createDirs bool) error {
	clean, err := safeBundlePath(rel)
	if err != nil {
		return err
	}
	if parent := path.Dir(clean); parent != "." {
		if err := ensureNoSymlinkDirsInRoot(root, parent, createDirs); err != nil {
			return err
		}
	}
	info, err := root.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("unsafe relocation target: %s", clean)
	}
	return nil
}

func readFileInRootBounded(root *os.Root, rel string, maxBytes int64) ([]byte, os.FileMode, error) {
	clean, err := safeBundlePath(rel)
	if err != nil {
		return nil, 0, err
	}
	if parent := path.Dir(clean); parent != "." {
		if err := ensureNoSymlinkDirsInRoot(root, parent, false); err != nil {
			return nil, 0, err
		}
	}
	info, err := root.Lstat(clean)
	if err != nil {
		return nil, 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("forbidden non-regular file: %s", clean)
	}
	if info.Size() > maxBytes {
		return nil, 0, fmt.Errorf("prebuilt asset %q exceeds relocation size limit", clean)
	}
	f, err := root.Open(clean)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, 0, err
	}
	if int64(len(data)) > maxBytes {
		return nil, 0, fmt.Errorf("prebuilt asset %q exceeds relocation size limit", clean)
	}
	return data, info.Mode().Perm(), nil
}

func writeFileAtomicInRoot(root *os.Root, rel string, data []byte, perm os.FileMode) error {
	clean, err := safeBundlePath(rel)
	if err != nil {
		return err
	}
	if err := ensureNoSymlinkFileTargetInRoot(root, clean, true); err != nil {
		return err
	}
	if perm == 0 {
		perm = 0600
	}
	suffix, err := randomTempSuffix()
	if err != nil {
		return err
	}
	parent := path.Dir(clean)
	tmpRel := ".tier0-relocate-" + suffix + ".tmp"
	if parent != "." {
		tmpRel = parent + "/" + tmpRel
	}
	f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = root.Remove(tmpRel)
		}
	}()
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	// Re-check target right before atomic replace to keep symlink checks tight.
	if err = ensureNoSymlinkFileTargetInRoot(root, clean, false); err != nil {
		return err
	}
	if err = root.Rename(tmpRel, clean); err != nil {
		return err
	}
	ok = true
	return nil
}

func ensurePrivateDirNoSymlink(dir string) error {
	parent := filepath.Dir(dir)
	if info, err := os.Lstat(parent); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("relocation parent directory is invalid: %s", parent)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("relocation metadata directory is invalid: %s", dir)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("relocation metadata directory is invalid: %s", dir)
	}
	return nil
}

func openReleaseDistRoot(release, sourceDir string) (*os.Root, bool, error) {
	info, err := os.Lstat(release)
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, false, errors.New("App release directory must not be a symlink")
	}
	releaseRoot, err := os.OpenRoot(release)
	if err != nil {
		return nil, false, err
	}
	defer releaseRoot.Close()

	distRel := "dist"
	if sourceDir != "" && sourceDir != "." {
		cleanSource, err := safeBundlePath(sourceDir)
		if err != nil {
			return nil, false, err
		}
		if err := ensureNoSymlinkDirsInRoot(releaseRoot, cleanSource, false); err != nil {
			return nil, false, err
		}
		distRel = cleanSource + "/dist"
	}
	distInfo, err := releaseRoot.Lstat(distRel)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if distInfo.Mode()&os.ModeSymlink != 0 || !distInfo.IsDir() {
		return nil, false, errors.New("prebuilt dist path must be a regular directory")
	}
	distRoot, err := releaseRoot.OpenRoot(distRel)
	if err != nil {
		return nil, false, err
	}
	return distRoot, true, nil
}

func verifyExtractedPrebuiltPaths(directory string, b Bundle) error {
	dirInfo, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return errors.New("App source directory must be a regular directory")
	}
	dirRoot, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer dirRoot.Close()

	if b.Runtime.Entry != "" {
		cleanEntry, err := safeBundlePath(b.Runtime.Entry)
		if err != nil {
			return err
		}
		if parent := path.Dir(cleanEntry); parent != "." {
			if err := ensureNoSymlinkDirsInRoot(dirRoot, parent, false); err != nil {
				return errors.New("Node entry file is missing")
			}
		}
		info, err := dirRoot.Lstat(cleanEntry)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("Node entry file is missing")
		}
	}
	for _, rawPath := range b.Runtime.PrebuiltPaths {
		clean, err := safeBundlePath(rawPath)
		if err != nil {
			return err
		}
		if parent := path.Dir(clean); parent != "." {
			if err := ensureNoSymlinkDirsInRoot(dirRoot, parent, false); err != nil {
				return fmt.Errorf("prebuilt path %q has invalid parent directory: %w", clean, err)
			}
		}
		info, err := dirRoot.Lstat(clean)
		if err != nil {
			return fmt.Errorf("prebuilt path %q is missing", clean)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("prebuilt path %q must not be a symlink", clean)
		}
		if info.Mode().IsRegular() {
			continue
		}
		if !info.IsDir() {
			return fmt.Errorf("prebuilt path %q must be a regular file or directory", clean)
		}
		subRoot, err := dirRoot.OpenRoot(clean)
		if err != nil {
			return fmt.Errorf("prebuilt path %q cannot be opened: %w", clean, err)
		}
		hasFile := false
		walkErr := fs.WalkDir(subRoot.FS(), ".", func(rel string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("prebuilt path %q contains a forbidden symlink: %s", clean, rel)
			}
			if entry.IsDir() {
				return nil
			}
			if !entry.Type().IsRegular() {
				return fmt.Errorf("prebuilt path %q contains a forbidden special file: %s", clean, rel)
			}
			hasFile = true
			return nil
		})
		_ = subRoot.Close()
		if walkErr != nil {
			return walkErr
		}
		if !hasFile {
			return fmt.Errorf("prebuilt path %q is an empty directory", clean)
		}
	}
	return nil
}

// relocatePrebuiltBasePath replaces BasePathToken across text assets under
// <sourceDir>/dist with the target prefix ("/apps/<appID>" in path mode or ""
// in subdomain/port dedicated-origin mode). Original token-bearing files and
// state.json live in metaDir outside the release directory so App containers
// can never read or tamper with them. A dirty marker guarantees full self-healing
// replay from immutable templates if any rewrite fails mid-way.
func relocatePrebuiltBasePath(ctx context.Context, release, metaDir string, b Bundle, appID string) error {
	token := b.Runtime.BasePathToken
	if token == "" {
		return nil
	}
	if err := validateBasePathToken(token); err != nil {
		return err
	}
	desiredPrefix := effectiveBasePath(b, appID)
	if err := ensurePrivateDirNoSymlink(metaDir); err != nil {
		return err
	}
	metaRoot, err := os.OpenRoot(metaDir)
	if err != nil {
		return err
	}
	defer metaRoot.Close()

	distRoot, hasDist, err := openReleaseDistRoot(release, b.Runtime.SourceDir)
	if err != nil {
		return err
	}
	if !hasDist {
		return writeRelocateStateInRoot(metaRoot, relocateState{
			BasePathToken:  token,
			AppliedPrefix:  desiredPrefix,
			TemplatesReady: true,
			Dirty:          false,
		})
	}
	defer distRoot.Close()

	state, hasState, err := readRelocateStateInRoot(metaRoot)
	if err != nil {
		return err
	}
	if hasState && state.BasePathToken == token && state.TemplatesReady && !state.Dirty && state.AppliedPrefix == desiredPrefix {
		return nil
	}

	// Phase 1: if the immutable template set is not yet completely captured,
	// snapshot every token-bearing text file from dist/ without modifying dist/.
	if !hasState || state.BasePathToken != token || !state.TemplatesReady {
		if err := captureRelocateTemplates(ctx, distRoot, metaRoot, token); err != nil {
			return err
		}
		// Persist TemplatesReady=true, Dirty=true before touching any file in dist/.
		if err := writeRelocateStateInRoot(metaRoot, relocateState{
			BasePathToken:  token,
			AppliedPrefix:  "",
			TemplatesReady: true,
			Dirty:          true,
		}); err != nil {
			return err
		}
	} else {
		// Phase 2 pre-write fence: mark dirty before mutating dist/ so any mid-way
		// failure can never hit a stale AppliedPrefix cache on subsequent runs.
		if err := writeRelocateStateInRoot(metaRoot, relocateState{
			BasePathToken:  token,
			AppliedPrefix:  "",
			TemplatesReady: true,
			Dirty:          true,
		}); err != nil {
			return err
		}
	}

	// Phase 2: replay every immutable template into distRoot with desiredPrefix.
	if err := applyRelocateTemplatesInRoot(ctx, metaRoot, distRoot, token, desiredPrefix); err != nil {
		return err
	}
	return writeRelocateStateInRoot(metaRoot, relocateState{
		BasePathToken:  token,
		AppliedPrefix:  desiredPrefix,
		TemplatesReady: true,
		Dirty:          false,
	})
}

func captureRelocateTemplates(ctx context.Context, distRoot, metaRoot *os.Root, token string) error {
	if err := metaRoot.RemoveAll(relocateTemplatesDirName); err != nil {
		return err
	}
	if err := metaRoot.Mkdir(relocateTemplatesDirName, 0700); err != nil {
		return err
	}
	templatesRoot, err := metaRoot.OpenRoot(relocateTemplatesDirName)
	if err != nil {
		return err
	}
	defer templatesRoot.Close()

	tokenBytes := []byte(token)
	return fs.WalkDir(distRoot.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		clean, err := safeBundlePath(rel)
		if err != nil {
			return fmt.Errorf("unsafe relocation path %q: %w", rel, err)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("forbidden symlink in dist: %s", clean)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("forbidden special file in dist: %s", clean)
		}
		if !isRelocatableTextAsset(clean) {
			return nil
		}
		content, _, err := readFileInRootBounded(distRoot, clean, maxRelocateFileBytes)
		if err != nil {
			return err
		}
		if !bytes.Contains(content, tokenBytes) {
			return nil
		}
		return writeFileAtomicInRoot(templatesRoot, clean, content, 0600)
	})
}

func applyRelocateTemplatesInRoot(ctx context.Context, metaRoot, distRoot *os.Root, token, desiredPrefix string) error {
	info, err := metaRoot.Lstat(relocateTemplatesDirName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("relocation template directory is invalid")
	}
	templatesRoot, err := metaRoot.OpenRoot(relocateTemplatesDirName)
	if err != nil {
		return err
	}
	defer templatesRoot.Close()

	tokenBytes := []byte(token)
	prefixBytes := []byte(desiredPrefix)
	return fs.WalkDir(templatesRoot.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		clean, err := safeBundlePath(rel)
		if err != nil {
			return fmt.Errorf("unsafe relocation template path %q: %w", rel, err)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("forbidden symlink in relocation templates: %s", clean)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("forbidden special file in relocation templates: %s", clean)
		}
		content, _, err := readFileInRootBounded(templatesRoot, clean, maxRelocateFileBytes)
		if err != nil {
			return err
		}
		// Preserve existing target file permissions when present; validate no
		// symlink exists at any directory or leaf segment inside distRoot.
		perm := os.FileMode(0600)
		if err := ensureNoSymlinkFileTargetInRoot(distRoot, clean, true); err != nil {
			return err
		}
		if existing, err := distRoot.Lstat(clean); err == nil {
			if existing.Mode().Perm() != 0 {
				perm = existing.Mode().Perm()
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		replaced := bytes.ReplaceAll(content, tokenBytes, prefixBytes)
		return writeFileAtomicInRoot(distRoot, clean, replaced, perm)
	})
}

func readRelocateStateInRoot(metaRoot *os.Root) (relocateState, bool, error) {
	info, err := metaRoot.Lstat(relocateStateFileName)
	if errors.Is(err, os.ErrNotExist) {
		return relocateState{}, false, nil
	}
	if err != nil {
		return relocateState{}, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return relocateState{}, false, errors.New("relocation state file is invalid")
	}
	raw, err := metaRoot.ReadFile(relocateStateFileName)
	if err != nil {
		return relocateState{}, false, err
	}
	var state relocateState
	if err := json.Unmarshal(raw, &state); err != nil {
		return relocateState{}, false, nil
	}
	return state, true, nil
}

func writeRelocateStateInRoot(metaRoot *os.Root, state relocateState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeFileAtomicInRoot(metaRoot, relocateStateFileName, raw, 0600)
}
