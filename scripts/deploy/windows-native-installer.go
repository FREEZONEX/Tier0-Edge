//go:build ignore

// 由封装脚本复制到 backend/.build 下，嵌入单平台 payload.zip 后编译。
package main

import (
	"archive/zip"
	"backend/internal/nativedesktop"
	"backend/internal/nativeinstall"
	"backend/internal/nativeui"
	"backend/internal/runtimeenv"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

//go:embed payload.zip
var payload []byte

type installState struct {
	phase, message, details string
	position                int
	done                    bool
	err                     error
	root                    string
}
type reporter func(installState)

func setupLanguage() string {
	if !runtimeenv.IsEdge() {
		return "zh-CN"
	}
	return nativeui.DefaultLanguage()
}

func setupText(english, chinese string) string {
	return nativeui.Localized(setupLanguage(), english, chinese)
}

func main() {
	target := flag.String("target", "", "new installation directory")
	noStart := flag.Bool("no-start", false, "extract without launching")
	upgrade := flag.Bool("upgrade", false, "update an existing installation with backup and readiness verification")
	recover := flag.Bool("recover", false, "restore an interrupted update")
	extractOnly := flag.String("extract-program", "", "extract verified program files into a new private upgrade slot")
	flag.Parse()
	if runtimeenv.IsEdge() {
		archive, err := zip.NewReader(bytes.NewReader(payload), int64(len(payload)))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		raw, err := fs.ReadFile(archive, "package.json")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		site, err := nativedesktop.SiteFromManifest(raw)
		if err != nil || site != runtimeenv.BuildNativeSiteProfile {
			fmt.Fprintln(os.Stderr, "Invalid installer site")
			os.Exit(1)
		}
	}
	if err := nativeinstall.RequireUnprivilegedUser(); err != nil {
		if len(os.Args) != 1 {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if errors.Is(err, nativeinstall.ErrPrivilegedUser) {
			executable, launchErr := os.Executable()
			if launchErr == nil {
				launchErr = nativeinstall.StartAsDesktopUser(executable)
			}
			if launchErr == nil {
				return
			}
			err = fmt.Errorf(setupText("The installer could not start as the desktop user. Double-click the installer to try again: %w", "无法以桌面用户启动安装器，请直接双击安装包：%w"), launchErr)
		}
		nativeui.Error(runtimeenv.ProductName()+setupText(" Installer", " 安装器"), err.Error())
		os.Exit(1)
	}
	if *extractOnly != "" {
		if *target != "" || *upgrade || *recover || *noStart || !filepath.IsAbs(*extractOnly) || nativeinstall.SafePath(*extractOnly) != nil {
			os.Exit(2)
		}
		archive, total, err := archiveInfo()
		if err == nil {
			err = extractProgram(context.Background(), archive, total, *extractOnly, false, func(installState) {})
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 1 {
		if err := installWindow(); err != nil {
			nativeui.Error(runtimeenv.ProductName()+setupText(" Installer", " 安装器"), err.Error())
			os.Exit(1)
		}
		return
	}
	if *target == "" {
		fmt.Fprintln(os.Stderr, "--target is required for command-line installation")
		os.Exit(2)
	}
	if (*upgrade || *recover) && *noStart {
		fmt.Fprintln(os.Stderr, "updates require startup verification; --no-start is only for new installations")
		os.Exit(2)
	}
	report := func(s installState) { fmt.Println(s.message) }
	if *upgrade && os.Getenv("TIER0_NATIVE_UPDATE_PROGRESS") == "1" {
		report = func(s installState) {
			fmt.Printf("%s%d\n", nativeui.UpdateProgressPrefix, s.position)
			fmt.Println(s.message)
			if s.details != "" {
				fmt.Println(s.details)
			}
		}
	}
	if *upgrade && os.Getenv("TIER0_NATIVE_UPDATE_NOTIFY") == "1" {
		if err := onlineUpgradeWindow(*target); err != nil {
			fmt.Fprintln(os.Stderr, "Installation failed:", err)
			os.Exit(1)
		}
		return
	}
	var err error
	if *recover {
		err = recoverUpdate(*target, report)
	} else if *upgrade {
		err = updateInstallation(context.Background(), *target, false, report)
	} else {
		err = install(context.Background(), *target, *noStart, true, report)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Installation failed:", err)
		os.Exit(1)
	}
}

func onlineUpgradeWindow(root string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logPath := filepath.Join(filepath.Dir(exe), "upgrade.log")
	err = nativeui.RunProgress(runtimeenv.ProductName()+setupText(" · Upgrade", " · 升级"), nativeui.InstallUpdateScreen(setupLanguage()), nil, func(ctx context.Context, report func(int), _ func() bool) error {
		return updateInstallation(ctx, root, false, func(state installState) {
			fmt.Println(state.message)
			if state.details != "" {
				fmt.Println(state.details)
			}
			report(state.position)
		})
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		nativeui.LifecycleError(nil, runtimeenv.ProductName()+setupText(" · Upgrade", " · 升级"), setupText("Update failed", "更新未完成"), err.Error()+setupText("\r\n\r\nUpdate log: ", "\r\n\r\n更新日志：")+logPath, setupText("OK", "确定"))
	}
	return err
}
func archiveInfo() (*zip.Reader, uint64, error) {
	archive, err := zip.NewReader(bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		return nil, 0, err
	}
	var total uint64
	for _, file := range archive.File {
		total += file.UncompressedSize64
	}
	return archive, total, nil
}

func showManualUpdate(owner *nativeui.Window, root string) bool {
	product := runtimeenv.ProductName()
	title := product + setupText(" · Upgrade", " · 升级")
	plan, err := updatePreflight(root)
	alreadyInstalled := errors.Is(err, errPackageAlreadyInstalled)
	if err != nil && !alreadyInstalled {
		nativeui.LifecycleError(owner, title, setupText("Update unavailable", "无法更新"), err.Error(), setupText("OK", "确定"))
		return false
	}

	old, next := plan.current, plan.target
	currentVersion := runtimeenv.NormalizeUnpublishedVersion(old.ProductVersion, old.Revision)
	dialog := nativeui.UpgradeConfirmation{
		Title: title, Heading: setupText("Update ", "更新 ") + product,
		Detail:       setupText("Services will pause briefly during the update.", "更新时服务将短暂停止。"),
		CurrentLabel: setupText("Current version", "当前版本"), TargetLabel: setupText("Target version", "目标版本"),
		Action:  setupText("Update", "更新"),
		Current: nativeui.Version{Number: runtimeenv.NativeBaseVersion(currentVersion), Revision: old.PackageRevision},
		Target:  nativeui.Version{Number: next.ProductVersion, Revision: next.PackageRevision},
	}
	run := func(ctx context.Context, report func(int), _ func() bool) error {
		return updateInstallation(ctx, root, true, func(s installState) { report(s.position) })
	}
	if plan.sameVersion {
		dialog.Heading = setupText("Version comparison", "版本对比")
		dialog.Detail = setupText("The versions match. Services will pause briefly during installation.", "当前版本与目标版本一致。安装时，服务将短暂停止。")
		dialog.Action = setupText("Install", "安装")
		if alreadyInstalled {
			dialog.Detail = setupText("The current and target versions match. No update is needed.", "当前版本与目标版本一致，无需更新。")
			dialog.Action = setupText("OK", "确定")
			run = nil
		}
	}
	confirmed, err := nativeui.RunConfirmedUpgrade(owner, dialog, nativeui.InstallUpdateScreen(setupLanguage()), nil, run)
	if err != nil {
		nativeui.LifecycleError(owner, title, setupText("Update failed", "无法更新"), err.Error(), setupText("OK", "确定"))
	} else if confirmed && alreadyInstalled {
		if err := nativeinstall.EnsureShortcuts(root); err != nil {
			fmt.Fprintf(os.Stderr, "Windows launch shortcuts: %v\n", err)
		}
	}
	return confirmed
}

func installWindow() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	_, total, err := archiveInfo()
	if err != nil {
		return err
	}
	registered, err := installedRoot()
	if err != nil {
		return err
	}
	if registered != "" && !updatePending(registered) && !retainedInstallation(registered) {
		showManualUpdate(nil, registered)
		return nil
	}
	initial, _ := nativeui.DefaultInstallDirectory(total)
	if registered != "" {
		initial = registered
	}
	product := runtimeenv.ProductName()
	width, height := nativeui.BISWidth, 332
	edgeSetup := runtimeenv.IsEdge()
	if edgeSetup {
		width, height = 472, 180
	}
	window, err := nativeui.NewLifecycleWindow(product+setupText(" · Setup", " · 安装"), "Tier0NativeInstaller", width, height)
	if err != nil {
		return err
	}
	label := func(text string, x, y, width, height, size int, bold bool) nativeui.Control {
		return window.BISLabel(text, x, y, width, height, size, bold, nativeui.BISInk)
	}
	var heading, directory, browse, hint, installButton nativeui.Control
	var setupControls []nativeui.Control
	selectedPath := initial
	locationText := func() string { return setupText("Install to ", "安装到 ") + selectedPath }
	targetDirectory := func() string {
		if edgeSetup {
			return selectedPath
		}
		return directory.Text()
	}
	installText := setupText("Install", "开始安装")
	if edgeSetup {
		installText = setupText("Install", "安装")
		heading = label(setupText("Install ", "安装 ")+product, 24, 23, 424, 42, 26, true)
		directory = window.PathLabel(locationText(), 24, 77, 340, 22)
		browse = window.LinkButton(setupText("Change", "更改"), 2, 376, 69, 72, 36)
		window.Style(browse, 14, false, nativeui.Ink, nativeui.White)
		hint = window.BISLabel("", 24, 102, 424, 20, 12, false, nativeui.BISMuted)
		installButton = window.BISButton(installText, 1, 360, 122, 88, nativeui.BISLime)
		closeButton := window.BISButton(setupText("Cancel", "取消"), 3, 282, 122, 70, nativeui.White)
		setupControls = []nativeui.Control{directory, browse, hint, installButton, closeButton}
	} else {
		var subtitle nativeui.Control
		heading, subtitle = window.BISHeading(setupText("Install ", "安装 ")+product, setupText("Choose where to install the application.", "选择安装位置，即可开始安装。"), 40)
		dirLabel := label(setupText("Installation path", "安装位置"), 40, 132, 600, 24, 14, true)
		var pathFrame [2]nativeui.Control
		directory, pathFrame = window.BISEdit(initial, 20, 40, 164, 498)
		browse = window.BISButton(setupText("Change folder", "更改位置"), 2, 546, 164, 94, nativeui.White)
		hint = window.BISLabel("", 40, 209, 600, 24, 14, false, nativeui.BISMuted)
		installButton = window.BISButton(installText, 1, 548, 263, 92, nativeui.BISLime)
		closeButton := window.BISButton(setupText("Cancel", "取消"), 3, 476, 263, 64, nativeui.White)
		setupDivider := window.BISDivider(238, 600)
		setupControls = []nativeui.Control{subtitle, dirLabel, directory, pathFrame[0], pathFrame[1], browse, hint, installButton, closeButton, setupDivider}
	}
	if registered != "" {
		if !edgeSetup {
			directory.ReadOnly(true)
		}
		browse.Enable(false)
	}
	lastDirectory := ""
	refreshTarget := func() {
		target := strings.TrimSpace(targetDirectory())
		if filepath.IsAbs(target) {
			target = filepath.Clean(target)
		}
		if target == lastDirectory {
			return
		}
		lastDirectory = target
		installed, installedErr := installedManifest(target)
		existing := filepath.IsAbs(target) && (installedErr == nil || updatePending(target) || retainedInstallation(target))
		if existing {
			if installedErr == nil {
				hint.SetText(setupText("Installed v", "已安装 v") + installed.ProductVersion + " → v" + runtimeenv.BuildPackageVersion + setupText(". Your data will be retained.", "，更新保留原数据。"))
			} else {
				hint.SetText(setupText("Existing data and network settings will be reused.", "将继续使用原数据和网络配置。"))
			}
		} else {
			hint.SetText("")
		}
		if updatePending(target) && existing {
			installButton.SetText(setupText("Restore", "恢复"))
		} else if existing && !retainedInstallation(target) {
			installButton.SetText(setupText("Upgrade", "升级"))
		} else {
			installButton.SetText(installText)
		}
	}
	phase := label("", 40, 109, 480, 24, 15, false)
	progress := window.BISProgress(nativeui.BISInset, 156, nativeui.BISProgressWidth, nativeui.BISLime)
	percent := window.BISProgressPercent("", 102)
	refreshTarget()
	for _, control := range []nativeui.Control{phase, progress, percent} {
		control.Visible(false)
	}
	var mu sync.Mutex
	state := installState{phase: "idle", message: setupText("Ready to install", "准备安装")}
	active := false

	platformURL := ""
	autoAuthorize := false
	completion := setupText("Installation complete", "安装完成")
	showInitialCredentials := false
	const maskedPassword = "********"
	var initialPassword string
	var passwordLabel, passwordToggle nativeui.Control
	passwordVisible := false
	openPlatform := func() {
		if platformURL == "" {
			return
		}
		if err := nativeui.Open(platformURL); err != nil {
			nativeui.Error(setupText("Open platform", "打开平台"), err.Error())
		}
	}
	report := func(s installState) { mu.Lock(); state = s; mu.Unlock(); window.Wake() }
	stop := func() {
		if !active {
			window.Destroy()
		}
	}
	window.OnClose = stop
	window.OnCommand = func(id int) {
		switch id {
		case 1:
			mu.Lock()
			completed := state.done
			mu.Unlock()
			if completed {
				openPlatform()
				return
			}
			if active {
				return
			}
			root := strings.TrimSpace(targetDirectory())
			if filepath.IsAbs(root) {
				root = filepath.Clean(root)
			}
			if e := nativeinstall.CheckRootPath(root); e != nil {
				nativeui.Error(setupText("Installation folder", "安装目录"), e.Error())
				return
			}
			recovering := updatePending(root)
			_, installedErr := installedManifest(root)
			retained := retainedInstallation(root)
			updating := installedErr == nil && !retained
			if recovering {
				if !nativeui.LifecycleConfirm(window, runtimeenv.ProductName(),
					setupText("Restore the interrupted update", "恢复未完成的更新"),
					setupText("An update was interrupted. Restore the previous application and data, then start services?", "此目录存在未完成的更新。恢复升级前的程序和数据并启动？"),
					setupText("Restore", "恢复"), setupText("Cancel", "取消")) {
					return
				}
			} else if updating {
				if showManualUpdate(window, root) {
					window.Destroy()
				}
				return
			} else if !retained {
				if e := newRootAvailable(root); e != nil {
					nativeui.Error(setupText("Installation folder", "安装目录"), e.Error())
					return
				}
				showInitialCredentials = !runtimeenv.IsEdge()
			}
			autoAuthorize = !recovering
			active = true
			if recovering {
				completion = setupText("Installation restored", "已恢复安装")
			}
			for _, control := range setupControls {
				control.Visible(false)
			}
			if edgeSetup {
				heading.Visible(false)
				heading = label("", 40, 40, 600, 38, 28, true)
			}
			heading.SetText(setupText("Installing ", "正在安装 ") + product)
			if recovering {
				window.SetTitle(product + setupText(" · Upgrade", " · 升级"))
				heading.SetText(setupText("Installing update", "正在安装更新"))
			}
			window.ResizeLifecycleProgress(nativeui.BISWidth, 202)
			for _, control := range []nativeui.Control{phase, progress, percent} {
				control.Visible(true)
			}
			phase.SetText(setupText("Preparing to install…", "准备安装…"))
			go func() {
				var err error
				if recovering {
					err = recoverUpdate(root, report)
				} else {
					err = install(context.Background(), root, false, true, report)
				}
				mu.Lock()
				state.done = true
				state.err = err
				state.root = root
				if err != nil {
					state.message = setupText("Installation or startup failed", "安装或启动未完成")
					state.details = err.Error()
					if recovering {
						state.details += setupText("\r\nRun the installer again and select the original folder to resume recovery.", "\r\n重新运行安装器并选择原目录可继续恢复。")
					}
				} else {
					state.position = 1000
				}
				mu.Unlock()
				window.Wake()
			}()
		case 2:
			if registered != "" {
				return
			}
			current := targetDirectory()
			parent := filepath.Dir(current)
			selected, e := nativeui.ChooseFolder(window.Handle, parent)
			if e != nil {
				nativeui.Error(setupText("Select folder", "选择目录"), e.Error())
			} else if selected != "" {
				if edgeSetup {
					selectedPath = selected
					directory.SetText(locationText())
				} else {
					directory.SetText(selected)
				}
				refreshTarget()
			}
		case 3:
			stop()

		case 7:
			passwordVisible = !passwordVisible
			display := maskedPassword
			if passwordVisible {
				display = initialPassword
			}
			passwordLabel.SetText(display)
			window.SetPasswordVisible(&passwordToggle, passwordVisible)
		}
	}
	window.OnTick = func() {
		mu.Lock()
		s := state
		mu.Unlock()
		if !active {
			if !s.done {
				refreshTarget()
			}
			return
		}
		phase.SetText(s.message)

		progress.Position(s.position)
		percent.SetText(fmt.Sprintf("%d%%", s.position/10))
		if !s.done {
			return
		}
		active = false
		if s.err != nil {
			detail := s.details + setupText("\r\n\r\nLog directory: ", "\r\n\r\n日志目录：") + filepath.Join(nativeinstall.InstanceDir(s.root), "logs")
			nativeui.LifecycleError(window, product+setupText(" · Setup", " · 安装"), s.message, detail, setupText("OK", "确定"))
			window.Destroy()
			return
		}
		instance := nativeinstall.InstanceDir(s.root)
		if runtimeenv.IsEdge() {
			showEdgeInstallComplete(window, instance, completion, autoAuthorize)
			return
		}
		for _, control := range []nativeui.Control{heading, phase, progress, percent} {
			control.Visible(false)
		}
		program := nativeinstall.ProgramDir(s.root)
		if network, err := runtimeenv.ReadWindowsNetwork(instance); err == nil {
			platformURL = network.URL()
		}
		if platformURL == "" {
			platformURL = nativeui.Manager(instance, program, product, "backend", nativeui.NewProgress()).URL
		}
		window.ResizeLifecycle(553)
		window.BISStatusIcon(40, true)
		window.BISHeading(completion, setupText("Local services are running.", "本地服务已启动，可以开始使用。"), 112)
		window.BISDivider(204, 600)
		window.BISRow(setupText("Access URL", "访问地址"), platformURL, 221)
		window.BISDivider(261, 600)
		window.BISRow(setupText("Installation path", "安装位置"), s.root, 278)
		window.BISDivider(318, 600)
		window.BISDivider(459, 600)
		installButton = window.BISButton(setupText("Open platform", "打开平台"), 1, 548, 484, 92, nativeui.BISLime)
		if showInitialCredentials {
			var settings struct {
				InitialPassword string `json:"ADMIN_INITIAL_PASSWORD"`
			}
			if raw, err := os.ReadFile(filepath.Join(instance, "state", "environment.json")); err == nil && json.Unmarshal(raw, &settings) == nil {
				initialPassword = settings.InitialPassword
			}
			if initialPassword != "" {
				label(setupText("Username", "用户名"), 40, 342, 100, 28, 16, true)
				label("tier0", 162, 342, 450, 28, 16, false)
				label(setupText("Initial password", "初始密码"), 40, 382, 100, 28, 16, true)
				passwordWidth := 90
				if len(initialPassword) > 10 {
					passwordWidth = 400
				}
				passwordLabel = label(maskedPassword, 162, 382, passwordWidth, 28, 16, false)
				passwordToggle = window.PasswordToggle(7, 162+passwordWidth, 377)
			}
		}
		window.Show()
	}
	window.Show()
	return window.Loop()
}

func showEdgeInstallComplete(window *nativeui.Window, instance, title string, autoAuthorize bool) {
	const authorizeID = 6
	cloudDisconnected := setupText("Cloud disconnected", "尚未连接云端")
	authorizationDetail := setupText("Authorize to manage this device in the cloud.", "授权后可在云端管理此设备。")
	window.ShowInstallComplete(title, setupText("Local services are running.", "本地服务已启动，可以开始使用。"))
	cloudTitle, hint, authorize := window.BISAuthorizationCard(cloudDisconnected, authorizationDetail, setupText("Authorize", "去授权"), authorizeID, 208)

	ctx, cancel := context.WithCancel(context.Background())
	window.OnDestroy = cancel
	window.OnClose = window.Destroy

	type cloudResponse struct {
		action     string
		result     nativedesktop.Result
		err        error
		generation uint64
		automatic  bool
	}
	replies := make(chan cloudResponse, 2)
	var generation uint64
	var nextStatus, authorizeAt time.Time
	checking, authorizing, configured := false, false, false
	showConfigured := func(result nativedesktop.Result) bool {
		if !result.Configured && !result.Connected && result.Phase != "connecting" {
			return false
		}
		configured = true
		autoAuthorize = false
		authorizeAt = time.Time{}
		cloudTitle.SetText(setupText("Cloud connection configured", "已配置云端连接"))
		hint.SetText(setupText("Manage this device in the cloud.", "可在云端管理此设备。"))
		authorize.Visible(false)
		return true
	}
	request := func(action string, automatic bool) {
		started := generation
		go func() {
			result, err := nativedesktop.Request(ctx, instance, action)
			select {
			case replies <- cloudResponse{action, result, err, started, automatic}:
				window.Wake()
			case <-ctx.Done():
			}
		}()
	}
	begin := func(automatic bool) {
		if authorizing || configured {
			return
		}
		authorizing = true
		autoAuthorize = false
		authorizeAt = time.Time{}
		generation++
		authorize.Enable(false)
		hint.SetText(setupText("Opening cloud authorization…", "正在打开云端授权页…"))
		request(nativedesktop.DeviceStart, automatic)
	}
	window.OnCommand = func(id int) {
		if id == authorizeID {
			begin(false)
		}
	}
	window.OnTick = func() {
		select {
		case reply := <-replies:
			if reply.action == nativedesktop.DeviceStatus {
				checking = false
				if reply.err == nil && reply.generation == generation {
					if showConfigured(reply.result) {
						return
					}
					if configured {
						configured = false
						cloudTitle.SetText(cloudDisconnected)
						hint.SetText(authorizationDetail)
						authorize.Visible(true)
					}
					if autoAuthorize && reply.result.Phase == "waiting" {
						autoAuthorize = false
						authorizeAt = time.Time{}
						hint.SetText(setupText("Complete authorization in your browser.", "请在浏览器中完成授权。"))
					}
					if autoAuthorize && authorizeAt.IsZero() && reply.result.Phase == "unconfigured" {
						authorizeAt = time.Now().Add(3 * time.Second)
					}
				}
			} else {
				authorizing = false
				authorize.Enable(true)
				if reply.err == nil && showConfigured(reply.result) {
					return
				}
				skipOpen := reply.automatic && reply.result.Reused
				if reply.err == nil && (skipOpen || reply.result.URL != "" && nativeui.Open(reply.result.URL) == nil) {
					hint.SetText(setupText("Complete authorization in your browser.", "请在浏览器中完成授权。"))
				} else {
					hint.SetText(setupText("Could not open authorization. Try again.", "无法打开云端授权页，请重试。"))
				}
			}
		default:
		}
		if !authorizeAt.IsZero() {
			if remaining := time.Until(authorizeAt); remaining > 0 {
				seconds := (remaining + time.Second - 1) / time.Second
				hint.SetText(fmt.Sprintf(setupText("Opening cloud authorization in %ds…", "即将前往云端授权（%d 秒）"), seconds))
			} else {
				begin(true)
			}
		}
		if !checking && !authorizing && !time.Now().Before(nextStatus) {
			checking = true
			nextStatus = time.Now().Add(5 * time.Second)
			request(nativedesktop.DeviceStatus, false)
		}
	}
	window.Show()
	window.Wake()
}

type progressReader struct {
	ctx       context.Context
	r         io.Reader
	copied    *uint64
	total     uint64
	last      *time.Time
	component string
	report    reporter
}

func (r progressReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	*r.copied += uint64(n)
	if time.Since(*r.last) > 120*time.Millisecond {
		*r.last = time.Now()
		position := 0
		if r.total > 0 {
			position = int(*r.copied * 450 / r.total)
		}
		r.report(installState{phase: "extracting", message: setupText("Extracting installation files · ", "正在解压安装文件 · ") + r.component, position: position, details: fmt.Sprintf(setupText("Extracted %.1f / %.1f MiB\r\nCurrent component: %s", "已解压 %.1f / %.1f MiB\r\n当前组件：%s"), float64(*r.copied)/(1<<20), float64(r.total)/(1<<20), r.component)})
	}
	return n, err
}

func installedManifest(root string) (nativeManifest, error) {
	var manifest nativeManifest
	if err := nativeinstall.CheckRoot(root); err != nil {
		return manifest, err
	}
	program := nativeinstall.ProgramDir(root)
	for _, name := range []string{"package.json", "Start.exe", "backend/backend.exe"} {
		path := filepath.Join(program, name)
		if err := nativeinstall.SafePath(path); err != nil {
			return manifest, err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return manifest, err
		}
		if !info.Mode().IsRegular() {
			return manifest, errors.New(setupText("Application files are incomplete", "安装程序文件不完整"))
		}
	}
	raw, err := os.ReadFile(filepath.Join(program, "package.json"))
	if err != nil {
		return manifest, err
	}
	manifest, err = readNativeManifest(raw)
	if err != nil {
		return manifest, err
	}
	if manifest.Distribution.Identity != runtimeenv.Identity() ||
		!runtimeenv.ValidPackageVersion(manifest.ProductVersion, manifest.PackageVersion) {
		return manifest, errors.New(setupText("The product, platform, or version in the installation folder does not match", "安装目录的产品、平台或版本不匹配"))
	}
	return manifest, nil
}

func installedRoot() (string, error) {
	roots, err := nativeinstall.RegisteredRoots()
	if err != nil {
		return "", err
	}
	var found string
	for _, root := range roots {
		if _, err := installedManifest(root); err != nil && !updatePending(root) {
			continue
		}
		if found != "" {
			return "", errors.New(setupText("More than one installation was found. Uninstall the instances you no longer need first.", "发现多套同产品安装，请先保留需要的实例并卸载其余实例"))
		}
		found = root
	}
	return found, nil
}

func newRootAvailable(root string) error {
	if err := nativeinstall.CheckRootPath(root); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf(setupText("The folder is not empty or is not a recognized installation root: %s", "目录不为空或不是已识别的安装根目录：%s"), root)
	}
	return nil
}

func install(ctx context.Context, target string, noStart, register bool, report reporter) (resultErr error) {
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if err = nativeinstall.CheckRootPath(root); err != nil {
		return err
	}
	slot, err := nativeinstall.Lock("setup-" + runtimeenv.Edition())
	if err != nil {
		return err
	}
	defer slot()
	if existing, err := installedRoot(); err != nil {
		return err
	} else if existing != "" {
		return fmt.Errorf(setupText("Already installed in %s. Update the existing installation or cancel.", "已安装在 %s，请升级原实例或取消"), existing)
	}
	unlock, err := nativeinstall.Lock(root)
	if err != nil {
		return err
	}
	defer unlock()
	archive, total, err := archiveInfo()
	if err != nil {
		return err
	}
	retained := retainedInstallation(root)
	program, instance := nativeinstall.ProgramDir(root), nativeinstall.InstanceDir(root)
	if retained {
		if err = reinstallPreflight(root, archive); err != nil {
			return err
		}
	} else {
		if err = newRootAvailable(root); err != nil {
			return err
		}
		if !noStart {
			if _, _, err = runtimeenv.SelectNativeInstallNetwork(); err != nil {
				return fmt.Errorf(setupText("Pre-installation check: %w", "安装前检查：%w"), err)
			}
		}
		if err = os.MkdirAll(root, 0700); err != nil {
			return err
		}
	}
	u, err := user.Current()
	if err != nil {
		return err
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	acl := exec.Command(filepath.Join(systemDir, "icacls.exe"), root, "/inheritance:r", "/grant:r", "*"+u.Uid+":(OI)(CI)F", "*S-1-5-18:(OI)(CI)F")
	acl.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if output, err := acl.CombinedOutput(); err != nil {
		return fmt.Errorf(setupText("Could not secure %s. Select a directory that the current user can manage: %w\n%s", "无法保护安装目录 %s 的权限，请选择当前用户有权管理的目录：%w\n%s"), root, err, strings.TrimSpace(string(output)))
	}
	if !retained {
		if err = nativeinstall.MarkRoot(root); err != nil {
			return err
		}
	}
	if err = os.MkdirAll(instance, 0700); err != nil {
		return err
	}
	marker := filepath.Join(instance, ".installing")
	if err = os.WriteFile(marker, []byte("Incomplete extraction; do not start."), 0600); err != nil {
		return err
	}
	defer func() {
		if resultErr != nil {
			_ = os.MkdirAll(filepath.Join(instance, "logs"), 0700)
			f, e := os.OpenFile(filepath.Join(instance, "logs", "install.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if e == nil {
				fmt.Fprintln(f, time.Now().Format(time.RFC3339), resultErr)
				f.Close()
			}
		}
	}()
	if err = extractProgram(ctx, archive, total, program, retained, report); err != nil {
		return err
	}
	if runtimeenv.IsEdge() {
		if err = nativeinstall.ProvisionProgramBootstrap(root); err != nil {
			return err
		}
	}
	if err = os.Remove(marker); err != nil {
		return err
	}
	if retained {
		if err = os.Remove(filepath.Join(nativeinstall.DataDir(root), nativeinstall.RetainedMarker)); err != nil {
			return err
		}
	}
	if register {
		if err = nativeinstall.Register(root); err != nil {
			return err
		}
	}
	if noStart {
		report(installState{phase: "done", message: setupText("Installation files extracted and verified", "安装文件已解压并核验"), position: 1000, details: root})
		return nil
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return startInstalled(ctx, root, len(os.Args) != 1 && !retained && runtimeenv.IsEdge() && register, report)
}

func extractProgram(ctx context.Context, archive *zip.Reader, total uint64, target string, retained bool, report reporter) error {
	var err error
	if retained {
		err = os.MkdirAll(target, 0700)
	} else {
		err = os.Mkdir(target, 0700)
	}
	if err != nil {
		return err
	}
	report(installState{phase: "extracting", message: setupText("Extracting application files", "正在解压程序"), details: target})
	var copied uint64
	last := time.Time{}
	for _, file := range archive.File {
		if err = ctx.Err(); err != nil {
			return err
		}
		name := filepath.FromSlash(file.Name)
		if !filepath.IsLocal(name) || file.Mode()&os.ModeSymlink != 0 {
			return errors.New("unsafe archive entry")
		}
		path := filepath.Join(target, name)
		if file.FileInfo().IsDir() {
			if err = os.MkdirAll(path, 0700); err != nil {
				return err
			}
			continue
		}
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		src, e := file.Open()
		if e != nil {
			return e
		}
		flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
		if retained && (name == "package.json" || name == "FILES.txt") {
			flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
		}
		dst, e := os.OpenFile(path, flags, 0600)
		if e != nil {
			src.Close()
			if retained && errors.Is(e, os.ErrExist) && matchesRetainedDotfile(file, path) {
				copied += file.UncompressedSize64
				continue
			}
			return e
		}
		component := strings.SplitN(file.Name, "/", 2)[0]
		_, copyErr := io.Copy(dst, progressReader{ctx: ctx, r: src, copied: &copied, total: total, last: &last, component: component, report: report})
		closeErr := dst.Close()
		src.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	report(installState{phase: "verifying", message: setupText("Extraction complete. Verifying installation files.", "解压完成，正在核验安装文件"), position: 470, details: setupText("Checking that all files are present and match their expected sizes.", "检查所有文件的存在性和长度。")})
	for _, file := range archive.File {
		if err = ctx.Err(); err != nil {
			return err
		}
		if file.FileInfo().IsDir() {
			continue
		}
		info, e := os.Stat(filepath.Join(target, filepath.FromSlash(file.Name)))
		if e != nil || uint64(info.Size()) != file.UncompressedSize64 {
			return fmt.Errorf(setupText("Installation file missing or incomplete: %s. Check Protection history in Windows Security.", "安装文件缺失或不完整：%s。请检查 Windows 安全中心的保护历史记录，不要关闭防护。"), file.Name)
		}
	}
	return nil
}

func startInstalled(ctx context.Context, root string, connectCloud bool, report reporter) error {
	program, instance := nativeinstall.ProgramDir(root), nativeinstall.InstanceDir(root)
	args := []string{"--background"}
	if len(os.Args) == 1 || os.Getenv("TIER0_NATIVE_UPDATE_NOTIFY") == "1" || os.Getenv("TIER0_NATIVE_UPDATE_PROGRESS") == "1" {
		args = append(args, "--no-browser")
	}
	if connectCloud {
		args = append(args, "--connect-cloud")
	}
	cmd := exec.Command(filepath.Join(program, "Start.exe"), args...)
	cmd.Dir = program
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf(setupText("Files were installed, but the launcher could not start: %w", "文件已安装，但启动器未能启动：%w"), err)
	}
	exit := make(chan error, 1)
	go func() { exit <- cmd.Wait() }()
	report(installState{phase: "starting", message: setupText("Starting services and checking readiness", "正在启动服务并执行就绪检查"), position: 500, details: setupText("Waiting for component status from the launcher.", "正在等待本套启动器报告各组件状态。")})
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(7 * time.Minute)
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			stop := exec.Command(filepath.Join(program, "Start.exe"), "--stop")
			stop.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
			_ = stop.Run()
			return ctx.Err()
		case e := <-exit:
			if e == nil {
				return errors.New(setupText("Files were installed, but the launcher exited before services were ready. Run Start.exe or see logs/launcher.log.", "文件已安装，但启动器在就绪前退出；请运行 Start.exe 或查看 logs/launcher.log"))
			}
			return fmt.Errorf(setupText("Files were installed, but the launcher exited unexpectedly: %w", "文件已安装，启动器异常退出：%w"), e)
		case <-timeout.C:
			return errors.New(setupText("Files were installed, but services did not become ready in time. Check the system tray or logs and try again.", "文件已安装，等待服务就绪超时。请从托盘查看状态，或检查 logs 后重试"))
		case <-ticker.C:
			p, e := nativeui.ReadProgress(instance)
			if e != nil || p.PID != cmd.Process.Pid {
				continue
			}
			done := 0
			for _, s := range p.Services {
				if s.State == "running" || s.State == "ready" {
					done++
				}
			}
			position := 500
			if len(p.Services) > 0 {
				position += done * 450 / len(p.Services)
			}
			report(installState{phase: p.Phase, message: p.Message, details: p.Lines(), position: position})
			if p.Phase == "ready" {
				return nil
			}
			if p.Phase == "failed" {
				return errors.New(p.Error)
			}
			if p.Phase == "stopped" {
				return errors.New(setupText("Services stopped. Installation files remain. Restart from the system tray or Start.exe.", "服务已停止，安装文件已保留。可从托盘或 Start.exe 重新启动"))
			}
		}
	}
}

func retainedInstallation(root string) bool {
	if nativeinstall.CheckRoot(root) != nil {
		return false
	}
	info, err := os.Lstat(filepath.Join(nativeinstall.DataDir(root), nativeinstall.RetainedMarker))
	return err == nil && info.Mode().IsRegular()
}
func reinstallPreflight(root string, archive *zip.Reader) error {
	if updatePending(root) {
		return errors.New(setupText("Restore the interrupted update first", "请先恢复未完成的更新"))
	}
	marker := filepath.Join(nativeinstall.DataDir(root), nativeinstall.RetainedMarker)
	if err := nativeinstall.SafePath(marker); err != nil {
		return err
	}
	oldRaw, err := os.ReadFile(marker)
	if err != nil {
		return err
	}
	old, err := readNativeManifest(oldRaw)
	if err != nil {
		return err
	}
	f, err := archive.Open("package.json")
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	next, err := readNativeManifest(raw)
	if err != nil {
		return err
	}
	if err = runtimeenv.ValidateDistribution(next.Distribution); err != nil {
		return err
	}
	if old.Distribution.Edition != next.Distribution.Edition || old.Distribution.Platform != next.Distribution.Platform || old.Distribution.Deployment != next.Distribution.Deployment {
		return errors.New(setupText("The retained data is for a different product or platform", "保留数据的产品和平台不匹配"))
	}
	// Restoring the same code needs no database migration. A newer code revision
	// must use the normal upgrade transaction, which takes a complete backup.
	if old.Revision != next.Revision || old.ProductVersion != next.ProductVersion {
		return errors.New(setupText("Restore the application from the matching package, then use the normal update process to back up and upgrade.", "请先用原源码/业务版本的安装包恢复程序，再通过正常更新流程备份升级"))
	}
	if err = checkDataCompatibility(root, old, next); err != nil {
		return err
	}
	for _, file := range archive.File {
		name := filepath.FromSlash(file.Name)
		if !filepath.IsLocal(name) {
			return errors.New(setupText("Unsafe path in installation package", "安装包路径不安全"))
		}
		path := filepath.Join(nativeinstall.ProgramDir(root), name)
		if err = nativeinstall.SafePath(path); err != nil {
			return err
		}
		if file.FileInfo().IsDir() || name == "package.json" || name == "FILES.txt" {
			continue
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			if err == nil && matchesRetainedDotfile(file, path) {
				continue
			}
			return fmt.Errorf(setupText("Existing file was retained: %s. If uninstall was interrupted, retry it first.", "原目录存在程序同名文件，未覆盖：%s；卸载中断时请先重试卸载"), name)
		}
	}
	return nil
}

// Old inventories skipped dotfiles on Linux even though the ZIP included them.
// Reuse a leftover only when its bytes still match this same-source package.
func matchesRetainedDotfile(file *zip.File, path string) bool {
	dotfile := false
	for _, part := range strings.Split(file.Name, "/") {
		if strings.HasPrefix(part, ".") {
			dotfile = true
			break
		}
	}
	if !dotfile || !file.Mode().IsRegular() || nativeinstall.SafePath(path) != nil {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || uint64(info.Size()) != file.UncompressedSize64 {
		return false
	}
	bundled, err := file.Open()
	if err != nil {
		return false
	}
	defer bundled.Close()
	existing, err := os.Open(path)
	if err != nil {
		return false
	}
	defer existing.Close()
	want, have := sha256.New(), sha256.New()
	if _, err := io.Copy(want, bundled); err != nil {
		return false
	}
	n, err := io.Copy(have, io.LimitReader(existing, info.Size()))
	return err == nil && n == info.Size() && bytes.Equal(want.Sum(nil), have.Sum(nil))
}
