package main

import (
	"backend/internal/nativedesktop"
	"backend/internal/nativeui"
	"backend/internal/runtimeenv"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

func main() {
	if runtimeenv.IdentityQuery() {
		return
	}
	if handleProgramUpgradeWorker() || handleMacUpgradeRecovery() || handleNativeUpdate() || handleUnixNetwork() || handleUnixRestore() {
		return
	}
	rootFlag := flag.String("root", "", "persistent data directory (outside the app)")
	stop := flag.Bool("stop", false, "stop this installation and retain data")
	noBrowser := flag.Bool("no-browser", false, "do not open browser")
	status := flag.Bool("status-json", false, "read desktop status without starting services")
	desktop := flag.String("desktop-action", "", "native desktop platform or cloud action")
	flag.String("service", "backend", "legacy service status option")
	language := flag.String("language", "en", "desktop language: en or zh-CN")
	uiText := flag.Bool("ui-text", false, "read desktop translations without starting services")
	purge := flag.Bool("purge-data", false, "remove local instance data after stopping services")
	installApp := flag.String("install-local-app", "", "install the application containing this launcher")
	flag.Parse()
	if *uiText {
		if err := json.NewEncoder(os.Stdout).Encode(nativeui.Strings(*language)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" {
		fmt.Fprintln(os.Stderr, "macOS AMD64 or ARM64 required")
		os.Exit(1)
	}
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	program, err := filepath.EvalSymlinks(filepath.Dir(exe))
	if err != nil {
		panic(err)
	}
	root := *rootFlag
	if root == "" {
		home, e := os.UserHomeDir()
		if e != nil {
			panic(e)
		}
		root = filepath.Join(home, "Library", "Application Support", "Tier0 Edge")
	}
	if *installApp != "" {
		if err := installLocalMacApp(program, root, *installApp); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *desktop != "" {
		var result nativedesktop.Result
		var err error
		if *desktop == "status" {
			progress, readErr := nativeui.ReadProgress(root)
			backendReady := readErr == nil && desktopBackendReady(progress)
			result, err = nativedesktop.RequestTrayStatus(context.Background(), root, program, backendReady)
		} else {
			result, err = nativedesktop.Request(context.Background(), root, *desktop)
		}
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(result)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *purge {
		if *rootFlag == "" {
			fmt.Fprintln(os.Stderr, "an explicit data directory is required")
			os.Exit(1)
		}
		if err = purgeMacData(program, root); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *status {
		p, e := nativeui.ReadProgress(root)
		if e != nil {
			p = nativeui.NewProgress()
			p.Phase = "unknown"
			p.Message = nativeui.Text(*language, "no_status")
		}
		snapshot := nativeui.ManagerStatus(root, program, runtimeenv.ProductName(), p, *language)
		if n, networkErr := readUnixNetwork(root); networkErr == nil {
			snapshot.URL = n.URL()
		}
		if e = json.NewEncoder(os.Stdout).Encode(snapshot); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		panic(err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		panic(err)
	}
	if *stop {
		err = os.WriteFile(filepath.Join(root, "stop.request"), []byte("stop"), 0600)
	} else {
		err = runManagedAt(context.Background(), root, program, *noBrowser, nil)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
