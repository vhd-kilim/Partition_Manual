package preos

import (
	"debug/pe"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCopyExeAsConsole(t *testing.T) {
	for _, arch := range []string{"amd64", "386"} {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "gui.exe"), filepath.Join(dir, "console.exe")
		cmd := exec.Command("go", "build", "-ldflags=-H=windowsgui", "-o", src, "../../tools/mkimage")
		cmd.Env = append(cmd.Environ(), "GOOS=windows", "GOARCH="+arch, "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if err := copyExeAsConsole(src, dst); err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]uint16{src: pe.IMAGE_SUBSYSTEM_WINDOWS_GUI, dst: pe.IMAGE_SUBSYSTEM_WINDOWS_CUI} {
			f, err := pe.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			var got uint16
			switch h := f.OptionalHeader.(type) {
			case *pe.OptionalHeader64:
				got = h.Subsystem
			case *pe.OptionalHeader32:
				got = h.Subsystem
			}
			_ = f.Close()
			if got != want {
				t.Errorf("%s %s: subsystem %d, want %d", arch, filepath.Base(path), got, want)
			}
		}
	}
}
