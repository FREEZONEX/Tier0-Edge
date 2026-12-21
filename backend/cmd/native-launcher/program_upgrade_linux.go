package main

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativeui"
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const upgradeHelper = "/usr/libexec/tier0-edge-upgrade"
const upgradeControl = "/etc/tier0-edge/upgrade"

type helperRequest struct {
	Action  string                            `json:"action"`
	Request fleetprotocol.UpgradeStartRequest `json:"request"`
}
type installLedgerSnapshot struct {
	Exists    bool            `json:"exists"`
	State     json.RawMessage `json:"state,omitempty"`
	ErrorCode string          `json:"errorCode,omitempty"`
}

func configureUpgradeWorker(c *exec.Cmd)                          { c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
func provisionDesktopUpgradeBootstrap(root, program string) error { return nil }
func refreshUpgradeShortcuts(string)                              {}
func rootOwnedPath(path string) error {
	for p := path; ; p = filepath.Dir(p) {
		i, e := os.Lstat(p)
		if e != nil {
			return e
		}
		st, ok := i.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || i.Mode().Perm()&0022 != 0 || i.Mode()&os.ModeSymlink != 0 {
			return errors.New("UPGRADE_HELPER_UNTRUSTED")
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}
func systemUpgradeInstallation() (program, data string, err error) {
	if err = rootOwnedPath("/etc/tier0-edge"); err != nil {
		return
	}
	program, err = filepath.EvalSymlinks("/etc/tier0-edge/current")
	if err != nil {
		return
	}
	if err = rootOwnedPath(program); err != nil {
		return
	}
	data, err = linuxInstallationData(program)
	return
}
func linuxInstallationData(program string) (data string, err error) {
	metadata := filepath.Join(program, ".installation.json")
	if err = rootOwnedPath(metadata); err != nil {
		return
	}
	var install struct {
		DataRoot      string `json:"dataRoot"`
		SystemService bool   `json:"systemService"`
	}
	var raw []byte
	raw, err = os.ReadFile(metadata)
	if err != nil {
		return
	}
	if json.Unmarshal(raw, &install) != nil || !install.SystemService || !filepath.IsAbs(install.DataRoot) || filepath.Clean(install.DataRoot) != install.DataRoot {
		err = errors.New("UPGRADE_INSTALLATION_INVALID")
		return
	}
	data, err = filepath.EvalSymlinks(install.DataRoot)
	if err != nil || data != install.DataRoot {
		err = errors.New("UPGRADE_INSTALLATION_INVALID")
		return
	}
	service, e := user.Lookup("tier0-edge")
	if e != nil {
		err = e
		return
	}
	uid, e := strconv.Atoi(service.Uid)
	if e != nil {
		err = e
		return
	}
	info, e := os.Stat(data)
	if e != nil {
		err = e
		return
	}
	if int(info.Sys().(*syscall.Stat_t).Uid) != uid {
		err = errors.New("UPGRADE_SERVICE_OWNER_MISMATCH")
		return
	}
	return
}
func platformUpgradeCapability(root, program string) string {
	// Docker replaces the image as a unit, without the host's native update helper.
	var manifest struct {
		Kind string `json:"kind"`
	}
	if raw, err := os.ReadFile(filepath.Join(program, "package.json")); err == nil &&
		json.Unmarshal(raw, &manifest) == nil && manifest.Kind == "edge-container" {
		return "UPGRADE_UNSUPPORTED_INSTALLATION"
	}
	actual, data, e := systemUpgradeInstallation()
	if e != nil || actual != program || data != root {
		return "UPGRADE_INSTALLATION_INVALID"
	}
	if e = rootOwnedPath(upgradeHelper); e != nil {
		return "UPGRADE_HELPER_UNAVAILABLE"
	}
	if e = rootOwnedPath("/etc/systemd/system/tier0-edge-upgrade.service"); e != nil {
		return "UPGRADE_HELPER_UNAVAILABLE"
	}
	if os.Geteuid() != 0 {
		if reason := programUpgradeDataGuard(root, program, true); reason != "" {
			return reason
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, "/usr/bin/sudo", "-n", "-l", upgradeHelper)
		if c.Run() != nil {
			return "UPGRADE_HELPER_UNAVAILABLE"
		}
	}
	return ""
}
func callUpgradeHelper(ctx context.Context, request helperRequest, result any) error {
	raw, e := json.Marshal(request)
	if e != nil {
		return e
	}
	c := exec.CommandContext(ctx, "/usr/bin/sudo", "-n", upgradeHelper)
	if os.Geteuid() == 0 {
		c = exec.CommandContext(ctx, upgradeHelper)
	}
	c.Stdin = bytes.NewReader(raw)
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
	out, e := c.Output()
	if e != nil {
		return errors.New("UPGRADE_HELPER_UNAVAILABLE")
	}
	if len(out) > 2<<20 {
		return errors.New("UPGRADE_INVALID_JOURNAL")
	}
	var failure struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(out, &failure) == nil && failure.Code != "" {
		return errors.New(failure.Code)
	}
	if e = json.Unmarshal(out, result); e != nil {
		return errors.New("UPGRADE_HELPER_INVALID_RESPONSE")
	}
	return nil
}
func platformStartUpgrade(ctx context.Context, root, program string, r fleetprotocol.UpgradeStartRequest) (fleetprotocol.UpgradeOperation, error) {
	var op fleetprotocol.UpgradeOperation
	registered, data, e := systemUpgradeInstallation()
	if e != nil || registered != program || data != root {
		return op, errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	if existing, err := nativeupgrade.ReadOperation(upgradeControl, r); err == nil {
		return existing, nil
	} else if !os.IsNotExist(err) {
		return op, err
	}
	if reason := platformUpgradeCapability(root, program); reason != "" {
		return op, errors.New(reason)
	}
	e = callUpgradeHelper(ctx, helperRequest{Action: "start", Request: r}, &op)
	return op, e
}
func platformUpgradeStatus(root, id string) (fleetprotocol.UpgradeOperation, error) {
	_, data, e := systemUpgradeInstallation()
	if e != nil {
		if t, readErr := nativeupgrade.ReadTransaction(upgradeControl); readErr == nil {
			_, data, e = linuxWorkerInstallation(t)
		}
	}
	if e != nil || data != root {
		return fleetprotocol.UpgradeOperation{}, errors.New("UPGRADE_INSTALLATION_INVALID")
	}
	op, e := nativeupgrade.ReadOperation(upgradeControl, fleetprotocol.UpgradeStartRequest{OperationID: id})
	if os.IsNotExist(e) {
		e = errors.New("UPGRADE_NOT_FOUND")
	}
	return op, e
}
func platformCurrentUpgrade(root string) (*fleetprotocol.UpgradeOperation, error) {
	t, e := nativeupgrade.ReadTransaction(upgradeControl)
	if e != nil {
		return nil, e
	}
	op := t.Operation()
	return &op, nil
}
func platformReadUpgradeTransaction(root string) (*nativeupgrade.Transaction, error) {
	if rootOwnedPath(upgradeHelper) != nil {
		return nil, os.ErrNotExist
	}
	t, e := nativeupgrade.ReadTransaction(upgradeControl)
	if e == nil {
		program, data, err := systemUpgradeInstallation()
		if err != nil || t.DataRoot != data || t.ProgramRoot != program {
			return nil, errors.New("UPGRADE_JOURNAL_MISMATCH")
		}
	}
	return t, e
}
func validateUpgradeWorker(t *nativeupgrade.Transaction) error {
	if os.Geteuid() != 0 || t.ControlRoot != upgradeControl {
		return errors.New("UPGRADE_HELPER_UNTRUSTED")
	}
	program, data, e := linuxWorkerInstallation(t)
	if e != nil {
		return e
	}
	if t.ProgramRoot != program || t.DataRoot != data {
		return errors.New("UPGRADE_JOURNAL_MISMATCH")
	}
	return rootOwnedPath(upgradeControl)
}
func unpackProgramUpgrade(t *nativeupgrade.Transaction, p *nativeupgrade.PreparedUpgrade) error {
	if e := nativeupgrade.ExtractRun(p.PackageFile, t.StageDir()); e != nil {
		return e
	}
	raw, e := os.ReadFile(filepath.Join(t.ProgramRoot, ".installation.json"))
	if e != nil {
		return e
	}
	if e = os.WriteFile(filepath.Join(t.StageDir(), ".installation.json"), raw, 0644); e != nil {
		return e
	}
	if e = nativeupgrade.ValidatePreparedPayload(p, t.StageDir()); e != nil {
		return e
	}
	p.TargetManifest, e = os.ReadFile(filepath.Join(t.StageDir(), "package.json"))
	if e != nil {
		return e
	}
	// The root worker has UMask=0077. The verified program must remain readable
	// and executable by the fixed service user after it replaces current.
	return normalizeLinuxProgramPermissions(t.StageDir())
}

func handoffProgramUpgrade(t *nativeupgrade.Transaction) (bool, error) {
	executable, err := os.Executable()
	if err != nil {
		return false, err
	}
	if executable == upgradeHelper && nativeupgrade.ValidatePreparedExecutable(t.Prepared, executable, "native-launcher") == nil {
		return false, nil
	}
	if err := installLinuxUpgradeHelper(t.Prepared, filepath.Join(t.StageDir(), "native-launcher")); err != nil {
		return false, err
	}
	// The new launcher resumes the prepared transaction in the same systemd
	// worker. Both lock descriptors close on exec and it acquires them again.
	args := []string{upgradeHelper, "--program-upgrade-worker", upgradeControl}
	return false, syscall.Exec(upgradeHelper, args, []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"})
}

func normalizeLinuxProgramPermissions(stage string) error {
	return filepath.WalkDir(stage, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := (info.Mode().Perm() | 0444) &^ 0022
		if info.Mode().Perm()&0111 != 0 {
			mode |= 0111
		}
		if entry.IsDir() {
			mode = 0755
		}
		return os.Chmod(path, mode)
	})
}
func systemctlUpgrade(action string) error {
	c := exec.Command("/usr/bin/systemctl", action, "tier0-edge.service")
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
	if e := c.Run(); e != nil {
		return errors.New("UPGRADE_SERVICE_CONTROL_FAILED")
	}
	return nil
}
func stopProgramUpgrade(t *nativeupgrade.Transaction) error {
	if e := systemctlUpgrade("stop"); e != nil {
		return e
	}
	if _, e := os.Lstat(filepath.Join(t.DataRoot, "data", "postgres", "postmaster.pid")); !os.IsNotExist(e) {
		return errors.New("UPGRADE_DATABASE_NOT_STOPPED")
	}
	return nil
}
func launchProgramUpgrade(t *nativeupgrade.Transaction) error { return systemctlUpgrade("start") }
func recoverPlatformUpgrade(t *nativeupgrade.Transaction) error {
	// The system service's privileged ExecStartPre recovers before the user
	// process starts. While its worker is alive, only a verified candidate runs.
	if (t.Status.Phase == "verifying" && t.Prepared != nil) || (t.Status.Phase == "rollbackVerifying" && t.MatchesPreviousProgram(t.ProgramRoot)) {
		return nil
	}
	return errors.New("UPGRADE_RECOVERY_REQUIRED")
}

func handleLinuxUpgradeHelper() bool {
	exe, e := os.Executable()
	if e != nil {
		return false
	}
	helper := len(os.Args) > 1 && os.Args[1] == "--fleet-upgrade-helper"
	if !helper {
		return false
	}
	if os.Geteuid() != 0 || rootOwnedPath(exe) != nil || runtimeenv.Identity().Edition != "edge" || runtimeenv.Identity().Deployment != "native" {
		os.Exit(1)
	}
	os.Args = append([]string{os.Args[0]}, os.Args[2:]...)
	if len(os.Args) == 3 && os.Args[1] == "--program-upgrade-worker" {
		return false
	}
	if len(os.Args) == 2 && os.Args[1] == "--recover" {
		t, err := nativeupgrade.ReadTransaction(upgradeControl)
		if os.IsNotExist(err) {
			return true
		}
		if err != nil {
			os.Exit(1)
		}
		if err = validateUpgradeWorker(t); err != nil {
			os.Exit(1)
		}
		unlock, err := nativeupgrade.LockTransaction(upgradeControl)
		if err != nil {
			return true
		}
		defer unlock()
		if err = t.Recover(); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		if t.Status.Phase == "rollbackVerifying" {
			if err = startSystemUpgradeWorker(); err != nil {
				os.Exit(1)
			}
		}
		return true
	}
	program, data, e := systemUpgradeInstallation()
	if e != nil {
		os.Exit(1)
	}
	if len(os.Args) != 1 {
		os.Exit(2)
	}
	var request helperRequest
	d := json.NewDecoder(io.LimitReader(os.Stdin, 4097))
	d.DisallowUnknownFields()
	if d.Decode(&request) != nil {
		os.Exit(2)
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		os.Exit(2)
	}
	var result any
	switch request.Action {
	case "start":
		result, e = acceptLinuxUpgrade(program, data, request.Request)
	case "status":
		result, e = nativeupgrade.ReadOperation(upgradeControl, request.Request)
	case "current", "inspect":
		var t *nativeupgrade.Transaction
		t, e = nativeupgrade.ReadTransaction(upgradeControl)
		if e == nil {
			e = validateUpgradeWorker(t)
			if e == nil {
				if request.Action == "inspect" {
					result = t
				} else {
					result = t.Operation()
				}
			}
		}
	default:
		e = errors.New("UPGRADE_INVALID_REQUEST")
	}
	if e != nil {
		code := upgradeCode(e)
		if os.IsNotExist(e) {
			code = "UPGRADE_NOT_FOUND"
		}
		result = map[string]string{"code": code}
	}
	_ = json.NewEncoder(os.Stdout).Encode(result)
	return true
}
func acceptLinuxUpgrade(program, data string, request fleetprotocol.UpgradeStartRequest) (fleetprotocol.UpgradeOperation, error) {
	if op, e := nativeupgrade.ReadOperation(upgradeControl, request); e == nil {
		return op, nil
	} else if !os.IsNotExist(e) {
		return op, e
	}
	unlock, e := nativeupgrade.LockTransaction(upgradeControl)
	if e != nil {
		return fleetprotocol.UpgradeOperation{}, errors.New("UPGRADE_BUSY")
	}
	defer unlock()
	check, e := nativeupgrade.CheckAt(context.Background(), program)
	if e != nil {
		return fleetprotocol.UpgradeOperation{}, e
	}
	if !check.Eligible || check.Target == nil {
		return fleetprotocol.UpgradeOperation{}, errors.New(check.Reason)
	}
	if request.TargetVersion != check.Target.Version || request.TargetRevision != check.Target.Revision || request.TargetDigest != check.Target.Digest {
		return fleetprotocol.UpgradeOperation{}, errors.New("UPGRADE_TARGET_CHANGED")
	}
	snapshot, e := readLinuxInstallLedger(program)
	if e != nil {
		return fleetprotocol.UpgradeOperation{}, e
	}
	t, e := nativeupgrade.NewTransactionAt(upgradeControl, data, program, request, check.Current, *check.Target)
	if e != nil {
		return fleetprotocol.UpgradeOperation{}, e
	}
	if e = t.RecordInstallState(snapshot.State, snapshot.Exists); e != nil {
		return t.Operation(), e
	}
	// The systemd worker downloads into a private program slot. Unlike the
	// desktop worker, systemd launches it directly from the fixed helper.
	if e = rootOwnedPath(filepath.Dir(t.WorkerDir())); e == nil {
		e = os.Mkdir(t.WorkerDir(), 0700)
	}
	if e == nil {
		e = startSystemUpgradeWorker()
	}
	if e != nil {
		_ = t.SetPhase("failed", "workerStart", "UPGRADE_WORKER_START_FAILED")
		return t.Operation(), errors.New("UPGRADE_WORKER_START_FAILED")
	}
	return t.Operation(), nil
}
func startSystemUpgradeWorker() error {
	if rootOwnedPath("/etc/systemd/system/tier0-edge-upgrade.service") != nil {
		return errors.New("UPGRADE_HELPER_UNAVAILABLE")
	}
	c := exec.Command("/usr/bin/systemctl", "start", "--no-block", "tier0-edge-upgrade.service")
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
	if e := c.Run(); e != nil {
		return errors.New("UPGRADE_WORKER_START_FAILED")
	}
	return nil
}
func readLinuxInstallLedger(program string) (installLedgerSnapshot, error) {
	var v installLedgerSnapshot
	c := exec.Command("/usr/sbin/runuser", "-u", "tier0-edge", "--", linuxUpgradeReader(program), "--program-upgrade-ledger-read")
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
	raw, e := c.Output()
	if e != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &v) != nil {
		return v, errors.New("UPGRADE_INVALID_INSTALL_STATE")
	}
	if v.ErrorCode != "" {
		return v, errors.New(v.ErrorCode)
	}
	return v, nil
}
func handleLinuxUpgradeLedgerRead() bool {
	if len(os.Args) != 2 || (os.Args[1] != "--program-upgrade-ledger-read" && os.Args[1] != "--program-upgrade-progress-read") {
		return false
	}
	if os.Geteuid() == 0 {
		os.Exit(1)
	}
	program, data, e := systemUpgradeInstallation()
	if e != nil {
		os.Exit(1)
	}
	if os.Args[1] == "--program-upgrade-progress-read" {
		p, err := nativeui.ReadProgress(data)
		if err != nil {
			os.Exit(1)
		}
		_ = json.NewEncoder(os.Stdout).Encode(p)
		return true
	}
	raw, e := os.ReadFile(filepath.Join(data, "state", "install-state.json"))
	v := installLedgerSnapshot{Exists: e == nil, State: raw}
	v.ErrorCode = programUpgradeDataGuard(data, program, true)
	if e != nil && !os.IsNotExist(e) {
		os.Exit(1)
	}
	_ = json.NewEncoder(os.Stdout).Encode(v)
	return true
}
func readProgramUpgradeProgress(t *nativeupgrade.Transaction) (nativeui.Progress, error) {
	var p nativeui.Progress
	c := exec.Command("/usr/sbin/runuser", "-u", "tier0-edge", "--", linuxUpgradeReader(t.ProgramRoot), "--program-upgrade-progress-read")
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
	raw, e := c.Output()
	if e != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &p) != nil {
		return p, errors.New("UPGRADE_STATUS_UNAVAILABLE")
	}
	pidCommand := exec.Command("/usr/bin/systemctl", "show", "--property=MainPID", "--value", "tier0-edge.service")
	pidCommand.Env = c.Env
	pidRaw, e := pidCommand.Output()
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if e != nil || parseErr != nil || pid <= 1 || p.PID != pid {
		return p, errors.New("UPGRADE_STATUS_UNAVAILABLE")
	}
	return p, nil
}
func holdUpgradeInstallation(t *nativeupgrade.Transaction) (func(), error) {
	f, e := os.Open("/etc/tier0-edge")
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); e != nil {
		f.Close()
		return nil, e
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}
func localUpgradeInstallation() (string, string, error) {
	p, d, e := systemUpgradeInstallation()
	return d, p, e
}

func linuxUpgradeReader(program string) string {
	if f, err := os.Open(upgradeHelper); err == nil {
		var magic [4]byte
		_, err = io.ReadFull(f, magic[:])
		f.Close()
		if err == nil && string(magic[:]) == "\x7fELF" && rootOwnedPath(upgradeHelper) == nil {
			return upgradeHelper
		}
	}
	return filepath.Join(program, "native-launcher")
}
