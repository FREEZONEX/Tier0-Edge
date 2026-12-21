//go:build ignore

package main

import (
	"archive/zip"
	"backend/internal/fleetprotocol"
	"backend/internal/nativedesktop"
	"backend/internal/nativeinstall"
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

type nativeManifest struct {
	Distribution    runtimeenv.Distribution `json:"distribution"`
	Edition         string                  `json:"productEdition"`
	Kind            string                  `json:"kind"`
	Platform        string                  `json:"platform"`
	Architecture    string                  `json:"architecture"`
	Revision        string                  `json:"sourceRevision"`
	PackageRevision uint32                  `json:"revision"`
	SiteProfile     string                  `json:"siteProfile"`
	CreatedAt       time.Time               `json:"createdAt"`
	ProductVersion  string                  `json:"productVersion"`
	PackageVersion  string                  `json:"packageVersion"`
	Dependencies    []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"dependencies"`
	Files map[string]string `json:"files"`
}
type updateRecord struct {
	Root  string `json:"root"`
	Stamp string `json:"stamp"`
	Phase string `json:"phase"`
}

type updatePlan struct {
	current, target nativeManifest
	sameVersion     bool
}

var errPackageAlreadyInstalled = errors.New(setupText("This version is already installed.", "当前已安装此版本，无需更新"))

const updateStampLayout = "20060102-150405.000000000"

func updateJournal(root string) string { return nativeinstall.UpdateJournal(root) }
func updatePending(root string) bool {
	if _, err := os.Lstat(updateJournal(root)); err == nil {
		return true
	}
	if runtimeenv.IsEdge() {
		t, err := nativeupgrade.ReadTransaction(nativeinstall.InstanceDir(root))
		return (err == nil && t.Active()) || (err != nil && !os.IsNotExist(err))
	}
	return false
}
func (r updateRecord) backupDir() string {
	return filepath.Join(nativeinstall.DataDir(r.Root), "backups", r.Stamp)
}
func readNativeManifest(raw []byte) (nativeManifest, error) {
	var m nativeManifest
	err := json.Unmarshal(raw, &m)
	if err != nil || m.Kind != "windows-native-validation" || m.Platform != "windows" || m.Architecture != "amd64" || m.Revision == "" || m.CreatedAt.IsZero() {
		return m, errors.New(setupText("This is not a complete Windows x64 native package", "不是完整的 Windows x64 原生安装包"))
	}
	return m, nil
}
func readEmbeddedManifest(archive *zip.Reader) (nativeManifest, error) {
	raw, err := fs.ReadFile(archive, "package.json")
	if err != nil {
		return nativeManifest{}, err
	}
	return readNativeManifest(raw)
}

func updatePreflight(root string) (updatePlan, error) {
	if err := nativeinstall.CheckRoot(root); err != nil {
		return updatePlan{}, err
	}
	program, instance := nativeinstall.ProgramDir(root), nativeinstall.InstanceDir(root)
	if executable, err := os.Executable(); err == nil {
		if rel, err := filepath.Rel(root, executable); err == nil && filepath.IsLocal(rel) {
			return updatePlan{}, errors.New(setupText("Move the installer outside the installation folder, then run the update again.", "请把新安装器放在原安装目录之外（例如下载目录）后再更新"))
		}
	}
	if updatePending(root) {
		return updatePlan{}, errors.New(setupText("Restore the previous installation before applying another update", "上次更新未完成，请先恢复"))
	}
	if _, err := os.Stat(filepath.Join(instance, ".installing")); err == nil {
		return updatePlan{}, errors.New(setupText("Finish the incomplete installation before updating", "此目录安装未完成，不能直接升级"))
	}
	old, err := installedManifest(root)
	if err != nil {
		return updatePlan{}, err
	}
	archive, _, err := archiveInfo()
	if err != nil {
		return updatePlan{}, err
	}
	next, err := readEmbeddedManifest(archive)
	if err != nil {
		return updatePlan{}, err
	}
	if err = runtimeenv.ValidateDistribution(next.Distribution); err != nil {
		return updatePlan{}, err
	}
	if !runtimeenv.ValidPackageVersion(next.ProductVersion, next.PackageVersion) || next.ProductVersion != next.Distribution.ProductVersion || next.PackageVersion != runtimeenv.BuildPackageVersion {
		return updatePlan{}, errors.New(setupText("The installer and payload versions do not match", "安装包版本标识不一致"))
	}
	installed := old.Distribution.Identity
	if !runtimeenv.IsEdge() {
		installed, err = runtimeenv.ReadArtifactIdentity(filepath.Join(program, "backend", "backend.exe"))
		if err != nil {
			return updatePlan{}, fmt.Errorf("cannot verify installed product identity: %w", err)
		}
	}
	if installed.Edition != next.Distribution.Edition || installed.Platform != next.Distribution.Platform || (installed.Deployment != "" && installed.Deployment != next.Distribution.Deployment) {
		return updatePlan{}, errors.New("product edition/platform/deployment conversion requires an explicit migration; ordinary upgrade refused")
	}
	if err = checkDataCompatibility(root, old, next); err != nil {
		return updatePlan{}, err
	}
	oldVersion := runtimeenv.NormalizeUnpublishedVersion(old.ProductVersion, old.Revision)
	order, compareErr := runtimeenv.CompareNativeVersions(oldVersion, old.PackageRevision, next.ProductVersion, next.PackageRevision)
	plan := updatePlan{current: old, target: next, sameVersion: compareErr == nil && order == 0}
	if plan.sameVersion && old.SiteProfile == next.SiteProfile {
		return plan, errPackageAlreadyInstalled
	}
	for _, name := range []string{"Start.exe", "backend/backend.exe", "postgres/bin/pg_ctl.exe"} {
		if _, err := os.Stat(filepath.Join(program, name)); err != nil {
			return updatePlan{}, fmt.Errorf(setupText("The existing installation is missing %s", "已有安装缺少 %s"), name)
		}
	}
	for _, f := range archive.File {
		name := filepath.FromSlash(f.Name)
		if !filepath.IsLocal(name) {
			return updatePlan{}, errors.New(setupText("Unsafe path in the installation package", "安装包路径不安全"))
		}
		top := strings.ToLower(strings.Split(strings.ReplaceAll(name, `\`, "/"), "/")[0])
		if top == "data" || top == "state" || top == "logs" || strings.HasPrefix(top, ".") || top == "stop.request" {
			return updatePlan{}, errors.New(setupText("The update package contains runtime data", "安装包混入运行数据，拒绝升级"))
		}
	}
	return plan, nil
}
func saveUpdate(r updateRecord) error {
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	path := updateJournal(r.Root)
	if err := nativeinstall.SafePath(path); err != nil {
		return err
	}
	f, err := os.CreateTemp(r.Root, ".tier0-update-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
func treeSize(root string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := nativeinstall.SafePath(path); err != nil {
			return err
		}
		if !d.IsDir() {
			st, err := d.Info()
			if err != nil {
				return err
			}
			total += uint64(st.Size())
		}
		return nil
	})
	return total, err
}
func copyUpdateTree(ctx context.Context, src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := nativeinstall.SafePath(path); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0700)
		}
		if err := os.MkdirAll(filepath.Dir(out), 0700); err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		file, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(file, in)
		if err == nil {
			err = file.Sync()
		}
		closeErr := file.Close()
		if err != nil {
			return err
		}
		return closeErr
	})
}

// Process exit and antivirus file-handle release can lag the service stop.
// Retry only transient Windows sharing/access failures; never delete a target.
func renameUpdateDirectory(from, to string) error {
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := os.Rename(from, to)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || (!errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION)) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func updateInstallation(ctx context.Context, target string, allowSiteSwitch bool, report reporter) (resultErr error) {
	if runtimeenv.IsEdge() {
		root, err := filepath.Abs(target)
		if err != nil {
			return err
		}
		archive, _, err := archiveInfo()
		if err != nil {
			return err
		}
		manifest, err := readEmbeddedManifest(archive)
		if err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		f, err := os.Open(exe)
		if err != nil {
			return err
		}
		hash := sha256.New()
		_, err = io.Copy(hash, f)
		err = errors.Join(err, f.Close())
		if err != nil {
			return err
		}
		digest := hex.EncodeToString(hash.Sum(nil))
		if handled, err := recoverProgramUpdate(root, report); handled {
			if err != nil {
				return err
			}
			t, err := nativeupgrade.ReadTransaction(nativeinstall.InstanceDir(root))
			if err != nil {
				return err
			}
			if t.Request.TargetVersion != manifest.ProductVersion || t.Request.TargetRevision != manifest.PackageRevision || t.Request.TargetDigest != digest {
				return errors.New("UPGRADE_BUSY")
			}
			return waitProgramUpdate(ctx, nativeinstall.InstanceDir(root), t.Request, report)
		}
		if _, err = updatePreflight(root); err != nil {
			return err
		}
		return bootstrapProgramUpdate(ctx, root, manifest, digest, allowSiteSwitch, report)
	}
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	unlock, err := nativeinstall.Lock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err = updatePreflight(root); err != nil {
		return err
	}
	program, instance := nativeinstall.ProgramDir(root), nativeinstall.InstanceDir(root)
	size, err := treeSize(instance)
	if err != nil {
		return err
	}
	archive, unpacked, err := archiveInfo()
	if err != nil {
		return err
	}
	path, _ := windows.UTF16PtrFromString(root)
	var free uint64
	if err = windows.GetDiskFreeSpaceEx(path, &free, nil, nil); err != nil {
		return err
	}
	if free < size+unpacked+(256<<20) {
		return errors.New(setupText("Insufficient disk space. The new program, a full data copy, and 256 MiB of free space are required.", "磁盘空间不足：需要新程序、完整数据副本及 256 MiB 余量"))
	}
	r := updateRecord{Root: root, Stamp: time.Now().Format(updateStampLayout), Phase: "extracting"}
	backup := r.backupDir()
	if err = nativeinstall.SafePath(backup); err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(backup), 0700); err != nil {
		return err
	}
	if err = os.Mkdir(backup, 0700); err != nil {
		return err
	}
	stage := filepath.Join(backup, "new-program")
	if err = saveUpdate(r); err != nil {
		return err
	}
	// The journal distinguishes a partial snapshot from a complete one.
	defer func() {
		if resultErr != nil {
			if r.Phase == "complete" {
				resultErr = fmt.Errorf(setupText("The update passed verification, but its transaction record could not be removed. Run the installer again to clean up: %w", "更新已经通过检查，但事务记录清理失败；重新运行安装器即可清理：%w"), resultErr)
				return
			}
			report(installState{phase: "restoring", message: setupText("Update failed. Restoring the previous installation.", "更新未完成，正在恢复原安装"), details: resultErr.Error()})
			if e := restoreUpdate(r, func(s installState) {
				s.phase = "restoring"
				s.message = setupText("Restoring the previous installation · ", "正在恢复原安装 · ") + s.message
				report(s)
			}); e != nil {
				resultErr = fmt.Errorf(setupText("%w. Automatic recovery failed: %v. Run the installer again to recover. Record: %s", "%w；自动恢复未完成：%v；请重新运行安装器恢复，记录：%s"), resultErr, e, updateJournal(root))
			} else {
				resultErr = fmt.Errorf(setupText("%w. The previous installation was restored.", "%w；已恢复原安装"), resultErr)
			}
		}
	}()
	if err = extractProgram(ctx, archive, unpacked, stage, false, report); err != nil {
		return err
	}
	r.Phase = "stopping"
	if err = saveUpdate(r); err != nil {
		return err
	}
	report(installState{phase: "stopping", message: setupText("Waiting for services and PostgreSQL to stop", "正在等待服务和 PostgreSQL 停止"), position: 480, details: setupText("The program will be replaced after services stop. If stopping times out, the previous installation is retained.", "服务退出后才会替换程序。如果等待超时，将保留原安装。")})
	if err = nativeinstall.Stop(root); err != nil {
		return err
	}
	report(installState{phase: "backing-up", message: setupText("Backing up the database and configuration", "正在备份数据库和配置"), position: 520, details: setupText("Full backup location: ", "完整备份将保留在：") + backup})
	if err = copyUpdateTree(ctx, instance, filepath.Join(backup, "instance")); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	r.Phase = "switching"
	if err = saveUpdate(r); err != nil {
		return err
	}
	report(installState{phase: "switching", message: setupText("Replacing the program and retaining the previous installation backup", "正在替换程序并保留原安装备份"), position: 650, details: backup})
	if err = renameUpdateDirectory(program, filepath.Join(backup, "program")); err != nil {
		return err
	}
	if err = renameUpdateDirectory(stage, program); err != nil {
		return err
	}
	r.Phase = "verifying"
	if err = saveUpdate(r); err != nil {
		return err
	}
	if err = nativeinstall.RemoveMarker(root); err != nil {
		return err
	}
	if err = startInstalled(ctx, root, false, func(s installState) {
		s.position = 700 + (s.position-500)*280/450
		report(s)
	}); err != nil {
		return err
	}
	if err = nativeinstall.Register(root); err != nil {
		return err
	}
	complete := r
	complete.Phase = "complete"
	if err = saveUpdate(complete); err != nil {
		return err
	}
	r = complete
	if err = os.Remove(updateJournal(root)); err != nil {
		return err
	}
	report(installState{phase: "done", message: setupText("Update complete. Data and device identity were retained.", "更新完成，数据和节点身份已保留"), position: 1000, details: setupText("Pre-update backup: ", "升级前完整备份：") + backup})
	return nil
}

// New Setup owns desktop updates for both earlier and modern Windows layouts.
// It never delegates acceptance to an installed old launcher.
func bootstrapProgramUpdate(ctx context.Context, root string, target nativeManifest, digest string, allowSiteSwitch bool, report reporter) (resultErr error) {
	unlock, err := nativeinstall.Lock(root)
	if err != nil {
		return err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	plan, err := updatePreflight(root)
	if err != nil {
		return err
	}
	site := plan.current.SiteProfile
	if site == "" {
		site = nativedesktop.LegacySiteProfile
	}
	switchSite := ""
	if site != target.SiteProfile {
		if !allowSiteSwitch || target.SiteProfile == "" {
			return errors.New("UPGRADE_BOOTSTRAP_SITE_MISMATCH")
		}
		switchSite = target.SiteProfile
	}
	instance, program := nativeinstall.InstanceDir(root), nativeinstall.ProgramDir(root)
	pg, err := os.ReadFile(filepath.Join(instance, "data", "postgres", "PG_VERSION"))
	if err != nil || strings.TrimSpace(string(pg)) != "17" {
		return errors.New("UPGRADE_DATABASE_CONTRACT_MISMATCH")
	}
	if _, err = os.Lstat(filepath.Join(instance, "state", "upgrade-pending.json")); !os.IsNotExist(err) {
		return errors.New("UPGRADE_INSTALLATION_INCOMPLETE")
	}
	// Windows normally has no install ledger. If present, require exact current
	// identity before any acceptance; do not guess or silently rewrite it.
	if raw, e := os.ReadFile(filepath.Join(instance, "state", "install-state.json")); e == nil {
		var ledger nativeManifest
		if json.Unmarshal(raw, &ledger) != nil || ledger.ProductVersion != plan.current.ProductVersion || ledger.PackageRevision != plan.current.PackageRevision || ledger.Revision != plan.current.Revision || ledger.SiteProfile != plan.current.SiteProfile || ledger.Distribution != plan.current.Distribution {
			return errors.New("UPGRADE_INSTALL_STATE_MISMATCH")
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	transactionUnlock, err := nativeupgrade.LockTransaction(instance)
	if err != nil {
		return errors.New("UPGRADE_BUSY")
	}
	defer func() {
		if transactionUnlock != nil {
			transactionUnlock()
		}
	}()
	packageFile, err := os.Executable()
	if err != nil {
		return err
	}
	request := fleetprotocol.UpgradeStartRequest{OperationID: uuid.NewString(), TargetVersion: target.ProductVersion, TargetRevision: target.PackageRevision, TargetDigest: digest}
	report(installState{phase: "verifying", message: setupText("Verifying the official Windows program upgrade", "正在核验官方 Windows 程序升级与完整性"), position: 80})
	prepared, err := nativeupgrade.PrepareWindowsSetupUpgradeAt(ctx, program, request, packageFile, switchSite)
	if err != nil {
		return err
	}
	var bootstrapPredecessor *nativeupgrade.PreparedUpgrade
	previousBootstrapDigest := ""
	bootstrap := filepath.Join(root, "Tier0.exe")
	if old, e := nativeupgrade.ReadTransaction(instance); e == nil && old.DataRoot == instance && old.ControlRoot == instance && old.ProgramRoot == program {
		for _, proof := range []*nativeupgrade.PreparedUpgrade{old.Prepared, old.PreviousInventory} {
			if proof != nil && nativeupgrade.ValidateBootstrapExecutable(proof, bootstrap) == nil {
				bootstrapPredecessor = proof
				break
			}
		}
		if bootstrapPredecessor == nil && old.VerifyPreviousSlot() == nil {
			previousBootstrapDigest, _ = matchingBootstrapDigest(filepath.Join(old.PreviousDir(), "Start.exe"), bootstrap)
		}
		if bootstrapPredecessor == nil && previousBootstrapDigest == "" && old.ValidateRememberedWindowsBootstrap() == nil {
			previousBootstrapDigest, _ = bootstrapFileDigest(bootstrap)
		}
	}
	t, err := nativeupgrade.NewTransaction(instance, program, request, prepared.Current, prepared.Target)
	if err != nil {
		return err
	}
	workerStarted := false
	defer func() {
		if resultErr != nil && !workerStarted {
			_ = t.SetPhase("failed", "bootstrap", "UPGRADE_BOOTSTRAP_FAILED")
		}
	}()
	archive, total, err := archiveInfo()
	if err != nil {
		return err
	}
	// The running Setup's complete bytes/size match the fixed official release
	// artifact. Extract its embedded archive without a second package download.
	if err = extractProgram(ctx, archive, total, t.StageDir(), false, report); err != nil {
		return err
	}
	if err = nativeupgrade.ValidatePreparedPayload(prepared, t.StageDir()); err != nil {
		return err
	}
	prepared.TargetManifest, err = os.ReadFile(filepath.Join(t.StageDir(), "package.json"))
	if err != nil {
		return err
	}
	if err = t.BindPrepared(prepared); err != nil {
		return err
	}
	if bootstrapPredecessor != nil {
		t.PreviousInventory = bootstrapPredecessor
		if err = t.SetPhase("running", "prepared", ""); err != nil {
			return err
		}
	}
	if _, e := os.Lstat(bootstrap); os.IsNotExist(e) {
		if err = copyBootstrapFile(filepath.Join(t.StageDir(), "Start.exe"), bootstrap); err != nil {
			return err
		}
	} else if e != nil {
		return e
	} else if nativeupgrade.ValidateBootstrapExecutable(prepared, bootstrap) != nil {
		currentDigest := previousBootstrapDigest
		if bootstrapPredecessor == nil {
			if currentDigest == "" {
				if err = t.VerifyPreviousProgram(); err != nil {
					return err
				}
				currentDigest, err = matchingBootstrapDigest(filepath.Join(program, "Start.exe"), bootstrap)
				if err != nil {
					return err
				}
			}
		}
		if err = publishBootstrapFileWithDigest(filepath.Join(t.StageDir(), "Start.exe"), bootstrap, bootstrapPredecessor, currentDigest); err != nil {
			return err
		}
	}
	if err = nativeupgrade.ValidateBootstrapExecutable(prepared, bootstrap); err != nil {
		return err
	}
	if err = t.RememberWindowsBootstrap(); err != nil {
		return err
	}
	if err = os.MkdirAll(t.WorkerDir(), 0700); err != nil {
		return err
	}
	worker := filepath.Join(t.WorkerDir(), "upgrade-worker.exe")
	if err = copyBootstrapFile(filepath.Join(t.StageDir(), "Start.exe"), worker); err != nil {
		return err
	}
	if err = nativeupgrade.ValidateBootstrapExecutable(prepared, worker); err != nil {
		return err
	}
	// The detached new worker acquires this same installation lock itself. Keep
	// the journal lock until it starts, but release the mutation mutex first.
	unlock()
	unlock = nil
	if err = startBootstrapCommand(exec.Command(worker, "--program-upgrade-worker", instance), instance); err != nil {
		return err
	}
	workerStarted = true
	transactionUnlock()
	transactionUnlock = nil
	return waitProgramUpdate(ctx, instance, request, report)
}

func copyBootstrapFile(source, target string) error {
	return publishBootstrapFile(source, target, nil)
}

func publishBootstrapFile(source, target string, predecessor *nativeupgrade.PreparedUpgrade) error {
	return publishBootstrapFileWithDigest(source, target, predecessor, "")
}

func publishBootstrapFileWithDigest(source, target string, predecessor *nativeupgrade.PreparedUpgrade, currentDigest string) error {
	if err := nativeinstall.SafePath(source); err != nil {
		return err
	}
	if err := nativeinstall.SafePath(target); err != nil {
		return err
	}
	s, err := os.Open(source)
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err = os.Lstat(target); !os.IsNotExist(err) && predecessor == nil && currentDigest == "" {
		return errors.New("UPGRADE_BOOTSTRAP_DESTINATION_EXISTS")
	}
	if predecessor != nil {
		if err = nativeupgrade.ValidateBootstrapExecutable(predecessor, target); err != nil {
			return err
		}
	} else if currentDigest != "" {
		if digest, err := bootstrapFileDigest(target); err != nil || digest != currentDigest {
			return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
		}
	}
	f, err := os.CreateTemp(filepath.Dir(target), ".bootstrap-copy-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, s)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	from, err := windows.UTF16PtrFromString(f.Name())
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	var flags uint32
	if predecessor != nil {
		if err = nativeupgrade.ValidateBootstrapExecutable(predecessor, target); err != nil {
			return err
		}
		flags = windows.MOVEFILE_REPLACE_EXISTING
	} else if currentDigest != "" {
		if digest, err := bootstrapFileDigest(target); err != nil || digest != currentDigest {
			return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
		}
		flags = windows.MOVEFILE_REPLACE_EXISTING
	}
	return windows.MoveFileEx(from, to, flags)
}

func bootstrapFileDigest(path string) (string, error) {
	if err := nativeinstall.SafePath(path); err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, err = io.Copy(hash, f)
	err = errors.Join(err, f.Close())
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// The caller first verifies the complete current (or retained previous) tree.
// Equality here authorizes replacing only that known installation's recovery copy.
func matchingBootstrapDigest(knownStart, bootstrap string) (string, error) {
	known, err := bootstrapFileDigest(knownStart)
	if err != nil {
		return "", err
	}
	actual, err := bootstrapFileDigest(bootstrap)
	if err != nil || known != actual {
		return "", errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	return known, nil
}

func waitProgramUpdate(ctx context.Context, instance string, request fleetprotocol.UpgradeStartRequest, report reporter) error {
	ctx, cancel := context.WithTimeout(ctx, 65*time.Minute)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	lastPhase := ""
	for {
		op, err := nativeupgrade.ReadOperation(instance, request)
		if err != nil {
			return err
		}
		if op.OperationID != request.OperationID {
			return errors.New("UPGRADE_OPERATION_CONFLICT")
		}
		expected := fleetprotocol.UpgradeVersion{Version: request.TargetVersion, Revision: request.TargetRevision, Digest: request.TargetDigest}
		if op.Target == nil || *op.Target != expected {
			return errors.New("UPGRADE_TARGET_CHANGED")
		}
		switch op.State {
		case "succeeded":
			if op.ObservedVersion == nil || *op.ObservedVersion != expected {
				return errors.New("UPGRADE_RESULT_INVALID")
			}
			report(installState{phase: "done", position: 1000, message: setupText("Program upgrade verified.", "程序升级已验证。")})
			return nil
		case "rolledBack":
			if op.Current == nil || op.ObservedVersion == nil || *op.ObservedVersion != *op.Current {
				return errors.New("UPGRADE_RESULT_INVALID")
			}
			return fmt.Errorf(setupText("Upgrade failed; the previous program was restored (%s).", "升级失败，已恢复原程序（%s）。"), op.ErrorCode)
		case "failed":
			return fmt.Errorf("UPGRADE_FAILED: %s", op.ErrorCode)
		case "running", "queued":
		default:
			return errors.New("UPGRADE_RESULT_INVALID")
		}
		if op.Phase != lastPhase {
			lastPhase = op.Phase
			position := 500
			if op.Phase == "verifying" {
				position = 700
			}
			if op.Phase == "rollingBack" || op.Phase == "rollbackVerifying" {
				position = 850
			}
			report(installState{phase: op.Phase, position: position, message: setupText("Updating and verifying services", "正在更新并验证服务"), details: op.Phase})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func startBootstrapCommand(command *exec.Cmd, instance string) error {
	log, err := os.OpenFile(filepath.Join(instance, "logs", "program-upgrade.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	command.Stdout, command.Stderr = log, log
	if command.Dir == "" && filepath.IsAbs(command.Path) {
		// The worker must not keep the replaceable program directory open
		// through a working directory inherited from the installer.
		command.Dir = filepath.Dir(command.Path)
	}
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	if err = command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}

func recoverProgramUpdate(root string, report reporter) (bool, error) {
	t, err := nativeupgrade.ReadTransaction(nativeinstall.InstanceDir(root))
	if os.IsNotExist(err) || (err == nil && !t.Active()) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if err = nativeinstall.CheckRoot(root); err != nil {
		return true, err
	}
	if t.DataRoot != nativeinstall.InstanceDir(root) || t.ProgramRoot != nativeinstall.ProgramDir(root) || t.ControlRoot != t.DataRoot {
		return true, errors.New("UPGRADE_JOURNAL_MISMATCH")
	}
	bootstrap := filepath.Join(root, "Tier0.exe")
	if _, missing := os.Lstat(bootstrap); os.IsNotExist(missing) && (t.Status.Phase == "preparing" || t.Status.Phase == "prepared") {
		return true, cancelUnstartedProgramUpdate(root, t.Request.OperationID)
	}
	if t.Prepared != nil && t.Prepared.Pair.From.ProgramInventoryDigest != "" {
		if err = nativeupgrade.ValidateBootstrapExecutable(t.Prepared, bootstrap); err != nil {
			if t.Status.Phase != "prepared" {
				return true, err
			}
			if nativeupgrade.ValidateBootstrapExecutable(t.PreviousInventory, bootstrap) != nil && t.ValidateRememberedWindowsBootstrap() != nil {
				if verifyErr := t.VerifyPreviousProgram(); verifyErr != nil {
					return true, verifyErr
				}
				if _, matchErr := matchingBootstrapDigest(filepath.Join(t.ProgramRoot, "Start.exe"), bootstrap); matchErr != nil {
					return true, matchErr
				}
			}
			return true, cancelUnstartedProgramUpdate(root, t.Request.OperationID)
		}
	} else if t.Prepared == nil {
		// Power loss before acceptance/staging cannot have moved the old program.
		if t.Status.Phase != "preparing" {
			return true, errors.New("UPGRADE_RECOVERY_REQUIRED")
		}
		return true, cancelUnstartedProgramUpdate(root, t.Request.OperationID)
	} else {
		if e := nativeinstall.SafePath(bootstrap); e != nil {
			return true, e
		}
		id, e := runtimeenv.ReadArtifactIdentity(bootstrap)
		if e != nil || id != runtimeenv.Identity() {
			return true, errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
		}
	}
	if err = nativeinstall.SafePath(bootstrap); err != nil {
		return true, err
	}
	err = startBootstrapCommand(exec.Command(bootstrap, "--no-browser"), t.DataRoot)
	if err == nil {
		report(installState{phase: "recovering", position: 500, message: setupText("Recovering the original installation.", "正在恢复原安装目录。")})
	}
	return true, err
}

func cancelUnstartedProgramUpdate(root, operationID string) error {
	maintenanceUnlock, err := nativeinstall.Lock(root)
	if err != nil {
		return err
	}
	defer maintenanceUnlock()
	instance := nativeinstall.InstanceDir(root)
	transactionUnlock, err := nativeupgrade.LockTransaction(instance)
	if err != nil {
		return errors.New("UPGRADE_BUSY")
	}
	defer transactionUnlock()
	// Re-read after both locks. A finished worker or concurrent Setup must not
	// have its newer journal overwritten by a stale recovery snapshot.
	t, err := nativeupgrade.ReadTransaction(instance)
	if err != nil {
		return err
	}
	if t.Request.OperationID != operationID || t.DataRoot != instance || t.ProgramRoot != nativeinstall.ProgramDir(root) {
		return errors.New("UPGRADE_JOURNAL_MISMATCH")
	}
	if !t.Active() {
		return nil
	}
	if t.Status.Phase != "preparing" && t.Status.Phase != "prepared" {
		return errors.New("UPGRADE_RECOVERY_REQUIRED")
	}
	if t.Prepared != nil {
		if err = t.VerifyPreviousProgram(); err != nil {
			return err
		}
	} else if !t.MatchesPreviousProgram(t.ProgramRoot) {
		return errors.New("UPGRADE_PREVIOUS_PROGRAM_CHANGED")
	}
	return t.Recover()
}
func restoreUpdate(r updateRecord, report reporter) error {
	if r.Phase == "extracting" {
		return os.Remove(updateJournal(r.Root))
	}
	instance := nativeinstall.InstanceDir(r.Root)
	if _, err := os.Stat(instance); err == nil {
		if err = nativeinstall.Stop(r.Root); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) || r.Phase != "restoring" {
		return err
	}
	if r.Phase != "stopping" {
		backup := r.backupDir()
		r.Phase = "restoring"
		if err := saveUpdate(r); err != nil {
			return err
		}
		if err := restoreDirectory(nativeinstall.ProgramDir(r.Root), backup, "program"); err != nil {
			return err
		}
		if err := restoreDirectory(instance, backup, "instance"); err != nil {
			return err
		}
	}
	if err := nativeinstall.RemoveMarker(r.Root); err != nil {
		return err
	}
	if err := startInstalled(context.Background(), r.Root, false, report); err != nil {
		return err
	}
	if err := nativeinstall.Register(r.Root); err != nil {
		return err
	}
	return os.Remove(updateJournal(r.Root))
}

// Recovery can resume after either rename. A consumed snapshot means that
// its original directory is already in place, or the program never moved.
func restoreDirectory(live, backup, name string) error {
	snapshot := filepath.Join(backup, name)
	failed := filepath.Join(backup, "failed-"+name)
	for _, path := range []string{live, snapshot, failed} {
		if err := nativeinstall.SafePath(path); err != nil {
			return err
		}
	}
	if _, err := os.Stat(snapshot); os.IsNotExist(err) {
		_, err = os.Stat(live)
		return err
	} else if err != nil {
		return err
	}
	if _, err := os.Stat(live); err == nil {
		if err := renameUpdateDirectory(live, failed); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return renameUpdateDirectory(snapshot, live)
}
func recoverUpdate(target string, report reporter) error {
	if runtimeenv.IsEdge() {
		root, err := filepath.Abs(target)
		if err != nil {
			return err
		}
		if handled, err := recoverProgramUpdate(root, report); handled {
			return err
		}
	}
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if err = nativeinstall.CheckRoot(root); err != nil {
		return err
	}
	unlock, err := nativeinstall.Lock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if err = nativeinstall.SafePath(updateJournal(root)); err != nil {
		return err
	}
	raw, err := os.ReadFile(updateJournal(root))
	if err != nil {
		return err
	}
	var r updateRecord
	if err = json.Unmarshal(raw, &r); err != nil {
		return err
	}
	if !strings.EqualFold(r.Root, root) {
		return errors.New(setupText("Installation folder does not match the recovery record", "恢复记录的安装目录不匹配"))
	}
	switch r.Phase {
	case "extracting", "stopping", "switching", "verifying", "restoring", "complete":
	default:
		return errors.New(setupText("Unknown update phase. All folders have been retained for diagnosis.", "无法识别更新阶段，保留所有目录以供诊断"))
	}
	if stamp, err := time.Parse(updateStampLayout, r.Stamp); err != nil || stamp.Format(updateStampLayout) != r.Stamp {
		return errors.New(setupText("Unsafe path in the recovery record", "恢复记录路径不安全"))
	}
	if err = nativeinstall.SafePath(r.backupDir()); err != nil {
		return err
	}
	if r.Phase == "complete" {
		return os.Remove(updateJournal(root))
	}
	return restoreUpdate(r, report)
}

func checkDataCompatibility(root string, old, next nativeManifest) error {
	if old.Distribution.DataCompatibility.Format != 0 && old.Distribution.DataCompatibility != next.Distribution.DataCompatibility {
		return errors.New("incompatible package data contract")
	}
	if old.PackageVersion != "" && old.PackageVersion == next.PackageVersion && old.PackageRevision == next.PackageRevision && old.Revision != next.Revision {
		return errors.New(setupText("The same package version was built from a different source revision", "同一安装包版本对应不同源码，拒绝更新"))
	}
	if old.ProductVersion != "" {
		comparison, e := runtimeenv.CompareNativeVersions(runtimeenv.NormalizeUnpublishedVersion(old.ProductVersion, old.Revision), old.PackageRevision, next.ProductVersion, next.PackageRevision)
		if e != nil || comparison > 0 {
			return errors.New(setupText("To downgrade, restore from a compatible backup.", "业务版本降级不受支持，请通过兼容备份恢复"))
		}
	}
	pgMajor := func(m nativeManifest) string {
		for _, d := range m.Dependencies {
			if d.Name == "postgresql.zip" {
				return strings.Split(d.Version, ".")[0]
			}
		}
		return ""
	}
	if pgMajor(old) == "" || pgMajor(old) != pgMajor(next) {
		return errors.New(setupText("Changing the PostgreSQL major version requires a separate migration", "PostgreSQL 主版本不同，需要专门迁移"))
	}
	if raw, err := os.ReadFile(filepath.Join(nativeinstall.InstanceDir(root), "data", "postgres", "PG_VERSION")); err == nil && strings.TrimSpace(string(raw)) != pgMajor(next) {
		return errors.New(setupText("The existing PostgreSQL major version does not match the installer", "现有数据库主版本与安装包不匹配"))
	}
	return nil
}
