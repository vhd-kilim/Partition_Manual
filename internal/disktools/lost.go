package disktools

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
	"strings"
	"unicode/utf16"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// Lost is a filesystem found in space that belongs to no partition.
type Lost struct {
	StartLBA   uint64               `json:"start_lba"`
	EndLBA     uint64               `json:"end_lba"`
	SizeBytes  uint64               `json:"size_bytes"`
	Filesystem model.FilesystemType `json:"filesystem"`
	Label      string               `json:"label"`
}

// Partition returns the partition entry that brings l back.
func (l Lost) Partition() model.Partition {
	return model.Partition{StartLBA: l.StartLBA, EndLBA: l.EndLBA, SizeBytes: l.SizeBytes, Filesystem: l.Filesystem, Label: l.Label}
}

const probeBytes = 4096

// FindLost looks for filesystems in the unallocated space of disk. It only reads.
func FindLost(ctx context.Context, dev engine.BlockDevice, disk model.Disk, found func(Lost), progress func(done, total uint64)) error {
	sector := sectorSize(disk)
	gaps := disk.Gaps
	if disk.TableType == model.TableUnknown || disk.TableType == "" {
		gaps = []model.Gap{{StartLBA: 1, EndLBA: disk.TotalSectors - 1}}
	}
	var total, before uint64
	for _, g := range gaps {
		total += g.EndLBA - g.StartLBA + 1
	}
	buf := make([]byte, probeBytes)
	for _, g := range gaps {
		for at, steps := g.StartLBA, 0; at <= g.EndLBA; steps++ {
			if steps%64 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				progress(before+at-g.StartLBA, total)
			}
			next := nextCandidate(at, sector)
			if (at+1)*sector+probeBytes <= disk.SizeBytes && readFull(dev, buf, at*sector) == nil {
				if l, ok := identify(dev, buf, at, sector); ok && l.EndLBA <= g.EndLBA {
					// Whole MiBs, as Windows itself would have made it.
					if end := (l.EndLBA/2048+1)*2048 - 1; end <= g.EndLBA {
						l.EndLBA = end
					}
					l.SizeBytes = (l.EndLBA - l.StartLBA + 1) * sector
					found(l)
					next = l.EndLBA + 1
				}
			}
			at = next
		}
		before += g.EndLBA - g.StartLBA + 1
	}
	progress(total, total)
	return nil
}

// nextCandidate returns the next place after at where partitions begin: every MiB on anything
// recent, and cylinder borders (and the first track) on old disks.
func nextCandidate(at, sector uint64) uint64 {
	mib := model.OneMiB / sector
	next := (at/mib + 1) * mib
	if sector == 512 {
		const cylinder, track = 16065, 63
		for _, c := range []uint64{(at/cylinder + 1) * cylinder, at/cylinder*cylinder + track, (at/cylinder+1)*cylinder + track} {
			if c > at && c < next {
				next = c
			}
		}
	}
	return next
}

// identify recognizes a filesystem whose first bytes are in b and checks it is really there.
func identify(r io.ReaderAt, b []byte, start, sector uint64) (Lost, bool) {
	le := binary.LittleEndian
	l := Lost{StartLBA: start}
	base := start * sector
	read := func(off uint64, n int) []byte {
		aligned := off / 4096 * 4096
		buf := make([]byte, (uint64(n)+off-aligned+4095)/4096*4096)
		if readFull(r, buf, base+aligned) != nil {
			return nil
		}
		return buf[off-aligned:][:n]
	}
	finish := func(bytes uint64) (Lost, bool) {
		if bytes < model.OneMiB || bytes > 1<<60 {
			return l, false
		}
		l.EndLBA = start + (bytes+sector-1)/sector - 1
		return l, true
	}

	bootSignature := b[510] == 0x55 && b[511] == 0xAA
	switch {
	case bootSignature && string(b[3:11]) == "NTFS    ":
		bps, spc := uint64(le.Uint16(b[11:])), uint64(b[13])
		if b[13] > 0x80 { // large clusters are stored as a negative power of two
			spc = 1 << (256 - uint(b[13]))
		}
		sectors, mft := le.Uint64(b[0x28:]), le.Uint64(b[0x30:])
		if bps != sector || spc == 0 || sectors == 0 || sectors > 1<<50 || mft > sectors/spc {
			return l, false
		}
		record := uint64(int8(b[0x40])) * spc * bps
		if int8(b[0x40]) < 0 {
			record = 1 << uint(-int8(b[0x40]))
		}
		if record < 512 || record > 65536 {
			return l, false
		}
		head := read(mft*spc*bps, int(4*record))
		if head == nil || string(head[:4]) != "FILE" {
			return l, false
		}
		l.Filesystem, l.Label = model.FSNTFS, ntfsLabel(head[3*record:])
		return finish((sectors + 1) * bps) // the backup boot sector follows the volume

	case bootSignature && string(b[3:11]) == "EXFAT   ":
		shift := uint(b[0x6C])
		if shift < 9 || shift > 12 || uint64(1)<<shift != sector || b[0x6E] == 0 || b[0x6E] > 2 {
			return l, false
		}
		fat := read(uint64(le.Uint32(b[0x50:]))<<shift, 4)
		if fat == nil || le.Uint32(fat) != 0xFFFFFFF8 {
			return l, false
		}
		l.Filesystem = model.FSExFAT
		return finish(le.Uint64(b[0x48:]) << shift)

	case bootSignature && string(b[82:90]) == "FAT32   ":
		bps := uint64(le.Uint16(b[11:]))
		if bps != sector || b[13] == 0 || bits.OnesCount8(b[13]) != 1 || b[16] == 0 {
			return l, false
		}
		fat := read(uint64(le.Uint16(b[14:]))*bps, 4)
		if fat == nil || le.Uint32(fat)&0x0FFFFF00 != 0x0FFFFF00 {
			return l, false
		}
		l.Filesystem, l.Label = model.FSFAT32, strings.TrimSpace(string(b[71:82]))
		if l.Label == "NO NAME" {
			l.Label = ""
		}
		return finish(uint64(le.Uint32(b[0x20:])) * bps)
	}

	sb := b[1024:]
	if le.Uint16(sb[0x38:]) == 0xEF53 && le.Uint32(sb[0x18:]) <= 6 && le.Uint16(sb[0x5A:]) == 0 && le.Uint32(sb[0x04:]) != 0 && le.Uint32(sb[0x20:]) != 0 {
		incompat, blocks := le.Uint32(sb[0x60:]), uint64(le.Uint32(sb[0x04:]))
		if incompat&0x80 != 0 {
			blocks |= uint64(le.Uint32(sb[0x150:])) << 32
		}
		l.Filesystem = model.FSExt2
		if le.Uint32(sb[0x5C:])&0x4 != 0 {
			l.Filesystem = model.FSExt3
		}
		if incompat&0x2C0 != 0 {
			l.Filesystem = model.FSExt4
		}
		l.Label = strings.TrimRight(string(sb[0x78:0x88]), "\x00")
		if blocks > 1<<48 {
			return l, false
		}
		return finish(blocks * (1024 << le.Uint32(sb[0x18:])))
	}
	return l, false
}

// ntfsLabel reads the volume name from the $Volume record.
func ntfsLabel(rec []byte) string {
	le := binary.LittleEndian
	if string(rec[:4]) != "FILE" {
		return ""
	}
	for at := int(le.Uint16(rec[0x14:])); at+24 <= len(rec); {
		size := int(le.Uint32(rec[at+4:]))
		if le.Uint32(rec[at:]) == 0x60 && rec[at+8] == 0 {
			n, off := int(le.Uint32(rec[at+16:])), at+int(le.Uint16(rec[at+20:]))
			if n < 0 || n > 512 || off+n > len(rec) {
				return ""
			}
			u := make([]uint16, n/2)
			for i := range u {
				u[i] = le.Uint16(rec[off+2*i:])
			}
			return string(utf16.Decode(u))
		}
		if size < 24 || le.Uint32(rec[at:]) == 0xFFFFFFFF {
			return ""
		}
		at += size
	}
	return ""
}

// String describes l for messages.
func (l Lost) String() string {
	name := l.Label
	if name == "" {
		name = "sem nome"
	}
	return fmt.Sprintf("%s (%s)", name, strings.ToUpper(string(l.Filesystem)))
}
