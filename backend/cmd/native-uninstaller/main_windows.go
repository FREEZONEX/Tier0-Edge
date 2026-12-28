package main

import (
	"backend/internal/nativedesktop"
	"backend/internal/nativeinstall"
	"backend/internal/nativeui"
	"backend/internal/runtimeenv"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/windows"
)

func uninstallText(english, chinese string) string {
	if !runtimeenv.IsEdge() {
		return chinese
	}
	return nativeui.Localized(nativeui.DefaultLanguage(), english, chinese)
}

func main() {
	if runtimeenv.IdentityQuery() {
		return
	}
	yes := flag.Bool("yes", false, "uninstall without confirmation; retain all user data")
	purge := flag.Bool("purge-data", false, "also delete the instance database, App data, configuration and identity")
	worker := flag.Bool("worker", false, "internal detached uninstall worker")
	target := flag.String("target", "", "internal installation path")
	parent := flag.Uint("parent", 0, "internal parent process")
	flag.Parse()
	exe, err := os.Executable()
	if err != nil {
		fail(err, *yes)
	}
	root := *target
	if *worker {
		if root == "" || *parent == 0 {
			fail(fmt.Errorf("worker requires an installation root and parent"), *yes)
		}
	} else if *target != "" || *parent != 0 {
		fail(fmt.Errorf("target/parent are internal worker options"), *yes)
	} else {
		root, err = nativeinstall.RootFromProgram(filepath.Dir(exe))
		if err != nil {
			fail(err, *yes)
		}
	}
	if err = nativeinstall.UninstallPreflight(root); err != nil {
		fail(err, *yes)
	}
	// The detached worker runs from a temporary directory. Read the locale
	// before uninstalling the program that owns the package manifest.
	if *worker && runtimeenv.IsEdge() {
		if site, e := nativedesktop.PackageSiteProfile(nativeinstall.ProgramDir(root)); e == nil {
			runtimeenv.BuildNativeSiteProfile = site
		}
	}
	if *yes && *purge {
		fail(fmt.Errorf("--purge-data requires interactive confirmation"), false)
	}
	if !*worker {
		if err = launchUninstallWorker(exe, root, *yes); err != nil {
			fail(err, *yes)
		}
		return
	}
	if h, e := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(*parent)); e == nil {
		state, waitErr := windows.WaitForSingleObject(h, 30000)
		windows.CloseHandle(h)
		if waitErr != nil || state != windows.WAIT_OBJECT_0 {
			fail(fmt.Errorf("waiting for uninstall launcher to exit"), *yes)
		}
	}
	if *yes {
		err = removeInstallation(root, false, false, nil)
	} else {
		err = uninstallWindow(root, func(purge bool, report func(int)) error {
			return removeInstallation(root, purge, true, report)
		})
	}
	if err != nil {
		fail(err, *yes)
	}
}

func launchUninstallWorker(exe, root string, quiet bool) error {
	// Windows locks the running executable. Start the worker before opening
	// the dialog so one process can own both the confirmation and progress.
	raw, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "tier0-uninstall-*.exe")
	if err != nil {
		return err
	}
	name := f.Name()
	_, writeErr := f.Write(raw)
	if err = errors.Join(writeErr, f.Close()); err != nil {
		_ = os.Remove(name)
		return err
	}
	args := []string{"--worker", "--target", root, "--parent", fmt.Sprint(os.Getpid())}
	if quiet {
		args = append(args, "--yes")
	}
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if err = cmd.Start(); err != nil {
		_ = os.Remove(name)
		return err
	}
	fmt.Printf("Uninstall started (PID %d): %s\n", cmd.Process.Pid, root)
	_ = cmd.Process.Release()
	return nil
}

func removeInstallation(root string, purge, interactive bool, report func(int)) error {
	var output io.Writer = os.Stdout
	var log *os.File
	if !purge {
		logPath := filepath.Join(nativeinstall.InstanceDir(root), "logs", "uninstall.log")
		if err := nativeinstall.SafePath(logPath); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
			return err
		}
		var err error
		log, err = os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer log.Close()
		output = log
	}
	if err := nativeinstall.UninstallWithProgress(root, purge, interactive, report); err != nil {
		if log != nil {
			fmt.Fprintln(log, err)
		}
		return err
	}
	if purge {
		fmt.Fprintln(output, "Uninstalled and deleted instance data:", root)
	} else {
		fmt.Fprintln(output, "Uninstalled; data retained:", root)
	}
	return nil
}

func uninstallWindow(root string, remove func(bool, func(int)) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	product := runtimeenv.ProductName()
	window, err := nativeui.NewLifecycleWindow(product+uninstallText(" · Uninstall", " · 卸载"), "Tier0NativeUninstall", nativeui.BISWidth, 440)
	if err != nil {
		return err
	}
	const contentWidth = nativeui.BISContent - 2
	const cancelID, uninstallID, deleteDataID = 2, 11, 10 // Keep the destructive action away from IDOK.
	window.BISHeading(uninstallText("Uninstall ", "卸载 ")+product+uninstallText("?", "？"), uninstallText("Uninstalling will stop services and disconnect this device.", "卸载将停止服务，并中断此设备的数据连接。"), 40)
	window.BISDivider(132, contentWidth)
	window.BISLabel(uninstallText("Installation path", "安装位置"), 40, 173, 120, 24, 14, false, nativeui.BISMuted)
	window.BISRightLabel(root, 168, 173, contentWidth-128, 24, 15, false)
	window.BISDivider(237, contentWidth)
	deleteData := window.BISCheckbox(uninstallText("Also delete local data", "同时删除本地数据"), deleteDataID, 40, 262, contentWidth, nativeui.BISRed)
	window.BISLabel(uninstallText("Data, configuration, logs, and backups will be deleted permanently.", "数据、配置、日志和备份将永久删除。"), 68, 290, 560, 24, 14, false, nativeui.BISMuted)
	window.BISDivider(346, contentWidth)
	window.BISButton(uninstallText("Cancel", "取消"), cancelID, 474, 371, 64, nativeui.White)
	window.BISButton(uninstallText("Uninstall", "卸载程序"), uninstallID, 546, 371, 92, nativeui.BISRed)
	var uninstallErr error
	window.OnCommand = func(id int) {
		switch id {
		case uninstallID:
			purge := deleteData.Checked()

			screen := nativeui.ProgressScreen{
				Heading: uninstallText("Uninstalling ", "正在卸载 ") + product, Detail: uninstallText("Stopping services and removing the application.", "正在停止服务并移除程序，请稍候。"),
				Stage: uninstallText("Removing the application", "正在移除程序"), Color: nativeui.BISRed,
			}
			if purge {
				screen.Detail = uninstallText("Stopping services and removing the application and local data.", "正在停止服务并移除程序和本地数据，请稍候。")
				screen.Stage = uninstallText("Removing the application and local data", "正在移除程序和本地数据")
			}
			window.ShowProgress(screen, func(report func(int)) error {
				return remove(purge, report)
			}, func(err error) {
				uninstallErr = err
				window.Destroy()
			})
		case cancelID:
			window.Destroy()
		}
	}
	window.Show()
	if err := window.Loop(); err != nil {
		return err
	}
	return uninstallErr
}

func fail(err error, quiet bool) {
	fmt.Fprintln(os.Stderr, err)
	if !quiet {
		nativeui.LifecycleError(nil, runtimeenv.ProductName()+uninstallText(" · Uninstall", " · 卸载"), uninstallText("Uninstall failed", "卸载未完成"), err.Error()+uninstallText("\r\nCheck the remaining files before retrying the uninstall.", "\r\n保留现场，请排查后重试卸载。"), uninstallText("OK", "确定"))
	}
	os.Exit(1)
}
