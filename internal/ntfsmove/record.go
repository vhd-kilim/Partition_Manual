// Package ntfsmove empties the end of an NTFS volume by relocating whatever is stored
// there, so the volume can be shrunk below its highest used cluster.
//
// It only decides what to move and where. The moving itself is done by the NTFS driver
// (FSCTL_MOVE_FILE), which keeps every step crash safe.
package ntfsmove

import (
	"encoding/binary"
	"errors"
	"unicode/utf16"
)

// NTFS attribute types that may own clusters.
const (
	attrFileName        = 0x30
	AttrData            = 0x80
	AttrIndexAllocation = 0xA0
	attrEnd             = 0xFFFFFFFF
)

// MFT record numbers of the metadata files the driver never relocates.
const (
	RecordMFT     = 0
	RecordMFTMirr = 1
	RecordLogFile = 2
	RecordRoot    = 5
	RecordBitmap  = 6
	RecordBoot    = 7
)

var errBadRecord = errors.New("registro MFT inválido")

// Extent is a contiguous run of clusters belonging to a stream (holes are never listed).
type Extent struct {
	VCN, LCN, Count int64
}

// Stream is one non-resident attribute (or part of one) found in an MFT record.
type Stream struct {
	Type    uint32
	Name    string
	Extents []Extent
}

// Record is the part of an MFT file record needed to know who owns which clusters.
type Record struct {
	Number  uint64
	Seq     uint16
	Base    uint64 // record number of the owning file; equals Number except in extension records
	BaseSeq uint16
	InUse   bool
	IsDir   bool
	Parent  uint64
	Name    string
	Streams []Stream
}

// ParseRecord decodes a raw MFT file record. number is the record's position in the MFT.
func ParseRecord(raw []byte, number uint64) (Record, error) {
	le := binary.LittleEndian
	if len(raw) < 48 || string(raw[:4]) != "FILE" {
		return Record{}, errBadRecord
	}
	buf := append([]byte(nil), raw...)

	// The last two bytes of each sector are swapped out on disk. The driver usually hands the
	// record back already restored; restoring again writes the same values, so it is harmless.
	usaOff, usaCount := int(le.Uint16(buf[4:])), int(le.Uint16(buf[6:]))
	if usaCount > 1 && usaOff+usaCount*2 <= len(buf) {
		const stride = 512
		for i := 1; i < usaCount && i*stride <= len(buf); i++ {
			end := i*stride - 2
			if le.Uint16(buf[end:]) == le.Uint16(buf[usaOff:]) {
				copy(buf[end:end+2], buf[usaOff+i*2:usaOff+i*2+2])
			}
		}
	}

	flags := le.Uint16(buf[22:])
	rec := Record{
		Number: number,
		Seq:    le.Uint16(buf[16:]),
		InUse:  flags&1 != 0,
		IsDir:  flags&2 != 0,
	}
	rec.Base, rec.BaseSeq = splitRef(le.Uint64(buf[32:]))
	if rec.Base == 0 && rec.BaseSeq == 0 {
		rec.Base, rec.BaseSeq = rec.Number, rec.Seq
	}
	if !rec.InUse {
		return rec, nil
	}

	end := int(le.Uint32(buf[24:]))
	if end > len(buf) {
		return Record{}, errBadRecord
	}
	nameRank := -1
	for off := int(le.Uint16(buf[20:])); off+8 <= end; {
		typ := le.Uint32(buf[off:])
		if typ == attrEnd {
			break
		}
		size := int(le.Uint32(buf[off+4:]))
		if size < 24 || size > end-off {
			return Record{}, errBadRecord
		}
		attr := buf[off : off+size]
		off += size

		if attr[8] == 0 {
			if typ == attrFileName {
				readFileName(attr, &rec, &nameRank)
			}
			continue
		}
		if size < 64 {
			return Record{}, errBadRecord
		}
		name, ok := utf16At(attr, int(le.Uint16(attr[10:])), int(attr[9]))
		runOff := int(le.Uint16(attr[32:]))
		if !ok || runOff > size {
			return Record{}, errBadRecord
		}
		extents, err := decodeRuns(attr[runOff:], int64(le.Uint64(attr[16:])))
		if err != nil {
			return Record{}, err
		}
		if len(extents) > 0 {
			rec.Streams = append(rec.Streams, Stream{Type: typ, Name: name, Extents: extents})
		}
	}
	return rec, nil
}

func splitRef(ref uint64) (number uint64, seq uint16) {
	return ref & (1<<48 - 1), uint16(ref >> 48)
}

func utf16At(b []byte, off, chars int) (string, bool) {
	if off < 0 || off+chars*2 > len(b) {
		return "", false
	}
	u := make([]uint16, chars)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[off+i*2:])
	}
	return string(utf16.Decode(u)), true
}

func readFileName(attr []byte, rec *Record, bestRank *int) {
	valOff := int(binary.LittleEndian.Uint16(attr[20:]))
	if valOff+66 > len(attr) {
		return
	}
	val := attr[valOff:]
	rank := 1
	if val[65] == 2 { // 8.3 alias
		rank = 0
	}
	name, ok := utf16At(val, 66, int(val[64]))
	if !ok || rank <= *bestRank {
		return
	}
	*bestRank = rank
	rec.Name = name
	rec.Parent, _ = splitRef(binary.LittleEndian.Uint64(val))
}

// decodeRuns decodes an NTFS mapping-pairs array, skipping sparse runs.
func decodeRuns(b []byte, vcn int64) ([]Extent, error) {
	var out []Extent
	var lcn int64
	for len(b) > 0 && b[0] != 0 {
		lenSize, offSize := int(b[0]&0x0F), int(b[0]>>4)
		if lenSize == 0 || lenSize > 8 || offSize > 8 || 1+lenSize+offSize > len(b) {
			return nil, errBadRecord
		}
		count := signedLE(b[1 : 1+lenSize])
		if count <= 0 {
			return nil, errBadRecord
		}
		if offSize > 0 {
			lcn += signedLE(b[1+lenSize : 1+lenSize+offSize])
			if lcn < 0 {
				return nil, errBadRecord
			}
			out = append(out, Extent{VCN: vcn, LCN: lcn, Count: count})
		}
		vcn += count
		b = b[1+lenSize+offSize:]
	}
	return out, nil
}

func signedLE(b []byte) int64 {
	var v uint64
	for i, x := range b {
		v |= uint64(x) << (8 * i)
	}
	shift := 64 - 8*len(b)
	return int64(v<<shift) >> shift
}
