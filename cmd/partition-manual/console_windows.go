//go:build windows

package main

import (
	"os"
	"syscall"
)

// attachConsole connects the text output to the terminal that started the program. The .exe is
// built without a console of its own, so that opening it never shows a black window.
func attachConsole() {
	usable := func(f *os.File) bool {
		t, err := syscall.GetFileType(syscall.Handle(f.Fd()))
		return err == nil && t != syscall.FILE_TYPE_UNKNOWN
	}
	if usable(os.Stdout) { // redirected to a file or pipe, or a console build
		return
	}
	const attachParentProcess = ^uintptr(0)
	if r, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("AttachConsole").Call(attachParentProcess); r == 0 {
		return
	}
	if out, err := os.OpenFile("CONOUT$", os.O_RDWR, 0); err == nil {
		os.Stdout = out
		if !usable(os.Stderr) {
			os.Stderr = out
		}
	}
	if in, err := os.OpenFile("CONIN$", os.O_RDWR, 0); err == nil {
		os.Stdin = in
	}
}
