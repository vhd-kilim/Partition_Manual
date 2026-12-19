//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func openBrowser(url string) error {
	appArg := "--app=" + url
	sizeArg := "--window-size=1320,860"

	edgeCandidates := []string{"msedge.exe"}
	if pf86 := os.Getenv("ProgramFiles(x86)"); pf86 != "" {
		edgeCandidates = append(edgeCandidates, filepath.Join(pf86, "Microsoft", "Edge", "Application", "msedge.exe"))
	}
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		edgeCandidates = append(edgeCandidates, filepath.Join(pf, "Microsoft", "Edge", "Application", "msedge.exe"))
	}

	for _, candidate := range edgeCandidates {
		if path, err := exec.LookPath(candidate); err == nil {
			if err := exec.Command(path, appArg, sizeArg).Start(); err == nil {
				return nil
			}
		} else if filepath.IsAbs(candidate) {
			if _, statErr := os.Stat(candidate); statErr == nil {
				if err := exec.Command(candidate, appArg, sizeArg).Start(); err == nil {
					return nil
				}
			}
		}
	}

	chromeCandidates := []string{"chrome.exe"}
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		chromeCandidates = append(chromeCandidates, filepath.Join(pf, "Google", "Chrome", "Application", "chrome.exe"))
	}
	if pf86 := os.Getenv("ProgramFiles(x86)"); pf86 != "" {
		chromeCandidates = append(chromeCandidates, filepath.Join(pf86, "Google", "Chrome", "Application", "chrome.exe"))
	}
	if local := os.Getenv("LocalAppData"); local != "" {
		chromeCandidates = append(chromeCandidates, filepath.Join(local, "Google", "Chrome", "Application", "chrome.exe"))
	}

	for _, candidate := range chromeCandidates {
		if path, err := exec.LookPath(candidate); err == nil {
			if err := exec.Command(path, appArg, sizeArg).Start(); err == nil {
				return nil
			}
		} else if filepath.IsAbs(candidate) {
			if _, statErr := os.Stat(candidate); statErr == nil {
				if err := exec.Command(candidate, appArg, sizeArg).Start(); err == nil {
					return nil
				}
			}
		}
	}

	if err := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url).Start(); err != nil {
		return fmt.Errorf("falha ao abrir navegador via Edge/Chrome/rundll32: %w", err)
	}
	return nil
}
