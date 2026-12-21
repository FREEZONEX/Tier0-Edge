package main

import (
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func applyNativeUpdate(program, root, file, staging, version string, revision uint32) error {
	app := filepath.Clean(filepath.Join(program, "..", "..", ".."))
	if filepath.Join(app, "Contents", "Resources", "runtime") != program || !strings.HasSuffix(app, ".app") {
		return errors.New("expected an installed Tier0 application bundle")
	}
	if !filepath.IsAbs(root) || root == app || strings.HasPrefix(root, app+"/") {
		return errors.New("data directory must be outside the application bundle")
	}
	if _, err := os.Stat(filepath.Join(root, "state", "install-state.json")); err != nil {
		return errors.New("installed data directory not found")
	}
	reportUpdate("upgrade_prepare")
	reportMacUpdateProgress(580)
	mount := filepath.Join(staging, "image")
	if err := os.Mkdir(mount, 0700); err != nil {
		return err
	}
	if err := updateCommand("/usr/bin/hdiutil", "attach", "-readonly", "-nobrowse", "-mountpoint", mount, file); err != nil {
		return err
	}
	defer updateCommand("/usr/bin/hdiutil", "detach", mount)
	mount, err := filepath.EvalSymlinks(mount)
	if err != nil {
		return err
	}
	source, err := filepath.EvalSymlinks(filepath.Join(mount, "Tier0 Edge.app"))
	if err != nil {
		return err
	}
	if !strings.HasPrefix(source, mount+string(os.PathSeparator)) {
		return errors.New("application payload is outside the update image")
	}
	release, err := validateUpdatePayload(macAppRuntime(source), version, revision)
	if err != nil {
		return err
	}
	return replaceMacApplication(source, app, root, release, false)
}

func macAppRuntime(app string) string {
	return filepath.Join(app, "Contents", "Resources", "runtime")
}

func installLocalMacApp(program, root, app string) error {
	source := filepath.Clean(filepath.Join(program, "..", "..", ".."))
	if macAppRuntime(source) != program || !strings.HasSuffix(source, ".app") {
		return errors.New("expected a Tier0 application bundle")
	}
	raw, err := os.ReadFile(filepath.Join(program, "package.json"))
	if err != nil {
		return err
	}
	var manifest nativeRelease
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	if runtimeenv.IsEdge() {
		if manifest.ProductVersion != runtimeenv.BuildVersion || manifest.SourceRevision != runtimeenv.BuildRevision || manifest.Distribution.Identity != runtimeenv.Identity() {
			return errors.New("UPGRADE_TARGET_CHANGED")
		}
		if _, stateErr := os.Lstat(filepath.Join(root, "state", "install-state.json")); stateErr == nil {
			var installed nativeInstallState
			state, err := os.ReadFile(filepath.Join(root, "state", "install-state.json"))
			if err != nil {
				return err
			}
			if err = json.Unmarshal(state, &installed); err != nil {
				return err
			}
			directSameRelease := sameMacRelease(installed.nativeRelease, manifest)
			if current, err := os.ReadFile(filepath.Join(macAppRuntime(app), "package.json")); err == nil {
				var old nativeRelease
				if json.Unmarshal(current, &old) != nil {
					return errors.New("UPGRADE_INSTALLATION_INVALID")
				}
				directSameRelease = directSameRelease && sameMacRelease(old, manifest)
			} else if !os.IsNotExist(err) {
				return err
			}
			if !directSameRelease {
				return installVerifiedMacUpgrade(root, app, runtimeenv.NativeBaseVersion(manifest.ProductVersion), manifest.Revision, manifest.SiteProfile)
			}
			if transaction, err := nativeupgrade.ReadTransaction(root); err == nil && transaction.Active() {
				return errors.New("UPGRADE_BUSY")
			} else if err != nil && !os.IsNotExist(err) {
				return err
			}
		} else if !os.IsNotExist(stateErr) {
			return stateErr
		}
	}
	release, err := validateUpdatePayload(program, runtimeenv.NativeBaseVersion(manifest.ProductVersion), manifest.Revision)
	if err != nil {
		return err
	}
	return replaceMacApplication(source, app, root, release, true)
}

func sameMacRelease(a, b nativeRelease) bool {
	return a.ProductVersion == b.ProductVersion && a.Revision == b.Revision && a.SourceRevision == b.SourceRevision && a.SourceRevision != "" && a.SiteProfile == b.SiteProfile && a.Distribution.Identity == b.Distribution.Identity
}

func replaceMacApplication(source, app, root string, release nativeRelease, local bool) error {
	if !filepath.IsAbs(app) || app != filepath.Clean(app) || !strings.HasSuffix(app, ".app") ||
		app == source || strings.HasPrefix(app, source+"/") || strings.HasPrefix(source, app+"/") {
		return errors.New("invalid application destination")
	}
	if !filepath.IsAbs(root) || root != filepath.Clean(root) || root == app ||
		strings.HasPrefix(root, app+"/") || strings.HasPrefix(app, root+"/") {
		return errors.New("data directory must be separate from the application bundle")
	}
	installed, err := os.Lstat(app)
	switch {
	case err == nil:
		if !installed.IsDir() {
			return errors.New("the application destination is not a bundle directory")
		}
		id, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :CFBundleIdentifier", filepath.Join(app, "Contents", "Info.plist")).Output()
		if err != nil || strings.TrimSpace(string(id)) != "cn.tier0.edge.native" {
			return errors.New("the application destination is not an existing Tier0 Edge bundle")
		}
	case !local || !os.IsNotExist(err):
		return err
	}
	preflight := func() error {
		err := preflightNativeInstall(root, release, local && installed == nil)
		if local && os.IsNotExist(err) {
			if _, stateErr := os.Lstat(filepath.Join(root, "state", "install-state.json")); !os.IsNotExist(stateErr) {
				return err
			}
			if _, pgErr := os.Lstat(filepath.Join(root, "data", "postgres", "PG_VERSION")); os.IsNotExist(pgErr) {
				return nil
			}
		}
		return err
	}
	if err = preflight(); err != nil {
		return err
	}
	// Stage beside the installed app so the final renames stay on one volume.
	swap, err := os.MkdirTemp(filepath.Dir(app), ".tier0-upgrade-")
	if err != nil {
		return fmt.Errorf("cannot write to the application directory: %w", err)
	}
	next := filepath.Join(swap, "New.app")
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(swap)
		}
	}()
	if err = updateCommand("/usr/bin/ditto", source, next); err != nil {
		return err
	}
	if err = updateCommand("/usr/bin/codesign", "--verify", "--deep", "--strict", next); err != nil {
		return err
	}
	reportUpdate("upgrade_stop")
	reportMacUpdateProgress(740)
	unlock, err := stopMacForMaintenance(root)
	if err != nil {
		return err
	}
	defer unlock()
	if err = preflight(); err != nil {
		return err
	}
	reportUpdate("upgrade_switch")
	reportMacUpdateProgress(870)
	if installed == nil {
		return unix.RenameatxNp(unix.AT_FDCWD, next, unix.AT_FDCWD, app, unix.RENAME_EXCL)
	}
	current, err := os.Lstat(app)
	if err != nil || !os.SameFile(installed, current) {
		return errors.New("the installed bundle changed during setup")
	}
	if err = unix.RenameatxNp(unix.AT_FDCWD, app, unix.AT_FDCWD, next, unix.RENAME_SWAP); err != nil {
		return err
	}
	committed = true
	old := filepath.Join(swap, "Previous.app")
	if err = os.Rename(next, old); err != nil {
		old = next
	}
	fmt.Println("Previous application retained at", old)
	return nil
}

func stopMacForMaintenance(root string) (func(), error) {
	unlock, err := lockInstallation(root, "")
	if err != nil {
		if err = os.WriteFile(filepath.Join(root, "stop.request"), []byte("stop"), 0600); err != nil {
			return nil, err
		}
		for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); {
			unlock, err = lockInstallation(root, "")
			if err == nil {
				break
			}
			time.Sleep(time.Second)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("timed out waiting for services to stop: %w", err)
	}
	if _, err = os.Lstat(filepath.Join(root, "data", "postgres", "postmaster.pid")); !os.IsNotExist(err) {
		unlock()
		return nil, errors.New("database did not stop cleanly")
	}
	return unlock, nil
}

func purgeMacData(program, root string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" ||
		strings.HasPrefix(program, root+"/") {
		return errors.New("invalid data directory")
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil || real != root {
		return errors.New("data directory must resolve to its recorded path")
	}
	var state nativeInstallState
	raw, err := os.ReadFile(filepath.Join(root, "state", "install-state.json"))
	if err != nil || json.Unmarshal(raw, &state) != nil || state.Distribution.Identity != runtimeenv.Identity() {
		return errors.New("installed data directory not found")
	}
	manifest, err := runtimeenv.ReadDistribution(program)
	if err != nil || runtimeenv.ValidateDistribution(manifest) != nil {
		return errors.New("invalid installed application")
	}
	unlock, err := stopMacForMaintenance(root)
	if err != nil {
		return err
	}
	defer unlock()
	owned, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer owned.Close()
	for _, rel := range []string{"data", "backend/etc", "state"} {
		if err = owned.RemoveAll(rel); err != nil {
			return err
		}
	}
	return nil
}
