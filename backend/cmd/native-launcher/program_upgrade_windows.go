package main

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativeinstall"
	"backend/internal/nativeui"
	"backend/internal/nativeupgrade"
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func configureUpgradeWorker(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	if c.Dir == "" && filepath.IsAbs(c.Path) {
		// A Windows process holds its working directory open. A detached worker
		// must not inherit program/ and prevent that directory from being moved.
		c.Dir = filepath.Dir(c.Path)
	}
}
func platformUpgradeCapability(root, program string) string {
	install := filepath.Dir(program)
	if nativeinstall.InstanceDir(install) != root || nativeinstall.ProgramDir(install) != program || nativeinstall.CheckRoot(install) != nil {
		return "UPGRADE_INSTALLATION_INVALID"
	}
	if nativeinstall.RequireUnprivilegedUser() != nil {
		return "UPGRADE_DESKTOP_USER_REQUIRED"
	}
	if _, e := os.Stat(filepath.Join(install, "Tier0.exe")); e != nil {
		return "UPGRADE_BOOTSTRAP_UNAVAILABLE"
	}
	if _, e := os.Lstat(nativeinstall.UpdateJournal(install)); !os.IsNotExist(e) {
		return "UPGRADE_INSTALLATION_INCOMPLETE"
	}
	return programUpgradeDataGuard(root, program, false)
}
func platformStartUpgrade(ctx context.Context, root, program string, r fleetprotocol.UpgradeStartRequest) (fleetprotocol.UpgradeOperation, error) {
	return acceptDesktopUpgrade(ctx, root, program, r, nil)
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
func validateUpgradeWorker(t *nativeupgrade.Transaction) error {
	if t.ControlRoot != t.DataRoot {
		return errors.New("UPGRADE_JOURNAL_MISMATCH")
	}
	if reason := platformUpgradeCapability(t.DataRoot, t.ProgramRoot); reason != "" {
		return errors.New(reason)
	}
	return nil
}
func unpackProgramUpgrade(t *nativeupgrade.Transaction, p *nativeupgrade.PreparedUpgrade) error {
	// The installer is an exact SHA-256-bound signed-policy artifact. Its only
	// worker mode extracts into a new private program slot; it never installs.
	c := exec.Command(p.PackageFile, "--extract-program", t.StageDir())
	configureUpgradeWorker(c)
	if e := c.Run(); e != nil {
		return errors.New("UPGRADE_EXTRACT_FAILED")
	}
	if e := nativeupgrade.ValidatePreparedPayload(p, t.StageDir()); e != nil {
		return e
	}
	var e error
	p.TargetManifest, e = os.ReadFile(filepath.Join(t.StageDir(), "package.json"))
	return e
}
func handoffProgramUpgrade(t *nativeupgrade.Transaction) (bool, error) {
	executable, err := os.Executable()
	if err != nil {
		return false, err
	}
	// Setup already starts the verified target Start.exe copy. Re-entering the
	// prepared transaction in that binary must not spawn another worker.
	if nativeupgrade.ValidatePreparedExecutable(t.Prepared, executable, "Start.exe") == nil {
		return false, nil
	}
	worker, err := prepareWindowsTargetWorker(t)
	if err != nil {
		return false, err
	}
	command := exec.Command(worker, "--program-upgrade-worker", t.ControlRoot)
	command.Dir = t.WorkerDir()
	if err = startDetachedUpgrade(command, t.DataRoot); err != nil {
		return false, err
	}
	return true, nil
}

func prepareWindowsTargetWorker(t *nativeupgrade.Transaction) (string, error) {
	directory := t.WorkerDir()
	if err := nativeinstall.SafePath(directory); err != nil {
		return "", err
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", err
	}
	worker := filepath.Join(directory, "target-worker.exe")
	if _, err := os.Lstat(worker); err == nil {
		return worker, nativeupgrade.ValidatePreparedExecutable(t.Prepared, worker, "Start.exe")
	} else if !os.IsNotExist(err) {
		return "", err
	}
	source := filepath.Join(t.StageDir(), "Start.exe")
	if err := nativeinstall.SafePath(source); err != nil {
		return "", err
	}
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.CreateTemp(directory, ".target-worker-*.exe")
	if err != nil {
		return "", err
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	err = errors.Join(err, out.Close())
	if err != nil {
		return "", err
	}
	if err = nativeupgrade.ValidatePreparedExecutable(t.Prepared, out.Name(), "Start.exe"); err != nil {
		return "", err
	}
	from, err := windows.UTF16PtrFromString(out.Name())
	if err != nil {
		return "", err
	}
	to, err := windows.UTF16PtrFromString(worker)
	if err != nil {
		return "", err
	}
	// Never replace a live or unrecognized worker, even if another process
	// creates it between the existence check and this publication.
	if err = windows.MoveFileEx(from, to, 0); err != nil {
		return "", err
	}
	return worker, nativeupgrade.ValidatePreparedExecutable(t.Prepared, worker, "Start.exe")
}

func stopProgramUpgrade(t *nativeupgrade.Transaction) error {
	return nativeinstall.Stop(filepath.Dir(t.ProgramRoot))
}
func launchProgramUpgrade(t *nativeupgrade.Transaction) error {
	if e := nativeinstall.RemoveMarker(filepath.Dir(t.ProgramRoot)); e != nil {
		return e
	}
	c := exec.Command(filepath.Join(t.ProgramRoot, "Start.exe"), "--background", "--no-browser")
	return startDetachedUpgrade(c, t.DataRoot)
}

// The stable outer launcher stays outside program/. Windows can therefore
// recover even if power fails between moving the two program directories.
func handleWindowsBootstrap() bool {
	exe, e := os.Executable()
	if e != nil || !strings.EqualFold(filepath.Base(exe), "Tier0.exe") {
		return false
	}
	root := filepath.Dir(exe)
	instance := nativeinstall.InstanceDir(root)
	e = nativeinstall.RequireUnprivilegedUser()
	if e == nil {
		e = nativeinstall.CheckRoot(root)
	}
	if e == nil {
		if t, readErr := nativeupgrade.ReadTransaction(instance); readErr == nil && t.Active() {
			if t.ProgramRoot != nativeinstall.ProgramDir(root) || t.DataRoot != instance || t.ControlRoot != instance {
				e = errors.New("UPGRADE_JOURNAL_MISMATCH")
			} else {
				var unlock func()
				for deadline := time.Now().Add(12 * time.Minute); time.Now().Before(deadline); {
					unlock, e = nativeupgrade.LockTransaction(instance)
					if e == nil {
						break
					}
					time.Sleep(250 * time.Millisecond)
				}
				if e == nil {
					t, e = nativeupgrade.ReadTransaction(instance)
					if e == nil && (t.ProgramRoot != nativeinstall.ProgramDir(root) || t.DataRoot != instance || t.ControlRoot != instance) {
						e = errors.New("UPGRADE_JOURNAL_MISMATCH")
					}
					if e == nil {
						maintenanceUnlock, lockErr := nativeinstall.Lock(root)
						e = lockErr
						if e == nil {
							// A worker can die while the candidate is still running.
							// Stop only this installation before recovery renames.
							if t.Status.Phase == "verifying" || t.Status.Phase == "recoveryRequired" {
								e = nativeinstall.Stop(root)
							}
							if e == nil {
								e = t.Recover()
							}
							maintenanceUnlock()
						}
						if e == nil && t.MatchesPreviousProgram(t.ProgramRoot) {
							e = t.VerifyPreviousProgram()
							if e == nil {
								e = nativeinstall.RemoveMarker(root)
							}
						}
						if e == nil && t.Status.Phase == "rollbackVerifying" {
							e = startUpgradeWorker(t)
						}
					}
					unlock()
				}
			}
		} else if readErr != nil && !os.IsNotExist(readErr) {
			e = readErr
		}
	}
	if e == nil {
		e = nativeinstall.CheckRoot(root)
	}
	if e == nil {
		c := exec.Command(filepath.Join(nativeinstall.ProgramDir(root), "Start.exe"), os.Args[1:]...)
		configureUpgradeWorker(c)
		e = c.Start()
		if e == nil {
			_ = c.Process.Release()
		}
	}
	if e != nil {
		os.Stderr.WriteString(e.Error() + "\n")
		os.Exit(1)
	}
	return true
}
func provisionDesktopUpgradeBootstrap(root, program string) error {
	install := filepath.Dir(program)
	if nativeinstall.InstanceDir(install) != root {
		return errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	destination := filepath.Join(install, "Tier0.exe")
	if _, e := os.Stat(destination); e == nil {
		return nil
	} else if !os.IsNotExist(e) {
		return e
	}
	return nativeinstall.ProvisionProgramBootstrap(install)
}

func refreshUpgradeShortcuts(program string) {
	if err := nativeinstall.EnsureShortcuts(filepath.Dir(program)); err != nil {
		fmt.Fprintf(os.Stderr, "Windows launch shortcuts: %v\n", err)
	}
}
func recoverPlatformUpgrade(t *nativeupgrade.Transaction) error {
	unlock, e := nativeupgrade.LockTransaction(t.ControlRoot)
	if e != nil {
		return nil
	}
	defer unlock()
	c := exec.Command(filepath.Join(filepath.Dir(t.ProgramRoot), "Tier0.exe"), "--no-browser")
	configureUpgradeWorker(c)
	if e = c.Start(); e != nil {
		return e
	}
	_ = c.Process.Release()
	return errors.New("UPGRADE_RECOVERED_RESTART_REQUIRED")
}
func handleWindowsProgramRecovery(root string) bool {
	instance := nativeinstall.InstanceDir(root)
	t, e := nativeupgrade.ReadTransaction(instance)
	if e != nil || !t.Active() {
		return false
	}
	unlock, e := nativeupgrade.LockTransaction(instance)
	if e != nil {
		return false
	}
	unlock()
	c := exec.Command(filepath.Join(root, "Tier0.exe"), os.Args[1:]...)
	configureUpgradeWorker(c)
	if e = c.Start(); e != nil {
		os.Stderr.WriteString(e.Error() + "\n")
		os.Exit(1)
	}
	_ = c.Process.Release()
	return true
}
func holdUpgradeInstallation(t *nativeupgrade.Transaction) (func(), error) {
	return nativeinstall.Lock(filepath.Dir(t.ProgramRoot))
}
func localUpgradeInstallation() (string, string, error) {
	exe, e := os.Executable()
	if e != nil {
		return "", "", e
	}
	program := filepath.Dir(exe)
	root, e := nativeinstall.RootFromProgram(program)
	return nativeinstall.InstanceDir(root), program, e
}
func readProgramUpgradeProgress(t *nativeupgrade.Transaction) (nativeui.Progress, error) {
	p, e := nativeui.ReadProgress(t.DataRoot)
	if e != nil {
		return p, e
	}
	h, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(p.PID))
	if e != nil {
		return p, errors.New("UPGRADE_SUPERVISOR_UNAVAILABLE")
	}
	defer windows.CloseHandle(h)
	name := make([]uint16, 32768)
	size := uint32(len(name))
	if e = windows.QueryFullProcessImageName(h, 0, &name[0], &size); e != nil || !strings.EqualFold(windows.UTF16ToString(name[:size]), filepath.Join(t.ProgramRoot, "Start.exe")) {
		return p, errors.New("UPGRADE_SUPERVISOR_UNAVAILABLE")
	}
	state, e := windows.WaitForSingleObject(h, 0)
	if e != nil || state != uint32(windows.WAIT_TIMEOUT) {
		return p, errors.New("UPGRADE_SUPERVISOR_UNAVAILABLE")
	}
	return p, nil
}
