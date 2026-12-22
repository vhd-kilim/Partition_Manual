//go:build windows

// Package appwindow shows the interface in a window of its own.
package appwindow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	className  = "PartitionManualWindow"
	iconID     = 1 // see cmd/partition-manual/res/resources.rc
	background = 0x00F9F6F4

	wmDestroy, wmMove, wmSize, wmSetFocus, wmClose = 0x02, 0x03, 0x05, 0x07, 0x10
	wmGetMinMaxInfo, wmDpiChanged                  = 0x24, 0x02E0
	wmFocusWindow                                  = 0x8001 // sent by a second copy of the program
	wsOverlappedWindow, wsClipChildren             = 0x00CF0000, 0x02000000
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")

	procRegisterClassExW    = user32.NewProc("RegisterClassExW")
	procCreateWindowExW     = user32.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procDestroyWindow       = user32.NewProc("DestroyWindow")
	procShowWindow          = user32.NewProc("ShowWindow")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procPostMessageW        = user32.NewProc("PostMessageW")
	procPostQuitMessage     = user32.NewProc("PostQuitMessage")
	procGetClientRect       = user32.NewProc("GetClientRect")
	procSetWindowPos        = user32.NewProc("SetWindowPos")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procGetDpiForSystem     = user32.NewProc("GetDpiForSystem")
	procGetDpiForWindow     = user32.NewProc("GetDpiForWindow")
	procLoadImageW          = user32.NewProc("LoadImageW")
	procLoadCursorW         = user32.NewProc("LoadCursorW")
	procMessageBoxW         = user32.NewProc("MessageBoxW")
	procFindWindowW         = user32.NewProc("FindWindowW")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procIsIconic            = user32.NewProc("IsIconic")
	procGetModuleHandleW    = kernel32.NewProc("GetModuleHandleW")
	procCreateSolidBrush    = gdi32.NewProc("CreateSolidBrush")
	procCoInitializeEx      = ole32.NewProc("CoInitializeEx")
	procCoTaskMemAlloc      = ole32.NewProc("CoTaskMemAlloc")
)

type wndClassEx struct {
	size, style                        uint32
	wndProc                            uintptr
	clsExtra, wndExtra                 int32
	instance, icon, cursor, background uintptr
	menuName, className                *uint16
	iconSm                             uintptr
}

type point struct{ x, y int32 }

type message struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
	private uint32
}

type minMaxInfo struct {
	reserved, maxSize, maxPosition, minTrack, maxTrack point
}

func dpiOf(proc *syscall.LazyProc, args ...uintptr) int32 {
	if proc.Find() == nil {
		if dpi, _, _ := proc.Call(args...); dpi != 0 {
			return int32(dpi)
		}
	}
	return 96
}

func utf16Ptr(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		p, _ = syscall.UTF16PtrFromString("")
	}
	return p
}

// FocusExisting brings the window of a copy already running to the front.
func FocusExisting() bool {
	hwnd, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(utf16Ptr(className))), 0)
	if hwnd == 0 {
		return false
	}
	_, _, _ = procSetForegroundWindow.Call(hwnd)
	_, _, _ = procPostMessageW.Call(hwnd, wmFocusWindow, 0, 0)
	return true
}

// Message shows a plain message box. warning selects the icon.
func Message(owner uintptr, title, text string, warning bool) {
	flags := uintptr(0x40)
	if warning {
		flags = 0x30
	}
	_, _, _ = procMessageBoxW.Call(owner, uintptr(unsafe.Pointer(utf16Ptr(text))), uintptr(unsafe.Pointer(utf16Ptr(title))), flags)
}

// Run opens the window and returns once it is closed. It fails right away, without showing
// anything, if this Windows cannot display it.
func Run(o Options) error {
	if _, err := findWebView2(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	_, _, _ = procCoInitializeEx.Call(0, 2) // apartment threaded

	base, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	dataDir := filepath.Join(base, "PartitionManual", "WebView2")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}

	var (
		view     *webView
		startErr error
	)
	fit := func(hwnd uintptr) {
		if view != nil {
			var r rect
			_, _, _ = procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
			view.setBounds(r)
		}
	}
	wndProc := syscall.NewCallback(func(hwnd uintptr, msg uint32, wParam uintptr, lParam unsafe.Pointer) uintptr {
		switch msg {
		case wmSize:
			if view != nil {
				view.show(wParam != 1) // 1: minimized
			}
			fit(hwnd)
			return 0
		case wmMove:
			if view != nil {
				view.moved()
			}
			return 0
		case wmSetFocus:
			if view != nil {
				view.focus()
			}
			return 0
		case wmFocusWindow:
			if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
				_, _, _ = procShowWindow.Call(hwnd, 9)
			}
			_, _, _ = procSetForegroundWindow.Call(hwnd)
			return 0
		case wmGetMinMaxInfo:
			dpi := dpiOf(procGetDpiForWindow, hwnd)
			(*minMaxInfo)(lParam).minTrack = point{900 * dpi / 96, 600 * dpi / 96}
			return 0
		case wmDpiChanged:
			r := (*rect)(lParam)
			_, _, _ = procSetWindowPos.Call(hwnd, 0, uintptr(r.left), uintptr(r.top), uintptr(r.right-r.left), uintptr(r.bottom-r.top), 0x14)
			return 0
		case wmClose:
			if o.CanClose != nil {
				if reason := o.CanClose(); reason != "" {
					Message(hwnd, o.Title, reason, true)
					return 0
				}
			}
			if view != nil {
				view.close()
				view = nil
			}
			_, _, _ = procDestroyWindow.Call(hwnd)
			return 0
		case wmDestroy:
			_, _, _ = procPostQuitMessage.Call(0)
			return 0
		}
		r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, uintptr(lParam))
		return r
	})

	instance, _, _ := procGetModuleHandleW.Call(0)
	icon := func(size int32) uintptr {
		h, _, _ := procLoadImageW.Call(instance, iconID, 1, uintptr(size), uintptr(size), 0)
		return h
	}
	dpi := dpiOf(procGetDpiForSystem)
	cursor, _, _ := procLoadCursorW.Call(0, 32512)
	brush, _, _ := procCreateSolidBrush.Call(background)
	class := wndClassEx{
		wndProc: wndProc, instance: instance, cursor: cursor, background: brush,
		icon: icon(32 * dpi / 96), iconSm: icon(16 * dpi / 96), className: utf16Ptr(className),
	}
	class.size = uint32(unsafe.Sizeof(class))
	if atom, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&class))); atom == 0 {
		return fmt.Errorf("RegisterClassExW: %w", err)
	}

	screenW, _, _ := procGetSystemMetrics.Call(0)
	screenH, _, _ := procGetSystemMetrics.Call(1)
	width, height := min(1280*dpi/96, int32(screenW)*95/100), min(840*dpi/96, int32(screenH)*90/100)
	hwnd, _, err := procCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(class.className)), uintptr(unsafe.Pointer(utf16Ptr(o.Title))),
		wsOverlappedWindow|wsClipChildren,
		uintptr((int32(screenW)-width)/2), uintptr((int32(screenH)-height)/2), uintptr(width), uintptr(height),
		0, 0, instance, 0)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowExW: %w", err)
	}

	quit := func(err error) {
		startErr = err
		_, _, _ = procDestroyWindow.Call(hwnd)
	}
	if o.Language == "" {
		o.Language = "en-US"
		const portuguese = 0x16
		if id, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetUserDefaultUILanguage").Call(); id&0x3FF == portuguese {
			o.Language = "pt-BR"
		}
	}
	err = startWebView(hwnd, dataDir, o.Language, func(w *webView, err error) {
		if err != nil {
			quit(err)
			return
		}
		view = w
		fit(hwnd)
		if err := w.navigate(o.URL); err != nil {
			quit(err)
			return
		}
		w.show(true)
		w.focus()
	})
	if err != nil {
		quit(err)
	} else {
		_, _, _ = procShowWindow.Call(hwnd, 1)
		_, _, _ = procSetForegroundWindow.Call(hwnd)
	}
	if o.Quit != nil {
		go func() {
			<-o.Quit
			_, _, _ = procPostMessageW.Call(hwnd, wmClose, 0, 0)
		}()
	}

	var m message
	for {
		r, _, err := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) < 0 {
			return errors.Join(startErr, fmt.Errorf("GetMessageW: %w", err))
		}
		if r == 0 {
			return startErr
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}
