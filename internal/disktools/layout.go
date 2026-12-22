// Package disktools holds the operations that create, remove, find or duplicate whole partitions.
// It works on any engine.BlockDevice; what depends on Windows (formatting, letters, snapshots)
// is in package win32.
package disktools

import (
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

// ErrLayoutChanged means that the disk no longer matches what was shown to the person.
var ErrLayoutChanged = errors.New("o disco mudou desde que foi lido; clique em Atualizar e tente de novo")

func sectorSize(d model.Disk) uint64 {
	if d.LogicalSectorSize == 0 {
		return 512
	}
	return d.LogicalSectorSize
}

// ReadLayout reads the partition table that is on dev right now, keeping the identity of like.
func ReadLayout(dev engine.BlockDevice, like model.Disk) (model.Disk, error) {
	d := like.Clone()
	d.Partitions, d.Gaps, d.LayoutError = nil, nil, ""
	d.SizeBytes = dev.SizeBytes()
	d.LogicalSectorSize = dev.SectorSize()
	d.TotalSectors = d.SizeBytes / d.LogicalSectorSize
	err := table.ReadDiskLayout(dev, &d)
	return d, err
}

// CheckUnchanged fails unless the table on dev is still the one in disk.
func CheckUnchanged(dev engine.BlockDevice, disk model.Disk) error {
	now, err := ReadLayout(dev, disk)
	if disk.TableType == model.TableUnknown || disk.TableType == "" {
		if err != nil && now.TableType == model.TableUnknown {
			return nil
		}
		return ErrLayoutChanged
	}
	if err != nil {
		return err
	}
	if now.TableType != disk.TableType || !strings.EqualFold(now.DiskGUID, disk.DiskGUID) ||
		now.MBRSignature != disk.MBRSignature || len(now.Partitions) != len(disk.Partitions) {
		return ErrLayoutChanged
	}
	for i, p := range now.Partitions {
		q := disk.Partitions[i]
		if p.Index != q.Index || p.StartLBA != q.StartLBA || p.EndLBA != q.EndLBA || !strings.EqualFold(p.UniqueGUID, q.UniqueGUID) {
			return ErrLayoutChanged
		}
	}
	return nil
}

// AlignedFree is the part of gap that a new partition can use, starting on a 1 MiB boundary.
func AlignedFree(disk model.Disk, gap model.Gap) (start, end uint64, ok bool) {
	align := disk.AlignSectors()
	start = (gap.StartLBA + align - 1) / align * align
	end = (gap.EndLBA+1)/align*align - 1
	if gap.EndLBA+1 < align || end < start || end > gap.EndLBA {
		return 0, 0, false
	}
	return start, end, true
}

// AddPartition writes a new entry for [p.StartLBA, p.EndLBA], which must be free. The filesystem
// decides the type unless p already names one. Nothing outside the table is written.
func AddPartition(dev engine.BlockDevice, disk model.Disk, p model.Partition) (model.Partition, error) {
	inside := false
	for _, g := range disk.Gaps {
		if p.StartLBA >= g.StartLBA && p.EndLBA <= g.EndLBA && p.StartLBA <= p.EndLBA {
			inside = true
		}
	}
	if !inside {
		return p, errors.New("esse pedaço do disco não está livre")
	}
	sector := sectorSize(disk)
	switch disk.TableType {
	case model.TableGPT:
		tbl, err := table.ParseGPT(dev, disk.TotalSectors, sector)
		if err != nil {
			return p, err
		}
		slot := -1
		for i, e := range tbl.Entries {
			if e.IsUnused() {
				slot = i
				break
			}
		}
		if slot < 0 {
			return p, errors.New("a tabela de partições do disco está cheia")
		}
		if p.TypeGUID == "" {
			p.TypeGUID = gptTypeFor(p.Filesystem)
		}
		if p.UniqueGUID == "" {
			p.UniqueGUID = table.NewGUID()
		}
		if p.GPTName == "" {
			p.GPTName = "Basic data partition"
		}
		typ, err := table.ParseGUID(p.TypeGUID)
		if err != nil {
			return p, err
		}
		id, err := table.ParseGUID(p.UniqueGUID)
		if err != nil {
			return p, err
		}
		tbl.Entries[slot] = table.GPTEntry{TypeGUID: typ, UniqueGUID: id, FirstLBA: p.StartLBA, LastLBA: p.EndLBA, Attributes: p.Attributes, Name: p.GPTName}
		p.Index = slot + 1
		return p, table.WriteGPT(dev, tbl)

	case model.TableMBR:
		tbl, err := table.ParseMBR(dev, disk.TotalSectors, sector)
		if err != nil {
			return p, err
		}
		slot := -1
		for i, e := range tbl.Primary {
			if e.Type == 0 {
				slot = i
				break
			}
		}
		if slot < 0 {
			return p, errors.New("discos MBR aceitam no máximo 4 partições primárias; apague uma ou converta o disco para GPT")
		}
		if p.EndLBA > math.MaxUint32 {
			return p, errors.New("discos MBR não alcançam além de 2 TB; converta o disco para GPT")
		}
		if p.MBRType == 0 {
			p.MBRType = mbrTypeFor(p.Filesystem)
		}
		chs := [3]byte{0xFE, 0xFF, 0xFF} // "use the LBA fields"
		tbl.Primary[slot] = table.MBREntry{Slot: slot + 1, Type: p.MBRType, Bootable: p.MBRBootable, StartCHS: chs, EndCHS: chs, StartLBA: p.StartLBA, SectorCount: p.LengthSectors()}
		p.Index = slot + 1
		if err := table.WriteMBR(dev, tbl); err != nil {
			return p, err
		}
		return p, dev.Sync()
	}
	return p, errors.New("o disco ainda não foi inicializado")
}

func gptTypeFor(fs model.FilesystemType) string {
	switch fs {
	case model.FSExt2, model.FSExt3, model.FSExt4, model.FSBtrfs, model.FSXFS, model.FSLUKS:
		return table.GUIDLinuxFS
	case model.FSLinuxSwap:
		return table.GUIDLinuxSwap
	}
	return table.GUIDBasicData
}

func mbrTypeFor(fs model.FilesystemType) uint8 {
	switch fs {
	case model.FSFAT32:
		return 0x0C
	case model.FSExt2, model.FSExt3, model.FSExt4, model.FSBtrfs, model.FSXFS, model.FSLUKS:
		return 0x83
	case model.FSLinuxSwap:
		return 0x82
	}
	return 0x07
}

// DeletePartition removes the entry of p. The data stays on the disk until something overwrites it,
// which is what lets FindLost bring a deleted partition back.
func DeletePartition(dev engine.BlockDevice, disk model.Disk, p model.Partition) error {
	sector := sectorSize(disk)
	switch disk.TableType {
	case model.TableGPT:
		tbl, err := table.ParseGPT(dev, disk.TotalSectors, sector)
		if err != nil {
			return err
		}
		if p.Index < 1 || p.Index > len(tbl.Entries) || tbl.Entries[p.Index-1].FirstLBA != p.StartLBA {
			return ErrLayoutChanged
		}
		tbl.Entries[p.Index-1] = table.GPTEntry{}
		return table.WriteGPT(dev, tbl)
	case model.TableMBR:
		if p.IsLogical {
			return errors.New("esta é uma partição lógica, dentro de uma estendida; este programa ainda não apaga partições lógicas")
		}
		if p.IsExtended {
			for _, q := range disk.Partitions {
				if q.IsLogical {
					return errors.New("a partição estendida ainda tem partições lógicas dentro dela")
				}
			}
		}
		tbl, err := table.ParseMBR(dev, disk.TotalSectors, sector)
		if err != nil {
			return err
		}
		if p.Index < 1 || p.Index > 4 || tbl.Primary[p.Index-1].StartLBA != p.StartLBA {
			return ErrLayoutChanged
		}
		tbl.Primary[p.Index-1] = table.MBREntry{Slot: p.Index}
		if err := table.WriteMBR(dev, tbl); err != nil {
			return err
		}
		return dev.Sync()
	}
	return errors.New("o disco não tem uma tabela de partições conhecida")
}

// ClearRange zeroes the edges of a range, so that leftovers of an old filesystem are not
// mistaken for a new one.
func ClearRange(dev engine.BlockDevice, startByte, length uint64) error {
	zeros := make([]byte, min(length, model.OneMiB))
	if _, err := dev.WriteAt(zeros, int64(startByte)); err != nil {
		return err
	}
	if length > 2*model.OneMiB {
		if _, err := dev.WriteAt(zeros, int64(startByte+length-model.OneMiB)); err != nil {
			return err
		}
	}
	return nil
}

// InitDisk erases whatever table dev has and writes an empty GPT.
func InitDisk(dev engine.BlockDevice) error {
	if err := ClearRange(dev, 0, dev.SizeBytes()/dev.SectorSize()*dev.SectorSize()); err != nil {
		return err
	}
	return table.WriteGPT(dev, table.CreateEmptyGPT(dev.SizeBytes()/dev.SectorSize(), dev.SectorSize(), ""))
}

// mbrLast delays the write of sector 0 so that the old MBR stays valid until the GPT is complete.
type mbrLast struct {
	engine.BlockDevice
	mbr []byte
}

func (m *mbrLast) WriteAt(p []byte, off int64) (int, error) {
	if off == 0 {
		m.mbr = append([]byte(nil), p...)
		return len(p), nil
	}
	return m.BlockDevice.WriteAt(p, off)
}

func (m *mbrLast) finish() error {
	if _, err := m.BlockDevice.WriteAt(m.mbr, 0); err != nil {
		return err
	}
	return m.BlockDevice.Sync()
}

// CheckConvertToGPT reports why the data disk cannot become GPT, or nil.
func CheckConvertToGPT(disk model.Disk) error {
	if disk.TableType != model.TableMBR {
		return errors.New("só discos MBR precisam ser convertidos")
	}
	if kind := table.ManagedDiskKind(disk); kind != "" {
		return fmt.Errorf("este disco é gerenciado por %s e não pode ser convertido", kind)
	}
	sector := sectorSize(disk)
	reserved := (128*128 + sector - 1) / sector
	for _, p := range disk.Partitions {
		if p.StartLBA < 2+reserved {
			return fmt.Errorf("não há espaço para a tabela GPT antes de %s; mova essa partição 1 MB para a frente primeiro", p.DisplayName())
		}
		if p.EndLBA+reserved+1 >= disk.TotalSectors {
			return fmt.Errorf("não há espaço para a cópia da tabela GPT depois de %s; diminua essa partição em 1 GB primeiro", p.DisplayName())
		}
	}
	return nil
}

// ConvertToGPT replaces the MBR of a data disk by a GPT. The partitions stay where they are;
// logical ones become ordinary partitions.
func ConvertToGPT(dev engine.BlockDevice, disk model.Disk) error {
	if err := CheckConvertToGPT(disk); err != nil {
		return err
	}
	gpt := disk.Clone()
	gpt.TableType, gpt.DiskGUID, gpt.FirstUsableLBA, gpt.LastUsableLBA = model.TableGPT, "", 0, 0
	gpt.Partitions = nil
	for _, p := range disk.Partitions {
		if p.IsExtended {
			continue
		}
		p.TypeGUID, p.UniqueGUID, p.GPTName, p.Attributes = gptTypeFor(p.Filesystem), "", "Basic data partition", 0
		if p.OSRole == model.RoleWinRE {
			p.TypeGUID, p.Attributes = table.GUIDWinRE, 0x8000000000000001 // required, no drive letter
		}
		if p.OSRole == model.RoleEFI {
			p.TypeGUID = table.GUIDEFI
		}
		gpt.Partitions = append(gpt.Partitions, p)
	}
	tbl, err := table.BuildGPTFromDisk(gpt)
	if err != nil {
		return err
	}
	w := &mbrLast{BlockDevice: dev}
	if err := table.WriteGPT(w, tbl); err != nil {
		return err
	}
	return w.finish()
}

// readFull reads exactly len(p) bytes.
func readFull(r io.ReaderAt, p []byte, off uint64) error {
	n, err := r.ReadAt(p, int64(off))
	if n == len(p) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return err
}
