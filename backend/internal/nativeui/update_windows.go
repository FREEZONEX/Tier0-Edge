package nativeui

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"time"
)

const UpdateProgressPrefix = "[upgrade-progress] "

const progressWindowHeight = 232

type ProgressScreen struct {
	Heading, Detail, Stage string
	Color                  uint32
}

// RunProgress uses one window for the download and application stages. The
// cancellation lock makes it impossible to cancel once installation has begun.
func RunProgress(title string, screen ProgressScreen, install *ProgressScreen, run func(context.Context, func(int), func() bool) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	w, err := NewLifecycleWindow(title, "Tier0NativeProgress", BISWidth, progressWindowHeight)
	if err != nil {
		return err
	}
	var result error
	cancel := w.startProgress(screen, install, run, func(err error) {
		result = err
		w.Destroy()
	})
	defer cancel()
	w.Show()
	if err := w.Loop(); err != nil {
		return err
	}
	return result
}

// ShowProgress replaces the content of an existing lifecycle window. The
// caller keeps its message loop and owns the window's completion behavior.
func (w *Window) ShowProgress(screen ProgressScreen, run func(func(int)) error, completed func(error)) {
	w.startProgress(screen, nil, func(_ context.Context, report func(int), _ func() bool) error {
		return run(report)
	}, completed)
}

func (w *Window) startProgress(screen ProgressScreen, install *ProgressScreen, run func(context.Context, func(int), func() bool) error, completed func(error)) context.CancelFunc {
	w.clearLifecycleContent()
	w.ResizeLifecycleProgress(w.lifecycle.width, progressWindowHeight)
	ctx, cancel := context.WithCancel(context.Background())
	hwnd := w.Handle
	wake := func() {
		user32.NewProc("PostMessageW").Call(hwnd, WakeMessage, 0, 0)
	}

	heading, detail := w.BISHeading(screen.Heading, screen.Detail, 40)
	stage := w.BISLabel(screen.Stage, 40, 139, 470, 24, 15, false, BISInk)
	percent := w.BISProgressPercent("0%", 132)
	bar := w.BISProgress(BISInset, 186, BISProgressWidth, screen.Color)

	var mu sync.Mutex
	position := 0
	var result error
	done, applying, rendered := false, install == nil, install == nil
	var closeAt time.Time
	w.OnClose = func() {
		mu.Lock()
		defer mu.Unlock()
		if !applying {
			cancel()
		}
	}
	w.OnCommand = nil
	w.OnTick = func() {
		mu.Lock()
		value, phase, finished, err := position, applying, done, result
		mu.Unlock()
		succeeded := err == nil
		if phase && !rendered {
			rendered = true
			heading.SetText(install.Heading)
			detail.SetText(install.Detail)
			stage.SetText(install.Stage)
		}
		bar.Position(value)
		percent.SetText(fmt.Sprintf("%d%%", value/10))
		if finished && succeeded && closeAt.IsZero() {
			closeAt = time.Now().Add(time.Second)
			time.AfterFunc(time.Second, wake)
		}
		if finished && (!succeeded || !time.Now().Before(closeAt)) {
			w.OnTick = nil
			cancel()
			completed(err)
		}
	}
	go func() {
		report := func(value int) {
			mu.Lock()
			position = max(position, min(value, 999))
			mu.Unlock()
			wake()
		}
		beginInstall := func() bool {
			mu.Lock()
			defer mu.Unlock()
			if ctx.Err() != nil {
				return false
			}
			applying, position = true, 0
			wake()
			return true
		}
		err := run(ctx, report, beginInstall)
		mu.Lock()
		result, done = err, true
		if err == nil {
			position = 1000
		}
		mu.Unlock()
		wake()
	}()
	return cancel
}

func DownloadUpdateScreen(language string) ProgressScreen {
	return ProgressScreen{
		Heading: Text(language, "update_download_heading"), Detail: Text(language, "update_download_detail"),
		Stage: Text(language, "update_download_stage"), Color: BISLime,
	}
}

func InstallUpdateScreen(language string) ProgressScreen {
	return ProgressScreen{
		Heading: Text(language, "update_install_heading"), Detail: Text(language, "update_install_detail"),
		Stage: Text(language, "update_install_stage"), Color: BISLime,
	}
}
