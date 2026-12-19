//go:build windows

package win32

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// IsAdmin reports whether the current process token has administrator elevation.
func IsAdmin() bool {
	proc, err := syscall.GetCurrentProcess()
	if err != nil {
		return false
	}
	var token syscall.Token
	r1, _, _ := procOpenProcessToken.Call(
		uintptr(proc),
		uintptr(syscall.TOKEN_QUERY),
		uintptr(unsafe.Pointer(&token)),
	)
	if r1 == 0 {
		return false
	}
	defer token.Close()

	var elev TokenElevationInfo
	var retLen uint32
	r1, _, _ = procGetTokenInformation.Call(
		uintptr(token),
		uintptr(TokenElevation),
		uintptr(unsafe.Pointer(&elev)),
		unsafe.Sizeof(elev),
		uintptr(unsafe.Pointer(&retLen)),
	)
	if r1 == 0 {
		return false
	}
	return elev.TokenIsElevated != 0
}

// RelaunchElevated restarts the current executable requesting UAC elevation ("runas").
func RelaunchElevated() error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("falha ao obter caminho do executável: %w", err)
	}
	verbPtr, err := syscall.UTF16PtrFromString("runas")
	if err != nil {
		return err
	}
	exePtr, err := syscall.UTF16PtrFromString(exePath)
	if err != nil {
		return err
	}

	var escapedArgs []string
	for _, arg := range os.Args[1:] {
		escapedArgs = append(escapedArgs, syscall.EscapeArg(arg))
	}
	argsStr := strings.Join(escapedArgs, " ")
	argsPtr, err := syscall.UTF16PtrFromString(argsStr)
	if err != nil {
		return err
	}

	var r1 uintptr
	if argsStr == "" {
		r1, _, err = procShellExecuteW.Call(
			0,
			uintptr(unsafe.Pointer(verbPtr)),
			uintptr(unsafe.Pointer(exePtr)),
			0,
			0,
			swShowNormal,
		)
	} else {
		r1, _, err = procShellExecuteW.Call(
			0,
			uintptr(unsafe.Pointer(verbPtr)),
			uintptr(unsafe.Pointer(exePtr)),
			uintptr(unsafe.Pointer(argsPtr)),
			0,
			swShowNormal,
		)
	}
	if r1 <= 32 {
		if err != nil && err != syscall.Errno(0) {
			return fmt.Errorf("ShellExecuteW(runas) falhou (código %d): %w", r1, err)
		}
		return fmt.Errorf("ShellExecuteW(runas) falhou com código %d", r1)
	}
	return nil
}
