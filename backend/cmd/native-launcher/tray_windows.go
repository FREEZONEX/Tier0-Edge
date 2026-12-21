package main

import (
	"backend/internal/nativedesktop"
	"backend/internal/nativeinstall"
	"backend/internal/nativeui"
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

const trayHealthFailureThreshold = 3

type trayServiceStatus struct {
	progress            nativeui.Progress
	startupComplete     bool
	consecutiveFailures int
	lastObservedAt      int64
}

func (s *trayServiceStatus) observe(p nativeui.Progress) {
	if p.PID != s.progress.PID {
		*s = trayServiceStatus{}
	}
	newSample := p.UpdatedAt != s.lastObservedAt
	s.lastObservedAt = p.UpdatedAt
	if s.startupComplete && trayServicesFailed(p) {
		// The observer tray can read the same snapshot on multiple UI ticks.
		if newSample {
			s.consecutiveFailures = min(s.consecutiveFailures+1, trayHealthFailureThreshold)
		}
		if s.consecutiveFailures < trayHealthFailureThreshold {
			return
		}
	} else {
		s.consecutiveFailures = 0
	}
	s.startupComplete = s.startupComplete || p.Phase == "ready"
	s.progress = p
}

func trayServicesFailed(p nativeui.Progress) bool {
	if p.Phase == "ready" {
		for _, service := range p.Services {
			if service.State == "failed" {
				return true
			}
		}
	}
	return p.Phase == "failed"
}

func launchTray(root string, noBrowser bool, background bool, readOnly bool, offerCloud bool) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	program, instance := nativeinstall.ProgramDir(root), nativeinstall.InstanceDir(root)
	logsDir := filepath.Join(instance, "logs")
	language := managerLanguage()
	t := func(key string) string { return nativeui.Text(language, key) }
	sum := sha256.Sum256([]byte(strings.ToLower(root)))
	id := hex.EncodeToString(sum[:6])
	if readOnly {
		id += "-observer"
	}
	className := "Tier0NativeTray-" + id
	mutexName, _ := windows.UTF16PtrFromString(`Local\Tier0NativeTray-` + id)
	mutex, err := windows.CreateMutex(nil, false, mutexName)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if mutex != 0 {
			windows.CloseHandle(mutex)
		}
		nativeui.ActivateWindow(className)
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(mutex)
	log := os.Stderr
	if !readOnly {
		if err = os.MkdirAll(logsDir, 0700); err != nil {
			return err
		}
		log, err = os.OpenFile(filepath.Join(logsDir, "launcher.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer log.Close()
		os.Stdout = log
		os.Stderr = log
	}
	window, err := nativeui.NewWindow(runtimeenv.ProductName(), className, filepath.Join(program, "tier0.ico"), 520, 104)
	if err != nil {
		return err
	}
	var lastRefresh time.Time
	var mu sync.Mutex
	serviceStatus := trayServiceStatus{progress: nativeui.NewProgress()}
	current := nativeui.ManagerStatus(instance, program, runtimeenv.ProductName(), serviceStatus.progress, language)
	running := false
	var cancel context.CancelFunc
	var runDone chan struct{}
	exiting := false
	restartPending := false
	showStartupFailure := false
	lastTip := ""
	notify := func(p nativeui.Progress) {
		mu.Lock()
		serviceStatus.observe(p)
		mu.Unlock()
		window.Wake()
	}
	start := func(showFailure bool) {
		mu.Lock()
		if running {
			mu.Unlock()
			return
		}
		running = true
		serviceStatus = trayServiceStatus{progress: nativeui.NewProgress()}
		ctx, c := context.WithCancel(context.Background())
		cancel = c
		done := make(chan struct{})
		runDone = done
		mu.Unlock()
		showStartupFailure = showFailure
		go func() {
			defer close(done)
			err := runManaged(ctx, root, noBrowser || desktopEdge(), notify)
			if err != nil && !errors.Is(err, context.Canceled) {
				fmt.Fprintln(log, "Supervisor failed:", err)
			}
			mu.Lock()
			if err != nil && !errors.Is(err, context.Canceled) {
				serviceStatus.progress.Phase = "failed"
				serviceStatus.progress.Error = err.Error()
				serviceStatus.progress.Message = "启动失败，请查看日志后重试"
			}
			running = false
			cancel = nil
			mu.Unlock()
			window.Wake()
		}()
	}
	defer func() {
		mu.Lock()
		c := cancel
		done := runDone
		mu.Unlock()
		if c != nil {
			c()
		}
		if done != nil {
			select {
			case <-done:
			case <-time.After(30 * time.Second):
			}
		}
	}()
	stop := func() {
		mu.Lock()
		c := cancel
		if running && c != nil {
			serviceStatus.progress.Phase = "stopping"
			serviceStatus.progress.Message = "正在停止服务并关闭数据库，请稍候…"
			c()
		}
		mu.Unlock()
		window.Wake()
	}
	type updateCheckAction uint8
	const (
		checkInBackground updateCheckAction = iota
		checkForConfirmation
	)
	type updateResult struct {
		release *nativeupgrade.Release
		err     error
		action  updateCheckAction
		apply   bool
	}
	updates := make(chan updateResult, 1)
	updateBusy := false
	updateApplying := false
	updateConfirming := false
	queuedUpdateCheck := checkInBackground
	canUpdate := !readOnly && runtimeenv.Edition() == "edge"
	canOpenPlatform := func() bool {
		return current.Phase == "ready" && current.URL != "" && (!desktopEdge() || desktopBackendReady(current.Progress))
	}
	type desktopResult struct {
		action     string
		result     nativedesktop.Result
		err        error
		silent     bool
		generation uint64
	}
	desktopResults := make(chan desktopResult, 1)
	desktopBusy := false
	statusBusy := false
	var desktopGeneration uint64
	cloud := nativedesktop.Result{Phase: "unknown"}
	cloudStatusUnavailable := false
	var lastCloudStatus time.Time
	requestDesktop := func(action string, silent bool) {
		backendReady := canOpenPlatform()
		if desktopBusy || action != "status" && !backendReady {
			return
		}
		if action == "status" {
			if statusBusy {
				return
			}
			statusBusy = true
		} else {
			desktopBusy = true
			desktopGeneration++
		}
		generation := desktopGeneration
		go func() {
			var result nativedesktop.Result
			var err error
			if action == "status" {
				result, err = nativedesktop.RequestTrayStatus(context.Background(), instance, program, backendReady)
			} else {
				result, err = nativedesktop.Request(context.Background(), instance, action)
			}
			desktopResults <- desktopResult{action, result, err, silent, generation}
			window.Wake()
		}()
	}
	openPlatform := func() {
		if canOpenPlatform() {
			if desktopEdge() {
				requestDesktop("platform", false)
				return
			}
			if err := nativeui.Open(current.URL); err != nil {
				nativeui.Error(runtimeenv.ProductName(), err.Error())
			}
		}
	}
	lastCheck := time.Time{}
	var available *nativeupgrade.Release
	updateText := func(en, zh string) string {
		if language == "zh-CN" {
			return zh
		}
		return en
	}
	checkUpdate := func(action updateCheckAction) {
		if !canUpdate || updateApplying || updateConfirming || exiting {
			return
		}
		if updateBusy {
			if action != checkInBackground {
				queuedUpdateCheck = action
			}
			return
		}
		updateBusy = true
		lastCheck = time.Now()
		go func() {
			release, err := nativeupgrade.Latest(context.Background())
			updates <- updateResult{release: release, err: err, action: action}
			window.Wake()
		}()
	}
	const (
		openPlatformID   = 1
		startServicesID  = 3
		stopServicesID   = 4
		quitID           = 6
		checkUpdateID    = 14
		uninstallID      = 17
		connectCloudID   = 18
		openLogsID       = 20
		settingsID       = 21
		restartID        = 22
		accessPasswordID = 23
	)
	cloudTarget := func() (action, nodeURL string) {
		if cloudStatusUnavailable {
			return "", cloud.FleetNodeURL
		}
		switch cloud.Phase {
		case "reauthorize":
			return nativedesktop.DeviceReauthorize, ""
		case "unconfigured", "waiting":
			return nativedesktop.DeviceStart, ""
		case "failed":
			if !cloud.Configured {
				return nativedesktop.DeviceStart, ""
			}
		case "connected", "connecting", "reconnecting":
			if cloud.Phase == "connecting" && !cloud.Configured {
				return nativedesktop.DeviceStart, ""
			}
			return "", cloud.FleetNodeURL
		}
		return "", ""
	}
	iconPath := filepath.Join(program, "tier0.ico")
	var flyout *nativeui.Window
	var legacy *nativeui.TrayCard
	var compact *nativeui.EdgeTray
	if desktopEdge() {
		compact, err = nativeui.NewEdgeTray(runtimeenv.ProductName(), className+"-flyout", iconPath, language,
			nativeui.EdgeTrayActions{Open: openPlatformID, Restart: restartID, Settings: settingsID, Connect: connectCloudID,
				AccessPassword: accessPasswordID, Update: checkUpdateID, Quit: quitID})
		if err == nil {
			flyout = compact.Window
		}
	} else {
		legacy, err = nativeui.NewTrayCard(runtimeenv.ProductName(), className+"-flyout", iconPath,
			t("open_platform"), t("tray_open_logs"), t("tray_quit"), t("uninstall"), nativeui.TrayActions{
				Open: openPlatformID, Services: stopServicesID, Update: checkUpdateID, Logs: openLogsID,
				Cloud: connectCloudID, Quit: quitID, Uninstall: uninstallID,
			})
		if err == nil {
			flyout = legacy.Window
		}
	}
	if err != nil {
		if flyout != nil {
			flyout.Destroy()
		}
		window.Destroy()
		return err
	}
	defer func() {
		if compact != nil {
			compact.Destroy()
		} else {
			flyout.Destroy()
		}
	}()
	if readOnly {
		flyout.OnDeactivate = nil
	}
	needsRestart := func(p nativeui.Progress) bool {
		return p.Phase == "stopped" || trayServicesFailed(p)
	}
	command := func(id int) {
		if exiting || updateApplying || updateConfirming {
			return
		}
		switch id {
		case openLogsID:
			if err := nativeui.Open(logsDir); err != nil {
				nativeui.Error(runtimeenv.ProductName(), err.Error())
			}
		case connectCloudID:
			action, nodeURL := cloudTarget()
			if nodeURL != "" {
				if err := nativeui.Open(nodeURL); err != nil {
					nativeui.Error(runtimeenv.ProductName(), err.Error())
				}
				return
			}
			if !readOnly && action != "" {
				requestDesktop(action, false)
			}
		case restartID:
			if readOnly || restartPending || desktopBusy || !needsRestart(current.Progress) {
				return
			}
			mu.Lock()
			active := running
			mu.Unlock()
			if active {
				restartPending = true
				stop()
			} else {
				start(true)
			}
		case openPlatformID:
			openPlatform()
		case accessPasswordID:
			if compact != nil && !readOnly && !restartPending {
				requestDesktop("access-password", false)
			}
		case checkUpdateID:
			checkUpdate(checkForConfirmation)
		case startServicesID:
			if !readOnly {
				start(true)
			}
		case stopServicesID:
			if !readOnly {
				stop()
			}
		case quitID:
			if readOnly {
				window.Destroy()
				return
			}
			exiting = true
			restartPending = false
			stop()
			window.Wake()
		case uninstallID:
			if readOnly {
				return
			}
			cmd := exec.Command(filepath.Join(program, "Uninstall.exe"))
			cmd.Dir = program
			if err := cmd.Start(); err != nil {
				nativeui.Error(t("uninstall"), err.Error())
			} else {
				_ = cmd.Process.Release()
			}
		}
	}

	flyout.OnCommand = func(id int) {
		if compact != nil && id == settingsID {
			compact.ShowSettings()
			return
		}
		if compact != nil {
			compact.Hide()
		}
		flyout.Hide()
		if id == stopServicesID {
			mu.Lock()
			active := running
			mu.Unlock()
			if !active {
				id = startServicesID
			}
		}
		command(id)
	}
	edgeState := func() nativeui.EdgeTrayState {
		busy := exiting || updateApplying || updateConfirming
		presentation := nativeui.EdgeTrayState{
			Status: nativeui.StateLabel(current.Phase, language), Color: nativeui.Muted,
			CanOpen: canOpenPlatform() && !desktopBusy && !busy && !restartPending, CanQuit: !busy,
			Cloud: t("tray_cloud_" + cloud.Phase), CloudColor: nativeui.Muted,
			Connection: t("settings_connect_cloud"), Workspace: cloud.WorkspaceName,
			Version:  fmt.Sprintf("v%s · rev %d", strings.TrimPrefix(current.Version, "v"), current.Revision),
			Checking: updateBusy, CanUpdate: canUpdate && !busy && !updateBusy && !restartPending,
		}
		action, nodeURL := cloudTarget()
		presentation.CanAccessPassword = !readOnly && presentation.CanOpen
		presentation.CanConnect = !readOnly && !desktopBusy && !busy && (nodeURL != "" || action != "" && canOpenPlatform())
		presentation.CloudConnected = cloud.Phase == "connected" && !cloudStatusUnavailable
		presentation.CloudBound = cloud.Phase != "reauthorize" && (cloud.Configured || cloud.Phase == "connected")
		switch {
		case presentation.CloudBound:
			presentation.Connection = t("settings_cloud")
			presentation.Cloud = t("settings_not_connected")
			if presentation.CloudConnected {
				presentation.Cloud, presentation.CloudColor = t("tray_connected"), nativeui.TrayGreen
			} else if cloudStatusUnavailable {
				presentation.Cloud = t("tray_cloud_unknown")
			} else if cloud.Phase == "failed" || cloud.Reason == "FLEET_CLOUD_UNAVAILABLE" {
				presentation.CloudColor = nativeui.TrayAmber
			}
			if name := strings.TrimSpace(cloud.NodeName); name != "" {
				presentation.Cloud = name
			}
		case cloud.Phase == "failed" || cloud.Phase == "reauthorize":
			presentation.CloudColor = nativeui.TrayAmber
			if cloud.Phase == "reauthorize" {
				presentation.Cloud = t("settings_connect_cloud")
			}
		case cloudStatusUnavailable || cloud.Phase == "" || cloud.Phase == "unknown":
			presentation.Cloud = t("tray_cloud_unknown")
		default:
			presentation.Cloud = t("settings_connect_cloud")
		}
		switch {
		case restartPending:
			presentation.Status = t("state_stopping")
		case needsRestart(current.Progress):
			presentation.Status, presentation.Color = t("tray_service_fault"), nativeui.TrayAmber
			presentation.ShowRestart, presentation.CanRestart = !readOnly, !busy && !desktopBusy
		case current.Phase == "ready":
			presentation.Status, presentation.Color = t("tray_healthy"), nativeui.TrayGreen
		}
		return presentation
	}
	refreshFlyout := func() {
		mu.Lock()
		active, phase := running, serviceStatus.progress.Phase
		mu.Unlock()
		busy := exiting || updateApplying || updateConfirming
		if compact != nil {
			compact.Render(edgeState())
			return
		}
		cloudAction, nodeURL := cloudTarget()
		card := nativeui.TrayCardState{
			LocalTitle: t("tray_local"), CloudTitle: t("tray_cloud"),
			Version:       fmt.Sprintf("v%s · rev %d", strings.TrimPrefix(current.Version, "v"), current.Revision),
			Service:       t("tray_service_" + current.Phase),
			ServiceColor:  nativeui.ServiceColor(current.Phase),
			Cloud:         t("tray_cloud_" + cloud.Phase),
			CloudColor:    nativeui.Muted,
			NoticeColor:   nativeui.Muted,
			ServiceAction: t("start_services"), ServiceIcon: nativeui.TrayIconStart,
			UpdateAction: t("tray_update"),
			CanOpen:      canOpenPlatform() && !desktopBusy && !busy,
			CanControl:   !readOnly && !busy && phase != "stopping",
			CanUpdate:    canUpdate && !busy,
			CanUninstall: !readOnly && !busy,
		}
		if desktopEdge() && !readOnly && canOpenPlatform() {
			switch {
			case nodeURL != "":
				card.CloudAction = t("tray_open_fleet")
			case cloudAction != "":
				card.CloudAction = t("tray_open_auth")
			}
			card.CanOpenCloud = card.CloudAction != "" && !desktopBusy && !busy
		}
		if card.Service == "tray_service_"+current.Phase {
			card.Service = t("state_" + current.Phase)
		}
		if card.Cloud == "tray_cloud_"+cloud.Phase || !canOpenPlatform() {
			card.Cloud = t("tray_cloud_unknown")
		}
		if current.Phase == "ready" {
			card.Service = t("tray_running")
			card.ServiceColor = nativeui.TrayGreen
		}
		if current.Phase == "stopped" {
			card.Service = t("tray_stopped")
		}
		if cloud.Configured && cloud.WorkspaceName != "" {
			card.CloudTitle = cloud.WorkspaceName
		}
		if canOpenPlatform() && cloud.Phase == "connected" {
			card.CloudColor = nativeui.TrayGreen
			card.Cloud = t("tray_connected")
			if cloud.WorkspaceName != "" {
				card.CloudTitle = cloud.WorkspaceName
			}
		}
		if cloudAction != "" && canOpenPlatform() {
			card.CloudTitle = t("tray_cloud")
			card.Cloud = t("tray_connect")
		}
		if active {
			card.ServiceAction, card.ServiceIcon = t("stop_services"), nativeui.TrayIconStop
		}
		if updateBusy {
			card.UpdateAction = t("tray_checking")
		} else if available != nil {
			card.UpdateBadge = t("tray_new")
		}
		switch {
		case current.Phase == "failed":
			card.Notice, card.NoticeColor = t("tray_service_error"), nativeui.Red
		case canOpenPlatform() && (cloud.Phase == "failed" || cloud.Phase == "reauthorize"):
			card.Notice = cloud.Message
			if cloud.Phase == "reauthorize" {
				card.Notice = t("cloud_reauthorize")
			}
			card.NoticeColor = nativeui.Red
		case canOpenPlatform() && cloud.Sync != nil && cloud.Sync.State == "partialFailure":
			card.Notice = fmt.Sprintf(t("tray_sync_failed"), cloud.Sync.DefinitionsFailed, cloud.Sync.DeliveriesFailed)
			card.NoticeColor = nativeui.Red
		case canOpenPlatform() && cloud.Sync != nil && cloud.Sync.State == "pending":
			card.Notice = t("sync_pending")
		}
		legacy.Render(card)
	}
	menu := func() {
		if updateApplying {
			return
		}
		refreshFlyout()
		flyout.ShowByTray(window)
	}
	window.OnActivate = menu
	window.OnClose = window.Hide
	window.OnTray = func(event uint32) {
		switch event {
		case 0x205, 0x7b, 0x202, 0x400, 0x401:
			menu()
		}
	}
	window.OnTick = func() {
		if canUpdate && time.Since(lastCheck) >= time.Hour {
			checkUpdate(checkInBackground)
		}
		readyUpdates := updates
		if updateConfirming || exiting {
			readyUpdates = nil
		}
		select {
		case result := <-readyUpdates:
			updateBusy = false
			updateApplying = false
			if queuedUpdateCheck != checkInBackground {
				action := queuedUpdateCheck
				queuedUpdateCheck = checkInBackground
				checkUpdate(action)
				return
			}
			if result.err != nil && (result.action != checkInBackground || result.apply) {
				nativeui.Error(updateText("Update failed", "更新失败"), result.err.Error())
			}
			if !result.apply && result.err == nil {
				available = result.release
				lastRefresh = time.Time{}
				if result.action != checkInBackground && available == nil {
					nativeui.Info(runtimeenv.ProductName(), updateText("No newer compatible package was found.", "没有找到更新的兼容安装包。"))
				}
				if result.action == checkForConfirmation && available != nil {
					release := *available
					updateApplying = true
					go func() {
						defer window.Wake()
						err := launchWindowsUpdate(root, language, release)
						if errors.Is(err, errUpdateTargetChanged) {
							latest, err := nativeupgrade.Latest(context.Background())
							updates <- updateResult{release: latest, err: err, action: checkForConfirmation}
							return
						}
						updates <- updateResult{err: err, apply: true}
					}()
				}
			}
		default:
		}
		mu.Lock()
		p := serviceStatus.progress
		startupComplete := serviceStatus.startupComplete
		active := running
		mu.Unlock()
		if readOnly {
			var e error
			p, e = nativeui.ReadProgress(instance)
			if e != nil {
				p = nativeui.NewProgress()
				p.Phase = "unknown"
				p.Error = t("no_status")
			}
			if e == nil && p.Phase == "stopped" {
				serviceStatus = trayServiceStatus{}
			}
			if e == nil && p.Phase != "stopped" {
				h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(p.PID))
				var code uint32
				if err == nil {
					err = windows.GetExitCodeProcess(h, &code)
					windows.CloseHandle(h)
				}
				if err == nil && code == 259 {
					serviceStatus.observe(p)
					p = serviceStatus.progress
				} else {
					serviceStatus = trayServiceStatus{}
					if p.Phase != "failed" {
						p.Phase = "unknown"
						p.Error = t("supervisor_unavailable")
						for i := range p.Services {
							p.Services[i].State = "unknown"
						}
					}
				}
			}
		}
		if p.Phase != current.Phase || time.Since(lastRefresh) > time.Second {
			current = nativeui.ManagerStatus(instance, program, runtimeenv.ProductName(), p, language)
			if config, err := runtimeenv.ReadWindowsNetwork(instance); err == nil {
				current.URL = config.URL()
			}
			lastRefresh = time.Now()
		}
		select {
		case result := <-desktopResults:
			if result.action == "status" {
				statusBusy = false
				if result.generation != desktopGeneration {
					break
				}
			} else {
				desktopBusy = false
			}
			if result.err == nil {
				switch result.action {
				case "status", nativedesktop.DeviceStart, nativedesktop.DeviceReauthorize:
					cloud = result.result
					cloudStatusUnavailable = false
				}
				isAuthorization := result.action == nativedesktop.DeviceStart || result.action == nativedesktop.DeviceReauthorize
				if isAuthorization && cloud.Phase == "failed" && cloud.Message != "" {
					result.err = errors.New(cloud.Message)
				}
				skipOpen := result.silent && isAuthorization && result.result.Reused
				if !skipOpen && (result.action == "platform" || result.action == "access-password" || isAuthorization) && result.result.URL != "" && !exiting {
					result.err = nativeui.Open(result.result.URL)
				}
			}
			if result.err != nil && result.action == "status" {
				cloudStatusUnavailable = true
			}
			if result.err != nil && result.action != "status" {
				if result.silent {
					fmt.Fprintln(log, "Cloud setup:", result.err)
				} else if !exiting {
					nativeui.Error(runtimeenv.ProductName(), result.err.Error())
				}
			}
		default:
		}
		if desktopEdge() && !readOnly && !desktopBusy && !exiting && !updateApplying {
			if offerCloud && canOpenPlatform() {
				offerCloud = false
				requestDesktop(nativedesktop.DeviceStart, true)
			} else if !statusBusy && time.Since(lastCloudStatus) >= 5*time.Second {
				lastCloudStatus = time.Now()
				requestDesktop("status", true)
			}
		}
		tip := runtimeenv.ProductName() + " · " + t("state_"+p.Phase)
		if updateApplying {
			tip = runtimeenv.ProductName() + " · " + t("upgrade_in_progress")
		} else if available != nil {
			tip += " · " + t("update_available")
		}
		if tip != lastTip {
			window.TrayTip(tip)
			lastTip = tip
		}
		if p.Phase == "failed" && showStartupFailure && !startupComplete && !updateApplying && !exiting {
			showStartupFailure = false
			nativeui.Error(runtimeenv.ProductName(), current.Notice+"\r\n"+filepath.Join(logsDir, "launcher.log"))
		}
		if flyout.Visible() {
			refreshFlyout()
		}
		if restartPending && !active {
			restartPending = false
			start(true)
		}
		if exiting && !active {
			window.Destroy()
		}
	}
	trayIdentity := program
	if readOnly {
		trayIdentity += ":observer"
	}
	if err = window.AddTray(trayIdentity, runtimeenv.ProductName()+" · "+t("state_starting")); err != nil {
		window.Destroy()
		return err
	}
	if !readOnly {
		start(!background)
	} else {
		menu()
	}
	return window.Loop()
}
