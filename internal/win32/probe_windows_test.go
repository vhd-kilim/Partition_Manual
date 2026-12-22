//go:build windows

package win32

import (
	"context"
	"encoding/binary"
	"os"
	"testing"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
)

func dump(t *testing.T, d *PhysicalDiskDevice, tag string) []byte {
	l := make([]byte, 48+16*144)
	n, err := deviceIoControl(d.handle, IOCTL_DISK_GET_DRIVE_LAYOUT_EX, nil, l)
	if err != nil {
		t.Logf("%s GET: %v", tag, err)
		return nil
	}
	l = l[:n]
	c := int(binary.LittleEndian.Uint32(l[4:]))
	for i := 0; i < c; i++ {
		e := l[48+i*144:]
		t.Logf("%s part %d start=%d len=%d", tag, binary.LittleEndian.Uint32(e[24:]), binary.LittleEndian.Uint64(e[8:])>>10, binary.LittleEndian.Uint64(e[16:])>>10)
	}
	return l
}

func TestRealProbeLayout(t *testing.T) {
	for _, variant := range []string{"raw+GROW", "GROW-only"} {
		t.Run(variant, func(t *testing.T) {
			n := newVirtualDisk(t, 600, 500)
			held, err := os.Create(`T:\held.txt`)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			alive := func(tag string) {
				_, serr := os.Stat(`T:\held.txt`)
				_, werr := held.WriteString("x")
				t.Logf("%s: stat=%v write=%v sync=%v", tag, serr, werr, held.Sync())
			}
			d := findDisk(t, n)
			p := ntfsPartition(t, d)
			plan, err := planner.PlanResize(d, model.ResizeRequest{PartitionID: p.ID, NewSizeBytes: 300 << 20})
			if err != nil {
				t.Fatal(err)
			}
			bd, err := OpenPhysicalDisk(n, true)
			if err != nil {
				t.Fatal(err)
			}
			dev := bd.(*PhysicalDiskDevice)
			defer dev.Close()
			alive("start")
			if variant == "UPDATE" {
				_, err = deviceIoControl(dev.handle, IOCTL_DISK_UPDATE_PROPERTIES, nil, nil)
				t.Log("update without change", err)
				time.Sleep(time.Second)
				alive("after update without change")
			}
			if err := dev.ShrinkFilesystem(context.Background(), p, 300<<20, nil); err != nil {
				t.Fatal(err)
			}
			alive("fs shrunk")
			if variant == "GROW-only" {
				grow(t, dev, -200<<20)
			} else {
				_, err := engine.ExecutePlan(context.Background(), rawOnly{dev}, plan, engine.ExecOptions{})
				t.Log("raw commit", err)
				alive("raw")
				time.Sleep(time.Second)
				alive("raw+1s")
				if variant == "raw+GROW" {
					grow(t, dev, -200<<20)
				}
				if variant == "raw+GET" {
					dump(t, dev, "after raw")
				}
				if variant == "raw+SET" {
					t.Log("announce", dev.announceLayout())
				}
				if variant == "UPDATE" {
					_, err := deviceIoControl(dev.handle, IOCTL_DISK_UPDATE_PROPERTIES, nil, nil)
					t.Log("update", err)
				}
			}
			alive("after")
			time.Sleep(2 * time.Second)
			alive("after+2s")
			dump(t, dev, "end")
			gotDisk := findDisk(t, n)
			t.Logf("on disk: %d MiB", ntfsPartition(t, gotDisk).SizeBytes>>20)
			grow(t, dev, 100<<20)
			alive("grown")
			for _, delta := range []uint64{50, 30} {
				d := findDisk(t, n)
				p := ntfsPartition(t, d)
				_ = held.Close()
				err := movePartition(t, n, d, p, p.StartLBA+delta<<20/512)
				q := ntfsPartition(t, findDisk(t, n))
				t.Logf("move: %v letter %q guid %v", err, q.DriveLetter, q.VolumeGUID == p.VolumeGUID)
				time.Sleep(2 * time.Second)
				q = ntfsPartition(t, findDisk(t, n))
				t.Logf("2s later: letter %q", q.DriveLetter)
			}
			t.Log(ps(t, "Get-Partition -DiskNumber "+itoa(n)+" | Format-Table PartitionNumber,DriveLetter,Size"))
		})
	}
}

func itoa(n int) string { return string(rune('0' + n)) }

// rawOnly hides the volume controller so that only the table gets written.
type rawOnly struct{ d *PhysicalDiskDevice }

func (r rawOnly) ReadAt(p []byte, off int64) (int, error)  { return r.d.ReadAt(p, off) }
func (r rawOnly) WriteAt(p []byte, off int64) (int, error) { return r.d.WriteAt(p, off) }
func (r rawOnly) Sync() error                              { return r.d.Sync() }
func (r rawOnly) SizeBytes() uint64                        { return r.d.SizeBytes() }
func (r rawOnly) SectorSize() uint64                       { return r.d.SectorSize() }
func (r rawOnly) Close() error                             { return nil }

func grow(t *testing.T, d *PhysicalDiskDevice, n int64) {
	var in [16]byte
	binary.LittleEndian.PutUint32(in[:], 2)
	binary.LittleEndian.PutUint64(in[8:], uint64(n))
	_, err := deviceIoControl(d.handle, 0x0007C0D0, in[:], nil)
	t.Logf("GROW %d: %v", n>>20, err)
}
