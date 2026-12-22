//go:build !windows

// Package appwindow shows the interface in a window of its own.
package appwindow

import "errors"

// Run is only available on Windows.
func Run(Options) error { return errors.New("janela própria disponível apenas no Windows") }

// FocusExisting is only available on Windows.
func FocusExisting() bool { return false }

// Message is only available on Windows.
func Message(_ uintptr, _, _ string, _ bool) {}
