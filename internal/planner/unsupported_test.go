package planner

import (
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

func TestResizeSupportByFilesystem(t *testing.T) {
	for _, tc := range []struct {
		fs           model.FilesystemType
		grow, shrink bool
	}{
		{model.FSNTFS, true, true}, {model.FSExt4, true, false}, {model.FSBtrfs, true, false}, {model.FSXFS, true, false},
		{model.FSFAT32, false, false}, {model.FSExFAT, false, false}, {model.FSReFS, false, false}, {model.FSBitLocker, false, false},
	} {
		disk := makeDualBootWinLinuxDisk(false)
		p := &disk.Partitions[len(disk.Partitions)-1]
		p.Filesystem, p.OSRole = tc.fs, model.RoleData
		for name, c := range map[string]struct {
			size uint64
			want bool
		}{"shrink": {p.SizeBytes - 1024*model.OneMiB, tc.shrink}, "grow": {p.SizeBytes + 1024*model.OneMiB, tc.grow}} {
			d := disk.Clone()
			// Leave room to grow.
			d.TotalSectors += 1 << 24
			d.LastUsableLBA += 1 << 24
			d.SizeBytes = d.TotalSectors * d.LogicalSectorSize
			_, err := PlanResize(d, model.ResizeRequest{PartitionID: p.ID, NewSizeBytes: c.size, AllowMovingSystemPartitions: true})
			if (err == nil) != c.want {
				t.Errorf("%s %s: accepted=%v want %v (err=%v)", tc.fs, name, err == nil, c.want, err)
			}
		}
	}
}

func TestManagedDisksAreRefused(t *testing.T) {
	for _, typ := range []string{table.GUIDLDMData, table.GUIDLDMMetadata, table.GUIDStorageSpaces} {
		disk := makeDualBootWinLinuxDisk(false)
		disk.Partitions[1].TypeGUID = typ
		if _, err := PlanCompact(disk, model.CompactRequest{AllowMovingSystemPartitions: true}); err == nil {
			t.Errorf("disk with partition type %s must be refused", typ)
		}
	}
	mbr := makeDualBootWinLinuxDisk(false)
	mbr.TableType = model.TableMBR
	mbr.Partitions[1].MBRType = 0x42
	if _, err := PlanCompact(mbr, model.CompactRequest{AllowMovingSystemPartitions: true}); err == nil {
		t.Error("MBR dynamic disk must be refused")
	}
}
