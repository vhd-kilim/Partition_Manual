package table

import "github.com/vhd-kilim/Partition_Manual/internal/model"

// GPT/MBR types of disks managed by something above the partition table.
const (
	GUIDLDMMetadata   = "5808C8AA-7E8F-42E0-85D2-E1E90434CFB3"
	GUIDLDMData       = "AF9B60A0-1431-4F62-BC68-3311714A69AD"
	GUIDStorageSpaces = "E75CAF8F-F680-4CEE-AFA3-B001E56EFC2D"
	mbrTypeLDM        = 0x42
)

// ManagedDiskKind names the volume manager that owns disk, or "" for a basic disk.
// Volumes on such disks do not follow the partition table, so editing it breaks them.
func ManagedDiskKind(disk model.Disk) string {
	for _, p := range disk.Partitions {
		switch p.TypeGUID {
		case GUIDLDMMetadata, GUIDLDMData:
			return "disco dinâmico do Windows"
		case GUIDStorageSpaces:
			return "Espaços de Armazenamento do Windows (Storage Spaces)"
		}
		if disk.TableType == model.TableMBR && p.MBRType == mbrTypeLDM {
			return "disco dinâmico do Windows"
		}
	}
	return ""
}

// ConfirmActiveOS replaces the "this looks like Windows" guess made from names and
// boot flags once the partition really running Windows is known (activeIDs).
func ConfirmActiveOS(parts []model.Partition, activeIDs map[string]bool) {
	for i := range parts {
		p := &parts[i]
		if activeIDs[p.ID] {
			p.IsActiveOS = true
			p.OSRole = model.RoleWindowsActive
			p.IsSystemCritical = true
		} else if p.IsActiveOS {
			p.IsActiveOS = false
			p.OSRole = model.RoleWindowsOther
		}
	}
}
