package nativeui

import (
	_ "embed"
	"unsafe"
)

const (
	captionHeight             = 40
	captionButtonWidth        = 49
	captionRadius             = 8
	captionBackground  uint32 = 0xf2f2f2
)

const (
	frameMinimize = 0x7ff0 + iota
	frameMaximize
	frameClose
)

//go:embed assets/bis-caption-logo.png
var captionLogo []byte

//go:embed assets/bis-caption-minus.png
var captionMinus []byte

//go:embed assets/bis-caption-maximize.png
var captionMaximize []byte

//go:embed assets/bis-caption-close.png
var captionClose []byte

type lifecycleFrame struct {
	title         string
	width, height int
	progress      bool
	client        rect
	origin        point
	logo, font    uintptr
	buttons       [3]Control
	children      map[uintptr]point
	decorations   []lifecycleDecoration
}

type lifecycleDecoration struct {
	area     rect
	fill     uint32
	icon     uintptr
	iconSize int32
}

type lifecyclePaint struct {
	dc              uintptr
	erase           int32
	bounds          rect
	restore, update int32
	reserved        [32]byte
}

func (w *Window) lifecycleIcon(png []byte, size int) uintptr {
	icon, _, _ := user32.NewProc("CreateIconFromResourceEx").Call(uintptr(unsafe.Pointer(&png[0])),
		uintptr(len(png)), 1, 0x00030000, w.px(size), w.px(size), 0)
	return icon
}

// Paint decorative backgrounds and images as part of the window so they
// cannot obscure a sibling control when the installer replaces its content.
func (w *Window) addLifecycleDecoration(x, y, width, height int, fill uint32, icon uintptr, iconSize int) {
	f := w.lifecycle
	f.decorations = append(f.decorations, lifecycleDecoration{
		area: rect{int32(w.px(x)), int32(w.px(y)), int32(w.px(x + width)), int32(w.px(y + height))},
		fill: fill, icon: icon, iconSize: int32(w.px(iconSize)),
	})
	user32.NewProc("InvalidateRect").Call(w.Handle, 0, 0)
}

func (w *Window) clearLifecycleContent() {
	for hwnd := range w.lifecycle.children {
		user32.NewProc("DestroyWindow").Call(hwnd)
		delete(w.lifecycle.children, hwnd)
		delete(w.theme.styles, hwnd)
	}
	w.releaseLifecycleDecorations()
}

func (w *Window) releaseLifecycleDecorations() {
	for _, decoration := range w.lifecycle.decorations {
		if decoration.icon != 0 {
			user32.NewProc("DestroyIcon").Call(decoration.icon)
		}
	}
	w.lifecycle.decorations = nil
}

func (w *Window) initLifecycleFrame(title string, width, height int) {
	f := &lifecycleFrame{
		title: title, width: width, height: height,
		logo: w.lifecycleIcon(captionLogo, 20), children: make(map[uintptr]point),
	}
	f.font = w.createFont(13, 400, windowsUIFont)
	w.lifecycle = f
	controls := []struct {
		name, fallback string
		image          []byte
	}{
		{"Minimize", "−", captionMinus},
		{"Maximize or restore", "□", captionMaximize},
		{"Close", "×", captionClose},
	}
	for i, item := range controls {
		x := width - 1 - (len(controls)-i)*captionButtonWidth
		c := w.child("BUTTON", item.name, 0xb, frameMinimize+i, x, 1, captionButtonWidth, captionHeight)
		w.theme.styles[c.Handle] = controlStyle{caption: true, image: w.lifecycleIcon(item.image, 17), glyph: item.fallback}
		f.buttons[i] = c
	}
	w.layoutLifecycleFrame()
}

func isFrameButton(id int) bool { return id >= frameMinimize && id <= frameClose }

func (f *lifecycleFrame) captionInset() int {
	if f.progress {
		return 0
	}
	return captionHeight + 1
}

func (w *Window) ResizeLifecycle(height int) {
	w.resizeLifecycle(height, false)
}

// ResizeLifecycleProgress displays only the progress content in the rounded window.
func (w *Window) ResizeLifecycleProgress(width, height int) {
	w.lifecycle.width = width
	w.resizeLifecycle(height, true)
}

func (w *Window) resizeLifecycle(height int, progress bool) {
	f := w.lifecycle
	f.height, f.progress = height, progress
	for _, button := range f.buttons {
		button.Visible(!progress)
	}
	if zoomed, _, _ := user32.NewProc("IsZoomed").Call(w.Handle); zoomed != 0 {
		if !progress {
			w.layoutLifecycleFrame()
			return
		}
		user32.NewProc("ShowWindow").Call(w.Handle, 9) // SW_RESTORE
	}
	var outer rect
	user32.NewProc("GetWindowRect").Call(w.Handle, uintptr(unsafe.Pointer(&outer)))
	next := int(w.px(height + f.captionInset()))
	top := max(0, int(outer.Top)+(int(f.client.Bottom)-next)/2)
	user32.NewProc("SetWindowPos").Call(w.Handle, 0, uintptr(outer.Left), uintptr(top), w.px(f.width), uintptr(next), 0x14)
	w.layoutLifecycleFrame()
}

func (w *Window) layoutLifecycleFrame() {
	f := w.lifecycle
	var client rect
	user32.NewProc("GetClientRect").Call(w.Handle, uintptr(unsafe.Pointer(&client)))
	if client.Right <= 0 || client.Bottom <= 0 {
		return
	}
	zoomed, _, _ := user32.NewProc("IsZoomed").Call(w.Handle)
	if client != f.client {
		f.client = client
		if zoomed == 0 {
			radius := w.px(2 * captionRadius)
			region, _, _ := gdi32.NewProc("CreateRoundRectRgn").Call(0, 0, uintptr(client.Right), uintptr(client.Bottom), radius, radius)
			if region != 0 {
				if ok, _, _ := user32.NewProc("SetWindowRgn").Call(w.Handle, region, 1); ok == 0 {
					gdi32.NewProc("DeleteObject").Call(region)
				}
			}
		} else {
			user32.NewProc("SetWindowRgn").Call(w.Handle, 0, 1)
		}
	}
	caption := f.captionInset()
	f.origin = point{
		X: int32(w.px(1)) + max(0, (client.Right-int32(w.px(f.width)))/2),
		Y: int32(w.px(caption)) + max(0, (client.Bottom-int32(w.px(f.height+caption)))/2),
	}
	for hwnd, original := range f.children {
		user32.NewProc("SetWindowPos").Call(hwnd, 0, uintptr(f.origin.X+original.X), uintptr(f.origin.Y+original.Y), 0, 0, 0x15)
	}
	for i, c := range f.buttons {
		right := client.Right - int32(w.px(1+(len(f.buttons)-i)*captionButtonWidth))
		user32.NewProc("SetWindowPos").Call(c.Handle, 0, uintptr(right), w.px(1), 0, 0, 0x15)
	}
	user32.NewProc("InvalidateRect").Call(w.Handle, 0, 1)
}

func (w *Window) lifecycleCommand(id int) bool {
	if w.lifecycle == nil || !isFrameButton(id) {
		return false
	}
	if w.lifecycle.progress {
		return true
	}
	switch id {
	case frameMinimize:
		user32.NewProc("ShowWindow").Call(w.Handle, 6) // SW_MINIMIZE
	case frameMaximize:
		w.toggleLifecycleMaximize()
	case frameClose:
		user32.NewProc("SendMessageW").Call(w.Handle, 0x10, 0, 0) // WM_CLOSE
	}
	return true
}

func (w *Window) toggleLifecycleMaximize() {
	zoomed, _, _ := user32.NewProc("IsZoomed").Call(w.Handle)
	if zoomed != 0 {
		user32.NewProc("ShowWindow").Call(w.Handle, 9) // SW_RESTORE
		if w.lifecycle.client.Bottom != int32(w.px(w.lifecycle.height+w.lifecycle.captionInset())) {
			w.ResizeLifecycle(w.lifecycle.height)
		}
	} else {
		user32.NewProc("ShowWindow").Call(w.Handle, 3) // SW_MAXIMIZE
	}
}

func (w *Window) lifecycleMessage(message uint32, wp, lp uintptr) (uintptr, bool) {
	f := w.lifecycle
	if f == nil {
		return 0, false
	}
	switch message {
	case 0x000f: // WM_PAINT
		w.paintLifecycleFrame()
		return 0, true
	case 0x0005: // WM_SIZE
		if wp != 1 { // SIZE_MINIMIZED
			w.layoutLifecycleFrame()
		}
	case 0x0024: // WM_GETMINMAXINFO
		w.limitLifecycleMaximize(lp)
		return 0, true
	case 0x0112: // WM_SYSCOMMAND
		if f.progress && wp&0xfff0 == 0xf030 { // SC_MAXIMIZE
			return 0, true
		}
	case 0x0084: // WM_NCHITTEST
		if f.progress {
			break
		}
		p := point{X: int32(int16(lp)), Y: int32(int16(lp >> 16))}
		user32.NewProc("ScreenToClient").Call(w.Handle, uintptr(unsafe.Pointer(&p)))
		if p.X >= 0 && p.Y >= 0 && p.Y < int32(w.px(captionHeight)) &&
			p.X < f.client.Right-int32(w.px(3*captionButtonWidth)) {
			return 2, true // HTCAPTION
		}
	case 0x00a3: // WM_NCLBUTTONDBLCLK
		if !f.progress && wp == 2 {
			w.toggleLifecycleMaximize()
			return 0, true
		}
	case 0x0002: // WM_DESTROY
		w.releaseLifecycleDecorations()
		if f.logo != 0 {
			user32.NewProc("DestroyIcon").Call(f.logo)
		}
		if f.font != 0 {
			gdi32.NewProc("DeleteObject").Call(f.font)
		}
	}
	return 0, false
}

func (w *Window) limitLifecycleMaximize(lp uintptr) {
	monitor, _, _ := user32.NewProc("MonitorFromWindow").Call(w.Handle, 2)
	info := struct {
		size          uint32
		monitor, work rect
		flags         uint32
	}{}
	info.size = uint32(unsafe.Sizeof(info))
	if ok, _, _ := user32.NewProc("GetMonitorInfoW").Call(monitor, uintptr(unsafe.Pointer(&info))); ok != 0 {
		limits := (*struct {
			reserved, size, position, minTrack, maxTrack point
		})(unsafe.Pointer(lp))
		limits.position = point{info.work.Left - info.monitor.Left, info.work.Top - info.monitor.Top}
		limits.size = point{info.work.Right - info.work.Left, info.work.Bottom - info.work.Top}
	}
}

func (w *Window) paintLifecycleFrame() {
	f := w.lifecycle
	var paint lifecyclePaint
	dc, _, _ := user32.NewProc("BeginPaint").Call(w.Handle, uintptr(unsafe.Pointer(&paint)))
	if dc != 0 && !f.progress {
		w.paintLifecycleDecorations(dc)
		top := rect{Left: int32(w.px(1)), Top: int32(w.px(1)), Right: f.client.Right - int32(w.px(1)), Bottom: int32(w.px(captionHeight + 1))}
		user32.NewProc("FillRect").Call(dc, uintptr(unsafe.Pointer(&top)), w.brush(captionBackground))
		if f.logo != 0 {
			user32.NewProc("DrawIconEx").Call(dc, w.px(13), w.px(11), f.logo, w.px(20), w.px(20), 0, 0, 3)
		}
		titleArea := rect{Left: int32(w.px(42)), Top: top.Top, Right: top.Right - int32(w.px(3*captionButtonWidth+8)), Bottom: top.Bottom}
		oldFont, _, _ := gdi32.NewProc("SelectObject").Call(dc, f.font)
		gdi32.NewProc("SetBkMode").Call(dc, 1)
		gdi32.NewProc("SetTextColor").Call(dc, uintptr(BISInk))
		user32.NewProc("DrawTextW").Call(dc, uintptr(unsafe.Pointer(textPointer(f.title))), ^uintptr(0), uintptr(unsafe.Pointer(&titleArea)), 0x8824)
		gdi32.NewProc("SelectObject").Call(dc, oldFont)
		zoomed, _, _ := user32.NewProc("IsZoomed").Call(w.Handle)
		if zoomed == 0 {
			diameter := w.px(2 * captionRadius)
			region, _, _ := gdi32.NewProc("CreateRoundRectRgn").Call(0, 0, uintptr(f.client.Right), uintptr(f.client.Bottom), diameter, diameter)
			if region != 0 {
				gdi32.NewProc("FrameRgn").Call(dc, region, w.brush(BISBorder), w.px(1), w.px(1))
				gdi32.NewProc("DeleteObject").Call(region)
			}
		}
	}
	user32.NewProc("EndPaint").Call(w.Handle, uintptr(unsafe.Pointer(&paint)))
}

func (w *Window) paintLifecycleDecorations(dc uintptr) {
	f := w.lifecycle
	for _, decoration := range f.decorations {
		bounds := decoration.area
		bounds.Left += f.origin.X
		bounds.Right += f.origin.X
		bounds.Top += f.origin.Y
		bounds.Bottom += f.origin.Y
		if decoration.icon == 0 {
			user32.NewProc("FillRect").Call(dc, uintptr(unsafe.Pointer(&bounds)), w.brush(decoration.fill))
			continue
		}
		if decoration.fill != White {
			nullPen, _, _ := gdi32.NewProc("GetStockObject").Call(8)
			oldPen, _, _ := gdi32.NewProc("SelectObject").Call(dc, nullPen)
			oldBrush, _, _ := gdi32.NewProc("SelectObject").Call(dc, w.brush(decoration.fill))
			gdi32.NewProc("Ellipse").Call(dc, uintptr(bounds.Left), uintptr(bounds.Top), uintptr(bounds.Right), uintptr(bounds.Bottom))
			gdi32.NewProc("SelectObject").Call(dc, oldBrush)
			gdi32.NewProc("SelectObject").Call(dc, oldPen)
		}
		size := decoration.iconSize
		x, y := (bounds.Left+bounds.Right-size)/2, (bounds.Top+bounds.Bottom-size)/2
		user32.NewProc("DrawIconEx").Call(dc, uintptr(x), uintptr(y), decoration.icon, uintptr(size), uintptr(size), 0, 0, 3)
	}
}

func (w *Window) drawLifecycleButton(d *drawItem, s controlStyle) {
	fill := captionBackground
	if d.State&1 != 0 {
		fill = 0xe0e0e0
	}
	user32.NewProc("FillRect").Call(d.DC, uintptr(unsafe.Pointer(&d.Bounds)), w.brush(fill))
	if s.image != 0 {
		side := int32(w.px(17))
		x, y := (d.Bounds.Left+d.Bounds.Right-side)/2, (d.Bounds.Top+d.Bounds.Bottom-side)/2
		user32.NewProc("DrawIconEx").Call(d.DC, uintptr(x), uintptr(y), s.image, uintptr(side), uintptr(side), 0, 0, 3)
	} else {
		gdi32.NewProc("SetBkMode").Call(d.DC, 1)
		gdi32.NewProc("SetTextColor").Call(d.DC, uintptr(BISInk))
		user32.NewProc("DrawTextW").Call(d.DC, uintptr(unsafe.Pointer(textPointer(s.glyph))), ^uintptr(0), uintptr(unsafe.Pointer(&d.Bounds)), 0x25)
	}
}
