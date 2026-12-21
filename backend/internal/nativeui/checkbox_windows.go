package nativeui

import (
	"syscall"
	"unsafe"
)

var (
	commonControls         = syscall.NewLazyDLL("comctl32.dll")
	setControlSubclass     = commonControls.NewProc("SetWindowSubclass")
	defaultControlSubclass = commonControls.NewProc("DefSubclassProc")
	checkboxCallback       = syscall.NewCallback(paintBISCheckbox)
)

// BISCheckbox keeps the native auto-checkbox state and keyboard handling.
func (w *Window) BISCheckbox(text string, id, x, y, width int, checkedFill uint32) Control {
	c := w.Checkbox(text, id, x, y, width, 24)
	w.Style(c, 15, false, BISInk, White)
	style := w.theme.styles[c.Handle]
	style.checkboxFill = checkedFill
	w.theme.styles[c.Handle] = style
	setControlSubclass.Call(c.Handle, checkboxCallback, 1, 0)
	return c
}

func paintBISCheckbox(hwnd uintptr, message uint32, wp, lp, _, _ uintptr) uintptr {
	parent, _, _ := user32.NewProc("GetParent").Call(hwnd)
	w := windowsByHandle[parent]
	if w != nil {
		switch message {
		case 0xf: // WM_PAINT
			var paint lifecyclePaint
			dc, _, _ := user32.NewProc("BeginPaint").Call(hwnd, uintptr(unsafe.Pointer(&paint)))
			if dc != 0 {
				w.drawBISCheckbox(hwnd, dc)
			}
			user32.NewProc("EndPaint").Call(hwnd, uintptr(unsafe.Pointer(&paint)))
			return 0
		case 0x318: // WM_PRINTCLIENT
			w.drawBISCheckbox(hwnd, wp)
			return 0
		}
	}
	result, _, _ := defaultControlSubclass.Call(hwnd, uintptr(message), wp, lp)
	switch message {
	case 0xf1, 0x202, 0x101: // BM_SETCHECK, WM_LBUTTONUP, WM_KEYUP
		// Native state changes may repaint only the stock checkbox glyph.
		user32.NewProc("InvalidateRect").Call(hwnd, 0, 0)
	case 7, 8, 0x128: // WM_SETFOCUS, WM_KILLFOCUS, WM_UPDATEUISTATE
		user32.NewProc("InvalidateRect").Call(hwnd, 0, 0)
	}
	return result
}

func (w *Window) drawBISCheckbox(hwnd, dc uintptr) {
	control := Control{Handle: hwnd}
	style := w.theme.styles[hwnd]
	var bounds rect
	user32.NewProc("GetClientRect").Call(hwnd, uintptr(unsafe.Pointer(&bounds)))
	user32.NewProc("FillRect").Call(dc, uintptr(unsafe.Pointer(&bounds)), w.brush(style.background))

	checked := control.Checked()
	fill, outline := White, BISMuted
	if checked {
		fill, outline = style.checkboxFill, style.checkboxFill
	}
	top := uintptr((bounds.Bottom - int32(w.px(16))) / 2)
	pen, _, _ := gdi32.NewProc("CreatePen").Call(0, w.px(1), uintptr(outline))
	oldPen, _, _ := gdi32.NewProc("SelectObject").Call(dc, pen)
	oldBrush, _, _ := gdi32.NewProc("SelectObject").Call(dc, w.brush(fill))
	gdi32.NewProc("RoundRect").Call(dc, 0, top, w.px(16), top+w.px(16), w.px(6), w.px(6))
	if checked {
		checkPen, _, _ := gdi32.NewProc("CreatePen").Call(0, w.px(1), uintptr(White))
		gdi32.NewProc("SelectObject").Call(dc, checkPen)
		gdi32.NewProc("MoveToEx").Call(dc, w.px(3), top+w.px(8), 0)
		gdi32.NewProc("LineTo").Call(dc, w.px(6), top+w.px(11))
		gdi32.NewProc("LineTo").Call(dc, w.px(13), top+w.px(4))
		gdi32.NewProc("SelectObject").Call(dc, pen)
		gdi32.NewProc("DeleteObject").Call(checkPen)
	}
	gdi32.NewProc("SelectObject").Call(dc, oldBrush)
	gdi32.NewProc("SelectObject").Call(dc, oldPen)
	gdi32.NewProc("DeleteObject").Call(pen)

	oldFont, _, _ := gdi32.NewProc("SelectObject").Call(dc, style.font)
	gdi32.NewProc("SetBkMode").Call(dc, 1)
	gdi32.NewProc("SetTextColor").Call(dc, uintptr(style.foreground))
	bounds.Left = int32(w.px(28))
	text := textPointer(control.Text())
	const singleLineCentered = 0x20 | 0x4 | 0x800
	user32.NewProc("DrawTextW").Call(dc, uintptr(unsafe.Pointer(text)), ^uintptr(0), uintptr(unsafe.Pointer(&bounds)), singleLineCentered)
	if focus, _, _ := user32.NewProc("GetFocus").Call(); focus == hwnd {
		state, _, _ := user32.NewProc("SendMessageW").Call(hwnd, 0x129, 0, 0) // WM_QUERYUISTATE
		if state&1 == 0 {
			user32.NewProc("DrawTextW").Call(dc, uintptr(unsafe.Pointer(text)), ^uintptr(0), uintptr(unsafe.Pointer(&bounds)), 0x400|0x20|0x800)
			user32.NewProc("DrawFocusRect").Call(dc, uintptr(unsafe.Pointer(&bounds)))
		}
	}
	gdi32.NewProc("SelectObject").Call(dc, oldFont)
}
