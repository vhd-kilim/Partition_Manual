package engine

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

const (
	oneMiB    uint64 = 1024 * 1024
	oneGiB    uint64 = 1024 * 1024 * 1024
	testImgSz uint64 = 64 * oneMiB
)

// GetDemoDisks returns 4 realistic full-scale SSD scenarios for planning and UI inspection.
func GetDemoDisks() []model.Disk {
	return []model.Disk{
		buildDemoDualbootWin11Ubuntu(),
		buildDemoDualWindows1011(),
		buildDemoFragmentedNVMe4Kn(),
		buildDemoWinRightOfLinux(),
	}
}

func buildDemoDualbootWin11Ubuntu() model.Disk {
	const sectorSize uint64 = 512
	totalSectors := (512 * oneGiB) / sectorSize
	d := newBaseGPTDisk(
		"dualboot-win11-ubuntu",
		0,
		"Samsung SSD 990 PRO 512GB",
		"S6Z1NX0T123456",
		model.MediaNVMESSD,
		model.BusNVMe,
		true,
		true,
		sectorSize,
		4096,
		totalSectors,
		"A1000000-0000-4000-8000-000000000001",
	)

	cursor := oneMiB / sectorSize
	add := func(id, label, drive, gptName, typeGUID, guid string, sizeBytes uint64, fs model.FilesystemType, role model.OSRole, osName string, used, minSz uint64, usedKnown, active, critical bool) {
		secs := sizeBytes / sectorSize
		p := makePartition(len(d.Partitions)+1, id, label, drive, gptName, typeGUID, guid, cursor, cursor+secs-1, sectorSize, fs, role, osName, used, minSz, usedKnown, active, critical)
		d.Partitions = append(d.Partitions, p)
		cursor += secs
	}

	add("p-efi", "EFI", "", "EFI system partition", table.GUIDEFI, "A1000001-0000-4000-8000-000000000001", 100*oneMiB, model.FSFAT32, model.RoleEFI, "", 34*oneMiB, 64*oneMiB, true, false, true)
	add("p-msr", "MSR", "", "Microsoft reserved partition", table.GUIDMSR, "A1000001-0000-4000-8000-000000000002", 16*oneMiB, model.FSUnknown, model.RoleMSR, "", 16*oneMiB, 16*oneMiB, false, false, true)
	add("p-win11", "Windows 11", "C:", "Basic data partition", table.GUIDBasicData, "A1000001-0000-4000-8000-000000000003", 280*oneGiB, model.FSNTFS, model.RoleWindowsActive, "Windows 11 Pro", 140*oneGiB, 148*oneGiB, true, true, true)
	add("p-winre", "WinRE", "", "Basic data partition", table.GUIDWinRE, "A1000001-0000-4000-8000-000000000004", 1*oneGiB, model.FSNTFS, model.RoleWinRE, "Windows Recovery", 720*oneMiB, 850*oneMiB, true, false, true)
	add("p-ubuntu", "Ubuntu", "", "Ubuntu 24.04", table.GUIDLinuxFS, "A1000001-0000-4000-8000-000000000005", 200*oneGiB, model.FSExt4, model.RoleLinux, "Ubuntu 24.04 LTS", 80*oneGiB, 85*oneGiB, true, false, false)
	add("p-swap", "Swap", "", "Linux swap", table.GUIDLinuxSwap, "A1000001-0000-4000-8000-000000000006", 8*oneGiB, model.FSLinuxSwap, model.RoleSwap, "Linux Swap", 0, 8*oneGiB, false, false, false)

	d.RecomputeGaps()
	return d
}

func buildDemoDualWindows1011() model.Disk {
	const sectorSize uint64 = 512
	totalSectors := (512 * oneGiB) / sectorSize
	d := newBaseGPTDisk(
		"dual-windows-10-11",
		1,
		"Crucial MX500 512GB SATA SSD",
		"CT512MX5000002",
		model.MediaSATASSD,
		model.BusSATA,
		true,
		true,
		sectorSize,
		4096,
		totalSectors,
		"A2000000-0000-4000-8000-000000000002",
	)

	cursor := oneMiB / sectorSize
	add := func(id, label, drive, gptName, typeGUID, guid string, sizeBytes uint64, fs model.FilesystemType, role model.OSRole, osName string, used, minSz uint64, usedKnown, active, critical bool) {
		secs := sizeBytes / sectorSize
		p := makePartition(len(d.Partitions)+1, id, label, drive, gptName, typeGUID, guid, cursor, cursor+secs-1, sectorSize, fs, role, osName, used, minSz, usedKnown, active, critical)
		d.Partitions = append(d.Partitions, p)
		cursor += secs
	}

	add("p-efi", "EFI", "", "EFI system partition", table.GUIDEFI, "A2000002-0000-4000-8000-000000000001", 100*oneMiB, model.FSFAT32, model.RoleEFI, "", 32*oneMiB, 64*oneMiB, true, false, true)
	add("p-msr", "MSR", "", "Microsoft reserved partition", table.GUIDMSR, "A2000002-0000-4000-8000-000000000002", 16*oneMiB, model.FSUnknown, model.RoleMSR, "", 16*oneMiB, 16*oneMiB, false, false, true)
	add("p-win10", "Windows 10", "C:", "Windows 10 Pro", table.GUIDBasicData, "A2000002-0000-4000-8000-000000000003", 200*oneGiB, model.FSNTFS, model.RoleWindowsActive, "Windows 10 Pro", 110*oneGiB, 118*oneGiB, true, true, true)
	add("p-dados", "Dados", "D:", "Dados", table.GUIDBasicData, "A2000002-0000-4000-8000-000000000004", 100*oneGiB, model.FSNTFS, model.RoleData, "", 45*oneGiB, 50*oneGiB, true, false, false)
	add("p-win11", "Windows 11", "W:", "Windows 11 Home", table.GUIDBasicData, "A2000002-0000-4000-8000-000000000005", 180*oneGiB, model.FSNTFS, model.RoleWindowsOther, "Windows 11 Home", 90*oneGiB, 98*oneGiB, true, false, false)
	add("p-winre", "WinRE", "", "Windows RE tools", table.GUIDWinRE, "A2000002-0000-4000-8000-000000000006", 1*oneGiB, model.FSNTFS, model.RoleWinRE, "Windows Recovery", 700*oneMiB, 850*oneMiB, true, false, true)

	d.RecomputeGaps()
	return d
}

func buildDemoFragmentedNVMe4Kn() model.Disk {
	const sectorSize uint64 = 4096
	totalSectors := (1024 * oneGiB) / sectorSize
	d := newBaseGPTDisk(
		"fragmented-nvme-4kn",
		2,
		"WD Black SN850X 1TB (4Kn)",
		"WDS100T2X0E003",
		model.MediaNVMESSD,
		model.BusNVMe,
		true,
		true,
		sectorSize,
		sectorSize,
		totalSectors,
		"A3000000-0000-4000-8000-000000000003",
	)

	addAt := func(id, label, drive, gptName, typeGUID, guid string, startLBA, sizeBytes uint64, fs model.FilesystemType, role model.OSRole, osName string, used, minSz uint64, usedKnown, active, critical bool) {
		secs := sizeBytes / sectorSize
		p := makePartition(len(d.Partitions)+1, id, label, drive, gptName, typeGUID, guid, startLBA, startLBA+secs-1, sectorSize, fs, role, osName, used, minSz, usedKnown, active, critical)
		d.Partitions = append(d.Partitions, p)
	}

	mibSectors := oneMiB / sectorSize
	gibSectors := oneGiB / sectorSize

	// 3 scattered gaps plus a misaligned Data partition (+1 4KiB sector -> Align4K).
	efiStart := mibSectors
	addAt("p-efi", "EFI", "", "EFI system partition", table.GUIDEFI, "A3000003-0000-4000-8000-000000000001", efiStart, 260*oneMiB, model.FSFAT32, model.RoleEFI, "", 48*oneMiB, 96*oneMiB, true, false, true)

	// Gap 1: ~20 GiB
	win11Start := 21 * gibSectors
	addAt("p-win11", "Windows 11", "C:", "Windows 11 Pro", table.GUIDBasicData, "A3000003-0000-4000-8000-000000000002", win11Start, 260*oneGiB, model.FSNTFS, model.RoleWindowsActive, "Windows 11 Pro", 130*oneGiB, 138*oneGiB, true, true, true)

	// Gap 2: 40 GiB + 1 sector (Data intentionally shifted by +1 4KiB sector -> Align4K)
	dataStart := (281+40)*gibSectors + 1
	addAt("p-data", "Data", "D:", "Data (4K aligned only)", table.GUIDBasicData, "A3000003-0000-4000-8000-000000000003", dataStart, 200*oneGiB, model.FSNTFS, model.RoleData, "", 90*oneGiB, 95*oneGiB, true, false, false)

	// Gap 3: ~60 GiB
	archiveStart := (521 + 60) * gibSectors
	addAt("p-archive", "Archive", "E:", "Archive", table.GUIDBasicData, "A3000003-0000-4000-8000-000000000004", archiveStart, 442*oneGiB, model.FSNTFS, model.RoleData, "", 160*oneGiB, 168*oneGiB, true, false, false)

	winreStart := (581 + 442) * gibSectors
	winreSectors := d.LastUsableLBA - winreStart + 1
	addAt("p-winre", "WinRE", "", "Windows RE tools", table.GUIDWinRE, "A3000003-0000-4000-8000-000000000005", winreStart, winreSectors*sectorSize, model.FSNTFS, model.RoleWinRE, "Windows Recovery", 750*oneMiB, 900*oneMiB, true, false, true)

	d.RecomputeGaps()
	return d
}

func buildDemoWinRightOfLinux() model.Disk {
	const sectorSize uint64 = 512
	totalSectors := (512 * oneGiB) / sectorSize
	d := newBaseGPTDisk(
		"win-right-of-linux",
		3,
		"SK hynix Platinum P41 512GB",
		"SKP41000000004",
		model.MediaNVMESSD,
		model.BusNVMe,
		true,
		true,
		sectorSize,
		4096,
		totalSectors,
		"A4000000-0000-4000-8000-000000000004",
	)

	cursor := oneMiB / sectorSize
	add := func(id, label, drive, gptName, typeGUID, guid string, sizeBytes uint64, fs model.FilesystemType, role model.OSRole, osName string, used, minSz uint64, usedKnown, active, critical bool) {
		secs := sizeBytes / sectorSize
		p := makePartition(len(d.Partitions)+1, id, label, drive, gptName, typeGUID, guid, cursor, cursor+secs-1, sectorSize, fs, role, osName, used, minSz, usedKnown, active, critical)
		d.Partitions = append(d.Partitions, p)
		cursor += secs
	}

	add("p-efi", "EFI", "", "EFI system partition", table.GUIDEFI, "A4000004-0000-4000-8000-000000000001", 100*oneMiB, model.FSFAT32, model.RoleEFI, "", 36*oneMiB, 64*oneMiB, true, false, true)
	add("p-ubuntu", "Ubuntu", "", "Ubuntu 24.04", table.GUIDLinuxFS, "A4000004-0000-4000-8000-000000000002", 220*oneGiB, model.FSExt4, model.RoleLinux, "Ubuntu 24.04 LTS", 90*oneGiB, 96*oneGiB, true, false, false)
	add("p-win11", "Windows 11", "C:", "Windows 11 Pro", table.GUIDBasicData, "A4000004-0000-4000-8000-000000000003", 260*oneGiB, model.FSNTFS, model.RoleWindowsActive, "Windows 11 Pro", 130*oneGiB, 138*oneGiB, true, true, true)
	add("p-winre", "WinRE", "", "Windows RE tools", table.GUIDWinRE, "A4000004-0000-4000-8000-000000000004", 1*oneGiB, model.FSNTFS, model.RoleWinRE, "Windows Recovery", 700*oneMiB, 850*oneMiB, true, false, true)

	d.RecomputeGaps()
	return d
}

// CreateTestDiskImage creates a real 64 MiB binary GPT disk image matching the
// given scenario name, populated with valid Protective MBR, Primary & Backup GPT,
// FAT32/NTFS/ext4/swap headers, and deterministic distinct partition payloads.
func CreateTestDiskImage(path string, scenario string) (*model.Disk, error) {
	spec, err := buildTestImageSpec(scenario)
	if err != nil {
		return nil, err
	}
	// Atributos GPT reais do Windows: WinRE = obrigatória + sem letra de
	// unidade (0x8000000000000001). Valores acima de 2^53 exercitam o caminho
	// que antes quebrava o hash do plano no navegador.
	for i := range spec.Partitions {
		if spec.Partitions[i].OSRole == model.RoleWinRE {
			spec.Partitions[i].Attributes = 0x8000000000000001
		}
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("scenarios: create dir for %q: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("scenarios: create image %q: %w", path, err)
	}
	if err := f.Truncate(int64(testImgSz)); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("scenarios: truncate image %q: %w", path, err)
	}

	tbl, err := table.BuildGPTFromDisk(spec)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("scenarios: build GPT for %q: %w", scenario, err)
	}
	if err := table.WriteGPT(f, tbl); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("scenarios: write GPT for %q: %w", scenario, err)
	}

	sectorSize := spec.LogicalSectorSize
	for i, p := range spec.Partitions {
		startOff := p.StartLBA * sectorSize
		if err := writeDeterministicPayload(f, startOff, p.SizeBytes, uint64(i+1)); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("scenarios: populate payload for %q: %w", p.ID, err)
		}
		if err := writeFilesystemHeader(f, p, sectorSize, uint64(i+1)); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("scenarios: write fs header for %q: %w", p.ID, err)
		}
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("scenarios: sync image %q: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("scenarios: close image %q: %w", path, err)
	}

	// Use os.Open because table.ProbeFilesystem performs sub-4KiB reads
	// (512B/1024B/10B) that a strict 4Kn BlockDevice rejects.
	rf, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("scenarios: reopen image %q: %w", path, err)
	}
	defer func() { _ = rf.Close() }()

	out := model.Disk{
		ID:                 spec.ID,
		DiskNumber:         spec.DiskNumber,
		Model:              spec.Model,
		Serial:             spec.Serial,
		MediaType:          spec.MediaType,
		BusType:            spec.BusType,
		IsSSD:              spec.IsSSD,
		TrimSupported:      spec.TrimSupported,
		LogicalSectorSize:  sectorSize,
		PhysicalSectorSize: spec.PhysicalSectorSize,
		TotalSectors:       spec.TotalSectors,
		SizeBytes:          spec.SizeBytes,
		IsSimulated:        true,
	}
	if err := table.ReadDiskLayout(rf, &out); err != nil {
		return nil, fmt.Errorf("scenarios: read back layout for %q: %w", scenario, err)
	}

	// Enrich probed partitions with OS role, label, active-OS, and usage metadata.
	byGUID := make(map[string]model.Partition, len(spec.Partitions))
	byStart := make(map[uint64]model.Partition, len(spec.Partitions))
	for _, tmpl := range spec.Partitions {
		if tmpl.UniqueGUID != "" {
			byGUID[strings.ToUpper(tmpl.UniqueGUID)] = tmpl
		}
		byStart[tmpl.StartLBA] = tmpl
	}
	for i := range out.Partitions {
		p := &out.Partitions[i]
		tmpl, ok := byGUID[strings.ToUpper(p.UniqueGUID)]
		if !ok {
			tmpl, ok = byStart[p.StartLBA]
		}
		if !ok {
			continue
		}
		p.ID = tmpl.ID
		p.Label = tmpl.Label
		p.DriveLetter = tmpl.DriveLetter
		p.OSRole = tmpl.OSRole
		p.OSName = tmpl.OSName
		p.UsedBytes = tmpl.UsedBytes
		p.FreeBytes = tmpl.FreeBytes
		p.UsedKnown = tmpl.UsedKnown
		p.MinSizeBytes = tmpl.MinSizeBytes
		p.IsActiveOS = tmpl.IsActiveOS
		p.IsSystemCritical = tmpl.IsSystemCritical
		if p.Filesystem == model.FSUnknown && tmpl.Filesystem != model.FSUnknown {
			p.Filesystem = tmpl.Filesystem
		}
		if p.SizeBytes >= p.UsedBytes && p.UsedKnown {
			p.FreeBytes = p.SizeBytes - p.UsedBytes
		}
		p.Alignment = model.ComputeAlignment(p.StartLBA, sectorSize)
	}
	out.RecomputeGaps()
	return &out, nil
}

func buildTestImageSpec(scenario string) (model.Disk, error) {
	switch scenario {
	case "dualboot-win11-ubuntu":
		const sectorSize uint64 = 512
		totalSectors := testImgSz / sectorSize
		d := newBaseGPTDisk("dualboot-win11-ubuntu", 0, "Test Dualboot NVMe 64MB", "TEST-DUALBOOT-1", model.MediaNVMESSD, model.BusNVMe, true, true, sectorSize, 4096, totalSectors, "B1000000-0000-4000-8000-000000000001")
		cursor := oneMiB / sectorSize
		add := func(id, label, drive, gptName, typeGUID, guid string, sizeBytes uint64, fs model.FilesystemType, role model.OSRole, osName string, used, minSz uint64, usedKnown, active, critical bool) {
			secs := sizeBytes / sectorSize
			d.Partitions = append(d.Partitions, makePartition(len(d.Partitions)+1, id, label, drive, gptName, typeGUID, guid, cursor, cursor+secs-1, sectorSize, fs, role, osName, used, minSz, usedKnown, active, critical))
			cursor += secs
		}
		add("p-efi", "EFI", "", "EFI system partition", table.GUIDEFI, "B1000001-0000-4000-8000-000000000001", 4*oneMiB, model.FSFAT32, model.RoleEFI, "", 1*oneMiB, 2*oneMiB, true, false, true)
		add("p-msr", "MSR", "", "Microsoft reserved partition", table.GUIDMSR, "B1000001-0000-4000-8000-000000000002", 2*oneMiB, model.FSUnknown, model.RoleMSR, "", 2*oneMiB, 2*oneMiB, false, false, true)
		add("p-win11", "Windows 11", "C:", "Windows 11 Pro", table.GUIDBasicData, "B1000001-0000-4000-8000-000000000003", 24*oneMiB, model.FSNTFS, model.RoleWindowsActive, "Windows 11 Pro", 12*oneMiB, 13*oneMiB, true, true, true)
		add("p-winre", "WinRE", "", "Windows RE tools", table.GUIDWinRE, "B1000001-0000-4000-8000-000000000004", 4*oneMiB, model.FSNTFS, model.RoleWinRE, "Windows Recovery", 2*oneMiB, 3*oneMiB, true, false, true)
		add("p-ubuntu", "Ubuntu", "", "Ubuntu 24.04", table.GUIDLinuxFS, "B1000001-0000-4000-8000-000000000005", 20*oneMiB, model.FSExt4, model.RoleLinux, "Ubuntu 24.04 LTS", 8*oneMiB, 9*oneMiB, true, false, false)
		add("p-swap", "Swap", "", "Linux swap", table.GUIDLinuxSwap, "B1000001-0000-4000-8000-000000000006", 4*oneMiB, model.FSLinuxSwap, model.RoleSwap, "Linux Swap", 0, 4*oneMiB, false, false, false)
		d.RecomputeGaps()
		return d, nil

	case "dual-windows-10-11":
		const sectorSize uint64 = 512
		totalSectors := testImgSz / sectorSize
		d := newBaseGPTDisk("dual-windows-10-11", 1, "Test Dual Windows SSD 64MB", "TEST-DUALWIN-2", model.MediaSATASSD, model.BusSATA, true, true, sectorSize, 4096, totalSectors, "B2000000-0000-4000-8000-000000000002")
		cursor := oneMiB / sectorSize
		add := func(id, label, drive, gptName, typeGUID, guid string, sizeBytes uint64, fs model.FilesystemType, role model.OSRole, osName string, used, minSz uint64, usedKnown, active, critical bool) {
			secs := sizeBytes / sectorSize
			d.Partitions = append(d.Partitions, makePartition(len(d.Partitions)+1, id, label, drive, gptName, typeGUID, guid, cursor, cursor+secs-1, sectorSize, fs, role, osName, used, minSz, usedKnown, active, critical))
			cursor += secs
		}
		add("p-efi", "EFI", "", "EFI system partition", table.GUIDEFI, "B2000002-0000-4000-8000-000000000001", 4*oneMiB, model.FSFAT32, model.RoleEFI, "", 1*oneMiB, 2*oneMiB, true, false, true)
		add("p-msr", "MSR", "", "Microsoft reserved partition", table.GUIDMSR, "B2000002-0000-4000-8000-000000000002", 2*oneMiB, model.FSUnknown, model.RoleMSR, "", 2*oneMiB, 2*oneMiB, false, false, true)
		add("p-win10", "Windows 10", "C:", "Windows 10 Pro", table.GUIDBasicData, "B2000002-0000-4000-8000-000000000003", 18*oneMiB, model.FSNTFS, model.RoleWindowsActive, "Windows 10 Pro", 9*oneMiB, 10*oneMiB, true, true, true)
		add("p-dados", "Dados", "D:", "Dados", table.GUIDBasicData, "B2000002-0000-4000-8000-000000000004", 12*oneMiB, model.FSNTFS, model.RoleData, "", 5*oneMiB, 6*oneMiB, true, false, false)
		add("p-win11", "Windows 11", "W:", "Windows 11 Home", table.GUIDBasicData, "B2000002-0000-4000-8000-000000000005", 18*oneMiB, model.FSNTFS, model.RoleWindowsOther, "Windows 11 Home", 9*oneMiB, 10*oneMiB, true, false, false)
		add("p-winre", "WinRE", "", "Windows RE tools", table.GUIDWinRE, "B2000002-0000-4000-8000-000000000006", 4*oneMiB, model.FSNTFS, model.RoleWinRE, "Windows Recovery", 2*oneMiB, 3*oneMiB, true, false, true)
		d.RecomputeGaps()
		return d, nil

	case "fragmented-nvme-4kn":
		const sectorSize uint64 = 4096
		totalSectors := testImgSz / sectorSize
		d := newBaseGPTDisk("fragmented-nvme-4kn", 2, "Test Fragmented NVMe 4Kn 64MB", "TEST-FRAG4KN-3", model.MediaNVMESSD, model.BusNVMe, true, true, sectorSize, sectorSize, totalSectors, "B3000000-0000-4000-8000-000000000003")
		mibSecs := oneMiB / sectorSize
		addAt := func(id, label, drive, gptName, typeGUID, guid string, startLBA, sizeBytes uint64, fs model.FilesystemType, role model.OSRole, osName string, used, minSz uint64, usedKnown, active, critical bool) {
			secs := sizeBytes / sectorSize
			d.Partitions = append(d.Partitions, makePartition(len(d.Partitions)+1, id, label, drive, gptName, typeGUID, guid, startLBA, startLBA+secs-1, sectorSize, fs, role, osName, used, minSz, usedKnown, active, critical))
		}
		// 3 scattered internal gaps + Data shifted by +1 4KiB sector (Align4K, not 1 MiB).
		addAt("p-efi", "EFI", "", "EFI system partition", table.GUIDEFI, "B3000003-0000-4000-8000-000000000001", 1*mibSecs, 4*oneMiB, model.FSFAT32, model.RoleEFI, "", 1*oneMiB, 2*oneMiB, true, false, true)
		addAt("p-win11", "Windows 11", "C:", "Windows 11 Pro", table.GUIDBasicData, "B3000003-0000-4000-8000-000000000002", 9*mibSecs, 16*oneMiB, model.FSNTFS, model.RoleWindowsActive, "Windows 11 Pro", 8*oneMiB, 9*oneMiB, true, true, true)
		addAt("p-data", "Data", "D:", "Data (4K shifted)", table.GUIDBasicData, "B3000003-0000-4000-8000-000000000003", 31*mibSecs+1, 12*oneMiB, model.FSNTFS, model.RoleData, "", 6*oneMiB, 7*oneMiB, true, false, false)
		addAt("p-archive", "Archive", "E:", "Archive", table.GUIDBasicData, "B3000003-0000-4000-8000-000000000004", 49*mibSecs, 10*oneMiB, model.FSNTFS, model.RoleData, "", 4*oneMiB, 5*oneMiB, true, false, false)
		addAt("p-winre", "WinRE", "", "Windows RE tools", table.GUIDWinRE, "B3000003-0000-4000-8000-000000000005", 59*mibSecs, 4*oneMiB, model.FSNTFS, model.RoleWinRE, "Windows Recovery", 2*oneMiB, 3*oneMiB, true, false, true)
		d.RecomputeGaps()
		return d, nil

	case "win-right-of-linux":
		const sectorSize uint64 = 512
		totalSectors := testImgSz / sectorSize
		d := newBaseGPTDisk("win-right-of-linux", 3, "Test Win-Right-of-Linux 64MB", "TEST-WINRIGHT-4", model.MediaNVMESSD, model.BusNVMe, true, true, sectorSize, 4096, totalSectors, "B4000000-0000-4000-8000-000000000004")
		cursor := oneMiB / sectorSize
		add := func(id, label, drive, gptName, typeGUID, guid string, sizeBytes uint64, fs model.FilesystemType, role model.OSRole, osName string, used, minSz uint64, usedKnown, active, critical bool) {
			secs := sizeBytes / sectorSize
			d.Partitions = append(d.Partitions, makePartition(len(d.Partitions)+1, id, label, drive, gptName, typeGUID, guid, cursor, cursor+secs-1, sectorSize, fs, role, osName, used, minSz, usedKnown, active, critical))
			cursor += secs
		}
		add("p-efi", "EFI", "", "EFI system partition", table.GUIDEFI, "B4000004-0000-4000-8000-000000000001", 4*oneMiB, model.FSFAT32, model.RoleEFI, "", 1*oneMiB, 2*oneMiB, true, false, true)
		add("p-ubuntu", "Ubuntu", "", "Ubuntu 24.04", table.GUIDLinuxFS, "B4000004-0000-4000-8000-000000000002", 22*oneMiB, model.FSExt4, model.RoleLinux, "Ubuntu 24.04 LTS", 9*oneMiB, 10*oneMiB, true, false, false)
		add("p-win11", "Windows 11", "C:", "Windows 11 Pro", table.GUIDBasicData, "B4000004-0000-4000-8000-000000000003", 26*oneMiB, model.FSNTFS, model.RoleWindowsActive, "Windows 11 Pro", 13*oneMiB, 14*oneMiB, true, true, true)
		add("p-winre", "WinRE", "", "Windows RE tools", table.GUIDWinRE, "B4000004-0000-4000-8000-000000000004", 4*oneMiB, model.FSNTFS, model.RoleWinRE, "Windows Recovery", 2*oneMiB, 3*oneMiB, true, false, true)
		d.RecomputeGaps()
		return d, nil

	default:
		return model.Disk{}, fmt.Errorf("scenarios: unknown scenario %q (valid: dualboot-win11-ubuntu, dual-windows-10-11, fragmented-nvme-4kn, win-right-of-linux)", scenario)
	}
}

func newBaseGPTDisk(id string, num int, modelName, serial string, media model.MediaType, bus model.BusType, isSSD, trim bool, logicalSec, physicalSec, totalSectors uint64, diskGUID string) model.Disk {
	reserved := uint64(34)
	if logicalSec == 4096 {
		reserved = 6
	}
	return model.Disk{
		ID:                 id,
		DiskNumber:         num,
		Model:              modelName,
		Serial:             serial,
		MediaType:          media,
		BusType:            bus,
		IsSSD:              isSSD,
		TrimSupported:      trim,
		LogicalSectorSize:  logicalSec,
		PhysicalSectorSize: physicalSec,
		TotalSectors:       totalSectors,
		SizeBytes:          totalSectors * logicalSec,
		TableType:          model.TableGPT,
		DiskGUID:           diskGUID,
		FirstUsableLBA:     reserved,
		LastUsableLBA:      totalSectors - reserved,
		IsSimulated:        true,
	}
}

func makePartition(
	index int,
	id, label, drive, gptName, typeGUID, uniqueGUID string,
	startLBA, endLBA, sectorSize uint64,
	fs model.FilesystemType,
	role model.OSRole,
	osName string,
	usedBytes, minSizeBytes uint64,
	usedKnown, isActiveOS, isSystemCritical bool,
) model.Partition {
	sizeBytes := (endLBA - startLBA + 1) * sectorSize
	var freeBytes uint64
	if usedKnown && sizeBytes >= usedBytes {
		freeBytes = sizeBytes - usedBytes
	}
	return model.Partition{
		ID:               id,
		Index:            index,
		StartLBA:         startLBA,
		EndLBA:           endLBA,
		SizeBytes:        sizeBytes,
		TypeGUID:         typeGUID,
		UniqueGUID:       uniqueGUID,
		GPTName:          gptName,
		Label:            label,
		DriveLetter:      drive,
		Filesystem:       fs,
		OSRole:           role,
		OSName:           osName,
		UsedBytes:        usedBytes,
		FreeBytes:        freeBytes,
		UsedKnown:        usedKnown,
		MinSizeBytes:     minSizeBytes,
		IsActiveOS:       isActiveOS,
		IsSystemCritical: isSystemCritical,
		Alignment:        model.ComputeAlignment(startLBA, sectorSize),
	}
}

func writeDeterministicPayload(f *os.File, startOffset, length, seed uint64) error {
	const bufSz uint64 = 64 * 1024
	buf := make([]byte, bufSz)
	var written uint64
	for written < length {
		step := bufSz
		if rem := length - written; rem < step {
			step = rem
		}
		chunk := buf[:step]
		for off := uint64(0); off+8 <= step; off += 8 {
			z := (seed << 40) ^ ((written + off) * 0x9E3779B97F4A7C15)
			z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
			z = (z ^ (z >> 27)) * 0x94D049BB133111EB
			z = z ^ (z >> 31)
			binary.LittleEndian.PutUint64(chunk[off:off+8], z)
		}
		for off := (step / 8) * 8; off < step; off++ {
			chunk[off] = byte((seed*31 + written + off) & 0xFF)
		}
		if err := writeFullAt(f, chunk, int64(startOffset+written)); err != nil {
			return err
		}
		written += step
	}
	return nil
}

func writeFilesystemHeader(f *os.File, p model.Partition, sectorSize, seed uint64) error {
	startOff := int64(p.StartLBA * sectorSize)
	switch p.Filesystem {
	case model.FSFAT32:
		buf := make([]byte, sectorSize)
		if err := readFullAt(f, buf, startOff); err != nil {
			return err
		}
		buf[0], buf[1], buf[2] = 0xEB, 0x58, 0x90
		copy(buf[3:11], "MSDOS5.0")
		binary.LittleEndian.PutUint16(buf[11:13], uint16(sectorSize))
		buf[13] = 1 // sectors per cluster
		binary.LittleEndian.PutUint16(buf[14:16], 32)
		buf[16] = 2 // number of FATs
		binary.LittleEndian.PutUint32(buf[28:32], uint32(p.StartLBA))
		binary.LittleEndian.PutUint32(buf[32:36], uint32(p.LengthSectors()))
		binary.LittleEndian.PutUint32(buf[36:40], 64) // FAT size in sectors
		binary.LittleEndian.PutUint32(buf[44:48], 2)  // root cluster
		binary.LittleEndian.PutUint16(buf[48:50], 1)  // FSInfo sector
		binary.LittleEndian.PutUint16(buf[50:52], 6)  // backup boot sector
		buf[66] = 0x29
		binary.LittleEndian.PutUint32(buf[67:71], uint32(0x46415430+seed))
		label := fmt.Sprintf("%-11.11s", strings.ToUpper(p.Label))
		copy(buf[71:82], label)
		copy(buf[82:90], "FAT32   ")
		buf[510], buf[511] = 0x55, 0xAA
		return writeFullAt(f, buf, startOff)

	case model.FSNTFS:
		buf := make([]byte, sectorSize)
		if err := readFullAt(f, buf, startOff); err != nil {
			return err
		}
		buf[0], buf[1], buf[2] = 0xEB, 0x52, 0x90
		copy(buf[3:11], "NTFS    ")
		binary.LittleEndian.PutUint16(buf[11:13], uint16(sectorSize))
		spc := uint8(4096 / sectorSize)
		if spc == 0 {
			spc = 1
		}
		buf[13] = spc
		buf[21] = 0xF8
		binary.LittleEndian.PutUint32(buf[28:32], uint32(p.StartLBA))
		binary.LittleEndian.PutUint32(buf[36:40], 0x00800080)
		totalSecs := p.LengthSectors()
		if totalSecs > 0 {
			totalSecs--
		}
		binary.LittleEndian.PutUint64(buf[40:48], totalSecs)
		binary.LittleEndian.PutUint64(buf[48:56], 4)
		totalClusters := p.SizeBytes / 4096
		binary.LittleEndian.PutUint64(buf[56:64], max(uint64(1), totalClusters/2))
		buf[64] = 0xF6
		buf[68] = 0x01
		binary.LittleEndian.PutUint64(buf[72:80], 0x4E54465300000000|seed)
		buf[510], buf[511] = 0x55, 0xAA
		return writeFullAt(f, buf, startOff)

	case model.FSExt4:
		if p.SizeBytes < 4096 {
			return nil
		}
		buf := make([]byte, 4096)
		if err := readFullAt(f, buf, startOff); err != nil {
			return err
		}
		sb := buf[1024:2048]
		clear(sb)
		const blockSize uint64 = 4096
		blocksCount := p.SizeBytes / blockSize
		usedBlocks := p.UsedBytes / blockSize
		if usedBlocks > blocksCount {
			usedBlocks = blocksCount
		}
		freeBlocks := blocksCount - usedBlocks

		binary.LittleEndian.PutUint32(sb[0x00:0x04], uint32(blocksCount*4)) // s_inodes_count
		binary.LittleEndian.PutUint32(sb[0x04:0x08], uint32(blocksCount))   // s_blocks_count_lo
		binary.LittleEndian.PutUint32(sb[0x0C:0x10], uint32(freeBlocks))    // s_free_blocks_count_lo
		binary.LittleEndian.PutUint32(sb[0x10:0x14], uint32(blocksCount*3)) // s_free_inodes_count
		binary.LittleEndian.PutUint32(sb[0x14:0x18], 0)                     // s_first_data_block (0 for 4 KiB blocks)
		binary.LittleEndian.PutUint32(sb[0x18:0x1C], 2)                     // s_log_block_size (1024 << 2 == 4096)
		binary.LittleEndian.PutUint32(sb[0x20:0x24], 32768)                 // s_blocks_per_group
		binary.LittleEndian.PutUint32(sb[0x28:0x2C], 8192)                  // s_inodes_per_group
		binary.LittleEndian.PutUint16(sb[0x38:0x3A], 0xEF53)                // s_magic at 1024+56
		binary.LittleEndian.PutUint32(sb[0x5C:0x60], 0x0000003C)            // s_feature_compat (has_journal etc.)
		binary.LittleEndian.PutUint32(sb[0x60:0x64], 0x00000242)            // s_feature_incompat (filetype|extents|flex_bg)
		binary.LittleEndian.PutUint32(sb[0x64:0x68], 0x0000006B)            // s_feature_ro_compat
		binary.LittleEndian.PutUint64(sb[0x68:0x70], 0xE400000000000000|seed)
		binary.LittleEndian.PutUint64(sb[0x70:0x78], 0x1122334455667788)
		copy(sb[0x78:0x88], p.Label)
		return writeFullAt(f, buf, startOff)

	case model.FSLinuxSwap:
		if p.SizeBytes < 4096 {
			return nil
		}
		buf := make([]byte, 4096)
		if err := readFullAt(f, buf, startOff); err != nil {
			return err
		}
		binary.LittleEndian.PutUint32(buf[1024:1028], 1)
		if pages := p.SizeBytes / 4096; pages > 0 {
			binary.LittleEndian.PutUint32(buf[1028:1032], uint32(pages-1))
		}
		copy(buf[4086:4096], "SWAPSPACE2")
		return writeFullAt(f, buf, startOff)
	}
	return nil
}
