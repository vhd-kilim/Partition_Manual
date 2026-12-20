package preos

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

func TestParseReagentcLocationMultiLocale(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
	}{
		{
			name: "pt_BR",
			out: `Informações de configuração do Ambiente de Recuperação do Windows (Windows RE) e
de restauração do sistema:

    Status do Windows RE:           Enabled
    Local do Windows RE:            \\?\GLOBALROOT\device\harddisk0\partition4\Recovery\WindowsRE
    Identificador BCD:              7a1e2f30-1122-3344-5566-778899aabbcc
`,
			want: `\\?\GLOBALROOT\device\harddisk0\partition4\Recovery\WindowsRE`,
		},
		{
			name: "en_US",
			out: `Windows Recovery Environment (Windows RE) and system reset configuration
Information:

    Windows RE status:         Enabled
    Windows RE location:       \\?\GLOBALROOT\device\harddisk1\partition5\Recovery\WindowsRE\
`,
			want: `\\?\GLOBALROOT\device\harddisk1\partition5\Recovery\WindowsRE`,
		},
		{
			name: "disabled",
			out:  "Windows RE status: Disabled\nWindows RE location:\n",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseReagentcLocation(tc.out); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseBCDCreatedGUIDMultiLocale(t *testing.T) {
	cases := []struct {
		name    string
		out     string
		want    string
		wantErr bool
	}{
		{
			name: "pt_BR",
			out:  "A entrada {A1B2C3D4-E5F6-4789-80AB-CDEF01234567} foi criada com êxito.",
			want: "{a1b2c3d4-e5f6-4789-80ab-cdef01234567}",
		},
		{
			name: "en_US",
			out:  "The entry {00112233-4455-6677-8899-AABBCCDDEEFF} was successfully created.",
			want: "{00112233-4455-6677-8899-aabbccddeeff}",
		},
		{
			name:    "error_no_guid",
			out:     "The boot configuration data store could not be opened.",
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseBCDCreatedGUID(tc.out)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildWinpeshlINI(t *testing.T) {
	ini := BuildWinpeshlINI("", "", "")
	if !strings.Contains(ini, "\r\n") {
		t.Fatal("expected CRLF line endings in winpeshl.ini")
	}
	if !strings.HasPrefix(ini, "[LaunchApps]\r\n") {
		t.Fatalf("unexpected header: %q", ini)
	}
	wantLine := `%SYSTEMDRIVE%\PartitionManual\PartitionManual.exe, preos-run --plan X:\PartitionManual\plan.json --meta X:\PartitionManual\preos-meta.json`
	if !strings.Contains(ini, wantLine) {
		t.Fatalf("unexpected launch command: %q (want %q)", ini, wantLine)
	}
	if strings.Contains(ini, `"preos-run`) {
		t.Fatalf("winpeshl.ini LaunchApps options must NOT be wrapped in outer quotes: %q", ini)
	}
	if len(wantLine) > 250 {
		t.Fatalf("winpeshl.ini command line length %d exceeds Microsoft 250-char limit", len(wantLine))
	}
}

func TestSelectTargetDiskByIdentityIgnoresDiskNumber(t *testing.T) {
	wantGPT := model.Disk{
		DiskNumber:        0,
		TableType:         model.TableGPT,
		SizeBytes:         512 * 1024 * 1024 * 1024,
		LogicalSectorSize: 512,
		DiskGUID:          "11111111-2222-4333-8444-555555555555",
	}
	disks := []model.Disk{
		{DiskNumber: 0, TableType: model.TableGPT, SizeBytes: wantGPT.SizeBytes, LogicalSectorSize: 512, DiskGUID: "99999999-2222-4333-8444-555555555555"},
		{DiskNumber: 2, TableType: model.TableGPT, SizeBytes: wantGPT.SizeBytes, LogicalSectorSize: 512, DiskGUID: "11111111-2222-4333-8444-555555555555"},
	}
	got, err := SelectTargetDiskFromList(disks, wantGPT)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.DiskNumber != 2 {
		t.Fatalf("expected shifted DiskNumber=2, got %d", got.DiskNumber)
	}

	wantMBR := model.Disk{
		DiskNumber:        0,
		TableType:         model.TableMBR,
		SizeBytes:         256 * 1024 * 1024 * 1024,
		LogicalSectorSize: 512,
		MBRSignature:      0xDEADBEEF,
	}
	mbrDisks := []model.Disk{
		{DiskNumber: 0, TableType: model.TableMBR, SizeBytes: wantMBR.SizeBytes, LogicalSectorSize: 512, MBRSignature: 0x11223344},
		{DiskNumber: 1, TableType: model.TableMBR, SizeBytes: wantMBR.SizeBytes, LogicalSectorSize: 512, MBRSignature: 0xDEADBEEF},
	}
	gotMBR, err := SelectTargetDiskFromList(mbrDisks, wantMBR)
	if err != nil {
		t.Fatalf("unexpected MBR error: %v", err)
	}
	if gotMBR.DiskNumber != 1 {
		t.Fatalf("expected shifted MBR DiskNumber=1, got %d", gotMBR.DiskNumber)
	}
}

func TestNeedsWindowsBootRepair(t *testing.T) {
	// 1. GPT moving active Windows -> no boot repair needed (PARTUUID preserved).
	gptPlan := model.Plan{
		BeforeDisk: model.Disk{
			TableType: model.TableGPT,
			Partitions: []model.Partition{
				{ID: "efi", OSRole: model.RoleEFI, StartLBA: 2048, EndLBA: 4095},
				{ID: "win", OSRole: model.RoleWindowsActive, IsActiveOS: true, StartLBA: 4096, EndLBA: 20479},
			},
		},
		AfterDisk: model.Disk{
			TableType: model.TableGPT,
			Partitions: []model.Partition{
				{ID: "efi", OSRole: model.RoleEFI, StartLBA: 2048, EndLBA: 4095},
				{ID: "win", OSRole: model.RoleWindowsActive, IsActiveOS: true, StartLBA: 8192, EndLBA: 24575},
			},
		},
	}
	needed, isMBR, efiMoved, _ := NeedsWindowsBootRepair(gptPlan)
	if needed || isMBR || efiMoved {
		t.Fatalf("GPT Windows move should not need boot repair: needed=%v isMBR=%v efiMoved=%v", needed, isMBR, efiMoved)
	}

	// 2. GPT moving EFI -> boot repair needed.
	gptEFIMoved := gptPlan
	gptEFIMoved.AfterDisk = gptPlan.AfterDisk.Clone()
	gptEFIMoved.AfterDisk.Partitions[0].StartLBA = 4096
	needed, isMBR, efiMoved, _ = NeedsWindowsBootRepair(gptEFIMoved)
	if !needed || isMBR || !efiMoved {
		t.Fatalf("GPT EFI move must require boot repair: needed=%v isMBR=%v efiMoved=%v", needed, isMBR, efiMoved)
	}

	// 3. MBR moving active Windows -> boot repair needed.
	mbrPlan := model.Plan{
		BeforeDisk: model.Disk{
			TableType: model.TableMBR,
			Partitions: []model.Partition{
				{ID: "win", OSRole: model.RoleWindowsActive, IsActiveOS: true, StartLBA: 2048, EndLBA: 20479},
			},
		},
		AfterDisk: model.Disk{
			TableType: model.TableMBR,
			Partitions: []model.Partition{
				{ID: "win", OSRole: model.RoleWindowsActive, IsActiveOS: true, StartLBA: 6144, EndLBA: 24575},
			},
		},
	}
	needed, isMBR, _, _ = NeedsWindowsBootRepair(mbrPlan)
	if !needed || !isMBR {
		t.Fatalf("MBR Windows move must require boot repair: needed=%v isMBR=%v", needed, isMBR)
	}
}

func TestPreOSRunE2EWinRightOfLinux(t *testing.T) {
	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "win_right_of_linux.img")
	planPath := filepath.Join(tmp, "plan.json")
	metaPath := filepath.Join(tmp, "preos-meta.json")

	disk, err := engine.CreateTestDiskImage(imgPath, "win-right-of-linux")
	if err != nil {
		t.Fatalf("CreateTestDiskImage: %v", err)
	}
	var ubuntuID, winID string
	var winBefore model.Partition
	for _, p := range disk.Partitions {
		switch p.OSRole {
		case model.RoleLinux:
			ubuntuID = p.ID
		case model.RoleWindowsActive:
			winID = p.ID
			winBefore = p
		}
	}
	if ubuntuID == "" || winID == "" {
		t.Fatalf("expected ubuntu and active win11 partitions, got %+v", disk.Partitions)
	}

	// Plan expanding Ubuntu by 8 MiB from active Windows on its right -> forces ExecOfflinePreOSRequired.
	plan, err := planner.PlanTransfer(*disk, model.TransferRequest{
		SourcePartitionID:           winID,
		TargetPartitionID:           ubuntuID,
		AmountBytes:                 8 * model.OneMiB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("PlanTransfer: %v", err)
	}
	if plan.ExecutionMode != model.ExecOfflinePreOSRequired {
		t.Fatalf("expected offline_preos_required when active Windows sits right of Linux, got %s", plan.ExecutionMode)
	}
	if err := writeJSONFileAtomic(planPath, plan); err != nil {
		t.Fatalf("write plan.json: %v", err)
	}
	meta := Meta{
		PlanID:      plan.PlanID,
		PlanHash:    plan.PlanHash,
		DiskID:      plan.DiskID,
		GoalSummary: plan.GoalSummary,
	}
	if err := writeJSONFileAtomic(metaPath, meta); err != nil {
		t.Fatalf("write meta.json: %v", err)
	}

	// Track hook call order to verify WIM deletion happens BEFORE execution and cleanup/writeback AFTER.
	var callOrder []string
	deps := defaultRunnerDeps()
	deps.DeleteStagingWIM = func(_ *Meta, _ model.Disk, _ func(string)) error {
		callOrder = append(callOrder, "delete_wim")
		return nil
	}
	deps.RepairBoot = func(_ model.Plan, _ model.Disk, _ func(string)) ([]string, error) {
		callOrder = append(callOrder, "repair_boot")
		return []string{"ok"}, nil
	}
	deps.CleanupBCD = func(_ *Meta, _ func(string)) error {
		callOrder = append(callOrder, "cleanup_bcd")
		return nil
	}

	var logBuf bytes.Buffer
	res, err := Run(context.Background(), RunOptions{
		PlanPath:    planPath,
		MetaPath:    metaPath,
		ImagePath:   imgPath,
		NoCountdown: true,
		NoReboot:    true,
		Stdout:      &logBuf,
	}, &deps)
	if err != nil {
		t.Fatalf("preos.Run failed: %v\nlog:\n%s", err, logBuf.String())
	}
	if !res.Success {
		t.Fatalf("expected Success=true, got %+v", res)
	}
	if got := strings.Join(callOrder, ","); got != "delete_wim,repair_boot,cleanup_bcd" {
		t.Fatalf("unexpected hook order: %s", got)
	}

	// Verify resulting GPT table integrity (no backup fallback required).
	f, err := os.Open(imgPath)
	if err != nil {
		t.Fatalf("open img: %v", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		t.Fatalf("stat img: %v", err)
	}
	parsed, err := table.ParseGPT(f, uint64(fi.Size())/disk.LogicalSectorSize, disk.LogicalSectorSize)
	if err != nil {
		t.Fatalf("ParseGPT after Pre-OS run failed: %v", err)
	}
	if parsed.UsedBackupFallback {
		t.Fatal("expected both Primary and Backup GPT to be valid without fallback")
	}

	// Confirm active Windows partition moved right as planned.
	var winAfter model.Partition
	for _, p := range plan.AfterDisk.Partitions {
		if p.ID == winID {
			winAfter = p
		}
	}
	if winAfter.StartLBA <= winBefore.StartLBA {
		t.Fatalf("expected active Windows StartLBA to move right (> %d), got %d", winBefore.StartLBA, winAfter.StartLBA)
	}

	// Verify meta hash tampering is rejected before touching disk.
	var badMeta Meta
	_ = json.Unmarshal([]byte(`{"plan_hash":"0000"}`), &badMeta)
	badMetaPath := filepath.Join(tmp, "bad-meta.json")
	_ = writeJSONFileAtomic(badMetaPath, badMeta)
	if _, err := Run(context.Background(), RunOptions{
		PlanPath:    planPath,
		MetaPath:    badMetaPath,
		ImagePath:   imgPath,
		NoCountdown: true,
		NoReboot:    true,
		Stdout:      &logBuf,
	}, &deps); err == nil {
		t.Fatal("expected preos.Run to reject mismatched meta plan_hash")
	}
}

func TestParseBitLockerStatus(t *testing.T) {
	cases := map[string]BitLockerState{
		"PMSTATUS=0\r\n":           BitLockerOff,
		"PMSTATUS=1":               BitLockerOn,
		"PMSTATUS=2":               BitLockerUnknown,
		"PMSTATUS=Off":             BitLockerOff,
		"PMSTATUS=On":              BitLockerOn,
		"PMSTATUS=Unknown":         BitLockerUnknown,
		"PMSTATUS=NONE":            BitLockerNotFound,
		"PMSTATUS=ERR":             BitLockerUnknown,
		"":                         BitLockerUnknown,
		"Acesso negado.":           BitLockerUnknown,
		"WARNING: x\nPMSTATUS=0\n": BitLockerOff,
	}
	for in, want := range cases {
		if got := ParseBitLockerStatus(in); got != want {
			t.Errorf("ParseBitLockerStatus(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestIsBitLockerPartitionIgnoresEnrichedFilesystem(t *testing.T) {
	// An unlocked BitLocker C: is reported as NTFS by Windows but the raw probe keeps IsEncrypted.
	if !IsBitLockerPartition(model.Partition{IsEncrypted: true, Filesystem: model.FSNTFS}) {
		t.Fatal("unlocked BitLocker volume (Filesystem=ntfs, IsEncrypted) must count as BitLocker")
	}
	if !IsBitLockerPartition(model.Partition{IsEncrypted: true, Filesystem: model.FSBitLocker}) {
		t.Fatal("locked BitLocker volume must count as BitLocker")
	}
	if IsBitLockerPartition(model.Partition{IsEncrypted: true, Filesystem: model.FSLUKS}) {
		t.Fatal("LUKS is not BitLocker")
	}
	if IsBitLockerPartition(model.Partition{Filesystem: model.FSNTFS}) {
		t.Fatal("plain NTFS is not BitLocker")
	}
}

func TestBitLockerBlocksPreOSFailsClosed(t *testing.T) {
	for _, st := range []BitLockerState{BitLockerOn, BitLockerUnknown, BitLockerNotFound} {
		if !BitLockerBlocksPreOS(true, st) {
			t.Errorf("encrypted volume with status %s must block", st)
		}
	}
	if BitLockerBlocksPreOS(true, BitLockerOff) {
		t.Error("encrypted volume with protection suspended/off must not block")
	}
	if !BitLockerBlocksPreOS(false, BitLockerOn) {
		t.Error("Windows reporting protection on must block even if the scan missed it")
	}
	for _, st := range []BitLockerState{BitLockerOff, BitLockerUnknown, BitLockerNotFound} {
		if BitLockerBlocksPreOS(false, st) {
			t.Errorf("unencrypted volume with status %s must not block", st)
		}
	}
}
