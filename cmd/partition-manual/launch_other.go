//go:build !windows

package main

import (
	"os/exec"
	"runtime"
)

func openBrowser(url string) error {
	var opener string
	switch runtime.GOOS {
	case "darwin":
		opener = "open"
	case "linux":
		opener = "xdg-open"
	default:
		return nil
	}

	path, err := exec.LookPath(opener)
	if err != nil {
		return nil
	}
	return exec.Command(path, url).Start()
}
