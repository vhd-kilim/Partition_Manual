package table

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

const (
	mbrEntryTableOffset = 446
	mbrEntrySize        = 16
	mbrSignatureOffset  = 440
	mbrCopyProtOffset   = 444
	mbrBootSigOffset    = 510
	maxEBRChain         = 64
)

// MBREntry represents a primary or logical MBR partition entry.
type MBREntry struct {
	Slot        int     // 1..4 for primary entries, 5+ for logical entries
	Bootable    bool    // true when status byte == 0x80
	Status      uint8   // raw status byte
	StartCHS    [3]byte // CHS start address
	Type        uint8   // partition type ID
	EndCHS      [3]byte // CHS end address
	StartLBA    uint64  // absolute starting LBA
	SectorCount uint64  // total sector count
	IsExtended  bool    // true for extended container entries (0x05, 0x0F, 0x85)
	IsLogical   bool    // true for logical partitions parsed from EBR chain
	EBRLBA      uint64  // LBA of the EBR describing this logical entry (0 for primary)
	RawOffset   uint32  // relative LBA stored in the MBR/EBR slot
}

// MBRTable holds a parsed Master Boot Record including its boot code and logical EBR chain.
type MBRTable struct {
	BootCode      [446]byte
	RawSector     []byte
	SectorSize    uint64
	TotalSectors  uint64
	DiskSignature uint32
	CopyProtected uint16
	Primary       [4]MBREntry
	Logical       []MBREntry
	Warnings      []string
}

func isExtendedMBRType(t uint8) bool {
	return t == 0x05 || t == 0x0F || t == 0x85
}

func parseMBREntryBytes(raw []byte, slot int) MBREntry {
	status := raw[0]
	ptype := raw[4]
	startLBA := binary.LittleEndian.Uint32(raw[8:12])
	count := binary.LittleEndian.Uint32(raw[12:16])
	return MBREntry{
		Slot:        slot,
		Bootable:    status == 0x80,
		Status:      status,
		StartCHS:    [3]byte{raw[1], raw[2], raw[3]},
		Type:        ptype,
		EndCHS:      [3]byte{raw[5], raw[6], raw[7]},
		StartLBA:    uint64(startLBA),
		SectorCount: uint64(count),
		IsExtended:  isExtendedMBRType(ptype),
		RawOffset:   startLBA,
	}
}

func encodeMBREntryBytes(e MBREntry, dst []byte) error {
	if e.StartLBA > math.MaxUint32 {
		return fmt.Errorf("MBR slot %d StartLBA %d exceeds 32-bit limit", e.Slot, e.StartLBA)
	}
	if e.SectorCount > math.MaxUint32 {
		return fmt.Errorf("MBR slot %d SectorCount %d exceeds 32-bit limit", e.Slot, e.SectorCount)
	}
	status := e.Status
	if e.Bootable {
		status = 0x80
	} else if status == 0x80 {
		status = 0x00
	}
	dst[0] = status
	dst[1], dst[2], dst[3] = e.StartCHS[0], e.StartCHS[1], e.StartCHS[2]
	dst[4] = e.Type
	dst[5], dst[6], dst[7] = e.EndCHS[0], e.EndCHS[1], e.EndCHS[2]
	binary.LittleEndian.PutUint32(dst[8:12], uint32(e.StartLBA))
	binary.LittleEndian.PutUint32(dst[12:16], uint32(e.SectorCount))
	return nil
}

// ParseMBR parses the MBR at LBA 0 (4 primary slots, disk signature, boot code) and walks
// any Extended (0x05/0x0F/0x85) EBR chain with a cycle guard and maxEBR=64 limit.
func ParseMBR(r io.ReaderAt, totalSectors, sectorSize uint64) (*MBRTable, error) {
	if r == nil {
		return nil, errors.New("reader is nil")
	}
	if sectorSize == 0 {
		sectorSize = 512
	}
	if !isValidSectorSize(sectorSize) {
		return nil, fmt.Errorf("unsupported sector size: %d", sectorSize)
	}

	buf := make([]byte, sectorSize)
	if !readAtExact(r, 0, buf) {
		return nil, errors.New("failed to read MBR sector at LBA 0")
	}
	if buf[mbrBootSigOffset] != 0x55 || buf[mbrBootSigOffset+1] != 0xAA {
		return nil, fmt.Errorf("invalid MBR boot signature: 0x%02X%02X", buf[mbrBootSigOffset], buf[mbrBootSigOffset+1])
	}

	tbl := &MBRTable{
		RawSector:     make([]byte, len(buf)),
		SectorSize:    sectorSize,
		TotalSectors:  totalSectors,
		DiskSignature: binary.LittleEndian.Uint32(buf[mbrSignatureOffset : mbrSignatureOffset+4]),
		CopyProtected: binary.LittleEndian.Uint16(buf[mbrCopyProtOffset : mbrCopyProtOffset+2]),
	}
	copy(tbl.RawSector, buf)
	copy(tbl.BootCode[:], buf[:446])

	nextLogicalSlot := 5
	for i := 0; i < 4; i++ {
		off := mbrEntryTableOffset + i*mbrEntrySize
		entry := parseMBREntryBytes(buf[off:off+mbrEntrySize], i+1)
		tbl.Primary[i] = entry

		if entry.IsExtended && entry.SectorCount > 0 {
			tbl.parseEBRChain(r, entry, &nextLogicalSlot)
		}
	}

	return tbl, nil
}

func (tbl *MBRTable) parseEBRChain(r io.ReaderAt, ext MBREntry, nextSlot *int) {
	extBase := ext.StartLBA
	extEnd := extBase + ext.SectorCount
	currEBR := extBase
	visited := make(map[uint64]bool)
	ebrBuf := make([]byte, tbl.SectorSize)

	for step := 0; step < maxEBRChain; step++ {
		if visited[currEBR] {
			tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("MBR EBR cycle detected at LBA %d", currEBR))
			return
		}
		if currEBR < extBase || currEBR >= extEnd || (tbl.TotalSectors > 0 && currEBR >= tbl.TotalSectors) {
			tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("MBR EBR LBA %d outside extended partition bounds", currEBR))
			return
		}
		visited[currEBR] = true

		off, ov := mulOverflow(currEBR, tbl.SectorSize)
		if ov || off > math.MaxInt64 {
			tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("MBR EBR LBA %d overflows byte offset", currEBR))
			return
		}
		if !readAtExact(r, off, ebrBuf) {
			tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("failed to read MBR EBR at LBA %d", currEBR))
			return
		}
		if ebrBuf[mbrBootSigOffset] != 0x55 || ebrBuf[mbrBootSigOffset+1] != 0xAA {
			tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("invalid EBR signature at LBA %d", currEBR))
			return
		}

		// Slot 0 describes the logical partition relative to currEBR.
		logicalRaw := parseMBREntryBytes(ebrBuf[mbrEntryTableOffset:mbrEntryTableOffset+mbrEntrySize], *nextSlot)
		if logicalRaw.Type != 0 && logicalRaw.SectorCount > 0 {
			absStart := currEBR + uint64(logicalRaw.RawOffset)
			if absStart < currEBR || (tbl.TotalSectors > 0 && absStart+logicalRaw.SectorCount > tbl.TotalSectors) {
				tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("logical partition at EBR LBA %d exceeds disk bounds", currEBR))
			} else {
				logicalRaw.StartLBA = absStart
				logicalRaw.IsLogical = true
				logicalRaw.IsExtended = false
				logicalRaw.EBRLBA = currEBR
				tbl.Logical = append(tbl.Logical, logicalRaw)
				*nextSlot++
			}
		}

		// Slot 1 points to the next EBR relative to extBase.
		nextOff := mbrEntryTableOffset + mbrEntrySize
		nextRaw := parseMBREntryBytes(ebrBuf[nextOff:nextOff+mbrEntrySize], 0)
		if nextRaw.Type == 0 || nextRaw.SectorCount == 0 {
			return
		}
		if !nextRaw.IsExtended {
			tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("unexpected EBR chain entry type 0x%02X at LBA %d", nextRaw.Type, currEBR))
			return
		}
		nextEBR := extBase + uint64(nextRaw.RawOffset)
		if nextEBR < extBase {
			tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("EBR next pointer overflow at LBA %d", currEBR))
			return
		}
		currEBR = nextEBR
	}

	tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("MBR EBR chain exceeded maximum depth (%d)", maxEBRChain))
}

// WriteMBR writes the MBR at LBA 0, preserving bootstrap code bytes 0..443, disk signature
// 440..443, and copy-protected bytes 444..445, updating the 4 primary slots and writing 0x55AA.
func WriteMBR(w io.WriterAt, tbl *MBRTable) error {
	if w == nil {
		return errors.New("writer is nil")
	}
	if tbl == nil {
		return errors.New("MBR table is nil")
	}
	sectorSize := tbl.SectorSize
	if sectorSize == 0 {
		sectorSize = 512
	}
	if !isValidSectorSize(sectorSize) {
		return fmt.Errorf("unsupported sector size: %d", sectorSize)
	}

	buf := make([]byte, sectorSize)
	if len(tbl.RawSector) >= 512 {
		copy(buf, tbl.RawSector)
	} else {
		copy(buf[:446], tbl.BootCode[:])
	}

	if tbl.DiskSignature != 0 {
		binary.LittleEndian.PutUint32(buf[mbrSignatureOffset:mbrSignatureOffset+4], tbl.DiskSignature)
	}
	if tbl.CopyProtected != 0 {
		binary.LittleEndian.PutUint16(buf[mbrCopyProtOffset:mbrCopyProtOffset+2], tbl.CopyProtected)
	}

	for i := 0; i < 4; i++ {
		e := tbl.Primary[i]
		if e.Slot == 0 {
			e.Slot = i + 1
		}
		off := mbrEntryTableOffset + i*mbrEntrySize
		if err := encodeMBREntryBytes(e, buf[off:off+mbrEntrySize]); err != nil {
			return err
		}
	}

	buf[mbrBootSigOffset] = 0x55
	buf[mbrBootSigOffset+1] = 0xAA

	if _, err := w.WriteAt(buf, 0); err != nil {
		return fmt.Errorf("write MBR: %w", err)
	}
	tbl.RawSector = buf
	copy(tbl.BootCode[:], buf[:446])
	tbl.DiskSignature = binary.LittleEndian.Uint32(buf[mbrSignatureOffset : mbrSignatureOffset+4])
	tbl.CopyProtected = binary.LittleEndian.Uint16(buf[mbrCopyProtOffset : mbrCopyProtOffset+2])
	return nil
}

// UpdateMBRFromPartitions updates primary MBR slot bounds from parts.
// Logical partitions are skipped safely, and changing the bounds of an extended container is rejected.
func UpdateMBRFromPartitions(tbl *MBRTable, parts []model.Partition) error {
	if tbl == nil {
		return errors.New("MBR table is nil")
	}
	for _, p := range parts {
		if p.IsLogical {
			continue
		}
		idx := p.Index - 1
		if idx < 0 || idx >= 4 {
			return fmt.Errorf("primary MBR partition %q has invalid index %d (expected 1..4)", p.DisplayName(), p.Index)
		}
		if p.StartLBA > p.EndLBA {
			return fmt.Errorf("partition %q has invalid LBA range [%d, %d]", p.DisplayName(), p.StartLBA, p.EndLBA)
		}
		length := p.EndLBA - p.StartLBA + 1
		if p.StartLBA > math.MaxUint32 || length > math.MaxUint32 {
			return fmt.Errorf("partition %q exceeds MBR 32-bit LBA limits", p.DisplayName())
		}

		cur := tbl.Primary[idx]
		if p.IsExtended || cur.IsExtended || isExtendedMBRType(cur.Type) {
			if p.StartLBA != cur.StartLBA || length != cur.SectorCount {
				return fmt.Errorf("refusing to modify extended MBR container slot %d bounds", p.Index)
			}
			continue
		}

		if cur.Type == 0 && p.MBRType == 0 {
			return fmt.Errorf("MBR primary slot %d is empty and partition %q has no MBR type", p.Index, p.DisplayName())
		}
		tbl.Primary[idx].StartLBA = p.StartLBA
		tbl.Primary[idx].SectorCount = length
	}
	return nil
}
