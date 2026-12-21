package main

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// The mounted installer only selects the compiled target. The replacement and
// detached worker both come from the complete, hash-verified official DMG.
func installVerifiedMacUpgrade(root, app, version string, revision uint32, site string) (result error) {
	program := macAppRuntime(app)
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || !filepath.IsAbs(app) || filepath.Clean(app) != app || !strings.HasSuffix(app, ".app") || strings.HasPrefix(app, "/Volumes/") || strings.Contains(app, "/AppTranslocation/") || pathsContain(root, app) {
		return errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil || realRoot != root || os.Geteuid() == 0 {
		return errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	if info, err := os.Lstat(app); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("UPGRADE_INSTALLATION_INVALID")
		}
		id, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :CFBundleIdentifier", filepath.Join(app, "Contents", "Info.plist")).Output()
		if err != nil || strings.TrimSpace(string(id)) != "cn.tier0.edge.native" {
			return errors.New("UPGRADE_INSTALLATION_INVALID")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Minute)
	defer cancel()
	unlock, err := nativeupgrade.LockTransaction(root)
	if err != nil {
		t, readErr := nativeupgrade.ReadTransaction(root)
		if readErr != nil || !matchingMacUpgrade(t, root, program, version, revision, site) || t.Prepared == nil {
			return errors.New("UPGRADE_BUSY")
		}
		return waitForNativeProgramUpgrade(ctx, root, t.Request.OperationID, *t.Status.Target)
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	if old, readErr := nativeupgrade.ReadTransaction(root); readErr == nil && old.Active() {
		if !matchingMacUpgrade(old, root, program, version, revision, site) {
			return errors.New("UPGRADE_BUSY")
		}
		if old.Status.Phase == "preparing" || old.Status.Phase == "prepared" {
			if !old.MatchesPreviousProgram(program) {
				return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
			}
			if err = detachInterruptedMacImage(old); err != nil {
				return err
			}
			if err = old.Recover(); err != nil {
				return err
			}
		} else {
			maintenanceDone, err := holdUpgradeInstallation(old)
			if err != nil {
				return err
			}
			defer maintenanceDone()
			worker, err := verifiedMacRecoveryWorker(old)
			if err != nil {
				return err
			}
			if err = stopProgramUpgrade(old); err != nil {
				return err
			}
			err = old.Recover()
			if err != nil {
				return err
			}
			if err = launchProgramUpgrade(old); err != nil {
				return err
			}
			if old.Status.Phase != "rollbackVerifying" {
				return errors.New("UPGRADE_INTERRUPTED")
			}
			if err = startDetachedUpgrade(exec.Command(worker, "--program-upgrade-worker", root), root); err != nil {
				return err
			}
			unlock()
			unlock = nil
			return waitForNativeProgramUpgrade(ctx, root, old.Request.OperationID, *old.Status.Target)
		}
	} else if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	if reason := platformUpgradeCapability(root, program); reason != "" {
		return errors.New(reason)
	}
	if realApp, err := filepath.EvalSymlinks(app); err != nil || realApp != app {
		return errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	staging, err := os.MkdirTemp(filepath.Dir(app), ".tier0-installer-download-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging) // Only this invocation's program download scratch.
	reportMacUpdateProgress(40)
	prepared, err := nativeupgrade.PrepareDarwinInstallerUpgradeAt(ctx, program, staging, version, revision, site)
	if err != nil {
		return err
	}
	request := fleetprotocol.UpgradeStartRequest{OperationID: uuid.NewString(), TargetVersion: prepared.Target.Version, TargetRevision: prepared.Target.Revision, TargetDigest: prepared.Target.Digest}
	if err = cleanupPreviousMacUpgradeImage(root, program); err != nil {
		return err
	}
	t, err := nativeupgrade.NewTransaction(root, program, request, prepared.Current, prepared.Target)
	if err != nil {
		return err
	}
	started := false
	defer func() {
		if result != nil && !started {
			_ = t.SetPhase("failed", "installerPrepare", upgradeCode(result))
		}
	}()
	reportMacUpdateProgress(560)
	if err = unpackProgramUpgrade(t, prepared); err != nil {
		return err
	}
	stagedProgram := macAppRuntime(t.StageDir())
	prepared.TargetManifest, err = os.ReadFile(filepath.Join(stagedProgram, "package.json"))
	if err != nil {
		return err
	}
	if err = t.BindPrepared(prepared); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.MkdirAll(t.WorkerDir(), 0700); err != nil {
		return err
	}
	worker, err := verifiedMacRecoveryWorker(t)
	if err != nil {
		return err
	}
	if err = startDetachedUpgrade(exec.Command(worker, "--program-upgrade-worker", root), root); err != nil {
		return err
	}
	started = true
	unlock()
	unlock = nil
	return waitForNativeProgramUpgrade(ctx, root, request.OperationID, prepared.Target)
}

func pathsContain(a, b string) bool {
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		if rel, err := filepath.Rel(pair[0], pair[1]); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}

func matchingMacUpgrade(t *nativeupgrade.Transaction, root, program, version string, revision uint32, site string) bool {
	if t == nil || t.ControlRoot != root || t.DataRoot != root || t.ProgramRoot != program || t.Status.Target == nil || t.Status.Target.Version != version || t.Status.Target.Revision != revision {
		return false
	}
	if t.Prepared == nil {
		return t.Status.Phase == "preparing"
	}
	return t.Prepared.Pair.To.SourceRevision == runtimeenv.BuildRevision && t.Prepared.SiteProfile == site
}

// Called with the transaction lock held, before pruning any previous worker.
func cleanupPreviousMacUpgradeImage(root, program string) error {
	t, err := nativeupgrade.ReadTransaction(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if t.ControlRoot != root || t.DataRoot != root || t.ProgramRoot != program {
		return errors.New("UPGRADE_JOURNAL_MISMATCH")
	}
	if t.Active() {
		return errors.New("UPGRADE_BUSY")
	}
	return detachInterruptedMacImage(t)
}

func detachInterruptedMacImage(t *nativeupgrade.Transaction) error {
	worker := t.WorkerDir()
	parent, err := os.Lstat(worker)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(worker)
	if err != nil || real != worker || !parent.IsDir() || parent.Mode()&os.ModeSymlink != 0 || parent.Mode().Perm()&0022 != 0 || parent.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return errors.New("UPGRADE_WORKER_IDENTITY_MISMATCH")
	}
	image := filepath.Join(t.WorkerDir(), "image")
	info, err := os.Lstat(image)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("UPGRADE_MOUNT_FAILED")
	}
	if info.Sys().(*syscall.Stat_t).Dev != parent.Sys().(*syscall.Stat_t).Dev {
		if err = updateCommand("/usr/bin/hdiutil", "detach", image); err != nil {
			return err
		}
		info, err = os.Lstat(image)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Sys().(*syscall.Stat_t).Dev != parent.Sys().(*syscall.Stat_t).Dev {
			return errors.New("UPGRADE_UNMOUNT_FAILED")
		}
	}
	return nil
}
