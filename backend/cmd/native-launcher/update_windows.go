package main

import (
	"backend/internal/nativeinstall"
	"backend/internal/nativeui"
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

const (
	updateTargetChangedExitCode = 3
	updateFailureShownExitCode  = 4
)

var errUpdateTargetChanged = errors.New("confirmed release is no longer available")

// The worker owns the confirmation and runs outside the installation so the window survives
// stopping the current tray process and replacing the installed programs.
func launchWindowsUpdate(root, language string, release nativeupgrade.Release) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	staging, err := os.MkdirTemp("", "tier0-update-")
	if err != nil {
		return err
	}
	defer os.Remove(staging)
	worker := filepath.Join(staging, "update-worker.exe")
	manifest := filepath.Join(staging, "package.json")
	defer os.Remove(worker)
	defer os.Remove(manifest)
	for _, file := range []struct{ source, destination string }{
		{exe, worker},
		{filepath.Join(filepath.Dir(exe), "package.json"), manifest},
	} {
		raw, err := os.ReadFile(file.source)
		if err == nil {
			err = os.WriteFile(file.destination, raw, 0600)
		}
		if err != nil {
			return err
		}
	}
	cmd := exec.Command(worker, "--update-worker", root, language, release.Version, strconv.FormatUint(uint64(release.Revision), 10), release.Digest)
	cmd.Dir = staging
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	if err := cmd.Run(); err != nil {
		var child *exec.ExitError
		if errors.As(err, &child) {
			switch child.ExitCode() {
			case updateTargetChangedExitCode:
				return errUpdateTargetChanged
			case updateFailureShownExitCode:
				return nil
			}
		}
		return err
	}
	return nil
}

func productUpdateTitle(language string) string {
	return runtimeenv.ProductName() + " · " + nativeui.Text(language, "update_window_title")
}

func runWindowsUpdateWorker(root, language, version, revision, digest string) int {
	t := func(key string) string { return nativeui.Text(language, key) }
	exe, err := os.Executable()
	if err != nil {
		nativeui.LifecycleError(nil, productUpdateTitle(language), t("upgrade_failed"), err.Error(), t("ok"))
		return updateFailureShownExitCode
	}
	staging := filepath.Dir(exe)
	current := nativeui.ManagerStatus(nativeinstall.InstanceDir(root), staging, runtimeenv.ProductName(), nativeui.NewProgress(), language)
	targetRevision, err := strconv.ParseUint(revision, 10, 32)
	if err != nil {
		nativeui.LifecycleError(nil, productUpdateTitle(language), t("upgrade_failed"), err.Error(), t("ok"))
		return updateFailureShownExitCode
	}
	dialog := nativeui.UpgradeConfirmation{
		Title: productUpdateTitle(language), Heading: t("update_heading"), Detail: t("update_confirm_detail"),
		CurrentLabel: t("update_current_version"), TargetLabel: t("update_target_version"), Action: t("update_action"),
		Current: nativeui.Version{Number: current.Version, Revision: current.Revision},
		Target:  nativeui.Version{Number: version, Revision: uint32(targetRevision)},
	}
	download := nativeui.DownloadUpdateScreen(language)
	install := nativeui.InstallUpdateScreen(language)
	_, err = nativeui.RunConfirmedUpgrade(nil, dialog, download, &install, func(ctx context.Context, progress func(int), beginInstall func() bool) error {
		release, err := nativeupgrade.Latest(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if release == nil || release.Version != version || release.Revision != uint32(targetRevision) || release.Digest != digest {
			return errUpdateTargetChanged
		}
		file, err := release.Download(ctx, staging, func(p nativeupgrade.DownloadProgress) {
			if p.Verifying {
				progress(996)
			} else {
				progress(int(p.Bytes * 990 / release.Size))
			}
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		defer os.Remove(file)
		if !beginInstall() {
			return context.Canceled
		}
		return applyWindowsUpdate(root, file, progress, *release)
	})
	if errors.Is(err, context.Canceled) {
		return 0
	}
	if errors.Is(err, errUpdateTargetChanged) {
		return updateTargetChangedExitCode
	}
	if err != nil {
		nativeui.LifecycleError(nil, productUpdateTitle(language), t("upgrade_failed"), err.Error(), t("ok"))
		return updateFailureShownExitCode
	}
	return 0
}

func applyWindowsUpdate(root, file string, progress func(int), confirmed nativeupgrade.Release) error {
	if err := nativeinstall.SafePath(file); err != nil {
		return err
	}
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() != confirmed.Size {
		return errors.New("UPGRADE_PACKAGE_INVALID")
	}
	artifact, err := os.Open(file)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(hash, artifact)
	err = errors.Join(err, artifact.Close())
	if err != nil || hex.EncodeToString(hash.Sum(nil)) != confirmed.Digest {
		return errors.New("UPGRADE_PACKAGE_INVALID")
	}
	staging := filepath.Dir(file)
	logPath := filepath.Join(staging, "upgrade.log")
	log, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(file, "--target", root, "--upgrade")
	cmd.Dir = staging
	cmd.Env = append(os.Environ(), "TIER0_NATIVE_UPDATE_NOTIFY=0", "TIER0_NATIVE_UPDATE_PROGRESS=1")
	cmd.Stderr = log
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	lines := bufio.NewScanner(io.TeeReader(out, log))
	for lines.Scan() {
		if raw, ok := strings.CutPrefix(lines.Text(), nativeui.UpdateProgressPrefix); ok {
			if value, err := strconv.Atoi(raw); err == nil && value >= 0 && value <= 1000 {
				progress(value)
			}
		}
	}
	if lines.Err() != nil {
		_, _ = io.Copy(log, out)
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%w\n%s", err, logPath)
	}
	return nil
}
