//go:build windows

package appwindow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

// This file talks to the WebView2 runtime that comes with Windows 10/11 directly through its COM
// interface, so the program needs neither WebView2Loader.dll nor any Go dependency.

var errNoWebView2 = errors.New("WebView2 não está instalado")

const (
	hrOK          = 0
	hrFalse       = 1
	hrNoInterface = 0x80004002
)

// comCall invokes method number index of the COM object obj.
func comCall(obj unsafe.Pointer, index int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(obj)
	method := *(*uintptr)(unsafe.Add(vtbl, uintptr(index)*unsafe.Sizeof(uintptr(0))))
	all := append([]uintptr{uintptr(obj)}, args...)
	r, _, _ := syscall.SyscallN(method, all...)
	return r
}

func hresult(what string, hr uintptr) error {
	if int32(hr) >= 0 {
		return nil
	}
	return fmt.Errorf("%s: 0x%08X", what, uint32(hr))
}

// comObject is a COM object implemented here. Objects are never freed: the program creates three.
type comObject struct {
	vtbl *[12]uintptr
}

var (
	iidUnknown    = [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0xC0, 0, 0, 0, 0, 0, 0, 0x46}
	iidEnvOptions = [16]byte{0xa8, 0x08, 0xde, 0x2f, 0x9a, 0x1e, 0x66, 0x47, 0x8c, 0x05, 0x95, 0xa9, 0xce, 0xb9, 0xd1, 0xc5}
	iidEnvHandler = [16]byte{0x89, 0x33, 0x8a, 0x4e, 0xd8, 0xc9, 0xd2, 0x4b, 0xb6, 0xb5, 0x12, 0x4f, 0xee, 0x6c, 0xc1, 0x4d}
	iidCtlHandler = [16]byte{0xf3, 0x19, 0x48, 0x6c, 0xb7, 0xc9, 0x60, 0x42, 0x81, 0x27, 0xc9, 0xf5, 0xbd, 0xe7, 0xf6, 0x8c}
	liveObjects   []*comObject // keeps them away from the garbage collector
)

func newCOMObject(own [16]byte, methods ...any) unsafe.Pointer {
	var vtbl [12]uintptr
	vtbl[0] = syscall.NewCallback(func(this, iid unsafe.Pointer, out *unsafe.Pointer) uintptr {
		if out == nil {
			return hrNoInterface
		}
		// Anything else (marshalling, newer optional interfaces) is declined.
		if id := *(*[16]byte)(iid); id != iidUnknown && id != own {
			*out = nil
			return hrNoInterface
		}
		*out = this
		return hrOK
	})
	vtbl[1] = syscall.NewCallback(func(unsafe.Pointer) uintptr { return 2 })
	vtbl[2] = syscall.NewCallback(func(unsafe.Pointer) uintptr { return 1 })
	for i, m := range methods {
		vtbl[3+i] = syscall.NewCallback(m)
	}
	obj := &comObject{vtbl: &vtbl}
	liveObjects = append(liveObjects, obj)
	return unsafe.Pointer(obj)
}

// environmentOptions implements ICoreWebView2EnvironmentOptions.
func environmentOptions(language string) unsafe.Pointer {
	str := func(value string) func(unsafe.Pointer, **uint16) uintptr {
		return func(_ unsafe.Pointer, out **uint16) uintptr {
			u := append(utf16.Encode([]rune(value)), 0)
			p, _, _ := procCoTaskMemAlloc.Call(uintptr(len(u) * 2))
			if p == 0 {
				return 0x8007000E
			}
			dst := *(*unsafe.Pointer)(unsafe.Pointer(&p))
			copy(unsafe.Slice((*uint16)(dst), len(u)), u)
			*out = (*uint16)(dst)
			return hrOK
		}
	}
	ignored := func(unsafe.Pointer, uintptr) uintptr { return hrFalse }
	return newCOMObject(iidEnvOptions,
		str(""), ignored, // AdditionalBrowserArguments
		str(language), ignored, // Language
		str("86.0.616.0"), ignored, // TargetCompatibleBrowserVersion
		func(_ unsafe.Pointer, out *int32) uintptr { *out = 0; return hrOK }, ignored, // single sign-on
	)
}

type rect struct{ left, top, right, bottom int32 }

type webView struct {
	controller unsafe.Pointer
	view       unsafe.Pointer
}

// findWebView2 locates the client library of the installed runtime.
func findWebView2() (string, error) {
	arch := map[string]string{"amd64": "x64", "386": "x86", "arm64": "arm64"}[runtime.GOARCH]
	const key = `Software\Microsoft\EdgeUpdate\ClientState\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`
	for _, root := range []syscall.Handle{syscall.HKEY_LOCAL_MACHINE, syscall.HKEY_CURRENT_USER} {
		folder := registryString(root, key, "EBWebView")
		if folder == "" || !filepath.IsAbs(folder) {
			continue
		}
		dll := filepath.Join(folder, "EBWebView", arch, "EmbeddedBrowserWebView.dll")
		if _, err := os.Stat(dll); err == nil {
			return dll, nil
		}
	}
	return "", errNoWebView2
}

func registryString(root syscall.Handle, key, name string) string {
	const wow64_32Key = 0x0200
	k, err := syscall.UTF16PtrFromString(key)
	if err != nil {
		return ""
	}
	var h syscall.Handle
	if syscall.RegOpenKeyEx(root, k, 0, syscall.KEY_READ|wow64_32Key, &h) != nil {
		return ""
	}
	defer func() { _ = syscall.RegCloseKey(h) }()
	n, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return ""
	}
	var buf [1024]uint16
	size, typ := uint32(len(buf)*2-2), uint32(0)
	if syscall.RegQueryValueEx(h, n, nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &size) != nil || typ != syscall.REG_SZ {
		return ""
	}
	return syscall.UTF16ToString(buf[:])
}

// startWebView begins creating a web view inside hwnd. ready runs later, on the window's thread.
func startWebView(hwnd uintptr, dataDir, language string, ready func(*webView, error)) error {
	path, err := findWebView2()
	if err != nil {
		return err
	}
	// Set (even if empty) so that nothing outside the program can redirect the web view.
	for _, name := range []string{"PIPE_FOR_SCRIPT_DEBUGGER", "ADDITIONAL_BROWSER_ARGUMENTS", "BROWSER_EXECUTABLE_FOLDER", "USER_DATA_FOLDER"} {
		_ = os.Setenv("WEBVIEW2_"+name, "")
	}
	dll, err := syscall.LoadDLL(path)
	if err != nil {
		return err
	}
	create, err := dll.FindProc("CreateWebViewEnvironmentWithOptionsInternal")
	if err != nil {
		return err
	}
	dir, err := syscall.UTF16PtrFromString(dataDir)
	if err != nil {
		return err
	}

	onController := newCOMObject(iidCtlHandler, func(_ unsafe.Pointer, hr uintptr, controller unsafe.Pointer) uintptr {
		if err := hresult("criar a janela interna", hr); err != nil || controller == nil {
			ready(nil, errors.Join(err, errNoWebView2))
			return hrOK
		}
		w := &webView{controller: controller}
		comCall(controller, 1) // AddRef
		if err := hresult("obter a página", comCall(controller, 25, uintptr(unsafe.Pointer(&w.view)))); err != nil {
			ready(nil, err)
			return hrOK
		}
		var settings unsafe.Pointer
		if comCall(w.view, 3, uintptr(unsafe.Pointer(&settings))) == hrOK && settings != nil {
			for _, put := range []int{10, 12, 14, 18} { // status bar, dev tools, context menu, zoom
				comCall(settings, put, 0)
			}
			comCall(settings, 2)
		}
		ready(w, nil)
		return hrOK
	})
	onEnvironment := newCOMObject(iidEnvHandler, func(_ unsafe.Pointer, hr uintptr, env unsafe.Pointer) uintptr {
		if err := hresult("iniciar o WebView2", hr); err != nil || env == nil {
			ready(nil, errors.Join(err, errNoWebView2))
			return hrOK
		}
		if err := hresult("criar a janela interna", comCall(env, 3, hwnd, uintptr(onController))); err != nil {
			ready(nil, err)
		}
		return hrOK
	})
	hr, _, _ := create.Call(1, 0, uintptr(unsafe.Pointer(dir)), uintptr(environmentOptions(language)), uintptr(onEnvironment))
	return hresult("iniciar o WebView2", hr)
}

func (w *webView) navigate(url string) error {
	u, err := syscall.UTF16PtrFromString(url)
	if err != nil {
		return err
	}
	return hresult("abrir a interface", comCall(w.view, 5, uintptr(unsafe.Pointer(u))))
}

func (w *webView) setBounds(r rect) {
	if unsafe.Sizeof(uintptr(0)) == 4 { // the structure travels by value on the stack
		comCall(w.controller, 6, uintptr(r.left), uintptr(r.top), uintptr(r.right), uintptr(r.bottom))
		return
	}
	comCall(w.controller, 6, uintptr(unsafe.Pointer(&r)))
}

func (w *webView) moved() { comCall(w.controller, 23) }
func (w *webView) focus() { comCall(w.controller, 12, 0) }
func (w *webView) close() { comCall(w.controller, 24) }
func (w *webView) show(visible bool) {
	v := uintptr(0)
	if visible {
		v = 1
	}
	comCall(w.controller, 4, v)
}
