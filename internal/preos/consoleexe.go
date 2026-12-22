package preos

import (
	"debug/pe"
	"encoding/binary"
	"errors"
	"os"
)

// copyExeAsConsole copies the program so that Windows gives it a console. The installed one has
// none, and Pre-OS mode, which runs without any window system to speak of, shows its progress there.
func copyExeAsConsole(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	const (
		peOffsetAt = 0x3C
		// The subsystem sits 68 bytes into the optional header in both PE32 and PE32+.
		subsystemAt = 4 + 20 + 68
	)
	if len(b) < peOffsetAt+4 {
		return errors.New("executável inválido")
	}
	at := int64(binary.LittleEndian.Uint32(b[peOffsetAt:])) + subsystemAt
	if at+2 > int64(len(b)) || string(b[at-subsystemAt:at-subsystemAt+4]) != "PE\x00\x00" {
		return errors.New("executável inválido")
	}
	binary.LittleEndian.PutUint16(b[at:], pe.IMAGE_SUBSYSTEM_WINDOWS_CUI)
	return os.WriteFile(dst, b, 0o600)
}
