package main

import (
	"backend/internal/nativeinstall"
	"backend/internal/nativeui"
	"backend/internal/runtimeenv"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	if runtimeenv.IdentityQuery() {
		return
	}
	if handleProgramUpgradeWorker() || handleWindowsBootstrap() || handleLocalProgramUpgrade() {
		return
	}
	if len(os.Args) == 7 && os.Args[1] == "--update-worker" {
		if err := nativeinstall.RequireUnprivilegedUser(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(runWindowsUpdateWorker(os.Args[2], os.Args[3], os.Args[4], os.Args[5], os.Args[6]))
	}
	stop := flag.Bool("stop", false, "stop this installation, retaining data")
	noBrowser := flag.Bool("no-browser", false, "do not open the browser")
	headless := flag.Bool("headless", false, "run supervisor without tray (diagnostics only)")
	background := flag.Bool("background", false, "start in tray while the installer displays progress")
	connectCloud := flag.Bool("connect-cloud", false, "open cloud authorization after initial setup")
	inspect := flag.String("inspect-root", "", "open a read-only tray icon for an existing installation")
	flag.Parse()
	if !*stop && *inspect == "" {
		if err := nativeinstall.RequireUnprivilegedUser(); err != nil {
			if !*headless && !*background {
				nativeui.Error(runtimeenv.ProductName(), err.Error())
			}
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		panic(err)
	}
	if *inspect != "" {
		if err := nativeinstall.CheckRoot(*inspect); err != nil {
			nativeui.Error(runtimeenv.ProductName(), err.Error())
			os.Exit(1)
		}
		if err := launchTray(*inspect, true, false, true, false); err != nil {
			nativeui.Error(nativeui.Text(managerLanguage(), "service_status"), err.Error())
			os.Exit(1)
		}
		return
	}
	root, err := nativeinstall.RootFromProgram(filepath.Dir(executable))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if !*stop && !*headless {
			nativeui.Error(runtimeenv.ProductName(), err.Error())
		}
		os.Exit(1)
	}
	instance := nativeinstall.InstanceDir(root)
	if !*stop && handleWindowsProgramRecovery(root) {
		return
	}
	if *stop {
		if err := os.WriteFile(filepath.Join(instance, "stop.request"), []byte("stop"), 0600); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		return
	}
	if _, err := os.Lstat(nativeinstall.UpdateJournal(root)); !os.IsNotExist(err) && !*background {
		message := "请先用安装器完成或恢复更新"
		if *headless {
			fmt.Fprintln(os.Stderr, message)
		} else {
			nativeui.Error(runtimeenv.ProductName(), message)
		}
		os.Exit(1)
	}
	if !*headless {
		if err := launchTray(root, *noBrowser || *connectCloud, *background, false, *connectCloud); err != nil {
			nativeui.Error(runtimeenv.ProductName(), err.Error())
			os.Exit(1)
		}
		return
	}
	if err := runManaged(context.Background(), root, *noBrowser, nil); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Println("Startup failed:", err, "\nSee logs in", filepath.Join(instance, "logs"))
		os.Exit(1)
	}
}

func runManaged(ctx context.Context, root string, noBrowser bool, observer func(nativeui.Progress)) error {
	return runManagedAt(ctx, nativeinstall.InstanceDir(root), nativeinstall.ProgramDir(root), noBrowser, observer)
}
