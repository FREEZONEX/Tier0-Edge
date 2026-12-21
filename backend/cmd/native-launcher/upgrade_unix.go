//go:build darwin || linux

package main

import (
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

func verifyProgram(root string, raw []byte) error {
	var manifest struct {
		Files map[string]string `json:"files"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	if len(manifest.Files) == 0 {
		return errors.New("package file checksums missing")
	}
	for name, expected := range manifest.Files {
		clean := filepath.Clean(name)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return errors.New("unsafe package file path")
		}
		file := filepath.Join(root, clean)
		info, err := os.Lstat(file)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("package file not regular: %s", name)
		}
		f, err := os.Open(file)
		if err != nil {
			return err
		}
		hash := sha256.New()
		_, err = io.Copy(hash, f)
		f.Close()
		if err != nil {
			return err
		}
		if hex.EncodeToString(hash.Sum(nil)) != expected {
			return fmt.Errorf("package integrity failure: %s", name)
		}
	}
	return nil
}

type nativeRelease struct {
	Distribution   runtimeenv.Distribution `json:"distribution"`
	PackageVersion string                  `json:"packageVersion"`
	ProductVersion string                  `json:"productVersion"`
	Revision       uint32                  `json:"revision"`
	SourceRevision string                  `json:"sourceRevision"`
	SiteProfile    string                  `json:"siteProfile"`
	PostgresMajor  string                  `json:"postgresMajor"`
	DataFormat     int                     `json:"dataFormat"`
	CreatedAt      time.Time               `json:"createdAt"`
}

func productVersion(programRoot string) string {
	raw, err := os.ReadFile(filepath.Join(programRoot, "package.json"))
	if err != nil {
		return "unknown"
	}
	var r nativeRelease
	if json.Unmarshal(raw, &r) != nil {
		return "unknown"
	}
	return r.ProductVersion
}

type nativeInstallState struct {
	nativeRelease
	CompletedAt string `json:"completedAt"`
	Backup      string `json:"backup,omitempty"`
}

func handleUnixRestore() bool {
	if len(os.Args) < 2 || os.Args[1] != "--restore-backup" {
		return false
	}
	if len(os.Args) != 5 || os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "Usage: native-launcher --restore-backup DATA_DIR BACKUP_DIR NEW_DATA_DIR (as the installing user)")
		os.Exit(2)
	}
	if err := restoreNativeBackup(os.Args[2], os.Args[3], os.Args[4]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return true
}

func restoreNativeBackup(root, backup, destination string) error {
	for _, path := range []string{root, backup, destination} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
			return errors.New("backup and data directories must be absolute paths")
		}
	}
	realBackup, err := filepath.EvalSymlinks(backup)
	if err != nil || realBackup != backup || filepath.Dir(backup) != filepath.Join(root, "backups") {
		return errors.New("select a backup from this instance")
	}
	if strings.HasPrefix(destination, root+"/") {
		return errors.New("restore to a new data directory outside this instance")
	}
	raw, err := os.ReadFile(filepath.Join(backup, "backup.json"))
	if err != nil {
		return err
	}
	var snapshot struct {
		Complete bool               `json:"complete"`
		From     nativeInstallState `json:"from"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil || !snapshot.Complete || snapshot.From.Distribution.Identity != runtimeenv.Identity() {
		return errors.New("backup is incomplete or belongs to a different product or platform")
	}
	pg, err := os.ReadFile(filepath.Join(backup, "data", "postgres", "PG_VERSION"))
	if err != nil || strings.TrimSpace(string(pg)) != snapshot.From.PostgresMajor {
		return errors.New("backup does not contain the expected PostgreSQL cluster")
	}
	if _, err := os.Lstat(filepath.Join(backup, "data", "postgres", "postmaster.pid")); !os.IsNotExist(err) {
		return errors.New("backup was not made with PostgreSQL stopped")
	}
	raw, err = os.ReadFile(filepath.Join(backup, "state", "install-state.json"))
	if err != nil {
		return err
	}
	var saved nativeInstallState
	if err := json.Unmarshal(raw, &saved); err != nil || saved.SourceRevision != snapshot.From.SourceRevision ||
		saved.Revision != snapshot.From.Revision || saved.ProductVersion != snapshot.From.ProductVersion {
		return errors.New("backup does not match its recorded installed version")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(destination))
	if err != nil {
		return err
	}
	if parent != filepath.Dir(destination) {
		return errors.New("restore destination must use its resolved path")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		return errors.New("restore destination already exists or cannot be checked")
	}
	staging, err := os.MkdirTemp(parent, ".tier0-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	for _, name := range []string{"data", "state", "backend"} {
		if err := copyDataTree(filepath.Join(backup, name), filepath.Join(staging, name), backup); err != nil {
			return fmt.Errorf("could not restore %s: %w", name, err)
		}
	}
	if err := publishRestoredData(staging, destination); err != nil {
		return err
	}
	fmt.Printf("Restored v%s (revision %d) data to %s. Start the matching program with --root %q.\n",
		snapshot.From.ProductVersion, snapshot.From.Revision, destination, destination)
	return nil
}

var errNativeRevisionInstalled = errors.New("this package revision is already installed")

func checkNativeUpgradeVersion(old nativeInstallState, release nativeRelease) error {
	oldVersion := runtimeenv.NormalizeUnpublishedVersion(old.ProductVersion, old.SourceRevision)
	if oldVersion == "" {
		oldVersion = old.PackageVersion
	}
	comparison, err := runtimeenv.CompareNativeVersions(oldVersion, old.Revision, release.ProductVersion, release.Revision)
	if err != nil || comparison > 0 {
		return errors.New("version or revision downgrade refused; restore a compatible backup")
	}
	if comparison == 0 {
		if old.SourceRevision != release.SourceRevision {
			return errors.New("same package version has a different source revision")
		}
		if old.SiteProfile == release.SiteProfile {
			return errNativeRevisionInstalled
		}
	}
	return nil
}

func directoryBytes(root string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, e error) error {
		if os.IsNotExist(e) {
			return nil
		}
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.IsDir() {
			i, e := d.Info()
			if e != nil {
				return e
			}
			total += uint64(i.Size())
		}
		return nil
	})
	return total, err
}

// Offline snapshot: preserve permissions and internal symlinks, never follow links outside data.
func copyDataTree(source, target, allowedRoot string) error {
	return filepath.WalkDir(source, func(p string, d fs.DirEntry, e error) error {
		if os.IsNotExist(e) {
			return nil
		}
		if e != nil {
			return e
		}
		rel, e := filepath.Rel(source, p)
		if e != nil {
			return e
		}
		to := filepath.Join(target, rel)
		info, e := d.Info()
		if e != nil {
			return e
		}
		if d.IsDir() {
			return os.MkdirAll(to, info.Mode().Perm())
		}
		if d.Type()&os.ModeSymlink != 0 {
			link, e := os.Readlink(p)
			if e != nil {
				return e
			}
			resolved, e := filepath.EvalSymlinks(p)
			if e != nil {
				return e
			}
			inside, e := filepath.Rel(allowedRoot, resolved)
			if e != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(os.PathSeparator)) {
				return fmt.Errorf("backup refuses external link %s", p)
			}
			if filepath.IsAbs(link) {
				link, e = filepath.Rel(filepath.Dir(p), resolved)
				if e != nil {
					return e
				}
			}
			return os.Symlink(link, to)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("backup refuses special file %s", p)
		}
		in, e := os.Open(p)
		if e != nil {
			return e
		}
		defer in.Close()
		out, e := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if e != nil {
			return e
		}
		_, e = io.Copy(out, in)
		if e == nil {
			e = out.Sync()
		}
		ce := out.Close()
		if e != nil {
			return e
		}
		return ce
	})
}
func prepareInstallation(root, programRoot string) (func() error, func(error), error) {
	if finish, fail, handled, err := prepareProgramOnlyInstallation(root, programRoot); handled {
		return finish, fail, err
	}
	noop := func(error) {}
	fail := func(e error) (func() error, func(error), error) { return nil, noop, e }
	root = filepath.Clean(root)
	if root == programRoot || strings.HasPrefix(root, programRoot+string(os.PathSeparator)) || strings.Contains(root, ".app/") {
		return fail(errors.New("data directory must be outside the application bundle"))
	}
	raw, e := os.ReadFile(filepath.Join(programRoot, "package.json"))
	if e != nil {
		return fail(e)
	}
	var release nativeRelease
	if e = json.Unmarshal(raw, &release); e != nil {
		return fail(e)
	}
	if release.DataFormat != 1 || release.PostgresMajor != "17" || release.ProductVersion != runtimeenv.BuildVersion || !runtimeenv.ValidPackageVersion(release.ProductVersion, release.PackageVersion) || release.CreatedAt.IsZero() {
		return fail(errors.New("unsupported native package compatibility contract"))
	}
	if e = verifyProgram(programRoot, raw); e != nil {
		return fail(e)
	}
	stateFile := filepath.Join(root, "state", "install-state.json")
	pending := filepath.Join(root, "state", "upgrade-pending.json")
	if _, e = os.Stat(pending); e == nil {
		return fail(fmt.Errorf("previous initialization/upgrade did not complete; inspect %s and restore its backup to a new data directory before retrying", pending))
	} else if !os.IsNotExist(e) {
		return fail(e)
	}
	_, pidFileErr := os.Lstat(filepath.Join(root, "data", "postgres", "postmaster.pid"))
	if pidFileErr != nil && !os.IsNotExist(pidFileErr) {
		return fail(pidFileErr)
	}
	var old nativeInstallState
	raw, e = os.ReadFile(stateFile)
	fresh := os.IsNotExist(e)
	if !fresh {
		if e != nil {
			return fail(e)
		}
		if e = json.Unmarshal(raw, &old); e != nil {
			return fail(e)
		}
		if old.Distribution.Edition != "" && old.Distribution.Identity != release.Distribution.Identity {
			return fail(errors.New("product conversion requires an explicit migration"))
		}
		// The only pre-unified macOS packages were immutable Edge ARM64 native builds.
		if old.Distribution.Edition == "" && (runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" || runtimeenv.Edition() != "edge" || (old.PackageVersion != "0.1.0" && old.PackageVersion != "0.1.1" && old.PackageVersion != "0.1.2")) {
			return fail(errors.New("legacy product identity cannot be established"))
		}
		if old.DataFormat != release.DataFormat || old.PostgresMajor != release.PostgresMajor {
			return fail(errors.New("incompatible data format or PostgreSQL major; explicit migration and backup restore required"))
		}
		pg, e := os.ReadFile(filepath.Join(root, "data", "postgres", "PG_VERSION"))
		if e != nil {
			return fail(e)
		}
		if strings.TrimSpace(string(pg)) != release.PostgresMajor {
			return fail(errors.New("PG_VERSION does not match bundled PostgreSQL; refusing to start old data"))
		}
		if old.PackageVersion == release.PackageVersion && old.Revision == release.Revision {
			if old.SourceRevision != release.SourceRevision {
				return fail(errors.New("same package version has a different source revision; use a new supported package version"))
			}
			if old.SiteProfile == release.SiteProfile {
				// PostgreSQL checks its own lock file and performs crash recovery when Linux boots.
				if pidFileErr == nil && runtime.GOOS != "linux" {
					return fail(errors.New("PostgreSQL has a postmaster.pid; stop it cleanly before startup"))
				}
				return func() error { return nil }, noop, nil
			}
		}
		if e = checkNativeUpgradeVersion(old, release); e != nil {
			return fail(e)
		}
	} else if e = validateFreshDataRoot(root); e != nil {
		return fail(e)
	}
	if pidFileErr == nil {
		return fail(errors.New("PostgreSQL has a postmaster.pid; stop it cleanly before initialization or upgrade"))
	}
	if !fresh && runtimeenv.IsEdge() {
		return prepareLegacyMacSwap(root, programRoot, stateFile, old, release)
	}
	var size uint64
	for _, name := range []string{"data", "state", "backend"} {
		n, e := directoryBytes(filepath.Join(root, name))
		if e != nil {
			return fail(e)
		}
		size += n
	}
	var disk syscall.Statfs_t
	if e = syscall.Statfs(root, &disk); e != nil {
		return fail(e)
	}
	need := uint64(512 << 20)
	if !fresh {
		need += size
	}
	if disk.Bavail*uint64(disk.Bsize) < need {
		return fail(fmt.Errorf("insufficient free space; need at least %d bytes for backup and migration", need))
	}
	backup := ""
	if !fresh {
		backup = filepath.Join(root, "backups", time.Now().UTC().Format("20060102T150405.000000000Z")+"-"+old.PackageVersion)
		if e = os.MkdirAll(backup, 0700); e != nil {
			return fail(e)
		}
		for _, name := range []string{"data", "state", "backend"} {
			if e = copyDataTree(filepath.Join(root, name), filepath.Join(backup, name), root); e != nil {
				return fail(fmt.Errorf("backup incomplete at %s: %w", backup, e))
			}
		}
		if e = writeJSONAtomic(filepath.Join(backup, "backup.json"), map[string]any{"complete": true, "from": old, "targetVersion": release.PackageVersion, "bytes": size, "method": "offline physical copy"}); e != nil {
			return fail(e)
		}
	}
	attempt := map[string]any{"fromVersion": old.PackageVersion, "targetVersion": release.PackageVersion, "backup": backup, "startedAt": time.Now().UTC().Format(time.RFC3339), "status": "initializing"}
	if e = writeJSONAtomic(pending, attempt); e != nil {
		return fail(e)
	}
	completed := false
	return func() error {
			state := nativeInstallState{nativeRelease: release, CompletedAt: time.Now().UTC().Format(time.RFC3339), Backup: backup}
			if e := writeJSONAtomic(stateFile, state); e != nil {
				return e
			}
			attempt["status"] = "succeeded"
			if e := writeJSONAtomic(filepath.Join(root, "state", "last-upgrade.json"), attempt); e != nil {
				return e
			}
			if e := os.Remove(pending); e != nil {
				return e
			}
			completed = true
			return nil
		}, func(err error) {
			if completed {
				return
			}
			attempt["status"] = "failed"
			attempt["error"] = err.Error()
			_ = writeJSONAtomic(pending, attempt)
		}, nil
}

// Older Mac clients validate the DMG, stop the installation, then exchange the
// app bundle before they launch the new program. They leave the previous app
// beside the installed bundle and cannot write a modern upgrade journal.
func prepareLegacyMacSwap(root, program, stateFile string, old nativeInstallState, release nativeRelease) (func() error, func(error), error) {
	noop := func(error) {}
	approvalRequired := errors.New("UPGRADE_APPROVAL_REQUIRED: use the program-only update entry; data snapshots are not part of Edge upgrades")
	if runtime.GOOS != "darwin" || old.SiteProfile != release.SiteProfile ||
		old.Distribution.Identity != release.Distribution.Identity ||
		old.Distribution.DataCompatibility != release.Distribution.DataCompatibility ||
		runtimeenv.ValidateDistribution(release.Distribution) != nil {
		return nil, noop, approvalRequired
	}
	if _, err := platformReadUpgradeTransaction(root); !os.IsNotExist(err) {
		return nil, noop, approvalRequired
	}
	app := filepath.Clean(filepath.Join(program, "..", "..", ".."))
	runtimePath := filepath.Join("Contents", "Resources", "runtime")
	if filepath.Join(app, runtimePath) != program || !strings.HasSuffix(app, ".app") ||
		strings.HasPrefix(app, "/Volumes/") || strings.Contains(app, "/AppTranslocation/") {
		return nil, noop, approvalRequired
	}
	if resolved, err := filepath.EvalSymlinks(program); err != nil || resolved != program {
		return nil, noop, approvalRequired
	}
	if nativeupgrade.CheckProgramInventory(program) != nil ||
		updateCommand("/usr/bin/codesign", "--verify", "--deep", "--strict", app) != nil {
		return nil, noop, approvalRequired
	}
	parent := filepath.Dir(app)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil, noop, err
	}
	previous := ""
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), ".tier0-upgrade-")
		if !ok || suffix == "" || strings.Trim(suffix, "0123456789") != "" || !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			continue
		}
		// New.app is the old bundle if the legacy renaming step was interrupted
		// after the exchange but before recording it as Previous.app.
		for _, name := range []string{"Previous.app", "New.app"} {
			bundle := filepath.Join(parent, entry.Name(), name)
			oldProgram := filepath.Join(bundle, runtimePath)
			if resolved, err := filepath.EvalSymlinks(oldProgram); err != nil || resolved != oldProgram {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(oldProgram, "package.json"))
			var manifest nativeRelease
			if err != nil || json.Unmarshal(raw, &manifest) != nil || manifest != old.nativeRelease ||
				updateCommand("/usr/bin/codesign", "--verify", "--deep", "--strict", bundle) != nil ||
				nativeupgrade.CheckProgramInventory(oldProgram) != nil ||
				verifyProgram(oldProgram, raw) != nil {
				continue
			}
			if previous != "" {
				return nil, noop, approvalRequired
			}
			previous = bundle
		}
	}
	if previous == "" {
		return nil, noop, approvalRequired
	}
	return func() error {
		state := nativeInstallState{nativeRelease: release, CompletedAt: time.Now().UTC().Format(time.RFC3339)}
		return writeJSONAtomic(stateFile, state)
	}, noop, nil
}

func validateFreshDataRoot(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		switch name {
		case "state", "logs", ".maintenance.lock":
			continue
		case "backups":
			if runtime.GOOS == "linux" && entry.IsDir() {
				continue
			}
		case "backend", ".local":
			// Older Linux uninstallers leave empty application directories after purging.
			if runtime.GOOS == "linux" && entry.IsDir() && emptyDirectoryTree(filepath.Join(root, name)) {
				continue
			}
		}
		return fmt.Errorf("unrecognized nonempty data directory; refusing adoption or overwrite: %s", name)
	}
	return nil
}

func emptyDirectoryTree(root string) bool {
	err := filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			return errors.New("directory contains files or links")
		}
		return nil
	})
	return err == nil
}
