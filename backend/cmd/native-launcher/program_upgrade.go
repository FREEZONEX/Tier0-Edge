//go:build windows || darwin || linux

package main

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func upgradeHTTPError(w http.ResponseWriter, err error) {
	code := err.Error()
	if !strings.HasPrefix(code, "UPGRADE_") && !strings.HasPrefix(code, "FLEET_UPGRADE_") {
		code = "UPGRADE_INTERNAL_ERROR"
	}
	status := http.StatusConflict
	if code == "UPGRADE_NOT_FOUND" {
		status = 404
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
}
func decodeUpgrade(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return errors.New("UPGRADE_INVALID_REQUEST")
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("UPGRADE_INVALID_REQUEST")
	}
	return nil
}

// This handler is reached only after the existing random loopback bearer
// credential is checked. No executable, URL, filesystem path or shell is input.
func (s *supervisor) serveUpgrade(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/upgrade/") {
		return false
	}
	if runtimeenv.Identity().Edition != "edge" || runtimeenv.Identity().Deployment != "native" {
		upgradeHTTPError(w, errors.New("UPGRADE_UNSUPPORTED_INSTALLATION"))
		return true
	}
	var result any
	var err error
	switch r.URL.Path {
	case "/upgrade/check":
		var request struct{}
		err = decodeUpgrade(w, r, &request)
		if err == nil {
			var check fleetprotocol.UpgradeCheck
			if reason := platformUpgradeCapability(s.root, s.programRoot); reason != "" {
				// Fleet has no native upgrade version for an image or an unrevisioned build.
				// Product and agent versions are reported independently via management status.
				if current := readInstalledUpgradeVersion(s.programRoot); current.Revision > 0 && reason != "UPGRADE_UNSUPPORTED_INSTALLATION" {
					check.Current = current
				}
				check.Reason = reason
			} else {
				check, err = nativeupgrade.CheckAt(r.Context(), s.programRoot)
			}
			if op, e := platformCurrentUpgrade(s.root); e == nil && op != nil && upgradeActive(*op) {
				check.ActiveOperation = op
				check.Eligible = false
				check.Reason = "UPGRADE_BUSY"
			}
			result = check
		}
	case "/upgrade/start":
		var request fleetprotocol.UpgradeStartRequest
		err = decodeUpgrade(w, r, &request)
		if err == nil {
			s.controlMu.Lock()
			result, err = platformStartUpgrade(r.Context(), s.root, s.programRoot, request)
			s.controlMu.Unlock()
		}
	case "/upgrade/status":
		var request fleetprotocol.UpgradeStatusRequest
		err = decodeUpgrade(w, r, &request)
		if err == nil {
			result, err = platformUpgradeStatus(s.root, request.OperationID)
		}
	default:
		err = errors.New("UPGRADE_INVALID_REQUEST")
	}
	if err != nil {
		upgradeHTTPError(w, err)
	} else {
		_ = json.NewEncoder(w).Encode(result)
	}
	return true
}
func readInstalledUpgradeVersion(program string) fleetprotocol.UpgradeVersion {
	var v struct {
		Version  string `json:"productVersion"`
		Revision uint32 `json:"revision"`
	}
	raw, e := os.ReadFile(filepath.Join(program, "package.json"))
	if e == nil && len(raw) <= 2<<20 {
		_ = json.Unmarshal(raw, &v)
	}
	return fleetprotocol.UpgradeVersion{Version: v.Version, Revision: v.Revision}
}
func programUpgradeDataGuard(root, program string, ledgerRequired bool) string {
	for _, name := range []string{"state/upgrade-pending.json", ".installing"} {
		if _, e := os.Lstat(filepath.Join(root, name)); !os.IsNotExist(e) {
			return "UPGRADE_INSTALLATION_INCOMPLETE"
		}
	}
	var current, installed struct {
		Version      string                  `json:"productVersion"`
		Revision     uint32                  `json:"revision"`
		Source       string                  `json:"sourceRevision"`
		SiteProfile  string                  `json:"siteProfile"`
		Distribution runtimeenv.Distribution `json:"distribution"`
	}
	raw, e := os.ReadFile(filepath.Join(program, "package.json"))
	if e != nil || json.Unmarshal(raw, &current) != nil {
		return "UPGRADE_INSTALLATION_INVALID"
	}
	raw, e = os.ReadFile(filepath.Join(root, "state", "install-state.json"))
	if os.IsNotExist(e) && !ledgerRequired {
		return ""
	}
	if e != nil || json.Unmarshal(raw, &installed) != nil {
		return "UPGRADE_INSTALLATION_INCOMPLETE"
	}
	if current != installed {
		return "UPGRADE_INSTALL_STATE_MISMATCH"
	}
	pg, e := os.ReadFile(filepath.Join(root, "data", "postgres", "PG_VERSION"))
	if e != nil || strings.TrimSpace(string(pg)) != "17" {
		return "UPGRADE_DATABASE_CONTRACT_MISMATCH"
	}
	return ""
}
func upgradeActive(op fleetprotocol.UpgradeOperation) bool {
	return op.State != "succeeded" && op.State != "failed" && op.State != "rolledBack"
}

func acceptDesktopUpgrade(ctx context.Context, root, program string, request fleetprotocol.UpgradeStartRequest, prepareWorkspace func() error) (fleetprotocol.UpgradeOperation, error) {
	if op, e := nativeupgrade.ReadOperation(root, request); e == nil {
		return op, nil
	} else if !os.IsNotExist(e) {
		return op, e
	}
	if reason := platformUpgradeCapability(root, program); reason != "" {
		return fleetprotocol.UpgradeOperation{}, errors.New(reason)
	}
	unlock, e := nativeupgrade.LockTransaction(root)
	if e != nil {
		return fleetprotocol.UpgradeOperation{}, errors.New("UPGRADE_BUSY")
	}
	defer unlock()
	check, e := nativeupgrade.CheckAt(ctx, program)
	if e != nil {
		return fleetprotocol.UpgradeOperation{}, e
	}
	if !check.Eligible || check.Target == nil {
		return fleetprotocol.UpgradeOperation{}, errors.New(check.Reason)
	}
	if check.Target.Version != request.TargetVersion || check.Target.Revision != request.TargetRevision || check.Target.Digest != request.TargetDigest {
		return fleetprotocol.UpgradeOperation{}, errors.New("UPGRADE_TARGET_CHANGED")
	}
	if prepareWorkspace != nil {
		if e = prepareWorkspace(); e != nil {
			return fleetprotocol.UpgradeOperation{}, e
		}
	}
	t, e := nativeupgrade.NewTransaction(root, program, request, check.Current, *check.Target)
	if e != nil {
		return fleetprotocol.UpgradeOperation{}, e
	}
	if e = startUpgradeWorker(t); e != nil {
		_ = t.SetPhase("failed", "workerStart", "UPGRADE_WORKER_START_FAILED")
		return t.Operation(), errors.New("UPGRADE_WORKER_START_FAILED")
	}
	return t.Operation(), nil
}
func startUpgradeWorker(t *nativeupgrade.Transaction) error {
	if e := os.MkdirAll(t.WorkerDir(), 0700); e != nil {
		return e
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	worker := filepath.Join(t.WorkerDir(), binaryName("upgrade-worker"))
	if e = os.Remove(worker); e != nil && !os.IsNotExist(e) {
		return e
	}
	if e = copyUpgradeFile(exe, worker); e != nil {
		return e
	}
	cmd := exec.Command(worker, "--program-upgrade-worker", t.ControlRoot)
	return startDetachedUpgrade(cmd, t.DataRoot)
}
func copyUpgradeFile(source, destination string) error {
	s, e := os.Open(source)
	if e != nil {
		return e
	}
	defer s.Close()
	d, e := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if e != nil {
		return e
	}
	_, e = io.Copy(d, s)
	if e == nil {
		e = d.Sync()
	}
	return errors.Join(e, d.Close())
}
func startDetachedUpgrade(cmd *exec.Cmd, root string) error {
	log, e := os.OpenFile(filepath.Join(root, "logs", "program-upgrade.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	cmd.Stdout, cmd.Stderr = log, log
	configureUpgradeWorker(cmd)
	if e = cmd.Start(); e != nil {
		log.Close()
		return e
	}
	go func() { _ = cmd.Wait(); _ = log.Close() }()
	return nil
}

func handleProgramUpgradeWorker() bool {
	if len(os.Args) != 3 || os.Args[1] != "--program-upgrade-worker" {
		return false
	}
	if e := runProgramUpgradeWorker(os.Args[2]); e != nil {
		os.Stderr.WriteString(e.Error() + "\n")
		os.Exit(1)
	}
	return true
}

func recoverProgramUpgradeStartup(root, program string) error {
	t, e := platformReadUpgradeTransaction(root)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	if t == nil || !t.Active() {
		return nil
	}
	if t.ProgramRoot != program {
		return errors.New("UPGRADE_JOURNAL_MISMATCH")
	}
	// Linux recovery is exclusively the root-owned ExecStartPre helper's job.
	return recoverPlatformUpgrade(t)
}
func runProgramUpgradeWorker(control string) (result error) {
	// The accepting process still holds the lock until its HTTP receipt returns.
	var unlock func()
	var err error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		unlock, err = nativeupgrade.LockTransaction(control)
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		return errors.New("UPGRADE_BUSY")
	}
	defer unlock()
	t, err := nativeupgrade.ReadTransaction(control)
	if err != nil {
		return err
	}
	if !t.Active() {
		return nil
	}
	if err = validateUpgradeWorker(t); err != nil {
		return err
	}
	// These phases still have the original program in place. Persist failures
	// here so a rejected start does not leave a task blocking later upgrades.
	defer func() {
		if result != nil && (t.Status.Phase == "preparing" || t.Status.Phase == "prepared" || t.Status.Phase == "stopping") {
			result = errors.Join(result, t.SetPhase("failed", t.Status.Phase, upgradeCode(result)))
		}
	}()
	maintenanceUnlock, err := holdUpgradeInstallation(t)
	if err != nil {
		return err
	}
	defer maintenanceUnlock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()
	if t.Status.Phase == "rollbackVerifying" {
		return verifyProgramRollback(ctx, t, time.Now())
	}
	if t.Status.Phase != "preparing" && t.Status.Phase != "prepared" {
		if err = t.Recover(); err != nil {
			return err
		}
		if t.Status.Phase == "rollbackVerifying" {
			return restartProgramRollback(ctx, t)
		}
		return nil
	}
	// Verify the downloaded package and staged program before stopping services.
	if t.Status.Phase == "preparing" {
		if err = prepareProgramUpgrade(ctx, t); err != nil {
			return err
		}
	} else {
		// Recovery installers stage an approved target before invoking the worker.
		// Revalidate the journal and every target byte before stopping services.
		rel, e := filepath.Rel(t.InstallRoot, t.ProgramRoot)
		if e != nil || rel != "." && !filepath.IsLocal(rel) {
			return errors.New("UPGRADE_JOURNAL_MISMATCH")
		}
		if err = nativeupgrade.ValidatePreparedPayload(t.Prepared, filepath.Join(t.StageDir(), rel)); err != nil {
			return err
		}
	}
	handedOff, err := handoffProgramUpgrade(t)
	if err != nil {
		return err
	}
	if handedOff {
		return nil
	}
	if err = t.SetPhase("running", "stopping", ""); err != nil {
		return err
	}
	if err = stopProgramUpgrade(t); err != nil {
		// Stop can have already closed the management process before rejecting
		// an unclean database. Keep the original program, publish failure first,
		// then reopen only this installation's fixed entry to restore diagnostics.
		if persistErr := t.SetPhase("failed", "stopping", upgradeCode(err)); persistErr != nil {
			return persistErr
		}
		_ = launchProgramUpgrade(t)
		return err
	}
	if err = t.Switch(); err != nil {
		// A failed rename may have moved the old program. Recovery examines the
		// journal plus both fixed slots before any old program is restarted.
		if recovery := t.Recover(); recovery != nil {
			return recovery
		}
		if t.Status.Phase == "rollbackVerifying" {
			if e := restartProgramRollback(ctx, t); e != nil {
				return e
			}
		} else if e := launchProgramUpgrade(t); e != nil {
			return e
		}
		return err
	}
	started := time.Now()
	if err = launchProgramUpgrade(t); err == nil {
		err = waitProgramUpgradeReady(ctx, t, started)
	}
	if err == nil {
		err = t.Commit()
	}
	if err == nil {
		refreshUpgradeShortcuts(t.ProgramRoot)
		return nil
	}
	code := upgradeCode(err)
	if stopErr := stopProgramUpgrade(t); stopErr != nil {
		_ = t.SetPhase("running", "recoveryRequired", "UPGRADE_STOP_FAILED")
		return stopErr
	}
	if rollback := t.Rollback(code); rollback != nil {
		_ = t.SetPhase("running", "rollingBack", "UPGRADE_ROLLBACK_FAILED")
		return rollback
	}
	if e := restartProgramRollback(ctx, t); e != nil {
		return e
	}
	return err
}

func prepareProgramUpgrade(ctx context.Context, t *nativeupgrade.Transaction) error {
	download := filepath.Join(t.WorkerDir(), "download")
	if err := os.Mkdir(download, 0700); err != nil {
		return err
	}
	defer os.RemoveAll(download) // Fixed private program staging; never data.
	report := func(phase string, progress *fleetprotocol.UpgradeDownloadProgress) {
		if err := t.ReportPreparation(phase, progress); err != nil {
			log.Printf("publish upgrade preparation progress: %v", err)
		}
	}
	prepared, err := nativeupgrade.PrepareAt(ctx, t.ProgramRoot, t.Request, download, func(p nativeupgrade.DownloadProgress) {
		if p.Verifying {
			report("verifyingPackage", nil)
			return
		}
		report("downloading", &fleetprotocol.UpgradeDownloadProgress{
			BytesDownloaded: p.Bytes,
			TotalBytes:      p.TotalBytes,
			BytesPerSecond:  p.BytesPerSecond,
		})
	})
	if err != nil {
		return err
	}
	report("extracting", nil)
	if err = unpackProgramUpgrade(t, prepared); err != nil {
		return err
	}
	return t.BindPrepared(prepared)
}

func restartProgramRollback(ctx context.Context, t *nativeupgrade.Transaction) error {
	started := time.Now()
	if err := launchProgramUpgrade(t); err != nil {
		return errors.Join(err, t.SetPhase("failed", "recoveryRequired", "UPGRADE_ROLLBACK_BUSINESS_UNAVAILABLE"))
	}
	return verifyProgramRollback(ctx, t, started)
}

func verifyProgramRollback(ctx context.Context, t *nativeupgrade.Transaction, started time.Time) error {
	if e := waitProgramUpgradeReady(ctx, t, started); e != nil {
		return errors.Join(e, t.SetPhase("failed", "recoveryRequired", "UPGRADE_ROLLBACK_BUSINESS_UNAVAILABLE"))
	}
	return t.ConfirmRollback()
}
func upgradeCode(e error) string {
	if e != nil && strings.HasPrefix(e.Error(), "UPGRADE_") {
		return e.Error()
	}
	return "UPGRADE_FAILED"
}
func waitProgramUpgradeReady(ctx context.Context, t *nativeupgrade.Transaction, started time.Time) error {
	deadline := time.NewTimer(7 * time.Minute)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	stable := 0
	var lastSample int64
	lastPID := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("UPGRADE_READY_TIMEOUT")
		case <-ticker.C:
			p, e := readProgramUpgradeProgress(t)
			if e != nil || p.UpdatedAt < started.UnixMilli() || p.UpdatedAt > time.Now().Add(time.Second).UnixMilli() || p.UpdatedAt < time.Now().Add(-10*time.Second).UnixMilli() || p.PID <= 0 {
				if stable > 0 && e != nil {
					return errors.New("UPGRADE_SUPERVISOR_UNAVAILABLE")
				}
				stable = 0
				continue
			}
			if p.PID != lastPID {
				lastPID = p.PID
				lastSample = 0
				stable = 0
			}
			if p.UpdatedAt <= lastSample {
				continue
			}
			lastSample = p.UpdatedAt
			if p.Phase == "failed" {
				return errors.New("UPGRADE_BUSINESS_UNAVAILABLE")
			}
			backend, fleet := false, false
			for _, s := range p.Services {
				if s.ID == "backend" && s.State == "ready" {
					backend = true
				}
				if s.ID == "fleet" && (s.State == "ready" || s.State == "running") {
					fleet = true
				}
			}
			if p.Phase == "ready" && backend && fleet {
				stable++
			} else {
				stable = 0
			}
			// Agent connectivity does not establish business health. Require the
			// supervisor's dependency-aware Backend readiness to remain stable.
			if stable >= 5 {
				return nil
			}
		}
	}
}

// Called under the installation lock, before the legacy upgrade/backup path.
func prepareProgramOnlyInstallation(root, program string) (func() error, func(error), bool, error) {
	t, e := platformReadUpgradeTransaction(root)
	if os.IsNotExist(e) {
		return nil, nil, false, nil
	}
	if e != nil {
		return nil, nil, true, e
	}
	if t != nil && (t.Status.State == "rolledBack" || t.Status.Phase == "rollbackVerifying" || t.Status.Phase == "recoveryRequired") && t.ProgramRoot == program {
		if !t.MatchesPreviousProgram(program) {
			return nil, nil, false, nil
		}
		if e = t.RestoreInstallLedger(); e != nil {
			return nil, nil, true, e
		}
		return func() error { return nil }, func(error) {}, true, nil
	}
	if t == nil || !t.Active() || t.Status.Phase != "verifying" {
		return nil, nil, false, nil
	}
	if t.ProgramRoot != program || t.Prepared == nil {
		return nil, nil, true, errors.New("UPGRADE_JOURNAL_MISMATCH")
	}
	if e = nativeupgrade.ValidatePreparedPayload(t.Prepared, program); e != nil {
		return nil, nil, true, e
	}
	// The approved pair is the sole authority for a no-data-copy update.
	return func() error {
		if !t.HadInstallState {
			return nil
		}
		raw, e := os.ReadFile(filepath.Join(program, "package.json"))
		if e != nil {
			return e
		}
		var ledger map[string]any
		if e = json.Unmarshal(raw, &ledger); e != nil {
			return e
		}
		delete(ledger, "files")
		ledger["completedAt"] = time.Now().UTC().Format(time.RFC3339)
		encoded, e := json.MarshalIndent(ledger, "", "  ")
		if e != nil {
			return e
		}
		return nativeupgrade.AtomicWrite(filepath.Join(root, "state", "install-state.json"), encoded)
	}, func(error) {}, true, nil
}

func localUpgradeRequest(ctx context.Context, root, program string, release nativeupgrade.Release) (fleetprotocol.UpgradeOperation, error) {
	return platformStartUpgrade(ctx, root, program, fleetprotocol.UpgradeStartRequest{OperationID: uuid.NewString(), TargetVersion: release.Version, TargetRevision: release.Revision, TargetDigest: release.Digest})
}
func handleLocalProgramUpgrade() bool {
	if len(os.Args) != 5 || os.Args[1] != "--program-upgrade-local" {
		return false
	}
	revision, e := strconv.ParseUint(os.Args[3], 10, 32)
	if e != nil {
		os.Exit(2)
	}
	root, program, e := localUpgradeInstallation()
	if e == nil {
		_, e = localUpgradeRequest(context.Background(), root, program, nativeupgrade.Release{Version: os.Args[2], Revision: uint32(revision), Digest: os.Args[4]})
	}
	if e != nil {
		os.Stderr.WriteString(e.Error() + "\n")
		os.Exit(1)
	}
	return true
}
