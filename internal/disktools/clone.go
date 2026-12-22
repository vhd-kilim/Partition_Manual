package disktools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

// Range is a stretch of bytes.
type Range struct{ Off, Len uint64 }

// ClonePart is a partition of the source and the place it takes on the target.
type ClonePart struct {
	Source model.Partition `json:"source"`
	Target model.Partition `json:"target"`
	Grown  bool            `json:"grown"` // the filesystem must grow to fill the target partition
}

// TooSmallError says how much the source has to give up to fit the target disk.
type TooSmallError struct {
	MissingBytes uint64
	Shrink       model.Partition // the partition with the most room to give, if any
}

func (e *TooSmallError) Error() string {
	missing := fmt.Sprintf("faltam %.1f GB no disco de destino para caber tudo", float64(e.MissingBytes)/(1<<30))
	if e.Shrink.ID == "" {
		return missing + ". Libere espaço na origem ou use um disco maior"
	}
	return fmt.Sprintf("%s. Diminua antes a partição %s em pelo menos isso, na tela Redimensionar, e volte aqui", missing, e.Shrink.DisplayName())
}

// HasSystem reports whether disk holds something that boots from it.
func HasSystem(disk model.Disk) bool {
	for _, p := range disk.Partitions {
		if p.IsActiveOS || p.OSRole == model.RoleEFI || p.OSRole == model.RoleWindowsOther || p.MBRBootable {
			return true
		}
	}
	return false
}

// LayoutClone decides where each partition of src goes on dst. With useAll, the largest NTFS
// partition takes the space dst has to spare. Partitions before it never change position, which
// keeps Windows bootable on MBR disks too.
func LayoutClone(src, dst model.Disk, useAll bool) ([]ClonePart, error) {
	if len(src.Partitions) == 0 {
		return nil, errors.New("o disco de origem não tem partições para copiar")
	}
	if kind := table.ManagedDiskKind(src); kind != "" {
		return nil, fmt.Errorf("o disco de origem é gerenciado por %s e não pode ser clonado", kind)
	}
	sector := sectorSize(src)
	if sector != sectorSize(dst) {
		return nil, fmt.Errorf("os discos usam setores de tamanhos diferentes (%d e %d bytes) e a cópia não funcionaria", sector, sectorSize(dst))
	}
	total := dst.TotalSectors
	reserved := (128*128 + sector - 1) / sector
	last := total - 1
	if src.TableType == model.TableGPT {
		last = total - reserved - 2
	} else if last > math.MaxUint32-1 {
		last = math.MaxUint32 - 1
	}

	parts := append([]model.Partition(nil), src.Partitions...)
	sort.Slice(parts, func(i, j int) bool { return parts[i].StartLBA < parts[j].StartLBA })
	extended := false
	var end uint64
	for _, p := range parts {
		extended = extended || p.IsExtended
		end = max(end, p.EndLBA)
	}
	fits := end <= last
	if extended {
		if !fits {
			return nil, errors.New("o disco de destino é menor, e um disco com partições lógicas só pode ser copiado para um igual ou maior")
		}
		useAll = false
	}

	out := make([]ClonePart, len(parts))
	for i, p := range parts {
		out[i] = ClonePart{Source: p, Target: p}
	}
	if fits && !useAll {
		return out, nil
	}

	// Close the gaps and give what is left to the largest NTFS partition.
	align := dst.AlignSectors()
	grow := -1
	for i, p := range parts {
		if useAll && p.Filesystem == model.FSNTFS && p.OSRole != model.RoleWinRE && (grow < 0 || p.LengthSectors() > parts[grow].LengthSectors()) {
			grow = i
		}
	}
	next := parts[0].StartLBA
	for i := range out {
		size := parts[i].LengthSectors()
		start := next
		if i > 0 {
			start = (next + align - 1) / align * align
			if start > parts[i].StartLBA { // odd leftovers of rounding never push a partition ahead
				start = max(next, parts[i].StartLBA)
			}
		}
		out[i].Target.StartLBA, out[i].Target.EndLBA = start, start+size-1
		next = start + size
	}
	if next-1 > last {
		e := &TooSmallError{MissingBytes: (next - 1 - last + align) * sector}
		var most uint64
		for _, p := range parts {
			if p.Filesystem == model.FSNTFS && p.MinSizeBytes > 0 && p.SizeBytes > p.MinSizeBytes+e.MissingBytes && p.SizeBytes-p.MinSizeBytes > most {
				most, e.Shrink = p.SizeBytes-p.MinSizeBytes, p
			}
		}
		return nil, e
	}
	for i, p := range parts {
		if src.TableType == model.TableMBR && (p.IsActiveOS || p.OSRole == model.RoleWindowsOther || p.MBRBootable) && out[i].Target.StartLBA != p.StartLBA {
			return nil, fmt.Errorf("para caber no destino, a partição %s teria de mudar de lugar, e num disco MBR o Windows deixaria de iniciar", p.DisplayName())
		}
	}
	if spare := (last + 1 - next) / align * align; grow >= 0 && spare > 0 {
		out[grow].Target.EndLBA += spare
		out[grow].Grown = true
		for i := grow + 1; i < len(out); i++ {
			out[i].Target.StartLBA += spare
			out[i].Target.EndLBA += spare
		}
	}
	for i := range out {
		out[i].Target.SizeBytes = out[i].Target.LengthSectors() * sector
	}
	return out, nil
}

// WriteCloneTable writes the partition table of the copy. With sameIdentity the copy is, to the
// boot loader, the original disk; otherwise it gets identifiers of its own so that both can be
// used side by side.
func WriteCloneTable(srcDev, dst engine.BlockDevice, src model.Disk, parts []ClonePart, sameIdentity bool) error {
	sector := dst.SectorSize()
	if src.TableType == model.TableGPT {
		d := model.Disk{TableType: model.TableGPT, LogicalSectorSize: sector, SizeBytes: dst.SizeBytes(), TotalSectors: dst.SizeBytes() / sector}
		if sameIdentity {
			d.DiskGUID = src.DiskGUID
		}
		for _, c := range parts {
			p := c.Target
			if !sameIdentity {
				p.UniqueGUID = ""
			}
			d.Partitions = append(d.Partitions, p)
		}
		tbl, err := table.BuildGPTFromDisk(d)
		if err != nil {
			return err
		}
		return table.WriteGPT(dst, tbl)
	}

	tbl, err := table.ParseMBR(srcDev, src.TotalSectors, sector)
	if err != nil {
		return err
	}
	tbl.TotalSectors = dst.SizeBytes() / sector
	if !sameIdentity {
		id, err := table.ParseGUID(table.NewGUID())
		if err != nil {
			return err
		}
		tbl.DiskSignature = uint32(id[0]) | uint32(id[1])<<8 | uint32(id[2])<<16 | uint32(id[3])<<24 | 1
	}
	for _, c := range parts {
		if c.Source.IsLogical {
			continue
		}
		if c.Source.Index < 1 || c.Source.Index > 4 {
			return fmt.Errorf("posição inesperada da partição %s na tabela", c.Source.DisplayName())
		}
		e := &tbl.Primary[c.Source.Index-1]
		e.StartLBA, e.SectorCount = c.Target.StartLBA, c.Target.LengthSectors()
	}
	if err := table.WriteMBR(dst, tbl); err != nil {
		return err
	}
	return dst.Sync()
}

// CopyItem is one stretch of the source with the parts of it worth copying.
type CopyItem struct {
	Name   string
	Src    io.ReaderAt
	SrcOff uint64
	DstOff uint64
	Ranges []Range // relative to SrcOff and DstOff
}

// CopyResult summarizes a finished copy.
type CopyResult struct {
	Bytes      uint64
	Unreadable uint64 // bytes the source disk could not read, written as zeros
}

const (
	copyChunk = 4 << 20
	// This much in a row without a single readable sector means the source is gone, not scratched.
	maxUnreadableRun = 32 << 20
)

type chunk struct {
	buf      []byte
	dst      uint64
	name     string
	bad      uint64
	finished error
}

// Copy copies the items to dst and, with verify, reads everything back and compares.
func Copy(ctx context.Context, dst engine.BlockDevice, items []CopyItem, verify bool, progress func(phase, name string, done, total uint64)) (CopyResult, error) {
	var res CopyResult
	var total uint64
	for _, it := range items {
		for _, r := range it.Ranges {
			total += r.Len
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	free, full := make(chan []byte, 4), make(chan chunk, 4)
	for range cap(free) {
		free <- make([]byte, copyChunk)
	}
	go func() {
		defer close(full)
		var badRun uint64
		for _, it := range items {
			for _, r := range it.Ranges {
				for off := uint64(0); off < r.Len; off += copyChunk {
					var buf []byte
					select {
					case buf = <-free:
					case <-ctx.Done():
						full <- chunk{finished: ctx.Err()}
						return
					}
					buf = buf[:min(copyChunk, r.Len-off)]
					bad, err := readResilient(ctx, it.Src, buf, it.SrcOff+r.Off+off, dst.SectorSize())
					if bad == uint64(len(buf)) {
						badRun += bad
					} else {
						badRun = 0
					}
					if err == nil && badRun >= maxUnreadableRun {
						err = errors.New("o disco de origem parou de responder")
					}
					if err != nil {
						full <- chunk{finished: fmt.Errorf("ler %s: %w", it.Name, err)}
						return
					}
					full <- chunk{buf: buf, dst: it.DstOff + r.Off + off, name: it.Name, bad: bad}
				}
			}
		}
	}()

	type digest struct {
		dst uint64
		len int
		sum [32]byte
	}
	var digests []digest
	var failure error
	for c := range full {
		if failure != nil {
			continue // drain until the reader notices the cancellation
		}
		if c.finished != nil {
			failure = c.finished
			continue
		}
		if _, err := dst.WriteAt(c.buf, int64(c.dst)); err != nil {
			failure = fmt.Errorf("gravar %s no destino: %w", c.name, err)
			cancel()
			continue
		}
		if verify {
			digests = append(digests, digest{c.dst, len(c.buf), sha256.Sum256(c.buf)})
		}
		res.Bytes += uint64(len(c.buf))
		res.Unreadable += c.bad
		progress("copy", c.name, res.Bytes, total)
		free <- c.buf[:cap(c.buf)]
	}
	if failure == nil {
		failure = ctx.Err()
	}
	if failure != nil {
		return res, failure
	}
	if err := dst.Sync(); err != nil {
		return res, err
	}

	buf := make([]byte, copyChunk)
	var done uint64
	for _, d := range digests {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if err := readFull(dst, buf[:d.len], d.dst); err != nil {
			return res, fmt.Errorf("conferir a cópia: %w", err)
		}
		if sha256.Sum256(buf[:d.len]) != d.sum {
			return res, fmt.Errorf("a cópia não confere na posição %d do disco de destino; ele pode estar com defeito", d.dst)
		}
		done += uint64(d.len)
		progress("verify", "", done, total)
	}
	return res, nil
}

// readResilient reads buf, narrowing down around unreadable sectors, which are left as zeros.
func readResilient(ctx context.Context, r io.ReaderAt, buf []byte, off, sector uint64) (bad uint64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if readFull(r, buf, off) == nil {
		return 0, nil
	}
	if uint64(len(buf)) <= max(sector, 4096) {
		clear(buf)
		return uint64(len(buf)), nil
	}
	half := (uint64(len(buf))/2 + 4095) / 4096 * 4096
	if half >= uint64(len(buf)) {
		half = uint64(len(buf)) / 2 / sector * sector
	}
	a, err := readResilient(ctx, r, buf[:half], off, sector)
	if err != nil {
		return a, err
	}
	b, err := readResilient(ctx, r, buf[half:], off+half, sector)
	return a + b, err
}

// UsedRanges turns an NTFS cluster bitmap into the byte ranges to copy from a partition of length
// bytes. Short free stretches are copied along, and so are the borders of the partition.
func UsedRanges(bitmap []byte, clusters, clusterSize, length uint64) []Range {
	const joinBelow = 1 << 20
	out := []Range{{0, min(length, model.OneMiB)}}
	add := func(off, end uint64) {
		end = min(end, length)
		if off >= end {
			return
		}
		last := &out[len(out)-1]
		if off <= last.Off+last.Len+joinBelow {
			last.Len = max(last.Len, end-last.Off)
			return
		}
		out = append(out, Range{off, end - off})
	}
	for c := uint64(0); c < clusters; {
		if c%8 == 0 && bitmap[c/8] == 0 {
			c += 8
			continue
		}
		if bitmap[c/8]&(1<<(c%8)) == 0 {
			c++
			continue
		}
		first := c
		for c < clusters && bitmap[c/8]&(1<<(c%8)) != 0 {
			c++
		}
		add(first*clusterSize, c*clusterSize)
	}
	tail := min(clusters*clusterSize, length) // the backup boot sector lies after the last cluster
	if length > model.OneMiB {
		tail = min(tail, length-model.OneMiB)
	}
	add(tail/4096*4096, length)
	return out
}
