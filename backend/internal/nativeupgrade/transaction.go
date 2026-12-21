package nativeupgrade

// The journal contains program and install-ledger metadata only. No database,
// application file, log, Fleet identity or credential is copied by this engine.
import (
	"backend/internal/fleetprotocol"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type Transaction struct {
	Schema                 int                               `json:"schema"`
	ControlRoot            string                            `json:"controlRoot"`
	DataRoot               string                            `json:"dataRoot"`
	ProgramRoot            string                            `json:"programRoot"`
	InstallRoot            string                            `json:"installRoot"`
	Request                fleetprotocol.UpgradeStartRequest `json:"request"`
	Status                 fleetprotocol.UpgradeOperation    `json:"status"`
	Prepared               *PreparedUpgrade                  `json:"prepared,omitempty"`
	PreviousInventory      *PreparedUpgrade                  `json:"previousInventory,omitempty"`
	WindowsBootstrapDigest string                            `json:"windowsBootstrapDigest,omitempty"`
	OldManifestDigest      string                            `json:"oldManifestDigest"`
	OldInstallState        []byte                            `json:"oldInstallState,omitempty"`
	HadInstallState        bool                              `json:"hadInstallState"`
}

// Two bounded signed policies and target manifests (including base64 expansion)
// plus the small install ledger fit this limit. Writes and reads use one bound.
const maxTransactionBytes = 16 << 20

func TransactionPath(dataRoot string) string {
	return filepath.Join(dataRoot, "state", "program-upgrade.json")
}

func (t *Transaction) slot() string {
	return filepath.Join(filepath.Dir(t.InstallRoot), "."+filepath.Base(t.InstallRoot)+".upgrade")
}
func (t *Transaction) StageDir() string    { return filepath.Join(t.slot(), "stage") }
func (t *Transaction) PreviousDir() string { return filepath.Join(t.slot(), "previous") }
func (t *Transaction) WorkerDir() string   { return filepath.Join(t.slot(), "worker") }
func (t *Transaction) Operation() fleetprotocol.UpgradeOperation {
	if t.Active() && t.Status.Phase == "preparing" {
		if op, err := ReadOperation(t.ControlRoot, t.Request); err == nil && op.UpdatedAt >= t.Status.UpdatedAt {
			return op
		}
	}
	return t.Status
}
func (t *Transaction) Active() bool {
	switch t.Status.State {
	case "succeeded", "rolledBack", "failed":
		return false
	}
	return true
}
func pathsOverlap(a, b string) bool {
	if runtime.GOOS == "windows" {
		a, b = strings.ToLower(a), strings.ToLower(b)
	}
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		rel, e := filepath.Rel(pair[0], pair[1])
		if e == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}
func (t *Transaction) validateSeparation() error {
	for _, root := range []string{t.DataRoot, t.ControlRoot} {
		if pathsOverlap(root, t.InstallRoot) || pathsOverlap(root, t.slot()) {
			return errors.New("UPGRADE_DATA_INSIDE_PROGRAM")
		}
	}
	return nil
}

// Program installation roots are derived locally; .app is switched as a whole.
func installationRoot(program string) string {
	app := filepath.Clean(filepath.Join(program, "..", "..", ".."))
	if filepath.Join(app, "Contents", "Resources", "runtime") == program && strings.HasSuffix(app, ".app") {
		return app
	}
	return program
}
func safeResolved(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) == path {
		return errors.New("UPGRADE_UNSAFE_PATH")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	equal := real == path
	if runtime.GOOS == "windows" {
		equal = strings.EqualFold(real, path)
	}
	if !equal {
		return errors.New("UPGRADE_LINKED_PATH")
	}
	return nil
}
func digestFile(path string) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	_, e = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), e
}

func NewTransaction(dataRoot, programRoot string, request fleetprotocol.UpgradeStartRequest, current, target fleetprotocol.UpgradeVersion) (*Transaction, error) {
	return NewTransactionAt(dataRoot, dataRoot, programRoot, request, current, target)
}

// ControlRoot may be a root-owned Linux management directory, distinct from
// the service user's data directory. Privileged callers must supply it from
// the fixed installation registration, never from a request or data journal.
func NewTransactionAt(controlRoot, dataRoot, programRoot string, request fleetprotocol.UpgradeStartRequest, current, target fleetprotocol.UpgradeVersion) (*Transaction, error) {
	var previousInventory *PreparedUpgrade
	var windowsBootstrapDigest string
	if err := safeResolved(controlRoot); err != nil {
		return nil, err
	}
	if err := safeResolved(dataRoot); err != nil {
		return nil, err
	}
	if err := safeResolved(programRoot); err != nil {
		return nil, err
	}
	install := installationRoot(programRoot)
	if err := safeResolved(install); err != nil {
		return nil, err
	}
	if rel, e := filepath.Rel(install, dataRoot); e != nil || rel == "." || filepath.IsLocal(rel) {
		return nil, errors.New("UPGRADE_DATA_INSIDE_PROGRAM")
	}
	if old, e := ReadTransaction(controlRoot); e == nil {
		if old.Request.OperationID == request.OperationID {
			if old.Request != request {
				return nil, errors.New("UPGRADE_OPERATION_CONFLICT")
			}
			return old, nil
		}
		if old.Active() {
			return nil, errors.New("UPGRADE_BUSY")
		}
		windowsBootstrapDigest = old.WindowsBootstrapDigest
		if old.Prepared != nil && old.Prepared.Pair.From.ProgramInventoryDigest != "" && (old.Status.State == "succeeded" || old.PreviousInventory == nil) {
			previousInventory = old.Prepared
		} else {
			previousInventory = old.PreviousInventory
		}
	} else if !os.IsNotExist(e) {
		return nil, e
	}
	if request.OperationID == "" || len(request.OperationID) > 128 || strings.ContainsAny(request.OperationID, "/\\\r\n\x00") {
		return nil, errors.New("UPGRADE_INVALID_OPERATION")
	}
	t := &Transaction{Schema: 1, ControlRoot: controlRoot, DataRoot: dataRoot, ProgramRoot: programRoot, InstallRoot: install, Request: request, Status: fleetprotocol.UpgradeOperation{OperationID: request.OperationID, State: "running", Phase: "preparing", Current: &current, Target: &target}}
	t.PreviousInventory = previousInventory
	t.WindowsBootstrapDigest = windowsBootstrapDigest
	if err := t.validateSeparation(); err != nil {
		return nil, err
	}
	var err error
	t.OldManifestDigest, err = digestFile(filepath.Join(programRoot, "package.json"))
	if err != nil {
		return nil, err
	}
	if controlRoot == dataRoot {
		t.OldInstallState, err = os.ReadFile(filepath.Join(dataRoot, "state", "install-state.json"))
		t.HadInstallState = err == nil
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err == nil && (len(t.OldInstallState) > 1<<20 || !json.Valid(t.OldInstallState)) {
			return nil, errors.New("UPGRADE_INVALID_INSTALL_STATE")
		}
	}
	if err = os.MkdirAll(t.slot(), 0700); err != nil {
		return nil, err
	}
	if err = safeResolved(t.slot()); err != nil {
		return nil, err
	}
	// Only fixed program slots may be pruned. Never inspect or traverse data.
	if err = t.removeSlot("stage"); err != nil {
		return nil, err
	}
	if err = t.removeSlot("worker"); err != nil {
		return nil, err
	}
	if err = t.save(); err != nil {
		return nil, err
	}
	return t, nil
}

func ReadTransaction(controlRoot string) (*Transaction, error) {
	raw, err := os.ReadFile(TransactionPath(controlRoot))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxTransactionBytes {
		return nil, errors.New("UPGRADE_INVALID_JOURNAL")
	}
	var t Transaction
	if json.Unmarshal(raw, &t) != nil || t.Schema != 1 || t.ControlRoot != controlRoot || t.InstallRoot != installationRoot(t.ProgramRoot) || t.Request.OperationID != t.Status.OperationID {
		return nil, errors.New("UPGRADE_INVALID_JOURNAL")
	}
	if err = t.validateSeparation(); err != nil {
		return nil, err
	}
	if err = safeResolved(controlRoot); err != nil {
		return nil, err
	}
	// InstallRoot can be temporarily absent between the two durable renames.
	if err = safeResolved(filepath.Dir(t.InstallRoot)); err != nil {
		return nil, err
	}
	if err = safeResolved(t.slot()); err != nil {
		return nil, err
	}
	return &t, nil
}

// AtomicWrite flushes the replacement before publishing, on the same volume.
func AtomicWrite(path string, raw []byte) error {
	return atomicWrite(path, raw, 0600)
}

func atomicWrite(path string, raw []byte, mode os.FileMode) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".upgrade-write-")
	if e != nil {
		return e
	}
	temp := f.Name()
	defer os.Remove(temp)
	if e = inheritFileOwner(f, filepath.Dir(path)); e == nil {
		_, e = f.Write(raw)
	}
	if e == nil {
		e = f.Chmod(mode)
	}
	if e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return e
	}
	if e = os.Rename(temp, path); e != nil {
		return e
	}
	return syncDirectory(filepath.Dir(path))
}
func (t *Transaction) save() error {
	t.Status.UpdatedAt = time.Now().UnixMilli()
	raw, e := json.MarshalIndent(t, "", "  ")
	if e != nil {
		return e
	}
	if len(raw) > maxTransactionBytes {
		return errors.New("UPGRADE_JOURNAL_TOO_LARGE")
	}
	if e := t.writeControlFile(TransactionPath(t.ControlRoot), raw); e != nil {
		return e
	}
	return t.saveOperation(t.Status)
}

// ReportPreparation only updates the observable result. The recovery journal
// stays in its pre-switch phase until the verified payload has been staged.
func (t *Transaction) ReportPreparation(phase string, download *fleetprotocol.UpgradeDownloadProgress) error {
	status := t.Status
	status.Phase = phase
	status.Download = download
	status.UpdatedAt = time.Now().UnixMilli()
	return t.saveOperation(status)
}

func (t *Transaction) saveOperation(status fleetprotocol.UpgradeOperation) error {
	raw, e := json.MarshalIndent(struct {
		Request   fleetprotocol.UpgradeStartRequest `json:"request"`
		Operation fleetprotocol.UpgradeOperation    `json:"operation"`
	}{t.Request, status}, "", "  ")
	if e != nil {
		return e
	}
	return t.writeControlFile(operationPath(t.ControlRoot, t.Request.OperationID), raw)
}

func (t *Transaction) writeControlFile(path string, raw []byte) error {
	mode := os.FileMode(0600)
	if t.ControlRoot != t.DataRoot {
		// Publish with the service group's read permission already in place.
		mode = 0640
	}
	return atomicWrite(path, raw, mode)
}
func operationPath(root, id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(root, "state", "program-upgrade-"+hex.EncodeToString(sum[:])+".json")
}
func ReadOperation(root string, request fleetprotocol.UpgradeStartRequest) (fleetprotocol.UpgradeOperation, error) {
	raw, e := os.ReadFile(operationPath(root, request.OperationID))
	if e != nil {
		return fleetprotocol.UpgradeOperation{}, e
	}
	var v struct {
		Request   fleetprotocol.UpgradeStartRequest `json:"request"`
		Operation fleetprotocol.UpgradeOperation    `json:"operation"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Request.OperationID != request.OperationID {
		return v.Operation, errors.New("UPGRADE_INVALID_JOURNAL")
	}
	if request.TargetVersion != "" && v.Request != request {
		return v.Operation, errors.New("UPGRADE_OPERATION_CONFLICT")
	}
	return v.Operation, nil
}
func (t *Transaction) SetPhase(state, phase, code string) error {
	t.Status.State, t.Status.Phase, t.Status.ErrorCode = state, phase, code
	return t.save()
}
func (t *Transaction) BindPrepared(p *PreparedUpgrade) error {
	if p == nil || p.Target.Version != t.Request.TargetVersion || p.Target.Revision != t.Request.TargetRevision || p.Target.Digest != t.Request.TargetDigest {
		return errors.New("UPGRADE_TARGET_CHANGED")
	}
	if t.Status.Current == nil || p.Current != *t.Status.Current || p.Pair.From.ManifestDigest != t.OldManifestDigest {
		return errors.New("UPGRADE_INSTALLED_PROGRAM_CHANGED")
	}
	if p.Pair.From.ProgramInventoryDigest != "" {
		if err := checkBootstrapPrevious(p, t.ProgramRoot); err != nil {
			return err
		}
	} else if err := CheckProgramInventory(t.ProgramRoot); err != nil {
		return err
	}
	t.Prepared = p
	if runtime.GOOS == "windows" && !validSHA(t.WindowsBootstrapDigest) {
		installed, raw, err := manifestAt(t.ProgramRoot)
		if err == nil && digestBytes(raw) == t.OldManifestDigest {
			expected := installed.Files["Start.exe"]
			if checkWindowsBootstrapDigest(t.windowsBootstrapPath(), expected) == nil {
				t.WindowsBootstrapDigest = expected
			}
		}
	}
	if err := SyncProgramTree(t.StageDir()); err != nil {
		return err
	}
	return t.SetPhase("running", "prepared", "")
}

func SyncProgramTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("UPGRADE_PROGRAM_SPECIAL_FILE")
		}
		return syncProgramFile(path)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if e := syncDirectory(dirs[i]); e != nil {
			return e
		}
	}
	return nil
}
func (t *Transaction) RecordInstallState(raw json.RawMessage, exists bool) error {
	if exists && (!json.Valid(raw) || len(raw) > 1<<20) {
		return errors.New("UPGRADE_INVALID_INSTALL_STATE")
	}
	t.OldInstallState = raw
	t.HadInstallState = exists
	return t.save()
}
func (t *Transaction) RestoreInstallLedger() error {
	if !canRestoreLedger() {
		return errors.New("UPGRADE_SERVICE_USER_REQUIRED")
	}
	if t.HadInstallState {
		return AtomicWrite(filepath.Join(t.DataRoot, "state", "install-state.json"), t.OldInstallState)
	}
	return nil
}
func (t *Transaction) MatchesPreviousProgram(program string) bool {
	if program != t.ProgramRoot {
		return false
	}
	sum, e := digestFile(filepath.Join(program, "package.json"))
	return e == nil && sum == t.OldManifestDigest
}
func exists(path string) bool { _, e := os.Lstat(path); return e == nil }
func (t *Transaction) removeSlot(name string) error {
	if name != "stage" && name != "previous" && name != "rejected" && name != "worker" {
		return errors.New("UPGRADE_UNSAFE_SLOT")
	}
	if e := safeResolved(t.slot()); e != nil {
		return e
	}
	path := filepath.Join(t.slot(), name)
	if !exists(path) {
		return nil
	}
	if e := safeResolved(path); e != nil {
		return e
	}
	if name == "previous" || name == "rejected" {
		program := filepath.Dir(t.manifestAt(path))
		if exists(filepath.Join(program, "package.json")) {
			if e := CheckProgramInventory(program); e != nil {
				if t.PreviousInventory == nil || checkBootstrapPrevious(t.PreviousInventory, program) != nil {
					return e
				}
			}
		}
	}
	return os.RemoveAll(path)
}
func (t *Transaction) manifestAt(install string) string {
	rel, _ := filepath.Rel(t.InstallRoot, t.ProgramRoot)
	return filepath.Join(install, rel, "package.json")
}

// Switch requires the caller to stop all registered processes first. Every
// intent is persisted before a rename; Recover handles a crash in either gap.
func (t *Transaction) Switch() error {
	if err := t.checkPreviousInventory(t.ProgramRoot); err != nil {
		return err
	}
	if e := RequireCommitSpace(t.ProgramRoot); e != nil {
		return e
	}
	if t.Prepared == nil {
		return errors.New("UPGRADE_NOT_PREPARED")
	}
	if e := ValidatePreparedPayload(t.Prepared, filepath.Dir(t.manifestAt(t.StageDir()))); e != nil {
		return e
	}
	got, e := digestFile(t.manifestAt(t.InstallRoot))
	if e != nil || got != t.OldManifestDigest {
		return errors.New("UPGRADE_INSTALLED_PROGRAM_CHANGED")
	}
	if e = t.removeSlot("previous"); e != nil {
		return e
	}
	if e = t.removeSlot("rejected"); e != nil {
		return e
	}
	if e = t.SetPhase("running", "switching", ""); e != nil {
		return e
	}
	if exchanged, err := exchangePrograms(t.InstallRoot, t.StageDir()); err != nil {
		return err
	} else if exchanged {
		if e = os.Rename(t.StageDir(), t.PreviousDir()); e != nil {
			return e
		}
		if e = syncDirectory(filepath.Dir(t.InstallRoot)); e != nil {
			return e
		}
		return t.SetPhase("running", "verifying", "")
	}
	if e = os.Rename(t.InstallRoot, t.PreviousDir()); e != nil {
		return e
	}
	if e = syncDirectory(filepath.Dir(t.InstallRoot)); e != nil {
		return e
	}
	if e = t.SetPhase("running", "oldMoved", ""); e != nil {
		return e
	}
	if e = os.Rename(t.StageDir(), t.InstallRoot); e != nil {
		return e
	}
	if e = syncDirectory(filepath.Dir(t.InstallRoot)); e != nil {
		return e
	}
	return t.SetPhase("running", "verifying", "")
}

// Rollback restores only the previous program and its install ledger. Runtime
// data remains exactly where the old and approved new programs used it.
func (t *Transaction) Rollback(code string) error {
	// The exchange may already have restored the old program before the
	// previous worker lost power. Never exchange it back to the failed target.
	if t.MatchesPreviousProgram(t.ProgramRoot) && (t.Status.Phase == "rollingBack" || t.Status.Phase == "recoveryRequired") {
		if e := t.checkPreviousInventory(t.ProgramRoot); e != nil {
			return e
		}
		if canRestoreLedger() {
			if e := t.RestoreInstallLedger(); e != nil {
				return e
			}
		}
		if e := t.SetPhase("running", "rollbackVerifying", code); e != nil {
			return e
		}
		if e := t.removeSlot("previous"); e != nil {
			return t.SetPhase("running", "rollbackVerifying", "UPGRADE_PROGRAM_CLEANUP_REQUIRED")
		}
		if e := t.removeSlot("rejected"); e != nil {
			return t.SetPhase("running", "rollbackVerifying", "UPGRADE_PROGRAM_CLEANUP_REQUIRED")
		}
		return nil
	}
	if !exists(t.PreviousDir()) {
		return errors.New("UPGRADE_PREVIOUS_PROGRAM_MISSING")
	}
	got, e := digestFile(t.manifestAt(t.PreviousDir()))
	if e != nil || got != t.OldManifestDigest {
		return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
	}
	if e = t.checkPreviousInventory(filepath.Dir(t.manifestAt(t.PreviousDir()))); e != nil {
		return e
	}
	if e = t.SetPhase("running", "rollingBack", code); e != nil {
		return e
	}
	if exists(t.InstallRoot) {
		if exchanged, err := exchangePrograms(t.InstallRoot, t.PreviousDir()); err != nil {
			return err
		} else if exchanged {
			if e = syncDirectory(filepath.Dir(t.InstallRoot)); e != nil {
				return e
			}
			if canRestoreLedger() {
				if e = t.RestoreInstallLedger(); e != nil {
					return e
				}
			}
			if e = t.SetPhase("running", "rollbackVerifying", code); e != nil {
				return e
			}
			if e = t.removeSlot("previous"); e != nil {
				return t.SetPhase("running", "rollbackVerifying", "UPGRADE_PROGRAM_CLEANUP_REQUIRED")
			}
			if e = t.removeSlot("stage"); e != nil {
				return t.SetPhase("running", "rollbackVerifying", "UPGRADE_PROGRAM_CLEANUP_REQUIRED")
			}
			return nil
		}
	}
	if exists(t.InstallRoot) {
		if e = t.removeSlot("rejected"); e != nil {
			return e
		}
		if e = os.Rename(t.InstallRoot, filepath.Join(t.slot(), "rejected")); e != nil {
			return e
		}
	}
	if e = os.Rename(t.PreviousDir(), t.InstallRoot); e != nil {
		return e
	}
	if e = syncDirectory(filepath.Dir(t.InstallRoot)); e != nil {
		return e
	}
	if canRestoreLedger() {
		if e = t.RestoreInstallLedger(); e != nil {
			return e
		}
	}
	// Absence is not permission to delete a newly created ledger. A malformed
	// first-install state must never become an eligible program-only update.
	if e = t.SetPhase("running", "rollbackVerifying", code); e != nil {
		return e
	}
	if e = t.removeSlot("rejected"); e != nil {
		return t.SetPhase("running", "rollbackVerifying", "UPGRADE_PROGRAM_CLEANUP_REQUIRED")
	}
	if e = t.removeSlot("stage"); e != nil {
		return t.SetPhase("running", "rollbackVerifying", "UPGRADE_PROGRAM_CLEANUP_REQUIRED")
	}
	return nil
}
func (t *Transaction) ConfirmRollback() error {
	if !t.MatchesPreviousProgram(t.ProgramRoot) {
		return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
	}
	if e := t.checkPreviousInventory(t.ProgramRoot); e != nil {
		return e
	}
	t.Status.ObservedVersion = t.Status.Current
	if exists(t.PreviousDir()) || exists(filepath.Join(t.slot(), "rejected")) || exists(t.StageDir()) {
		return t.SetPhase("failed", "cleanupRequired", "UPGRADE_PROGRAM_CLEANUP_REQUIRED")
	}
	return t.SetPhase("rolledBack", "rolledBack", t.Status.ErrorCode)
}
func (t *Transaction) Commit() error {
	if t.Prepared == nil {
		return errors.New("UPGRADE_NOT_PREPARED")
	}
	if e := ValidatePreparedPayload(t.Prepared, t.ProgramRoot); e != nil {
		return e
	}
	t.Status.ObservedVersion = &t.Prepared.Target
	return t.SetPhase("succeeded", "committed", "")
}

// Recover must run before starting services when there is no surviving worker.
// Candidate startup while the worker holds the lock uses the validating path
// instead; it must not silently commit on Agent reachability alone.
func (t *Transaction) Recover() error {
	if !t.Active() {
		return nil
	}
	if t.Status.Phase == "rollbackVerifying" && t.MatchesPreviousProgram(t.ProgramRoot) {
		return nil
	}
	if t.Status.Phase == "rollingBack" && exists(t.InstallRoot) && t.MatchesPreviousProgram(t.ProgramRoot) {
		got, e := digestFile(t.manifestAt(t.InstallRoot))
		if e != nil || got != t.OldManifestDigest {
			return errors.New("UPGRADE_RECOVERY_REQUIRED")
		}
		if canRestoreLedger() {
			if e = t.RestoreInstallLedger(); e != nil {
				return e
			}
		}
		return t.Rollback("UPGRADE_INTERRUPTED")
	}
	if t.Status.Phase == "switching" && !exists(t.PreviousDir()) && exists(t.InstallRoot) {
		got, e := digestFile(t.manifestAt(t.InstallRoot))
		if e == nil && got == t.OldManifestDigest {
			return t.SetPhase("failed", "interrupted", "UPGRADE_INTERRUPTED")
		}
		old, e := digestFile(t.manifestAt(t.StageDir()))
		if e != nil || old != t.OldManifestDigest {
			return errors.New("UPGRADE_RECOVERY_REQUIRED")
		}
		if e = os.Rename(t.StageDir(), t.PreviousDir()); e != nil {
			return e
		}
	}
	switch t.Status.Phase {
	case "switching", "oldMoved", "verifying", "rollingBack", "recoveryRequired":
		return t.Rollback("UPGRADE_INTERRUPTED")
	default:
		if e := t.SetPhase("failed", "interrupted", "UPGRADE_INTERRUPTED"); e != nil {
			return e
		}
		return t.removeSlot("stage")
	}
}
