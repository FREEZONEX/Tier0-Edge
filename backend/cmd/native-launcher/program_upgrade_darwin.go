package main

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativeui"
	"backend/internal/nativeupgrade"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func configureUpgradeWorker(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
func platformUpgradeCapability(root, program string) string {
	app := filepath.Clean(filepath.Join(program, "..", "..", ".."))
	if filepath.Join(app, "Contents", "Resources", "runtime") != program || !strings.HasSuffix(app, ".app") || strings.HasPrefix(app, "/Volumes/") {
		return "UPGRADE_INSTALLATION_INVALID"
	}
	if os.Geteuid() == 0 {
		return "UPGRADE_DESKTOP_USER_REQUIRED"
	}
	if e := syscall.Access(filepath.Dir(app), 2); e != nil {
		return "UPGRADE_PROGRAM_NOT_WRITABLE"
	}
	return programUpgradeDataGuard(root, program, true)
}
func platformStartUpgrade(ctx context.Context, root, program string, r fleetprotocol.UpgradeStartRequest) (fleetprotocol.UpgradeOperation, error) {
	return acceptDesktopUpgrade(ctx, root, program, r, func() error {
		return cleanupPreviousMacUpgradeImage(root, program)
	})
}
func platformUpgradeStatus(root, id string) (fleetprotocol.UpgradeOperation, error) {
	o, e := nativeupgrade.ReadOperation(root, fleetprotocol.UpgradeStartRequest{OperationID: id})
	if os.IsNotExist(e) {
		e = errors.New("UPGRADE_NOT_FOUND")
	}
	return o, e
}
func platformCurrentUpgrade(root string) (*fleetprotocol.UpgradeOperation, error) {
	t, e := nativeupgrade.ReadTransaction(root)
	if e != nil {
		return nil, e
	}
	o := t.Operation()
	return &o, nil
}
func platformReadUpgradeTransaction(root string) (*nativeupgrade.Transaction, error) {
	return nativeupgrade.ReadTransaction(root)
}
func provisionDesktopUpgradeBootstrap(root, program string) error { return nil }
func refreshUpgradeShortcuts(string)                              {}
func validateUpgradeWorker(t *nativeupgrade.Transaction) error {
	if reason := platformUpgradeCapability(t.DataRoot, t.ProgramRoot); reason != "" {
		return errors.New(reason)
	}
	return nil
}
func unpackProgramUpgrade(t *nativeupgrade.Transaction, p *nativeupgrade.PreparedUpgrade) (result error) {
	if e := ensureMacUpgradeWorkerDir(t); e != nil {
		return e
	}
	mount := filepath.Join(t.WorkerDir(), "image")
	if e := os.Mkdir(mount, 0700); e != nil {
		return e
	}
	defer func() {
		if e := detachInterruptedMacImage(t); e != nil {
			// Keep an extraction or signature failure as the primary diagnosis.
			// A detach failure alone must also fail before binding or stopping UI.
			fmt.Fprintln(os.Stderr, "UPGRADE_UNMOUNT_FAILED:", e)
			if result == nil {
				result = errors.New("UPGRADE_UNMOUNT_FAILED")
			}
		}
	}()
	// hdiutil may report a failure after attaching a volume. Install cleanup
	// before invoking it so every exit checks this transaction's mountpoint.
	if e := updateCommand("/usr/bin/hdiutil", "attach", "-readonly", "-nobrowse", "-mountpoint", mount, p.PackageFile); e != nil {
		return errors.New("UPGRADE_MOUNT_FAILED")
	}
	realMount, e := filepath.EvalSymlinks(mount)
	if e != nil {
		return e
	}
	source, e := filepath.EvalSymlinks(filepath.Join(mount, "Tier0 Edge.app"))
	if e != nil {
		return e
	}
	if rel, e := filepath.Rel(realMount, source); e != nil || !filepath.IsLocal(rel) || rel == "." {
		return errors.New("UPGRADE_PAYLOAD_INVALID")
	}
	if e := updateCommand("/usr/bin/ditto", source, t.StageDir()); e != nil {
		return errors.New("UPGRADE_EXTRACT_FAILED")
	}
	if e := updateCommand("/usr/bin/codesign", "--verify", "--deep", "--strict", t.StageDir()); e != nil {
		return errors.New("UPGRADE_SIGNATURE_INVALID")
	}
	program := macAppRuntime(t.StageDir())
	if e := nativeupgrade.ValidatePreparedPayload(p, program); e != nil {
		return e
	}
	p.TargetManifest, e = os.ReadFile(filepath.Join(program, "package.json"))
	if e != nil {
		return e
	}
	candidate := filepath.Join(t.WorkerDir(), binaryName("candidate-worker"))
	if e = copyUpgradeFile(filepath.Join(program, "native-launcher"), candidate); e != nil {
		return e
	}
	return nativeupgrade.ValidatePreparedExecutable(p, candidate, "native-launcher")
}
func ensureMacUpgradeWorkerDir(t *nativeupgrade.Transaction) error {
	worker := t.WorkerDir()
	if e := os.Mkdir(worker, 0700); e != nil && !os.IsExist(e) {
		return e
	}
	info, e := os.Lstat(worker)
	if e != nil {
		return e
	}
	real, e := filepath.EvalSymlinks(worker)
	if e != nil || real != worker || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return errors.New("UPGRADE_WORKER_IDENTITY_MISMATCH")
	}
	return nil
}

func handoffProgramUpgrade(t *nativeupgrade.Transaction) (bool, error) {
	worker, e := verifiedMacRecoveryWorker(t)
	if e != nil {
		return false, e
	}
	executable, e := os.Executable()
	if e != nil {
		return false, e
	}
	if executable == worker {
		return false, nil
	}
	// The candidate lives outside the app slots being exchanged. Exec keeps the
	// detached session and closes the transaction lock's close-on-exec descriptor;
	// the verified candidate reopens the prepared transaction before stopping UI.
	return false, syscall.Exec(worker, []string{worker, "--program-upgrade-worker", t.ControlRoot}, os.Environ())
}

func stopProgramUpgrade(t *nativeupgrade.Transaction) error {
	var owner struct {
		PID               int    `json:"pid"`
		BundlePath        string `json:"bundlePath"`
		InstallerHandover bool   `json:"installerHandover"`
		SupervisorPID     int    `json:"supervisorPid"`
	}
	raw, e := os.ReadFile(filepath.Join(t.DataRoot, "state", "desktop-owner.json"))
	if e != nil && !os.IsNotExist(e) {
		return errors.New("UPGRADE_DESKTOP_OWNER_UNAVAILABLE")
	}
	if e == nil && (json.Unmarshal(raw, &owner) != nil || owner.PID <= 1 || owner.BundlePath != t.InstallRoot) {
		return errors.New("UPGRADE_DESKTOP_OWNER_UNAVAILABLE")
	}
	ownerAlive := owner.PID > 1 && syscall.Kill(owner.PID, 0) != syscall.ESRCH
	if !ownerAlive {
		unlock, e := lockInstallation(t.DataRoot, "")
		if e != nil {
			return errors.New("UPGRADE_DESKTOP_OWNER_UNAVAILABLE")
		}
		if _, e = os.Lstat(filepath.Join(t.DataRoot, "data", "postgres", "postmaster.pid")); !os.IsNotExist(e) {
			unlock()
			return errors.New("UPGRADE_STOP_FAILED")
		}
		if e = markMacUpgradeStop(t); e != nil {
			unlock()
			return e
		}
		macUpgradeInstallationRoot, macUpgradeInstallationUnlock = t.DataRoot, unlock
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	process, e := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(owner.PID), "-o", "uid=", "-o", "comm=").Output()
	row := strings.TrimSpace(string(process))
	uid := strconv.Itoa(os.Getuid())
	if e != nil || !strings.HasPrefix(row, uid+" ") || strings.TrimSpace(strings.TrimPrefix(row, uid)) != filepath.Join(t.InstallRoot, "Contents", "MacOS", "Tier0Edge") {
		return errors.New("UPGRADE_DESKTOP_OWNER_UNAVAILABLE")
	}
	if owner.InstallerHandover {
		progress, err := readProgramUpgradeProgress(t)
		if err != nil || progress.PID != owner.SupervisorPID || progress.UpdatedAt < time.Now().Add(-15*time.Second).UnixMilli() || progress.UpdatedAt > time.Now().Add(time.Second).UnixMilli() {
			return errors.New("UPGRADE_DESKTOP_OWNER_UNAVAILABLE")
		}
		parent, err := exec.CommandContext(ctx, "/bin/ps", "-p", strconv.Itoa(progress.PID), "-o", "ppid=").Output()
		if err != nil || strings.TrimSpace(string(parent)) != strconv.Itoa(owner.PID) {
			return errors.New("UPGRADE_DESKTOP_OWNER_UNAVAILABLE")
		}
	}
	// The existing Dock/menu-bar owner observes this marker and exits after its
	// own supervisor has stopped. No user-wide process-name kill is used.
	if e := markMacUpgradeStop(t); e != nil {
		return e
	}
	for deadline := time.Now().Add(100 * time.Second); time.Now().Before(deadline); {
		unlock, e := lockInstallation(t.DataRoot, "")
		if e == nil {
			if _, e = os.Lstat(filepath.Join(t.DataRoot, "data", "postgres", "postmaster.pid")); os.IsNotExist(e) && syscall.Kill(owner.PID, 0) == syscall.ESRCH {
				macUpgradeInstallationRoot, macUpgradeInstallationUnlock = t.DataRoot, unlock
				return nil
			}
			unlock()
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("UPGRADE_STOP_FAILED")
}
func launchProgramUpgrade(t *nativeupgrade.Transaction) error {
	for _, name := range []string{"stop.request", "state/program-upgrade-ui.request"} {
		if e := os.Remove(filepath.Join(t.DataRoot, name)); e != nil && !os.IsNotExist(e) {
			return e
		}
	}
	releaseMacUpgradeInstallation(t.DataRoot)
	// --data-root preserves this exact instance; the signed transaction, not a
	// generic UI confirmation flag, authorizes the candidate's no-copy startup.
	return updateCommand("/usr/bin/open", "-n", t.InstallRoot, "--args", "--data-root", t.DataRoot, "--confirmed-upgrade")
}
func recoverPlatformUpgrade(t *nativeupgrade.Transaction) error {
	unlock, e := nativeupgrade.LockTransaction(t.ControlRoot)
	if e != nil {
		return nil
	}
	defer unlock()
	installationUnlock, e := lockInstallation(t.DataRoot, "")
	if e != nil {
		return e
	}
	defer installationUnlock()
	if e = t.Recover(); e != nil {
		return e
	}
	for _, name := range []string{"stop.request", "state/program-upgrade-ui.request"} {
		if e = os.Remove(filepath.Join(t.DataRoot, name)); e != nil && !os.IsNotExist(e) {
			return e
		}
	}
	if t.Status.Phase == "rollbackVerifying" {
		worker, workerErr := verifiedMacRecoveryWorker(t)
		if workerErr != nil {
			return workerErr
		}
		if e = startDetachedUpgrade(exec.Command(worker, "--program-upgrade-worker", t.ControlRoot), t.DataRoot); e != nil {
			return e
		}
	}
	return errors.New("UPGRADE_RECOVERED_RESTART_REQUIRED")
}

func verifiedMacRecoveryWorker(t *nativeupgrade.Transaction) (string, error) {
	for _, name := range []string{"candidate-worker", "upgrade-worker"} {
		path := filepath.Join(t.WorkerDir(), binaryName(name))
		if nativeupgrade.ValidatePreparedExecutable(t.Prepared, path, "native-launcher") == nil {
			return path, nil
		}
	}
	return "", errors.New("UPGRADE_WORKER_IDENTITY_MISMATCH")
}
func handleMacUpgradeRecovery() bool {
	if len(os.Args) != 3 || os.Args[1] != "--recover-program-upgrade" {
		return false
	}
	exe, e := os.Executable()
	if e == nil {
		e = recoverProgramUpgradeStartup(os.Args[2], filepath.Dir(exe))
	}
	if e != nil {
		if e.Error() == "UPGRADE_RECOVERED_RESTART_REQUIRED" {
			os.Exit(11)
		}
		os.Stderr.WriteString(e.Error() + "\n")
		os.Exit(1)
	}
	return true
}

var macUpgradeInstallationRoot string
var macUpgradeInstallationUnlock func()

func markMacUpgradeStop(t *nativeupgrade.Transaction) error {
	if e := os.WriteFile(filepath.Join(t.DataRoot, "state", "program-upgrade-ui.request"), []byte(t.Request.OperationID), 0600); e != nil {
		return e
	}
	return os.WriteFile(filepath.Join(t.DataRoot, "stop.request"), []byte("stop"), 0600)
}
func releaseMacUpgradeInstallation(root string) {
	if macUpgradeInstallationUnlock != nil && macUpgradeInstallationRoot == root {
		macUpgradeInstallationUnlock()
		macUpgradeInstallationUnlock = nil
		macUpgradeInstallationRoot = ""
	}
}
func holdUpgradeInstallation(t *nativeupgrade.Transaction) (func(), error) {
	return func() { releaseMacUpgradeInstallation(t.DataRoot) }, nil
}
func localUpgradeInstallation() (string, string, error) {
	return "", "", errors.New("UPGRADE_INVALID_REQUEST")
}
func readProgramUpgradeProgress(t *nativeupgrade.Transaction) (nativeui.Progress, error) {
	p, e := nativeui.ReadProgress(t.DataRoot)
	if e != nil {
		return p, e
	}
	if p.PID <= 1 || syscall.Kill(p.PID, 0) != nil {
		return p, errors.New("UPGRADE_SUPERVISOR_UNAVAILABLE")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, e := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(p.PID), "-o", "uid=", "-o", "comm=").Output()
	row := strings.TrimSpace(string(raw))
	uid := strconv.Itoa(os.Getuid())
	if e != nil || !strings.HasPrefix(row, uid+" ") || strings.TrimSpace(strings.TrimPrefix(row, uid)) != filepath.Join(t.ProgramRoot, "native-launcher") {
		return p, errors.New("UPGRADE_SUPERVISOR_UNAVAILABLE")
	}
	return p, nil
}
