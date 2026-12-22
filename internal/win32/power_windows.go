//go:build windows

package win32

import (
	"runtime"
	"time"
)

var (
	procSetThreadExecutionState = modKernel32.NewProc("SetThreadExecutionState")
	procGetTickCount64          = modKernel32.NewProc("GetTickCount64")
)

// KeepAwake prevents the PC from sleeping on idle until the returned function is called.
func KeepAwake() func() {
	const (
		esContinuous     = 0x80000000
		esSystemRequired = 0x00000001
	)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The execution state belongs to the calling OS thread.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		_, _, _ = procSetThreadExecutionState.Call(esContinuous | esSystemRequired)
		<-stop
		_, _, _ = procSetThreadExecutionState.Call(esContinuous)
	}()
	return func() {
		close(stop)
		<-done
	}
}

// Uptime returns the time since Windows started (0 when unknown).
func Uptime() time.Duration {
	if procGetTickCount64.Find() != nil || runtime.GOARCH == "386" {
		return 0 // the 64-bit result does not fit the 32-bit syscall return value
	}
	ms, _, _ := procGetTickCount64.Call()
	return time.Duration(ms) * time.Millisecond
}
