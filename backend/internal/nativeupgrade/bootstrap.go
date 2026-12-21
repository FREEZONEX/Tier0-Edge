package nativeupgrade

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ProgramFingerprint hashes the complete immutable program tree, including
// package.json and the historical size-only FILES.txt. Runtime identity is the
// only excluded file. No data/state/log tree, link or special file is traversed.
// The publisher runs the identical algorithm on the extracted official package.
func ProgramFingerprint(program string) (string, error) {
	return programFingerprint(program, nil)
}

func programFingerprint(program string, expectedFiles map[string]string) (string, error) {
	if err := safeResolved(program); err != nil {
		return "", err
	}
	type entry struct{ name, digest string }
	var entries []entry
	seen := map[string]bool{}
	verified := 0
	err := filepath.WalkDir(program, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if path == program {
			return nil
		}
		name, e := filepath.Rel(program, path)
		if e != nil {
			return e
		}
		name = filepath.ToSlash(name)
		if !filepath.IsLocal(filepath.FromSlash(name)) || strings.ContainsAny(name, "\x00\r\n:") || strings.Contains(name, "\\") {
			return errors.New("UPGRADE_PROGRAM_INVENTORY_INVALID")
		}
		if e = checkProgramTreeEntry(path); e != nil {
			return e
		}
		top := strings.ToLower(strings.Split(name, "/")[0])
		if name == ".installation.json" && d.Type().IsRegular() {
			return nil
		}
		if top == "data" || top == "state" || top == "logs" || top == "backups" || top == "stop.request" || strings.HasPrefix(top, ".") || d.Type()&os.ModeSymlink != 0 {
			return errors.New("UPGRADE_UNMANAGED_PROGRAM_FILES")
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() || seen[strings.ToLower(name)] {
			return errors.New("UPGRADE_PROGRAM_INVENTORY_INVALID")
		}
		seen[strings.ToLower(name)] = true
		f, e := os.Open(path)
		if e != nil {
			return e
		}
		h := sha256.New()
		_, e = io.Copy(h, f)
		e = errors.Join(e, f.Close())
		if e != nil {
			return e
		}
		digest := hex.EncodeToString(h.Sum(nil))
		if expected, ok := expectedFiles[name]; ok {
			if digest != expected {
				return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
			}
			verified++
		}
		entries = append(entries, entry{name, digest})
		return nil
	})
	if err != nil {
		return "", err
	}
	if verified != len(expectedFiles) {
		return "", errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
	}
	if !seen["package.json"] || !seen["files.txt"] || !seen["start.exe"] || !seen["backend/backend.exe"] || !seen["postgres/bin/pg_ctl.exe"] {
		return "", errors.New("UPGRADE_BOOTSTRAP_LAYOUT_UNSUPPORTED")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	h := sha256.New()
	for _, v := range entries {
		_, _ = io.WriteString(h, v.name+"\x00"+v.digest+"\n")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func CheckProgramFingerprint(program, expected string) error {
	actual, err := ProgramFingerprint(program)
	if err != nil {
		return err
	}
	if !validSHA(expected) || actual != expected {
		return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
	}
	return nil
}

// Recovery uses the acceptance recorded before switching programs. It can
// verify the exact previous program even when the release source is offline.
func checkBootstrapPrevious(prepared *PreparedUpgrade, program string) error {
	if prepared == nil || !validSHA(prepared.Pair.From.ProgramInventoryDigest) {
		return errors.New("UPGRADE_PROGRAM_INVENTORY_MISSING")
	}
	if err := verifyStoredBootstrap(prepared); err != nil {
		return err
	}
	installed, raw, err := manifestAt(program)
	if err != nil || digestBytes(raw) != prepared.Pair.From.ManifestDigest {
		return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
	}
	if prepared.PreviousSiteProfile != "" && installed.SiteProfile != prepared.PreviousSiteProfile {
		return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
	}
	return CheckProgramFingerprint(program, prepared.Pair.From.ProgramInventoryDigest)
}

func verifyStoredBootstrap(prepared *PreparedUpgrade) error {
	if prepared == nil {
		return errors.New("UPGRADE_NOT_PREPARED")
	}
	if len(prepared.SignedPolicy) == 0 {
		if !validSHA(prepared.Pair.From.ProgramInventoryDigest) || !validSHA(prepared.Pair.To.ManifestDigest) {
			return errors.New("UPGRADE_NOT_PREPARED")
		}
		return verifyOfficialApproval(prepared)
	}
	var envelope SignedReleasePolicy
	var stamp struct {
		ExpiresAt int64 `json:"expiresAt"`
	}
	if json.Unmarshal(prepared.SignedPolicy, &envelope) != nil || json.Unmarshal(envelope.Payload, &stamp) != nil || stamp.ExpiresAt <= 0 {
		return errors.New("UPGRADE_POLICY_INVALID")
	}
	policy, err := VerifyReleasePolicy(prepared.SignedPolicy, ReleasePolicyPublicKey, prepared.SiteProfile, "windows/amd64", time.UnixMilli(stamp.ExpiresAt-1))
	if err != nil {
		return err
	}
	approved := false
	for _, pair := range policy.Pairs {
		if pair == prepared.Pair {
			approved = true
			break
		}
	}
	if !approved || !prepared.Pair.ProgramOnly {
		return errors.New("UPGRADE_PAIR_NOT_APPROVED")
	}
	return nil
}

// ValidateBootstrapExecutable binds the Windows recovery entry to Start.exe
// in the approved target manifest.
func ValidateBootstrapExecutable(prepared *PreparedUpgrade, path string) error {
	if err := verifyStoredBootstrap(prepared); err != nil {
		return err
	}
	return validatePreparedExecutable(prepared, path, "Start.exe")
}

// ValidatePreparedExecutable binds an installer worker to the executable
// recorded in the approved target program.
func ValidatePreparedExecutable(prepared *PreparedUpgrade, path, filename string) error {
	if prepared == nil || filename == "" || !filepath.IsLocal(filename) || filepath.Base(filename) != filename {
		return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	if err := verifyPreparedApproval(prepared); err != nil {
		return err
	}
	return validatePreparedExecutable(prepared, path, filename)
}

func validatePreparedExecutable(prepared *PreparedUpgrade, path, filename string) error {
	var manifest installedRelease
	if digestBytes(prepared.TargetManifest) != prepared.Pair.To.ManifestDigest || json.Unmarshal(prepared.TargetManifest, &manifest) != nil || !validSHA(manifest.Files[filename]) {
		return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	if err := safeResolved(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	sum, err := digestFile(path)
	if err != nil || sum != manifest.Files[filename] {
		return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	return nil
}

func (t *Transaction) checkPreviousInventory(program string) error {
	if t.Prepared != nil && t.Prepared.Pair.From.ProgramInventoryDigest != "" {
		return checkBootstrapPrevious(t.Prepared, program)
	}
	return CheckProgramInventory(program)
}

func (t *Transaction) VerifyPreviousProgram() error {
	if !t.MatchesPreviousProgram(t.ProgramRoot) {
		return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
	}
	return t.checkPreviousInventory(t.ProgramRoot)
}

// VerifyPreviousSlot validates the fixed previous program slot before its
// boot executable can establish the identity of an existing recovery launcher.
func (t *Transaction) VerifyPreviousSlot() error {
	program := filepath.Dir(t.manifestAt(t.PreviousDir()))
	if err := safeResolved(program); err != nil {
		return err
	}
	manifest, raw, err := manifestAt(program)
	if err != nil || digestBytes(raw) != t.OldManifestDigest {
		return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
	}
	if t.Prepared != nil && t.Prepared.Pair.From.ProgramInventoryDigest != "" {
		return checkBootstrapPrevious(t.Prepared, program)
	}
	if err := CheckProgramInventory(program); err != nil {
		return err
	}
	return verifyManifestFiles(program, manifest.Files)
}

func (t *Transaction) windowsBootstrapPath() string {
	return filepath.Join(filepath.Dir(t.ProgramRoot), "Tier0.exe")
}

func checkWindowsBootstrapDigest(path, expected string) error {
	if !validSHA(expected) {
		return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	if err := safeResolved(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	digest, err := digestFile(path)
	if err != nil || digest != expected {
		return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	return nil
}

// ValidateRememberedWindowsBootstrap checks the fixed recovery entry against
// the known bytes retained through subsequent ordinary program upgrades.
func (t *Transaction) ValidateRememberedWindowsBootstrap() error {
	return checkWindowsBootstrapDigest(t.windowsBootstrapPath(), t.WindowsBootstrapDigest)
}

// RememberWindowsBootstrap persists the verified candidate as the recovery
// entry before Setup releases the transaction to the detached worker.
func (t *Transaction) RememberWindowsBootstrap() error {
	path := t.windowsBootstrapPath()
	if err := ValidateBootstrapExecutable(t.Prepared, path); err != nil {
		return err
	}
	var manifest installedRelease
	if err := json.Unmarshal(t.Prepared.TargetManifest, &manifest); err != nil {
		return err
	}
	t.WindowsBootstrapDigest = manifest.Files["Start.exe"]
	return t.save()
}
