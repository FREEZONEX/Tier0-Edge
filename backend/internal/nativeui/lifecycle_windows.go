package nativeui

import (
	"backend/internal/runtimeenv"
	"context"
	_ "embed"
	"fmt"
	"runtime"
	"unsafe"
)

// BIS colors are COLORREF values (blue, green, red).
const (
	BISInk     uint32 = 0x191a15
	BISMuted   uint32 = 0x878787
	BISBorder  uint32 = 0xebebeb
	BISSurface uint32 = 0xf9f9f9
	BISLime    uint32 = 0x68f3cb
	BISRed     uint32 = 0x3636dd

	BISWidth         = 680
	BISInset         = 40
	BISContent       = BISWidth - 2*BISInset
	BISProgressWidth = BISContent - 2
)

func NewLifecycleWindow(title, className string, width, height int) (*Window, error) {
	const style = 0x80000000 | 0x00080000 | 0x00020000 | 0x00010000 | 0x02000000 // popup, system menu, min/max, clip children
	const appWindow = 0x00040000                                                 // WS_EX_APPWINDOW keeps minimized dialogs accessible from the taskbar.
	w, err := newWindow(title, className, "", width, height+captionHeight+1, style, appWindow)
	if err != nil {
		return nil, err
	}
	w.ManagerTheme()
	w.initLifecycleFrame(title, width, height)
	return w, nil
}

func (w *Window) BISHeading(title, detail string, y int) (Control, Control) {
	return w.BISLabel(title, BISInset, y, BISContent, 38, 28, true, BISInk),
		w.BISLabel(detail, BISInset, y+44, BISContent, 24, 15, false, BISMuted)
}

func (w *Window) BISLabel(text string, x, y, width, height, size int, bold bool, color uint32) Control {
	return w.ManagerLabel(text, x, y, width, height, size, bold, color, White)
}

func (w *Window) PathLabel(text string, x, y, width, height int) Control {
	const pathEllipsis = 0x8000
	c := w.child("STATIC", text, pathEllipsis, 0, x, y, width, height)
	w.Style(c, 15, false, BISMuted, White)
	return c
}

func (w *Window) BISRightLabel(text string, x, y, width, height, size int, bold bool) Control {
	const alignRightEllipsis = 0x4002
	c := w.child("STATIC", text, alignRightEllipsis, 0, x, y, width, height)
	w.Style(c, size, bold, BISInk, White)
	return c
}

func (w *Window) BISProgressPercent(text string, y int) Control {
	const width = 120
	return w.BISRightLabel(text, BISInset+BISProgressWidth-width, y, width, 38, 32, false)
}

func (w *Window) BISButton(text string, id, x, y, width int, fill uint32) Control {
	return w.bisButton(text, id, x, y, width, fill, White)
}

func (w *Window) bisButton(text string, id, x, y, width int, fill, canvas uint32) Control {
	c := w.child("BUTTON", text, 0x10000|0xb, id, x, y, width, 40)
	w.Style(c, 14, true, BISInk, fill)
	s := w.theme.styles[c.Handle]
	s.button, s.corner, s.canvas = true, 8, canvas
	if fill == BISRed {
		s.foreground = White
	}
	w.theme.styles[c.Handle] = s
	return c
}

func (w *Window) BISDivider(y, width int) Control {
	c := w.Label("", BISInset, y, width, 1)
	w.theme.styles[c.Handle] = controlStyle{background: BISBorder}
	return c
}

// ShowInstallComplete restores the titled completion window and success heading.
func (w *Window) ShowInstallComplete(title, detail string) {
	w.clearLifecycleContent()
	w.ResizeLifecycle(332)
	w.BISStatusIcon(40, true)
	w.BISHeading(title, detail, 112)
}

func (w *Window) BISAuthorizationCard(title, detail, action string, id, y int) (Control, Control, Control) {
	const padding, buttonWidth, gap = 16, 78, 16
	width := BISContent - 2 // The window border takes one pixel on each side.
	x := BISInset + padding
	bodyWidth := width - 2*padding - buttonWidth - gap
	w.addLifecycleDecoration(BISInset, y, width, 84, BISSurface, 0, 0)
	return w.ManagerLabel(title, x, y+padding, bodyWidth, 24, 14, true, BISInk, BISSurface),
		w.ManagerLabel(detail, x, y+padding+28, bodyWidth, 24, 14, false, BISMuted, BISSurface),
		w.bisButton(action, id, x+bodyWidth+gap, y+22, buttonWidth, BISLime, BISSurface)
}

func (w *Window) BISEdit(value string, id, x, y, width int) (Control, [2]Control) {
	border := w.Label("", x, y, width, 42)
	w.theme.styles[border.Handle] = controlStyle{background: BISBorder}
	fill := w.Label("", x+1, y+1, width-2, 40)
	w.theme.styles[fill.Handle] = controlStyle{background: White}
	c := w.child("EDIT", value, 0x10000|0x80, id, x+13, y+10, width-26, 24)
	w.Style(c, 15, false, BISInk, White)
	return c, [2]Control{border, fill}
}

func (w *Window) BISRow(label, value string, y int) {
	w.BISLabel(label, BISInset, y, 120, 24, 14, false, BISMuted)
	w.BISRightLabel(value, BISInset+128, y, BISContent-128, 24, 15, false)
}

//go:embed assets/bis-check.png
var bisCheck []byte

//go:embed assets/bis-alert.png
var bisAlert []byte

//go:embed assets/bis-arrow.png
var bisArrow []byte

func (w *Window) bisImage(png []byte, x, y, size, imageSize int, fill uint32) bool {
	icon := w.lifecycleIcon(png, imageSize)
	if icon == 0 {
		return false
	}
	w.addLifecycleDecoration(x, y, size, size, fill, icon, imageSize)
	return true
}

func (w *Window) BISStatusIcon(y int, success bool) {
	w.bisStatusIcon(BISInset, y, success)
}

func (w *Window) bisStatusIcon(x, y int, success bool) {
	symbol, color, fill, image := "!", BISRed, uint32(0xebebfe), bisAlert
	if success {
		symbol, color, fill, image = "✓", 0x508f11, 0xf1fae9, bisCheck
	}
	if w.bisImage(image, x, y, 48, 26, fill) {
		return
	}
	w.bisTextIcon(symbol, x, y, color, fill)
}

func (w *Window) bisTextIcon(symbol string, x, y int, color, fill uint32) {
	c := w.CenteredLabel(symbol, x, y, 48, 48, 26, color, fill)
	region, _, _ := gdi32.NewProc("CreateEllipticRgn").Call(0, 0, w.px(48), w.px(48))
	if region != 0 {
		if applied, _, _ := user32.NewProc("SetWindowRgn").Call(c.Handle, region, 0); applied == 0 {
			gdi32.NewProc("DeleteObject").Call(region)
		}
	}
}

func (w *Window) bisVersionCard(x int, caption string, v Version, target bool) {
	const y, width, height = 132, 273, 130
	fill := White
	if target {
		fill = BISSurface
	}
	panel := w.Label("", x, y, width, height)
	w.theme.styles[panel.Handle] = controlStyle{background: BISBorder}
	inner := w.Label("", x+1, y+1, width-2, height-2)
	w.theme.styles[inner.Handle] = controlStyle{background: fill}
	w.ManagerLabel(caption, x+21, y+21, width-42, 24, 14, false, BISMuted, fill)
	w.ManagerLabel("v"+v.Number, x+21, y+57, width-42, 28, 22, true, BISInk, fill)
	color := BISMuted
	if target {
		color = BISInk
	}
	w.ManagerLabel(fmt.Sprintf("revision %d", v.Revision), x+21, y+87, width-42, 24, 14, target, color, fill)
}

type Version struct {
	Number   string
	Revision uint32
}

type UpgradeConfirmation struct {
	Title, Heading, Detail, CurrentLabel, TargetLabel, Action string
	Current, Target                                           Version
}

// RunConfirmedUpgrade keeps the confirmation window open for the whole update.
// With no update callback, the action simply closes the version comparison.
func RunConfirmedUpgrade(owner *Window, dialog UpgradeConfirmation, screen ProgressScreen, install *ProgressScreen, run func(context.Context, func(int), func() bool) error) (bool, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	w, err := NewLifecycleWindow(dialog.Title, "Tier0NativeUpgradeConfirmation", BISWidth, 388)
	if err != nil {
		return false, err
	}
	w.BISHeading(dialog.Heading, dialog.Detail, 40)
	w.bisVersionCard(40, dialog.CurrentLabel, dialog.Current, false)
	if !w.bisImage(bisArrow, 330, 187, 20, 20, White) {
		w.BISLabel("→", 331, 183, 22, 24, 20, true, BISMuted)
	}
	w.bisVersionCard(367, dialog.TargetLabel, dialog.Target, true)
	w.BISDivider(294, BISContent)
	w.BISButton(dialog.Action, 1, 576, 319, 64, BISLime)
	var confirmed bool
	var result error
	var cancel context.CancelFunc
	w.OnCommand = func(id int) {
		if id != 1 {
			return
		}
		confirmed = true
		if run == nil {
			w.Destroy()
			return
		}
		if owner != nil {
			owner.Hide()
		}
		cancel = w.startProgress(screen, install, run, func(err error) {
			result = err
			w.Destroy()
		})
	}
	err = runLifecycleDialog(w, owner)
	if cancel != nil {
		cancel()
	}
	if err != nil {
		return confirmed, err
	}
	return confirmed, result
}

func runLifecycleDialog(w, owner *Window) error {
	if owner != nil {
		return w.Dialog(owner)
	}
	w.modal = true
	w.Show()
	return w.Loop()
}

func LifecycleError(owner *Window, title, heading, detail, okay string) {
	showMessage(owner, title, heading, detail, okay, "", true)
}

// LifecycleConfirm shares the notice layout and treats closing or Escape as cancel.
func LifecycleConfirm(owner *Window, title, heading, detail, action, cancel string) bool {
	return showMessage(owner, title, heading, detail, action, cancel, false)
}

func showDefaultNotice(title, detail string, failure bool) {
	locale, _, _ := kernel32.NewProc("GetUserDefaultUILanguage").Call()
	language := "en"
	if locale&0x3ff == 4 {
		language = "zh-CN"
	}
	if runtimeenv.IsEdge() {
		language = DefaultLanguage()
	}
	name := "notice_heading"
	if failure {
		name = "error_heading"
	}
	showMessage(nil, title, Text(language, name), detail, Text(language, "ok"), "", failure)
}

func showMessage(owner *Window, title, heading, detail, action, cancel string, failure bool) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if owner == nil {
		active, _, _ := user32.NewProc("GetActiveWindow").Call()
		owner = windowsByHandle[active]
	}
	w, err := NewLifecycleWindow(title, "Tier0NativeNotice", 520, 288)
	if err != nil {
		handle, flags := uintptr(0), uintptr(0x40)
		if owner != nil {
			handle = owner.Handle
		}
		if failure {
			flags = 0x10
		}
		if cancel != "" {
			flags = 0x4 | 0x20 | 0x100 // Only used if the shared window cannot be created.
		}
		result, _, _ := user32.NewProc("MessageBoxW").Call(handle, uintptr(unsafe.Pointer(textPointer(detail))), uintptr(unsafe.Pointer(textPointer(title))), flags)
		return cancel != "" && result == 6
	}
	if failure {
		w.bisStatusIcon(32, 32, false)
	} else {
		w.bisTextIcon("i", 32, 32, 0x8b5926, 0xf8f0e8)
	}
	w.BISLabel(heading, 32, 100, 456, 38, 28, true, BISInk)
	body := w.child("EDIT", detail, 0x00200000|0x10000|0x40|4|0x800, 10, 32, 146, 456, 168)
	w.Style(body, 15, false, BISMuted, White)
	const minLines, maxLines = 1, 7
	lines, _, _ := user32.NewProc("SendMessageW").Call(body.Handle, 0xba, 0, 0) // EM_GETLINECOUNT
	height := 24 * max(minLines, min(maxLines, int(lines)))
	if lines <= maxLines {
		user32.NewProc("ShowScrollBar").Call(body.Handle, 1, 0)
	}
	// Retain selection and keyboard scrolling for longer diagnostic text.
	user32.NewProc("SetWindowPos").Call(body.Handle, 0, 0, 0, w.px(456), w.px(height), 0x16)
	bottom := 146 + height + 32
	line := w.Label("", 32, bottom, 456, 1)
	w.theme.styles[line.Handle] = controlStyle{background: BISBorder}
	actionWidth := 64
	var focus Control
	if cancel != "" {
		actionWidth = 104
		focus = w.BISButton(cancel, 2, 268, bottom+21, 104, White)
	}
	confirm := w.BISButton(action, 1, 488-actionWidth, bottom+21, actionWidth, BISLime)
	if cancel == "" {
		focus = confirm
	}
	w.defaultButton = focus
	confirmed := false
	w.OnCommand = func(id int) {
		if id == 1 {
			confirmed = true
			w.Destroy()
		} else if id == 2 {
			w.Destroy()
		}
	}
	w.ResizeLifecycle(bottom + 85)
	w.OnTick = func() {
		w.OnTick = nil
		user32.NewProc("SetFocus").Call(focus.Handle)
	}
	w.Wake()
	if err := runLifecycleDialog(w, owner); err != nil {
		return false
	}
	return confirmed
}
