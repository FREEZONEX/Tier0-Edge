package main

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativedesktop"
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// Only the administrator-run complete installer accepts a local package path.
// The sudo helper's stdin protocol remains limited to typed Fleet requests.
func handleLinuxInstallerUpgrade() bool {
	if len(os.Args) < 2 || os.Args[1] != "--install-local-package" {
		return false
	}
	if len(os.Args) != 3 || os.Geteuid() != 0 || runtimeenv.Identity().Edition != "edge" || runtimeenv.Identity().Deployment != "native" {
		os.Exit(1)
	}
	if err := installVerifiedLinuxUpgrade(os.Args[2]); err != nil {
		os.Stderr.WriteString(upgradeCode(err) + "\n")
		os.Exit(1)
	}
	warnIfLinuxUpgradeSudoUnavailable()
	return true
}

func warnIfLinuxUpgradeSudoUnavailable() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/runuser", "-u", "tier0-edge", "--", "/usr/bin/sudo", "-n", "-l", upgradeHelper)
	if cmd.Run() != nil {
		fmt.Fprintln(os.Stderr, "Fleet online upgrade requires restricted sudo access for tier0-edge. An administrator can still upgrade using the .run installer.")
	}
}

func installVerifiedLinuxUpgrade(packageFile string) (result error) {
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Minute)
	defer cancel()
	if err := ensureLinuxUpgradeControl(); err != nil {
		return err
	}
	unlock, err := nativeupgrade.LockTransaction(upgradeControl)
	if err != nil {
		return errors.New("UPGRADE_BUSY")
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	maintenanceUnlock, err := holdUpgradeInstallation(nil)
	if err != nil {
		return err
	}
	defer func() {
		if maintenanceUnlock != nil {
			maintenanceUnlock()
		}
	}()
	program, data, err := systemUpgradeInstallation()
	if err != nil {
		return err
	}
	if old, e := nativeupgrade.ReadTransaction(upgradeControl); e == nil && old.Active() {
		return errors.New("UPGRADE_BUSY")
	} else if e != nil && !os.IsNotExist(e) {
		return e
	}
	// Hash and extract the same private root-owned copy. Never re-open the
	// caller's mutable downloaded file after approval.
	pinned, err := os.CreateTemp(upgradeControl, ".installer-*.run")
	if err != nil {
		return err
	}
	defer os.Remove(pinned.Name())
	source, err := os.Open(packageFile)
	if err != nil {
		pinned.Close()
		return err
	}
	info, statErr := source.Stat()
	if statErr != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 2<<30 {
		source.Close()
		pinned.Close()
		return errors.New("UPGRADE_PACKAGE_INVALID")
	}
	n, copyErr := io.Copy(pinned, io.LimitReader(source, (2<<30)+1))
	err = errors.Join(copyErr, source.Close(), pinned.Sync(), pinned.Close())
	if err != nil {
		return err
	}
	if n != info.Size() {
		return errors.New("UPGRADE_PACKAGE_INVALID")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	installerProgram := filepath.Dir(exe)
	target := readInstalledUpgradeVersion(installerProgram)
	site, err := nativedesktop.PackageSiteProfile(installerProgram)
	if err != nil {
		return err
	}
	prepared, err := nativeupgrade.PrepareLinuxInstallerUpgradeAt(ctx, program, pinned.Name(), target.Version, target.Revision, site)
	if err != nil {
		return err
	}
	request := fleetprotocol.UpgradeStartRequest{OperationID: uuid.NewString(), TargetVersion: prepared.Target.Version, TargetRevision: prepared.Target.Revision, TargetDigest: prepared.Target.Digest}
	t, err := nativeupgrade.NewTransactionAt(upgradeControl, data, program, request, readInstalledUpgradeVersion(program), prepared.Target)
	if err != nil {
		return err
	}
	accepted := false
	defer func() {
		if result != nil && !accepted && (t.Status.Phase == "preparing" || t.Status.Phase == "prepared") {
			_ = t.SetPhase("failed", t.Status.Phase, upgradeCode(result))
		}
	}()
	if err = unpackProgramUpgrade(t, prepared); err != nil {
		return err
	}
	if err = provisionLinuxUpgradeInfrastructure(prepared, t.StageDir(), program); err != nil {
		return err
	}
	snapshot, err := readLinuxInstallLedger(program)
	if err != nil {
		return err
	}
	if err = t.RecordInstallState(snapshot.State, snapshot.Exists); err != nil {
		return err
	}
	if err = t.BindPrepared(prepared); err != nil {
		return err
	}
	if err = startSystemUpgradeWorker(); err != nil {
		return err
	}
	accepted = true
	maintenanceUnlock()
	maintenanceUnlock = nil
	unlock()
	unlock = nil
	return waitForNativeProgramUpgrade(ctx, data, request.OperationID, prepared.Target)
}

// The stable root-owned binary survives the current directory's rename gap.
// Normal requests and unprepared online workers use the installed version.
func handleLinuxFixedUpgradeHelper() bool {
	exe, err := os.Executable()
	if err != nil || exe != upgradeHelper {
		return false
	}
	if os.Geteuid() != 0 || rootOwnedPath(exe) != nil {
		if rootOwnedPath(exe) == nil && len(os.Args) == 2 && (os.Args[1] == "--program-upgrade-ledger-read" || os.Args[1] == "--program-upgrade-progress-read") {
			return false
		}
		os.Exit(1)
	}
	forward := len(os.Args) == 1
	if len(os.Args) == 3 && os.Args[1] == "--program-upgrade-worker" && os.Args[2] == upgradeControl {
		t, e := nativeupgrade.ReadTransaction(upgradeControl)
		if e != nil {
			os.Exit(1)
		}
		forward = t.Prepared == nil && t.Status.Phase == "preparing"
	} else if len(os.Args) != 1 && !(len(os.Args) == 2 && os.Args[1] == "--recover") {
		os.Exit(2)
	}
	if forward {
		program, _, e := systemUpgradeInstallation()
		launcher := filepath.Join(program, "native-launcher")
		if e != nil || rootOwnedPath(launcher) != nil {
			os.Exit(1)
		}
		args := append([]string{launcher, "--fleet-upgrade-helper"}, os.Args[1:]...)
		if syscall.Exec(launcher, args, []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}) != nil {
			os.Exit(1)
		}
	}
	os.Args = append([]string{os.Args[0], "--fleet-upgrade-helper"}, os.Args[1:]...)
	return false
}

func installLinuxUpgradeHelper(prepared *nativeupgrade.PreparedUpgrade, source string) error {
	if rootOwnedPath(filepath.Dir(upgradeHelper)) != nil {
		return errors.New("UPGRADE_HELPER_UNTRUSTED")
	}
	if err := rootOwnedPath(upgradeHelper); err != nil && !os.IsNotExist(err) {
		return err
	}
	if nativeupgrade.ValidatePreparedExecutable(prepared, upgradeHelper, "native-launcher") == nil {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(upgradeHelper), ".tier0-edge-upgrade-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	s, err := os.Open(source)
	if err != nil {
		f.Close()
		return err
	}
	_, copyErr := io.Copy(f, s)
	err = errors.Join(copyErr, s.Close(), f.Chmod(0755), f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err = nativeupgrade.ValidatePreparedExecutable(prepared, name, "native-launcher"); err != nil {
		return err
	}
	if err = os.Rename(name, upgradeHelper); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(upgradeHelper))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func ensureLinuxUpgradeControl() error {
	if err := rootOwnedPath("/etc/tier0-edge"); err != nil {
		return err
	}
	service, err := user.Lookup("tier0-edge")
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(service.Gid)
	if err != nil {
		return err
	}
	for _, dir := range []string{upgradeControl, filepath.Join(upgradeControl, "state"), filepath.Join(upgradeControl, "logs")} {
		mode := os.FileMode(0750)
		if filepath.Base(dir) == "logs" {
			mode = 0700
		}
		if err = os.Mkdir(dir, mode); err == nil {
			if err = os.Chmod(dir, mode); err != nil {
				return err
			}
			if err = os.Chown(dir, 0, gid); err != nil {
				return err
			}
		} else if !os.IsExist(err) {
			return err
		}
		if err = rootOwnedPath(dir); err != nil {
			return err
		}
		if info, e := os.Stat(dir); e != nil || !info.IsDir() {
			return errors.New("UPGRADE_HELPER_UNTRUSTED")
		}
	}
	return nil
}

// Bridge older system installations using only the verified package's existing
// standard units. Administrator-modified units fail before any service change.
func provisionLinuxUpgradeInfrastructure(prepared *nativeupgrade.PreparedUpgrade, payload, program string) error {
	const unitDir = "/etc/systemd/system"
	if rootOwnedPath(unitDir) != nil || rootOwnedPath("/usr/libexec") != nil {
		return errors.New("UPGRADE_HELPER_UNTRUSTED")
	}
	paths := filepath.Join(unitDir, "tier0-edge.service.d", "paths.conf")
	if rootOwnedPath(paths) != nil {
		return errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	if info, err := os.Lstat(paths); err != nil || !info.Mode().IsRegular() {
		return errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	units := map[string][]byte{}
	for _, name := range []string{"tier0-edge.service", "tier0-edge-upgrade.service"} {
		raw, err := os.ReadFile(filepath.Join(payload, name))
		if err != nil {
			return err
		}
		path := filepath.Join(unitDir, name)
		if info, e := os.Lstat(path); e == nil {
			if !info.Mode().IsRegular() || rootOwnedPath(path) != nil {
				return errors.New("UPGRADE_HELPER_UNTRUSTED")
			}
			old, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			if !bytes.Equal(old, raw) {
				previous, e := os.ReadFile(filepath.Join(program, name))
				if name != "tier0-edge.service" || e != nil || !bytes.Equal(old, previous) {
					return errors.New("UPGRADE_SERVICE_CONFIGURATION_CHANGED")
				}
			}
		} else if !os.IsNotExist(e) || name == "tier0-edge.service" {
			return errors.New("UPGRADE_INSTALLATION_INVALID")
		}
		units[path] = raw
	}
	// No caller input can select an executable or sudo command.
	const rule = "tier0-edge ALL=(root) NOPASSWD: /usr/libexec/tier0-edge-upgrade \"\"\n"
	const rulePath = "/etc/sudoers.d/tier0-edge-upgrade"
	configureSudo := false
	if _, err := os.Stat("/usr/bin/sudo"); err == nil {
		if _, err = os.Stat("/usr/sbin/visudo"); err == nil {
			if rootOwnedPath("/etc/sudoers.d") != nil {
				return errors.New("UPGRADE_HELPER_UNTRUSTED")
			}
			if old, e := os.ReadFile(rulePath); e == nil {
				if rootOwnedPath(rulePath) != nil || string(old) != rule {
					return errors.New("UPGRADE_SERVICE_CONFIGURATION_CHANGED")
				}
			} else if !os.IsNotExist(e) {
				return e
			}
			configureSudo = true
		}
	}
	if err := installLinuxUpgradeHelper(prepared, filepath.Join(payload, "native-launcher")); err != nil {
		return err
	}
	for path, raw := range units {
		if err := atomicLinuxUpgradeFile(path, raw, 0644); err != nil {
			return err
		}
	}
	if configureSudo {
		f, err := os.CreateTemp("/etc/sudoers.d", ".tier0-edge-upgrade-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, err = f.WriteString(rule)
		err = errors.Join(err, f.Chmod(0440), f.Sync(), f.Close())
		if err != nil {
			return err
		}
		cmd := exec.Command("/usr/sbin/visudo", "-cf", f.Name())
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
		if cmd.Run() != nil {
			return errors.New("UPGRADE_HELPER_UNAVAILABLE")
		}
		if err = os.Rename(f.Name(), rulePath); err != nil {
			return err
		}
	}
	cmd := exec.Command("/usr/bin/systemctl", "daemon-reload")
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
	if cmd.Run() != nil {
		return errors.New("UPGRADE_SERVICE_CONTROL_FAILED")
	}
	return nil
}

func atomicLinuxUpgradeFile(path string, raw []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tier0-edge-unit-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func linuxWorkerInstallation(t *nativeupgrade.Transaction) (program, data string, err error) {
	program, data, err = systemUpgradeInstallation()
	if err == nil {
		return
	}
	// A real crash can leave current dangling between the durable renames.
	// Recover only the fixed registered target and its verified previous slot.
	if t == nil || t.ControlRoot != upgradeControl || t.InstallRoot != t.ProgramRoot || rootOwnedPath(upgradeControl) != nil || rootOwnedPath("/etc/tier0-edge") != nil || rootOwnedPath(filepath.Dir(t.ProgramRoot)) != nil {
		return "", "", errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	registered, e := os.Readlink("/etc/tier0-edge/current")
	if e != nil || registered != t.ProgramRoot {
		return "", "", errors.New("UPGRADE_JOURNAL_MISMATCH")
	}
	if _, e = os.Lstat(t.ProgramRoot); !os.IsNotExist(e) {
		return "", "", errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	if rootOwnedPath(t.PreviousDir()) != nil {
		return "", "", errors.New("UPGRADE_HELPER_UNTRUSTED")
	}
	if e = t.VerifyPreviousSlot(); e != nil {
		return "", "", e
	}
	data, err = linuxInstallationData(t.PreviousDir())
	return t.ProgramRoot, data, err
}
