package nativeui

import (
	"syscall"
	"unsafe"
)

var progressCallback = syscall.NewCallback(paintBISProgress)

// BISProgress uses a native progress control for its range and accessibility,
// with the BIS palette and geometry painted into the full client rectangle.
func (w *Window) BISProgress(x, y, width int, fill uint32) Control {
	commonControls.NewProc("InitCommonControls").Call()
	c := w.child("msctls_progress32", "", 1, 0, x, y, width, 6) // PBS_SMOOTH
	w.theme.styles[c.Handle] = controlStyle{progressFill: fill}
	user32.NewProc("SendMessageW").Call(c.Handle, 0x406, 0, 1000) // PBM_SETRANGE32
	setControlSubclass.Call(c.Handle, progressCallback, 1, 0)
	user32.NewProc("SetWindowPos").Call(c.Handle, 0, 0, 0, 0, 0, 0x37) // SWP_FRAMECHANGED, preserve placement
	return c
}

func paintBISProgress(hwnd uintptr, message uint32, wp, lp, _, _ uintptr) uintptr {
	parent, _, _ := user32.NewProc("GetParent").Call(hwnd)
	if w := windowsByHandle[parent]; w != nil {
		switch message {
		case 0x83, 0x85: // WM_NCCALCSIZE, WM_NCPAINT: omit the native edge.
			return 0
		case 0xf: // WM_PAINT
			var paint lifecyclePaint
			dc, _, _ := user32.NewProc("BeginPaint").Call(hwnd, uintptr(unsafe.Pointer(&paint)))
			if dc != 0 {
				w.drawBISProgress(hwnd, dc)
			}
			user32.NewProc("EndPaint").Call(hwnd, uintptr(unsafe.Pointer(&paint)))
			return 0
		case 0x318: // WM_PRINTCLIENT
			w.drawBISProgress(hwnd, wp)
			return 0
		}
	}
	result, _, _ := defaultControlSubclass.Call(hwnd, uintptr(message), wp, lp)
	if message == 0x402 && result != wp { // PBM_SETPOS returns the previous position.
		user32.NewProc("InvalidateRect").Call(hwnd, 0, 0)
	}
	return result
}

func (w *Window) drawBISProgress(hwnd, dc uintptr) {
	var bounds rect
	user32.NewProc("GetClientRect").Call(hwnd, uintptr(unsafe.Pointer(&bounds)))
	position, _, _ := user32.NewProc("SendMessageW").Call(hwnd, 0x408, 0, 0) // PBM_GETPOS
	fillRight := bounds.Right * int32(position) / 1000
	user32.NewProc("FillRect").Call(dc, uintptr(unsafe.Pointer(&bounds)), w.brush(White))

	w.fillRoundedRect(dc, bounds, bounds.Bottom, BISBorder)
	if fillRight > 0 {
		bounds.Right = fillRight
		w.fillRoundedRect(dc, bounds, bounds.Bottom, w.theme.styles[hwnd].progressFill)
	}
}
