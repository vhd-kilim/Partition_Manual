//go:build !windows

package win32

// KeepAwake is a no-op off Windows.
func KeepAwake() func() { return func() {} }
