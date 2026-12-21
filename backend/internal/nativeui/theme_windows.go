package nativeui

import (
	"syscall"
	"unsafe"
)

type managerTheme struct {
	styles  map[uintptr]controlStyle
	brushes map[uint32]uintptr
	fonts   []uintptr
	artwork map[string]uintptr
}
type controlStyle struct {
	foreground, background uint32
	font                   uintptr
	button                 bool
	corner                 int
	image                  uintptr
	canvas                 uint32
	checkboxFill           uint32
	progressFill           uint32
	caption                bool
	link                   bool
	indicator              bool
	glyph                  string
	tray                   *trayButtonStyle
}
type drawItem struct {
	Kind, ID, ItemID, Action, State uint32
	Window, DC                      uintptr
	Bounds                          rect
	Data                            uintptr
}

const windowsUIFont = "Segoe UI"

const (
	Ink      uint32 = 0x18120d
	Muted    uint32 = 0x666c64
	White    uint32 = 0xffffff
	Surface  uint32 = 0xf3f6f5
	Border   uint32 = 0xe1e6e1
	Lime     uint32 = 0x27eab5
	LimeTint uint32 = 0xddf6eb
	Green    uint32 = 0x287536
	Red      uint32 = 0x2b33b3
)

func (w *Window) drawBISButtonBackground(d *drawItem, s controlStyle, fill uint32) {
	user32.NewProc("FillRect").Call(d.DC, uintptr(unsafe.Pointer(&d.Bounds)), w.brush(s.canvas))
	outline := fill
	if d.State&4 != 0 {
		outline = 0xf6f6f6
	} else if fill == White || fill == BISSurface {
		outline = BISBorder
	}

	bounds := d.Bounds
	diameter := int32(w.px(s.corner))
	w.fillRoundedRect(d.DC, bounds, diameter, outline)
	if outline != fill {
		border := int32(w.px(1))
		bounds.Left += border
		bounds.Top += border
		bounds.Right -= border
		bounds.Bottom -= border
		w.fillRoundedRect(d.DC, bounds, diameter-2*border, fill)
	}
}

func (w *Window) fillRoundedRect(dc uintptr, bounds rect, diameter int32, color uint32) {
	const nullPen = 8
	pen, _, _ := gdi32.NewProc("GetStockObject").Call(nullPen)
	oldPen, _, _ := gdi32.NewProc("SelectObject").Call(dc, pen)
	oldBrush, _, _ := gdi32.NewProc("SelectObject").Call(dc, w.brush(color))
	ellipseWidth := min(diameter, bounds.Right-bounds.Left)
	gdi32.NewProc("RoundRect").Call(dc,
		uintptr(bounds.Left), uintptr(bounds.Top), uintptr(bounds.Right), uintptr(bounds.Bottom), uintptr(ellipseWidth), uintptr(diameter))
	gdi32.NewProc("SelectObject").Call(dc, oldBrush)
	gdi32.NewProc("SelectObject").Call(dc, oldPen)
}

func (w *Window) ManagerTheme() {
	w.theme = &managerTheme{styles: map[uintptr]controlStyle{}, brushes: map[uint32]uintptr{}}
	// The same light surface is used by the desktop lifecycle windows.
	user32.NewProc("SetClassLongPtrW").Call(w.Handle, ^uintptr(9), w.brush(White))
}
func (w *Window) brush(color uint32) uintptr {
	if b := w.theme.brushes[color]; b != 0 {
		return b
	}
	b, _, _ := gdi32.NewProc("CreateSolidBrush").Call(uintptr(color))
	w.theme.brushes[color] = b
	return b
}
func (w *Window) createFont(size, weight int, family string) uintptr {
	font, _, _ := gdi32.NewProc("CreateFontW").Call(
		uintptr(int64(-size*w.Scale/96)), 0, 0, 0, uintptr(weight), 0, 0, 0, 1, 0, 0, 5, 0,
		uintptr(unsafe.Pointer(textPointer(family))))
	return font
}

func (w *Window) Style(c Control, size int, bold bool, foreground, background uint32, family ...string) {
	weight := 400
	switch {
	case bold && w.lifecycle != nil:
		weight = 500
	case bold:
		weight = 600
	}
	fontName := windowsUIFont
	if len(family) > 0 {
		fontName = family[0]
	}
	f := w.createFont(size, weight, fontName)
	w.theme.fonts = append(w.theme.fonts, f)
	s := w.theme.styles[c.Handle]
	s.foreground = foreground
	s.background = background
	s.font = f
	w.theme.styles[c.Handle] = s
	user32.NewProc("SendMessageW").Call(c.Handle, 0x30, f, 1)
}
func (w *Window) ManagerLabel(text string, x, y, width, height, size int, bold bool, fg, bg uint32) Control {
	c := w.Label(text, x, y, width, height)
	w.Style(c, size, bold, fg, bg)
	return c
}
func (w *Window) ManagerButton(text string, id, x, y, width, height int, primary bool) Control {
	c := w.child("BUTTON", text, 0x10000|0xb, id, x, y, width, height)
	bg := White
	if primary {
		bg = Lime
	}
	w.Style(c, 15, true, Ink, bg)
	s := w.theme.styles[c.Handle]
	s.button = true
	w.theme.styles[c.Handle] = s
	return c
}
func (w *Window) DangerButton(text string, id, x, y, width, height int) Control {
	c := w.ManagerButton(text, id, x, y, width, height, false)
	s := w.theme.styles[c.Handle]
	s.foreground, s.background = White, Red
	w.theme.styles[c.Handle] = s
	return c
}
func (w *Window) LinkButton(text string, id, x, y, width, height int) Control {
	c := w.child("BUTTON", text, 0x10000|0xb, id, x, y, width, height)
	w.Style(c, 16, false, Green, White)
	s := w.theme.styles[c.Handle]
	s.button, s.link = true, true
	w.theme.styles[c.Handle] = s
	return c
}
func (w *Window) PasswordToggle(id, x, y int) Control {
	c := w.child("BUTTON", "", 0x10000|0xb, id, x, y, 36, 30)
	w.Style(c, 16, false, Ink, White, "Segoe MDL2 Assets")
	s := w.theme.styles[c.Handle]
	s.button = true
	w.theme.styles[c.Handle] = s
	w.SetPasswordVisible(&c, false)
	return c
}
func (w *Window) SetPasswordVisible(c *Control, visible bool) {
	s := w.theme.styles[c.Handle]
	glyph, title := "\ue890", "显示密码"
	if visible {
		glyph, title = "\ued1a", "隐藏密码"
	}
	s.glyph = glyph
	w.theme.styles[c.Handle] = s
	c.SetText(title)
}
func (w *Window) Divider(x, y, width int) {
	c := w.Label("", x, y, width, 1)
	w.theme.styles[c.Handle] = controlStyle{background: Border}
}
func ServiceColor(state string) uint32 {
	switch state {
	case "ready", "running":
		return Green
	case "failed":
		return Red
	case "starting":
		return 0x36a3da
	default:
		return Muted
	}
}
func (w *Window) Tint(c Control, color uint32) {
	s := w.theme.styles[c.Handle]
	if s.foreground == color {
		return
	}
	s.foreground = color
	w.theme.styles[c.Handle] = s
	user32.NewProc("InvalidateRect").Call(c.Handle, 0, 1)
}
func (w *Window) SetIndicator(c Control, visible bool) {
	s := w.theme.styles[c.Handle]
	if s.indicator == visible {
		return
	}
	s.indicator = visible
	w.theme.styles[c.Handle] = s
	user32.NewProc("InvalidateRect").Call(c.Handle, 0, 1)
}
func (w *Window) ManagerIcon(x, y, size int) Control {
	c := w.child("STATIC", "", 3, 0, x, y, size, size)
	icon, _, _ := user32.NewProc("CopyImage").Call(w.icon, 1, w.px(size), w.px(size), 0)
	user32.NewProc("SendMessageW").Call(c.Handle, 0x170, icon, 0)
	// Window owns the copied image until destruction.
	if w.OnDestroy == nil {
		w.OnDestroy = func() { user32.NewProc("DestroyIcon").Call(icon) }
	}
	return c
}
func (w *Window) CenteredLabel(text string, x, y, width, height, size int, fg, bg uint32) Control {
	const centerSingleLine = 0x201
	c := w.child("STATIC", text, centerSingleLine, 0, x, y, width, height)
	w.Style(c, size, true, fg, bg)
	return c
}
func (w *Window) themeMessage(message uint32, wp, lp uintptr) (uintptr, bool) {
	if w.theme == nil {
		return 0, false
	}
	switch message {
	case 0x20: // WM_SETCURSOR is forwarded by child buttons to their parent.
		if s, ok := w.theme.styles[wp]; ok && s.tray != nil && lp&0xffff == 1 {
			enabled, _, _ := user32.NewProc("IsWindowEnabled").Call(wp)
			if enabled != 0 {
				cursor, _, _ := user32.NewProc("LoadCursorW").Call(0, 32649) // IDC_HAND
				user32.NewProc("SetCursor").Call(cursor)
				return 1, true
			}
		}
	case 0x138, 0x133, 0x135:
		s, ok := w.theme.styles[lp]
		if !ok {
			return 0, false
		}
		gdi32.NewProc("SetTextColor").Call(wp, uintptr(s.foreground))
		gdi32.NewProc("SetBkColor").Call(wp, uintptr(s.background))
		return w.brush(s.background), true
	case 0x2b:
		d := (*drawItem)(unsafe.Pointer(lp))
		s, ok := w.theme.styles[d.Window]
		if !ok {
			return 0, false
		}
		if s.caption {
			w.drawLifecycleButton(d, s)
			return 1, true
		}
		if !s.button {
			return 0, false
		}
		if s.tray != nil {
			w.drawTrayButton(d, s)
			return 1, true
		}
		bg, fg := s.background, s.foreground
		if d.State&4 != 0 {
			fg, bg = Muted, Surface
		}
		if d.State&1 != 0 && s.corner == 0 {
			fg, bg = Ink, LimeTint
		}
		if s.corner != 0 && d.State&4 != 0 {
			fg, bg = 0x979896, White
		}
		if s.link {
			user32.NewProc("FillRect").Call(d.DC, uintptr(unsafe.Pointer(&d.Bounds)), w.brush(bg))
		} else if s.corner != 0 {
			w.drawBISButtonBackground(d, s, bg)
		} else {
			user32.NewProc("FillRect").Call(d.DC, uintptr(unsafe.Pointer(&d.Bounds)), w.brush(White))
			outline := bg
			if bg == White || bg == Surface {
				outline = Border
			}
			pen, _, _ := gdi32.NewProc("CreatePen").Call(0, 1, uintptr(outline))
			oldPen, _, _ := gdi32.NewProc("SelectObject").Call(d.DC, pen)
			oldBrush, _, _ := gdi32.NewProc("SelectObject").Call(d.DC, w.brush(bg))
			gdi32.NewProc("RoundRect").Call(d.DC, uintptr(d.Bounds.Left), uintptr(d.Bounds.Top), uintptr(d.Bounds.Right), uintptr(d.Bounds.Bottom), w.px(12), w.px(12))
			gdi32.NewProc("SelectObject").Call(d.DC, oldBrush)
			gdi32.NewProc("SelectObject").Call(d.DC, oldPen)
			gdi32.NewProc("DeleteObject").Call(pen)
		}
		gdi32.NewProc("SetBkMode").Call(d.DC, 1)
		gdi32.NewProc("SetTextColor").Call(d.DC, uintptr(fg))
		old, _, _ := gdi32.NewProc("SelectObject").Call(d.DC, s.font)
		text := (Control{Handle: d.Window}).Text()
		r := d.Bounds
		flags := uintptr(0x1 | 0x4 | 0x20)
		if s.glyph != "" {
			text = s.glyph
		}
		if s.link {
			flags = 0x4 | 0x20
		}
		user32.NewProc("DrawTextW").Call(d.DC, uintptr(unsafe.Pointer(textPointer(text))), ^uintptr(0), uintptr(unsafe.Pointer(&r)), flags)
		gdi32.NewProc("SelectObject").Call(d.DC, old)
		if s.indicator {
			right, top, size := d.Bounds.Right-int32(w.px(8)), d.Bounds.Top+int32(w.px(6)), int32(w.px(7))
			const nullPen = 8
			pen, _, _ := gdi32.NewProc("GetStockObject").Call(nullPen)
			oldPen, _, _ := gdi32.NewProc("SelectObject").Call(d.DC, pen)
			oldBrush, _, _ := gdi32.NewProc("SelectObject").Call(d.DC, w.brush(Red))
			gdi32.NewProc("Ellipse").Call(d.DC, uintptr(right-size), uintptr(top), uintptr(right), uintptr(top+size))
			gdi32.NewProc("SelectObject").Call(d.DC, oldBrush)
			gdi32.NewProc("SelectObject").Call(d.DC, oldPen)
		}
		if d.State&0x10 != 0 {
			r := d.Bounds
			r.Left += 3
			r.Right -= 3
			r.Top += 3
			r.Bottom -= 3
			user32.NewProc("DrawFocusRect").Call(d.DC, uintptr(unsafe.Pointer(&r)))
		}
		return 1, true
	case 2:
		for _, s := range w.theme.styles {
			if s.image != 0 {
				user32.NewProc("DestroyIcon").Call(s.image)
			}
		}
		for _, f := range w.theme.fonts {
			gdi32.NewProc("DeleteObject").Call(f)
		}
		for _, icon := range w.theme.artwork {
			if icon != 0 {
				user32.NewProc("DestroyIcon").Call(icon)
			}
		}
		// Class brush stays valid until the class is unregistered/process exits.
	}
	return 0, false
}

func CopyText(owner uintptr, text string) bool {
	chars, _ := syscall.UTF16FromString(text)
	ok, _, _ := user32.NewProc("OpenClipboard").Call(owner)
	if ok == 0 {
		return false
	}
	defer user32.NewProc("CloseClipboard").Call()
	h, _, _ := kernel32.NewProc("GlobalAlloc").Call(0x42, uintptr(len(chars)*2))
	if h == 0 {
		return false
	}
	p, _, _ := kernel32.NewProc("GlobalLock").Call(h)
	if p == 0 {
		kernel32.NewProc("GlobalFree").Call(h)
		return false
	}
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(p)), len(chars)), chars)
	kernel32.NewProc("GlobalUnlock").Call(h)
	user32.NewProc("EmptyClipboard").Call()
	ok, _, _ = user32.NewProc("SetClipboardData").Call(13, h)
	if ok == 0 {
		kernel32.NewProc("GlobalFree").Call(h)
	}
	return ok != 0
}
