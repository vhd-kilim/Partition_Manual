package preos

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

var (
	// Matches \\?\GLOBALROOT\device\harddisk<N>\partition<M>\... regardless of Windows display language.
	reReagentcLocation = regexp.MustCompile(`(?i)\\\\\?\\GLOBALROOT\\[^\r\n]+`)
	// Matches a standard braced BCD GUID {xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx} regardless of locale.
	reBCDGUID = regexp.MustCompile(`\{[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\}`)
)

// ParseReagentcLocation extracts the WinRE GLOBALROOT path from `reagentc /info` output
// across any Windows display language (pt-BR, en-US, es-ES, etc.).
func ParseReagentcLocation(output string) string {
	match := reReagentcLocation.FindString(output)
	if match == "" {
		return ""
	}
	match = strings.TrimSpace(match)
	match = strings.TrimRight(match, `.,;"' `)
	match = strings.TrimRight(match, `\`)
	return match
}

// ParseBCDCreatedGUID extracts the created BCD entry GUID from `bcdedit /create` output
// regardless of Windows display language.
func ParseBCDCreatedGUID(output string) (string, error) {
	m := reBCDGUID.FindString(output)
	if m == "" {
		return "", fmt.Errorf("não foi possível encontrar o GUID criado na saída do bcdedit: %q", strings.TrimSpace(output))
	}
	return strings.ToLower(m), nil
}

// DetectFirmwareFromBCDEnum detects "uefi" or "bios" by inspecting loader paths in `bcdedit /enum {current}`.
func DetectFirmwareFromBCDEnum(output string) string {
	lower := strings.ToLower(output)
	if strings.Contains(lower, "winload.efi") {
		return "uefi"
	}
	if strings.Contains(lower, "winload.exe") {
		return "bios"
	}
	return "unknown"
}

// BuildWinpeshlINI builds the CRLF Windows winpeshl.ini launching PartitionManual.exe in Pre-OS mode.
func BuildWinpeshlINI(exePath, planPath, metaPath string) string {
	if exePath == "" {
		exePath = `%SYSTEMDRIVE%\PartitionManual\PartitionManual.exe`
	}
	if planPath == "" {
		planPath = `X:\PartitionManual\plan.json`
	}
	if metaPath == "" {
		metaPath = `X:\PartitionManual\preos-meta.json`
	}
	args := fmt.Sprintf("preos-run --plan %s --meta %s", planPath, metaPath)
	return fmt.Sprintf("[LaunchApps]\r\n%s, %s\r\n", exePath, args)
}

// SelectTargetDiskFromList locates the target disk strictly by immutable identity
// (TableType, SizeBytes, LogicalSectorSize, and DiskGUID or MBRSignature), ignoring DiskNumber.
func SelectTargetDiskFromList(disks []model.Disk, expected model.Disk) (model.Disk, error) {
	for _, d := range disks {
		if expected.TableType != "" && expected.TableType != model.TableUnknown && d.TableType != expected.TableType {
			continue
		}
		if expected.SizeBytes > 0 && d.SizeBytes != expected.SizeBytes {
			continue
		}
		if expected.LogicalSectorSize > 0 && d.LogicalSectorSize != expected.LogicalSectorSize {
			continue
		}
		switch expected.TableType {
		case model.TableGPT:
			if expected.DiskGUID == "" {
				continue
			}
			if !strings.EqualFold(d.DiskGUID, expected.DiskGUID) {
				continue
			}
		case model.TableMBR:
			if expected.MBRSignature == 0 {
				continue
			}
			if d.MBRSignature != expected.MBRSignature {
				continue
			}
		default:
			continue
		}
		return d, nil
	}
	return model.Disk{}, errors.New("nenhum disco encontrado com a identidade exata esperada (tabela/tamanho/setor/GUID ou assinatura MBR)")
}

// FindStationaryJournalPartition returns a non-encrypted NTFS/FAT32 partition whose LBA range
// is completely untouched by every operation in plan (preferring non-EFI data partitions, then EFI).
func FindStationaryJournalPartition(plan model.Plan) (model.Partition, bool) {
	touched := make(map[string]bool)
	for _, op := range plan.Operations {
		if op.Type == model.OpTrimGap {
			continue
		}
		touched[op.PartitionID] = true
	}

	var efiFallback *model.Partition
	for i := range plan.BeforeDisk.Partitions {
		p := &plan.BeforeDisk.Partitions[i]
		if p.IsExtended || p.IsEncrypted || touched[p.ID] {
			continue
		}
		if p.Filesystem != model.FSNTFS && p.Filesystem != model.FSFAT32 {
			continue
		}
		// Ensure no operation's old or new range overlaps this partition.
		overlaps := false
		for _, op := range plan.Operations {
			if op.Type == model.OpTrimGap {
				continue
			}
			if rangesOverlap(p.StartLBA, p.EndLBA, op.OldStartLBA, op.OldEndLBA) ||
				rangesOverlap(p.StartLBA, p.EndLBA, op.NewStartLBA, op.NewEndLBA) {
				overlaps = true
				break
			}
		}
		if overlaps {
			continue
		}
		if p.OSRole == model.RoleEFI {
			if efiFallback == nil {
				cp := *p
				efiFallback = &cp
			}
			continue
		}
		if p.OSRole == model.RoleWinRE || p.OSRole == model.RoleMSR {
			continue
		}
		return *p, true
	}
	if efiFallback != nil {
		return *efiFallback, true
	}
	return model.Partition{}, false
}

// NeedsWindowsBootRepair reports whether a plan requires running bcdboot after execution.
// On UEFI/GPT, Windows Boot Manager locates Windows partitions by immutable PARTUUID,
// so boot repair is only needed if the EFI System Partition itself moved.
// On BIOS/MBR, bootmgr references the Windows partition start offset, so moving Windows
// requires rebuilding the BCD store via bcdboot.
func NeedsWindowsBootRepair(plan model.Plan) (needed bool, isMBR bool, efiMoved bool, winPartAfter model.Partition) {
	isMBR = plan.BeforeDisk.TableType == model.TableMBR
	beforeByID := make(map[string]model.Partition, len(plan.BeforeDisk.Partitions))
	for _, p := range plan.BeforeDisk.Partitions {
		beforeByID[p.ID] = p
	}

	var winMoved bool
	for _, ap := range plan.AfterDisk.Partitions {
		bp, ok := beforeByID[ap.ID]
		if !ok {
			continue
		}
		moved := ap.StartLBA != bp.StartLBA
		if bp.OSRole == model.RoleEFI && moved {
			efiMoved = true
		}
		if bp.IsActiveOS || bp.OSRole == model.RoleWindowsActive {
			winPartAfter = ap
			if moved {
				winMoved = true
			}
		} else if bp.OSRole == model.RoleWindowsOther && winPartAfter.ID == "" {
			winPartAfter = ap
			if moved {
				winMoved = true
			}
		}
	}

	if isMBR && winMoved {
		needed = true
	}
	if !isMBR && efiMoved {
		needed = true
	}
	return needed, isMBR, efiMoved, winPartAfter
}

func rangesOverlap(aStart, aEnd, bStart, bEnd uint64) bool {
	return aStart <= bEnd && bStart <= aEnd
}

// BitLockerState is the protection status of a Windows volume as reported by the
// Win32_EncryptableVolume WMI class (or Get-BitLockerVolume as fallback).
type BitLockerState int

const (
	// BitLockerUnknown means the status could not be determined (query failed,
	// volume locked, unexpected output). It must be treated as protected.
	BitLockerUnknown BitLockerState = iota
	// BitLockerOff means protection is off: never encrypted, fully decrypted or
	// suspended (clear key available, so WinRE can unlock it without a recovery key).
	BitLockerOff
	// BitLockerOn means protection is active: WinRE booted from a staged RAM disk
	// would find the volume locked.
	BitLockerOn
	// BitLockerNotFound means Windows reports no encryptable volume for that letter.
	BitLockerNotFound
)

func (s BitLockerState) String() string {
	switch s {
	case BitLockerOff:
		return "off"
	case BitLockerOn:
		return "on"
	case BitLockerNotFound:
		return "not_found"
	default:
		return "unknown"
	}
}

var reBitLockerStatus = regexp.MustCompile(`PMSTATUS=([A-Za-z0-9]+)`)

// ParseBitLockerStatus parses the "PMSTATUS=<value>" marker printed by the PowerShell
// probe. Numeric values follow Win32_EncryptableVolume.ProtectionStatus (0 off, 1 on,
// 2 unknown); textual values follow Get-BitLockerVolume (Off, On, Unknown). Anything
// else, including an empty or garbled output, is BitLockerUnknown.
func ParseBitLockerStatus(output string) BitLockerState {
	m := reBitLockerStatus.FindStringSubmatch(output)
	if m == nil {
		return BitLockerUnknown
	}
	switch strings.ToUpper(m[1]) {
	case "0", "OFF":
		return BitLockerOff
	case "1", "ON":
		return BitLockerOn
	case "NONE":
		return BitLockerNotFound
	default:
		return BitLockerUnknown
	}
}

// IsBitLockerPartition reports whether the raw on-disk probe found a BitLocker
// signature on p. The OS enrichment overwrites Filesystem with "NTFS" for an
// unlocked BitLocker volume, so IsEncrypted (non-LUKS) is the reliable signal.
func IsBitLockerPartition(p model.Partition) bool {
	return p.IsEncrypted && p.Filesystem != model.FSLUKS
}

// BitLockerBlocksPreOS decides, failing closed, whether a volume prevents a Pre-OS
// run. A volume the disk scan found encrypted is accepted only when Windows
// positively reports protection off (suspended or decrypted); a volume not seen
// as encrypted blocks only when Windows says protection is on.
func BitLockerBlocksPreOS(encryptedOnDisk bool, st BitLockerState) bool {
	if encryptedOnDisk {
		return st != BitLockerOff
	}
	return st == BitLockerOn
}
