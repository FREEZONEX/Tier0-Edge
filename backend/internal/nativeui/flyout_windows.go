package nativeui

import (
	"syscall"
	"unsafe"
)

// NewTrayFlyout is a non-modal tool window. Closing it never stops services.
func NewTrayFlyout(title, className, icon string, width, height int) (*Window, error) {
	return newTrayFlyout(title, className, icon, width, height, 2)
}

func newTrayFlyout(title, className, icon string, width, height int, corner uint32) (*Window, error) {
	f, err := NewWindow(title, className, icon, width, height)
	if err != nil {
		return nil, err
	}
	f.modal = true                                                               // Destruction must not terminate the owner's message loop.
	user32.NewProc("SetWindowLongPtrW").Call(f.Handle, ^uintptr(15), 0x80000000) // WS_POPUP
	user32.NewProc("SetWindowLongPtrW").Call(f.Handle, ^uintptr(19), 0x80)       // WS_EX_TOOLWINDOW
	f.SizeTray(width, height)
	f.OnClose, f.OnDeactivate = f.Hide, f.Hide
	f.ManagerTheme()
	dwm := syscall.NewLazyDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute")
	if dwm.Find() == nil {
		dwm.Call(f.Handle, 33, uintptr(unsafe.Pointer(&corner)), 4)
		if corner == 3 {
			border := BISBorder
			dwm.Call(f.Handle, 34, uintptr(unsafe.Pointer(&border)), 4)
		}
	}
	return f, nil
}

func (w *Window) SizeTray(width, height int) {
	user32.NewProc("SetWindowPos").Call(w.Handle, 0, 0, 0, w.px(width), w.px(height), 0x36)
}

func (w *Window) PlaceTrayControl(control Control, x, y, width, height int) {
	user32.NewProc("SetWindowPos").Call(control.Handle, 0, w.px(x), w.px(y), w.px(width), w.px(height), 0x14)
}

func (w *Window) Visible() bool {
	visible, _, _ := user32.NewProc("IsWindowVisible").Call(w.Handle)
	return visible != 0
}

func (w *Window) ShowByTray(owner *Window) {
	var cursor point
	user32.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&cursor)))
	if owner.tray != nil {
		identifier := struct {
			Size   uint32
			Window uintptr
			ID     uint32
			GUID   [16]byte
		}{Window: owner.Handle, ID: 1, GUID: owner.tray.GUID}
		identifier.Size = uint32(unsafe.Sizeof(identifier))
		var bounds rect
		if result, _, _ := shell32.NewProc("Shell_NotifyIconGetRect").Call(uintptr(unsafe.Pointer(&identifier)), uintptr(unsafe.Pointer(&bounds))); result == 0 {
			cursor = point{(bounds.Left + bounds.Right) / 2, bounds.Top}
		}
	}
	monitor, _, _ := user32.NewProc("MonitorFromPoint").Call(uintptr(uint64(uint32(cursor.X))|uint64(uint32(cursor.Y))<<32), 2)
	info := struct {
		Size          uint32
		Monitor, Work rect
		Flags         uint32
	}{}
	info.Size = uint32(unsafe.Sizeof(info))
	user32.NewProc("GetMonitorInfoW").Call(monitor, uintptr(unsafe.Pointer(&info)))
	var size rect
	user32.NewProc("GetWindowRect").Call(w.Handle, uintptr(unsafe.Pointer(&size)))
	width, height := size.Right-size.Left, size.Bottom-size.Top
	gap := int32(w.px(8))
	x, y := cursor.X-width/2, cursor.Y-height-gap
	if y < info.Work.Top {
		y = info.Work.Top + gap
	}
	if y+height > info.Work.Bottom {
		y = info.Work.Bottom - height - gap
	}
	if x+width > info.Work.Right {
		x = info.Work.Right - width - gap
	}
	if x < info.Work.Left {
		x = info.Work.Left + gap
	}
	// SWP_SHOWWINDOW does not inherit the launcher's STARTUPINFO show state.
	user32.NewProc("SetWindowPos").Call(w.Handle, 0, uintptr(x), uintptr(y), 0, 0, 0x45)
	user32.NewProc("SetForegroundWindow").Call(w.Handle)
}

type TrayButtonKind uint8

const (
	TrayAction TrayButtonKind = iota
	TrayDanger
	TrayStatus
)

const (
	TrayIconStart    = "\ue768"
	TrayIconStop     = "\ue71a"
	TrayIconRefresh  = "\ue895"
	TrayIconFolder   = "\ue8b7"
	TrayIconPower    = "\ue7e8"
	TrayIconTrash    = "\ue74d"
	TrayIconExternal = "\ue8a7"
	TrayIconLocal    = "\ue7f4"
	TrayIconCloud    = "\ue753"
)

const TrayGreen uint32 = 0x21d591

type trayButtonStyle struct {
	kind             TrayButtonKind
	icon, badge      string
	iconFont         uintptr
	title, subtitle  string
	statusColor      uint32
	subtitleFont     uintptr
	hover            bool
	flat, emphasized bool
}

func (w *Window) TrayButton(text string, id int, kind TrayButtonKind, icon string, x, y, width, height int) Control {
	c := w.LinkButton(text, id, x, y, width, height)
	color := Ink
	if kind == TrayDanger {
		color = Red
	}
	w.Style(c, 13, false, color, White)
	style := w.theme.styles[c.Handle]
	style.tray = &trayButtonStyle{kind: kind, icon: icon, iconFont: w.trayFont(15, "Segoe MDL2 Assets")}
	if kind == TrayStatus {
		style.tray.subtitleFont = w.trayFont(11, "Segoe UI")
	}
	w.theme.styles[c.Handle] = style
	return c
}

func (w *Window) trayFont(size int, family string) uintptr {
	font, _, _ := gdi32.NewProc("CreateFontW").Call(uintptr(-int(w.px(size))), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(textPointer(family))))
	w.theme.fonts = append(w.theme.fonts, font)
	return font
}

func (w *Window) SetTrayIcon(c Control, icon string) {
	s := w.theme.styles[c.Handle].tray
	if s.icon != icon {
		s.icon = icon
		invalidateTrayControl(c.Handle)
	}
}

func (w *Window) SetTrayBadge(c Control, badge string) {
	s := w.theme.styles[c.Handle].tray
	if s.badge != badge {
		s.badge = badge
		invalidateTrayControl(c.Handle)
	}
}

func invalidateTrayControl(handle uintptr) {
	user32.NewProc("InvalidateRect").Call(handle, 0, 0)
}

// The complete status row is one native button, including keyboard activation.
func (w *Window) SetTrayStatusButton(c Control, title, subtitle string, color uint32) {
	s := w.theme.styles[c.Handle].tray
	if s.title == title && s.subtitle == subtitle && s.statusColor == color {
		return
	}
	s.title, s.subtitle, s.statusColor = title, subtitle, color
	c.SetText(title + ". " + subtitle)
	invalidateTrayControl(c.Handle)
}

func (w *Window) RefreshTrayHover() {
	var cursor point
	user32.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&cursor)))
	handle, _, _ := user32.NewProc("WindowFromPoint").Call(uintptr(uint64(uint32(cursor.X)) | uint64(uint32(cursor.Y))<<32))
	for hwnd, s := range w.theme.styles {
		if s.tray != nil && s.tray.hover != (hwnd == handle) {
			s.tray.hover = hwnd == handle
			invalidateTrayControl(hwnd)
		}
	}
}

func (w *Window) drawTrayButton(d *drawItem, s controlStyle) {
	b := s.tray
	disabled := d.State&4 != 0
	if b.flat {
		w.drawFlatTrayButton(d, s, disabled)
		return
	}
	bg, fg := White, s.foreground
	if b.kind == TrayStatus {
		bg = 0xf8f8f7
	}
	if disabled {
		fg = 0x8c847b
	}
	keyboardFocus := d.State&0x10 != 0 && d.State&0x200 == 0
	if !disabled && (b.hover || d.State&1 != 0 || keyboardFocus) {
		bg = Surface
	}
	r := d.Bounds
	user32.NewProc("FillRect").Call(d.DC, uintptr(unsafe.Pointer(&r)), w.brush(White))
	if bg != White {
		w.trayShape(d.DC, r, bg, 10)
	}
	textBounds := r
	textBounds.Left += int32(w.px(34))
	textBounds.Right -= int32(w.px(10))
	iconBounds := r
	iconBounds.Left += int32(w.px(9))
	if b.badge != "" {
		badge := r
		badge.Right -= int32(w.px(7))
		badge.Left = badge.Right - int32(w.px(38))
		badge.Top += int32(w.px(4))
		badge.Bottom -= int32(w.px(4))
		w.trayShape(d.DC, badge, 0xede9e5, 8)
		w.trayText(d.DC, badge, s.font, Ink, b.badge, 1)
		dot := rect{Left: badge.Left - int32(w.px(12)), Top: r.Top + int32(w.px(10))}
		dot.Right, dot.Bottom = dot.Left+int32(w.px(6)), dot.Top+int32(w.px(6))
		w.trayShape(d.DC, dot, 0x2730ed, 7)
		textBounds.Right = dot.Left - int32(w.px(8))
	}
	if b.kind == TrayStatus {
		iconBounds.Right = iconBounds.Left + int32(w.px(18))
		w.trayText(d.DC, iconBounds, b.iconFont, fg, b.icon, 1)
		textBounds.Left = r.Left + int32(w.px(36))
		textBounds.Top, textBounds.Bottom = r.Top+int32(w.px(4)), r.Top+int32(w.px(23))
		w.trayText(d.DC, textBounds, s.font, fg, b.title, 0x8000)
		dot := rect{Left: textBounds.Left, Top: r.Top + int32(w.px(28))}
		dot.Right, dot.Bottom = dot.Left+int32(w.px(6)), dot.Top+int32(w.px(6))
		w.trayShape(d.DC, dot, b.statusColor, 6)
		textBounds.Left += int32(w.px(13))
		textBounds.Top, textBounds.Bottom = r.Top+int32(w.px(22)), r.Top+int32(w.px(40))
		w.trayText(d.DC, textBounds, b.subtitleFont, Muted, b.subtitle, 0x8000)
	} else {
		w.trayText(d.DC, iconBounds, b.iconFont, fg, b.icon, 0)
		w.trayText(d.DC, textBounds, s.font, fg, (Control{Handle: d.Window}).Text(), 0x8000)
	}
}

func (w *Window) trayText(dc uintptr, bounds rect, font uintptr, color uint32, text string, flags uintptr) {
	gdi32.NewProc("SetBkMode").Call(dc, 1)
	gdi32.NewProc("SetTextColor").Call(dc, uintptr(color))
	old, _, _ := gdi32.NewProc("SelectObject").Call(dc, font)
	user32.NewProc("DrawTextW").Call(dc, uintptr(unsafe.Pointer(textPointer(text))), ^uintptr(0), uintptr(unsafe.Pointer(&bounds)), flags|0x824)
	gdi32.NewProc("SelectObject").Call(dc, old)
}

func (w *Window) trayShape(dc uintptr, bounds rect, color uint32, radius int) {
	pen, _, _ := gdi32.NewProc("GetStockObject").Call(8)
	oldPen, _, _ := gdi32.NewProc("SelectObject").Call(dc, pen)
	oldBrush, _, _ := gdi32.NewProc("SelectObject").Call(dc, w.brush(color))
	gdi32.NewProc("RoundRect").Call(dc, uintptr(bounds.Left), uintptr(bounds.Top), uintptr(bounds.Right), uintptr(bounds.Bottom), w.px(radius), w.px(radius))
	gdi32.NewProc("SelectObject").Call(dc, oldBrush)
	gdi32.NewProc("SelectObject").Call(dc, oldPen)
}
