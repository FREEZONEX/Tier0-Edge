//go:build darwin || linux

package main

import (
	"backend/internal/fleetprotocol"
	"backend/internal/nativeui"
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// 与 macOS 面板约定的退出状态，提示已确认的更新目标发生变化。
const updateTargetChangedExitCode = 3
const updateCanceledExitCode = 5

var errUpdateTargetChanged = errors.New("confirmed release is no longer available; check for updates again")

func handleNativeUpdate() bool {
	if len(os.Args) < 2 || (os.Args[1] != "--check-update" && os.Args[1] != "--install-update") {
		return false
	}
	err := nativeUpdate(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errUpdateTargetChanged) {
			os.Exit(updateTargetChangedExitCode)
		}
		if errors.Is(err, context.Canceled) {
			os.Exit(updateCanceledExitCode)
		}
		os.Exit(1)
	}
	return true
}

func nativeUpdate(args []string) error {
	ctx := context.Background()
	check := args[0] == "--check-update"
	if check {
		if len(args) > 2 {
			return errors.New("usage: --check-update [DATA_DIR]")
		}
	} else {
		if len(args) != 4 {
			return errors.New("usage: --install-update VERSION REVISION DATA_DIR")
		}
		if runtime.GOOS == "linux" && os.Geteuid() != 0 {
			return errors.New("run sudo tier0 upgrade to update the system service")
		}
	}
	if !check && runtime.GOOS == "darwin" && os.Getenv("TIER0_NATIVE_UPDATE_CANCEL") == "1" {
		// The signal only interrupts fetching or verifying the download. Keep
		// consuming it through apply so a late UI click cannot interrupt a swap.
		var stop func()
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt)
		defer stop()
		reportMacUpdateProgress(0)
	}
	release, err := nativeupgrade.Latest(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if check {
		return json.NewEncoder(os.Stdout).Encode(release)
	}
	if release == nil || args[1] != release.Version || args[2] != strconv.FormatUint(uint64(release.Revision), 10) {
		return errUpdateTargetChanged
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	program := filepath.Dir(exe)
	if runtimeenv.IsEdge() {
		op, err := localUpgradeRequest(ctx, args[3], program, *release)
		if err != nil {
			return err
		}
		target := fleetprotocol.UpgradeVersion{Version: release.Version, Revision: release.Revision, Digest: release.Digest}
		return waitForNativeProgramUpgrade(context.WithoutCancel(ctx), args[3], op.OperationID, target)
	}
	stagingParent := ""
	if runtime.GOOS == "linux" {
		stagingParent = filepath.Dir(program)
	}
	staging, err := os.MkdirTemp(stagingParent, ".tier0-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	reportUpdate("upgrade_connecting")
	lastDownloadReport := time.Time{}
	file, err := release.Download(ctx, staging, func(p nativeupgrade.DownloadProgress) {
		if p.Verifying {
			reportUpdate("upgrade_verifying")
			reportMacUpdateProgress(540)
		} else if time.Since(lastDownloadReport) >= time.Second {
			lastDownloadReport = time.Now()
			reportUpdate("upgrade_downloading", float64(p.Bytes)/(1<<20), float64(release.Size)/(1<<20), 100*float64(p.Bytes)/float64(release.Size))
			reportMacUpdateProgress(10 + int(p.Bytes*520/release.Size))
		}
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	reportMacUpdateProgress(550)
	return applyNativeUpdate(program, args[3], file, staging, release.Version, release.Revision)
}

func waitForNativeProgramUpgrade(ctx context.Context, root, operationID string, target fleetprotocol.UpgradeVersion) error {
	ctx, cancel := context.WithTimeout(ctx, 65*time.Minute)
	defer cancel()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		op, err := platformUpgradeStatus(root, operationID)
		if err != nil {
			return err
		}
		if op.OperationID != operationID || op.Target == nil || *op.Target != target {
			return errors.New("UPGRADE_RESULT_INVALID")
		}
		switch op.State {
		case "succeeded":
			if op.ObservedVersion == nil || *op.ObservedVersion != target {
				return errors.New("UPGRADE_RESULT_INVALID")
			}
			reportMacUpdateProgress(1000)
			return nil
		case "rolledBack", "failed":
			return fmt.Errorf("program upgrade %s (%s)", op.State, op.ErrorCode)
		case "queued", "running":
		default:
			return errors.New("UPGRADE_RESULT_INVALID")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func reportUpdate(key string, args ...any) {
	message := fmt.Sprintf(nativeui.Text(os.Getenv("TIER0_NATIVE_UI_LANGUAGE"), key), args...)
	fmt.Fprintln(os.Stderr, "[upgrade]", message)
}

func reportMacUpdateProgress(position int) {
	if runtime.GOOS == "darwin" {
		fmt.Fprintln(os.Stderr, "[upgrade-progress]", position)
	}
}

func updateCommand(executable string, args ...string) error {
	cmd := exec.Command(executable, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func validateUpdatePayload(program, version string, revision uint32) (nativeRelease, error) {
	var next nativeRelease
	raw, err := os.ReadFile(filepath.Join(program, "package.json"))
	if err != nil {
		return next, err
	}
	if err = json.Unmarshal(raw, &next); err != nil {
		return next, err
	}
	if next.Distribution.Identity != runtimeenv.Identity() || runtimeenv.NativeBaseVersion(next.ProductVersion) != version || next.Revision != revision ||
		!runtimeenv.ValidPackageVersion(next.ProductVersion, next.PackageVersion) {
		return next, errors.New("package identity or version does not match confirmed release")
	}
	return next, verifyProgram(program, raw)
}

func preflightNativeUpdate(root string, release nativeRelease) error {
	return preflightNativeInstall(root, release, false)
}

func preflightNativeInstall(root string, release nativeRelease, allowReinstall bool) error {
	if _, err := os.Lstat(filepath.Join(root, "state", "upgrade-pending.json")); !os.IsNotExist(err) {
		return errors.New("resolve the pending installation or upgrade first")
	}
	raw, err := os.ReadFile(filepath.Join(root, "state", "install-state.json"))
	if err != nil {
		return err
	}
	var old nativeInstallState
	if err = json.Unmarshal(raw, &old); err != nil {
		return err
	}
	if old.Distribution.Identity != release.Distribution.Identity || old.DataFormat != release.DataFormat ||
		old.PostgresMajor != release.PostgresMajor || release.CreatedAt.IsZero() {
		return errors.New("installed instance is incompatible with this release")
	}
	pg, err := os.ReadFile(filepath.Join(root, "data", "postgres", "PG_VERSION"))
	if err != nil || strings.TrimSpace(string(pg)) != release.PostgresMajor {
		return errors.New("installed PostgreSQL major does not match the package")
	}
	err = checkNativeUpgradeVersion(old, release)
	if allowReinstall && errors.Is(err, errNativeRevisionInstalled) {
		return nil
	}
	return err
}
