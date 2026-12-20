package preos

import (
	"io"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

const (
	// DefaultStagingRelDir is the relative directory on the Windows system drive
	// where the RAM-disk WIM, boot.sdi, pending schedule, and execution result live.
	DefaultStagingRelDir = `ProgramData\PartitionManual\preos`
	// DefaultWIMFilename is the temporary WinRE RAM-disk image filename.
	DefaultWIMFilename = "PartitionManualPreOS.wim"
	// DefaultSDIFilename is the RAM-disk system deployment image filename.
	DefaultSDIFilename = "boot.sdi"
	// DefaultMinStagingFreeBytes is the minimum free space required on the staging
	// drive (~1.2 GiB) for copying Winre.wim plus DISM mount scratch overhead.
	DefaultMinStagingFreeBytes uint64 = 1200 * 1024 * 1024
)

// Readiness reports whether the host Windows installation can schedule a Pre-OS RAM-disk boot.
type Readiness struct {
	Supported        bool             `json:"supported"`
	Ready            bool             `json:"ready"`
	FirmwareType     string           `json:"firmware_type"` // "uefi", "bios", "unknown"
	ArchCompatible   bool             `json:"arch_compatible"`
	WinREPath        string           `json:"winre_path,omitempty"`
	BootSDIPath      string           `json:"boot_sdi_path,omitempty"`
	StagingDir       string           `json:"staging_dir,omitempty"`
	StagingDrive     string           `json:"staging_drive,omitempty"`
	StagingFreeBytes uint64           `json:"staging_free_bytes"`
	BitLockerActive  bool             `json:"bitlocker_active"`
	BitLockerVolumes []string         `json:"bitlocker_volumes,omitempty"`
	BlockingIssues   []string         `json:"blocking_issues,omitempty"`
	Warnings         []string         `json:"warnings,omitempty"`
	Pending          *PendingSchedule `json:"pending,omitempty"`
	LastResult       *RunResult       `json:"last_result,omitempty"`
}

// Meta is embedded inside the WinRE RAM-disk image alongside plan.json so the
// Pre-OS runner can verify plan identity, clean up the staging WIM before shrinking,
// remove temporary BCD entries, and write result.json back to Windows at its new LBA.
type Meta struct {
	PlanID              string    `json:"plan_id"`
	PlanHash            string    `json:"plan_hash"`
	DiskID              string    `json:"disk_id"`
	GoalSummary         string    `json:"goal_summary"`
	CreatedAt           time.Time `json:"created_at"`
	BCDEntryGUID        string    `json:"bcd_entry_guid,omitempty"`
	RamdiskSDIGUID      string    `json:"ramdisk_sdi_guid,omitempty"`
	FirmwareType        string    `json:"firmware_type"`
	StagingDiskGUID     string    `json:"staging_disk_guid,omitempty"`
	StagingMBRSignature uint32    `json:"staging_mbr_signature,omitempty"`
	StagingPartGUID     string    `json:"staging_part_guid,omitempty"`
	StagingPartStartLBA uint64    `json:"staging_part_start_lba,omitempty"`
	StagingPartEndLBA   uint64    `json:"staging_part_end_lba,omitempty"`
	StagingDiskSize     uint64    `json:"staging_disk_size,omitempty"`
	StagingSectorSize   uint64    `json:"staging_sector_size,omitempty"`
	StagingRelDir       string    `json:"staging_rel_dir"`
	WIMFilename         string    `json:"wim_filename"`
	WinPartRelDir       string    `json:"win_part_rel_dir,omitempty"`
}

// PendingSchedule describes a Pre-OS operation armed via bcdedit /bootsequence.
type PendingSchedule struct {
	PlanID         string    `json:"plan_id"`
	PlanHash       string    `json:"plan_hash"`
	DiskID         string    `json:"disk_id"`
	GoalSummary    string    `json:"goal_summary"`
	ScheduledAt    time.Time `json:"scheduled_at"`
	BCDEntryGUID   string    `json:"bcd_entry_guid,omitempty"`
	RamdiskSDIGUID string    `json:"ramdisk_sdi_guid,omitempty"`
	WIMPath        string    `json:"wim_path,omitempty"`
	PlanPath       string    `json:"plan_path,omitempty"`
}

// RunResult records the outcome of a Pre-OS execution and is surfaced back in the Windows GUI.
type RunResult struct {
	PlanID          string    `json:"plan_id"`
	PlanHash        string    `json:"plan_hash"`
	DiskID          string    `json:"disk_id"`
	GoalSummary     string    `json:"goal_summary"`
	StartedAt       time.Time `json:"started_at"`
	FinishedAt      time.Time `json:"finished_at"`
	Success         bool      `json:"success"`
	StepsCompleted  int       `json:"steps_completed"`
	BytesCopied     uint64    `json:"bytes_copied"`
	BootRepairNotes []string  `json:"boot_repair_notes,omitempty"`
	Error           string    `json:"error,omitempty"`
	LogLines        []string  `json:"log_lines,omitempty"`
}

// ScheduleOptions configures progress reporting for staging a Pre-OS boot.
type ScheduleOptions struct {
	JobID      string
	OnProgress func(model.ProgressEvent)
}

// RunOptions configures Pre-OS execution (real WinPE or --image E2E testing).
type RunOptions struct {
	PlanPath     string
	MetaPath     string
	ImagePath    string
	NoCountdown  bool
	NoReboot     bool
	CountdownSec int
	Stdout       io.Writer
	Stdin        io.Reader
}
