package model

import (
	"fmt"
	"sort"
)

// OneMiB is the standard SSD- and 4Kn-optimal partition alignment boundary in bytes.
const OneMiB uint64 = 1024 * 1024

// MediaType describes the physical storage medium of a disk.
type MediaType string

const (
	MediaUnknown      MediaType = "unknown"
	MediaHDD          MediaType = "hdd"
	MediaSATASSD      MediaType = "sata_ssd"
	MediaNVMESSD      MediaType = "nvme_ssd"
	MediaUSB          MediaType = "usb"
	MediaVirtualImage MediaType = "virtual_image"
)

// BusType describes the storage transport bus reported by the OS.
type BusType string

const (
	BusUnknown BusType = "unknown"
	BusNVMe    BusType = "nvme"
	BusSATA    BusType = "sata"
	BusSAS     BusType = "sas"
	BusSCSI    BusType = "scsi"
	BusUSB     BusType = "usb"
	BusVirtual BusType = "virtual"
)

// PartitionTableType identifies the partitioning scheme on a disk.
type PartitionTableType string

const (
	TableUnknown PartitionTableType = "unknown"
	TableGPT     PartitionTableType = "gpt"
	TableMBR     PartitionTableType = "mbr"
)

// FilesystemType identifies the detected filesystem or raw region type.
type FilesystemType string

const (
	FSUnknown     FilesystemType = "unknown"
	FSUnallocated FilesystemType = "unallocated"
	FSNTFS        FilesystemType = "ntfs"
	FSFAT32       FilesystemType = "fat32"
	FSExFAT       FilesystemType = "exfat"
	FSExt2        FilesystemType = "ext2"
	FSExt3        FilesystemType = "ext3"
	FSExt4        FilesystemType = "ext4"
	FSBtrfs       FilesystemType = "btrfs"
	FSXFS         FilesystemType = "xfs"
	FSLinuxSwap   FilesystemType = "linux_swap"
	FSBitLocker   FilesystemType = "bitlocker"
	FSLUKS        FilesystemType = "luks"
	FSReFS        FilesystemType = "refs"
)

// OSRole classifies the role of a partition in single- or multi-OS setups.
type OSRole string

const (
	RoleNone          OSRole = "none"
	RoleWindowsActive OSRole = "windows_active"
	RoleWindowsOther  OSRole = "windows_other"
	RoleLinux         OSRole = "linux"
	RoleEFI           OSRole = "efi"
	RoleMSR           OSRole = "msr"
	RoleWinRE         OSRole = "winre"
	RoleData          OSRole = "data"
	RoleSwap          OSRole = "swap"
)

// AlignmentStatus indicates whether a partition start aligns with SSD/4Kn boundaries.
type AlignmentStatus string

const (
	Align1MiB  AlignmentStatus = "aligned_1mib"
	Align4K    AlignmentStatus = "aligned_4k"
	Misaligned AlignmentStatus = "misaligned"
)

// CopyDirection specifies the overlap-safe byte copy order for moving a partition.
type CopyDirection string

const (
	CopyForward  CopyDirection = "forward"
	CopyBackward CopyDirection = "backward"
)

// ExecutionMode classifies whether a plan can run online inside Windows or needs Pre-OS/external tools.
type ExecutionMode string

const (
	ExecOnline                 ExecutionMode = "online"
	ExecOfflinePreOSRequired   ExecutionMode = "offline_preos_required"
	ExecExternalFSResizeNeeded ExecutionMode = "external_fs_resize_needed"
)

// OperationType identifies a single atomic step inside a reorganization plan.
type OperationType string

const (
	OpShrink  OperationType = "shrink"
	OpMove    OperationType = "move"
	OpExtend  OperationType = "extend"
	OpTrimGap OperationType = "trim_gap"
)

// Disk represents a physical HDD, SATA SSD, NVMe SSD, simulated disk, or binary disk image.
type Disk struct {
	ID                 string             `json:"id"`
	DiskNumber         int                `json:"disk_number"`
	Model              string             `json:"model"`
	Serial             string             `json:"serial"`
	MediaType          MediaType          `json:"media_type"`
	BusType            BusType            `json:"bus_type"`
	IsSSD              bool               `json:"is_ssd"`
	TrimSupported      bool               `json:"trim_supported"`
	LogicalSectorSize  uint64             `json:"logical_sector_size"`
	PhysicalSectorSize uint64             `json:"physical_sector_size"`
	TotalSectors       uint64             `json:"total_sectors"`
	SizeBytes          uint64             `json:"size_bytes"`
	TableType          PartitionTableType `json:"table_type"`
	DiskGUID           string             `json:"disk_guid,omitempty"`
	MBRSignature       uint32             `json:"mbr_signature,omitempty"`
	FirstUsableLBA     uint64             `json:"first_usable_lba"`
	LastUsableLBA      uint64             `json:"last_usable_lba"`
	Partitions         []Partition        `json:"partitions"`
	Gaps               []Gap              `json:"gaps"`
	LayoutError        string             `json:"layout_error,omitempty"`
	IsReadOnly         bool               `json:"is_read_only"`
	IsSimulated        bool               `json:"is_simulated"`
}

// Partition represents a single GPT or MBR partition entry and its probed metadata.
type Partition struct {
	ID               string          `json:"id"`
	Index            int             `json:"index"`
	StartLBA         uint64          `json:"start_lba"`
	EndLBA           uint64          `json:"end_lba"`
	SizeBytes        uint64          `json:"size_bytes"`
	TypeGUID         string          `json:"type_guid,omitempty"`
	UniqueGUID       string          `json:"unique_guid,omitempty"`
	Attributes       uint64          `json:"attributes,omitempty"`
	GPTName          string          `json:"gpt_name,omitempty"`
	MBRType          uint8           `json:"mbr_type,omitempty"`
	MBRBootable      bool            `json:"mbr_bootable,omitempty"`
	IsLogical        bool            `json:"is_logical,omitempty"`
	IsExtended       bool            `json:"is_extended,omitempty"`
	Label            string          `json:"label"`
	DriveLetter      string          `json:"drive_letter,omitempty"`
	VolumeGUID       string          `json:"volume_guid,omitempty"`
	Filesystem       FilesystemType  `json:"filesystem"`
	FSUUID           string          `json:"fs_uuid,omitempty"`
	OSRole           OSRole          `json:"os_role"`
	OSName           string          `json:"os_name,omitempty"`
	UsedBytes        uint64          `json:"used_bytes"`
	FreeBytes        uint64          `json:"free_bytes"`
	UsedKnown        bool            `json:"used_known"`
	MinSizeBytes     uint64          `json:"min_size_bytes"`
	IsActiveOS       bool            `json:"is_active_os"`
	IsSystemCritical bool            `json:"is_system_critical"`
	IsEncrypted      bool            `json:"is_encrypted"`
	Alignment        AlignmentStatus `json:"alignment"`
}

// Gap describes a contiguous unallocated LBA range inside usable disk space.
type Gap struct {
	StartLBA          uint64 `json:"start_lba"`
	EndLBA            uint64 `json:"end_lba"`
	SizeBytes         uint64 `json:"size_bytes"`
	BeforePartitionID string `json:"before_partition_id,omitempty"`
	AfterPartitionID  string `json:"after_partition_id,omitempty"`
}

// Operation describes a single verified step executed in sequence by the engine.
type Operation struct {
	StepNumber         int           `json:"step_number"`
	Type               OperationType `json:"type"`
	PartitionID        string        `json:"partition_id"`
	PartitionLabel     string        `json:"partition_label"`
	OldStartLBA        uint64        `json:"old_start_lba"`
	OldEndLBA          uint64        `json:"old_end_lba"`
	NewStartLBA        uint64        `json:"new_start_lba"`
	NewEndLBA          uint64        `json:"new_end_lba"`
	BytesToCopy        uint64        `json:"bytes_to_copy"`
	CopyDirection      CopyDirection `json:"copy_direction,omitempty"`
	SelfOverlaps       bool          `json:"self_overlaps"`
	RequiresVolumeLock bool          `json:"requires_volume_lock"`
	RequiresFSResize   bool          `json:"requires_fs_resize"`
	FSResizeMethod     string        `json:"fs_resize_method,omitempty"`
	Reason             string        `json:"reason"`
}

// SpacingDiagnosis captures fragmentation, alignment, and blocking-partition findings.
type SpacingDiagnosis struct {
	DirectAllocationBlocked   bool     `json:"direct_allocation_blocked"`
	BlockingReasons           []string `json:"blocking_reasons"`
	BlockingPartitionIDs      []string `json:"blocking_partition_ids"`
	FragmentedGapCount        int      `json:"fragmented_gap_count"`
	TotalUnallocatedBytes     uint64   `json:"total_unallocated_bytes"`
	LargestContiguousGapBytes uint64   `json:"largest_contiguous_gap_bytes"`
	MisalignedPartitionIDs    []string `json:"misaligned_partition_ids"`
	ReorganizationRequired    bool     `json:"reorganization_required"`
}

// SafetyCheck records an individual formal verification predicate result.
type SafetyCheck struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

// Plan represents a complete, verified, auditable partition reorganization plan.
type Plan struct {
	PlanID                 string           `json:"plan_id"`
	PlanHash               string           `json:"plan_hash"`
	DiskID                 string           `json:"disk_id"`
	GoalSummary            string           `json:"goal_summary"`
	ExecutionMode          ExecutionMode    `json:"execution_mode"`
	Diagnosis              SpacingDiagnosis `json:"diagnosis"`
	Operations             []Operation      `json:"operations"`
	BeforeDisk             Disk             `json:"before_disk"`
	AfterDisk              Disk             `json:"after_disk"`
	TotalBytesToCopy       uint64           `json:"total_bytes_to_copy"`
	EstimatedSSDWriteBytes uint64           `json:"estimated_ssd_write_bytes"`
	EstimatedDurationSec   float64          `json:"estimated_duration_sec"`
	TrimRangesAfterCommit  []Gap            `json:"trim_ranges_after_commit,omitempty"`
	SafetyChecks           []SafetyCheck    `json:"safety_checks"`
	Warnings               []string         `json:"warnings"`
	BootloaderNotes        []string         `json:"bootloader_notes"`
	Verified               bool             `json:"verified"`
}

// ShrinkObstacles describes what lies in the part of a volume that is about to be cut off.
type ShrinkObstacles struct {
	BytesToRelocate uint64
	LockedFiles     []string // files a running Windows does not let anyone move
	RestorePoints   bool     // shadow copies stored in the way
}

// TransferRequest asks the planner to shrink a source partition and expand a target partition.
type TransferRequest struct {
	SourcePartitionID           string `json:"source_partition_id"`
	TargetPartitionID           string `json:"target_partition_id"`
	AmountBytes                 uint64 `json:"amount_bytes"`
	UseExistingFreeFirst        bool   `json:"use_existing_free_first"`
	AllowMovingSystemPartitions bool   `json:"allow_moving_system_partitions"`
	PreferOnlineMode            bool   `json:"prefer_online_mode"`
}

// ResizeRequest asks the planner to resize a single partition, reorganizing neighbors if needed.
type ResizeRequest struct {
	PartitionID                 string `json:"partition_id"`
	NewSizeBytes                uint64 `json:"new_size_bytes"`
	AllowMovingSystemPartitions bool   `json:"allow_moving_system_partitions"`
	PreferOnlineMode            bool   `json:"prefer_online_mode"`
}

// CompactRequest asks the planner to coalesce fragmented unallocated gaps and optionally realign to 1 MiB.
type CompactRequest struct {
	KeepFreeAfterPartitionID    string `json:"keep_free_after_partition_id,omitempty"`
	RealignTo1MiB               bool   `json:"realign_to_1mib"`
	AllowMovingSystemPartitions bool   `json:"allow_moving_system_partitions"`
}

// MoveRequest asks the planner to relocate a single partition to a target starting LBA.
type MoveRequest struct {
	PartitionID             string `json:"partition_id"`
	TargetStartLBA          uint64 `json:"target_start_lba"`
	AllowAutoShiftNeighbors bool   `json:"allow_auto_shift_neighbors"`
}

// ProgressEvent streams live execution progress to the UI or CLI via SSE/callbacks.
type ProgressEvent struct {
	JobID          string        `json:"job_id"`
	StepNumber     int           `json:"step_number"`
	TotalSteps     int           `json:"total_steps"`
	OperationType  OperationType `json:"operation_type,omitempty"`
	PartitionLabel string        `json:"partition_label,omitempty"`
	Phase          string        `json:"phase"`
	Percent        float64       `json:"percent"`
	StepPercent    float64       `json:"step_percent"`
	BytesCopied    uint64        `json:"bytes_copied"`
	TotalBytes     uint64        `json:"total_bytes"`
	SpeedMBps      float64       `json:"speed_mbps"`
	Message        string        `json:"message"`
	Done           bool          `json:"done"`
	Error          string        `json:"error,omitempty"`
}

// LengthSectors returns the inclusive number of logical sectors occupied by the partition.
func (p Partition) LengthSectors() uint64 {
	if p.EndLBA < p.StartLBA {
		return 0
	}
	return p.EndLBA - p.StartLBA + 1
}

// AlignSectors returns the optimal alignment granularity in logical sectors:
// 1 MiB converted to logical sectors, and at least one full physical sector.
func (d Disk) AlignSectors() uint64 {
	logSize := d.LogicalSectorSize
	if logSize == 0 {
		logSize = 512
	}
	align := OneMiB / logSize
	if align == 0 {
		align = 1
	}
	physSectors := d.PhysicalSectorSize / logSize
	if physSectors > align {
		align = physSectors
	}
	if d.PhysicalSectorSize > 0 && physSectors > 0 && (align*logSize)%d.PhysicalSectorSize != 0 {
		rem := align % physSectors
		if rem != 0 {
			align += physSectors - rem
		}
	}
	return align
}

// ComputeAlignment reports whether startLBA aligns to 1 MiB, 4 KiB, or is misaligned.
func ComputeAlignment(startLBA, logicalSectorSize uint64) AlignmentStatus {
	if logicalSectorSize == 0 {
		logicalSectorSize = 512
	}
	byteOffset := startLBA * logicalSectorSize
	if byteOffset%OneMiB == 0 {
		return Align1MiB
	}
	if byteOffset%4096 == 0 {
		return Align4K
	}
	return Misaligned
}

// RecomputeGaps recalculates unallocated gaps across [FirstUsableLBA, LastUsableLBA].
// Logical partitions inside an MBR extended container do not produce top-level gaps.
func (d *Disk) RecomputeGaps() {
	logSize := d.LogicalSectorSize
	if logSize == 0 {
		logSize = 512
	}

	var top []Partition
	for _, p := range d.Partitions {
		if p.IsLogical {
			continue
		}
		if p.EndLBA < p.StartLBA {
			continue
		}
		top = append(top, p)
	}
	sort.Slice(top, func(i, j int) bool {
		if top[i].StartLBA == top[j].StartLBA {
			return top[i].EndLBA < top[j].EndLBA
		}
		return top[i].StartLBA < top[j].StartLBA
	})

	gaps := make([]Gap, 0)
	if d.LastUsableLBA < d.FirstUsableLBA {
		d.Gaps = gaps
		return
	}

	cursor := d.FirstUsableLBA
	prevID := ""
	for _, p := range top {
		if p.StartLBA > d.LastUsableLBA {
			break
		}
		if p.StartLBA > cursor {
			gapEnd := p.StartLBA - 1
			if gapEnd > d.LastUsableLBA {
				gapEnd = d.LastUsableLBA
			}
			if gapEnd >= cursor {
				gaps = append(gaps, Gap{
					StartLBA:          cursor,
					EndLBA:            gapEnd,
					SizeBytes:         (gapEnd - cursor + 1) * logSize,
					BeforePartitionID: prevID,
					AfterPartitionID:  p.ID,
				})
			}
		}
		if p.EndLBA+1 > cursor {
			cursor = p.EndLBA + 1
		}
		prevID = p.ID
	}

	if cursor <= d.LastUsableLBA {
		gaps = append(gaps, Gap{
			StartLBA:          cursor,
			EndLBA:            d.LastUsableLBA,
			SizeBytes:         (d.LastUsableLBA - cursor + 1) * logSize,
			BeforePartitionID: prevID,
		})
	}

	d.Gaps = gaps
}

// Clone returns a deep copy of the Disk including Partitions and Gaps slices.
func (d Disk) Clone() Disk {
	out := d
	if d.Partitions != nil {
		out.Partitions = make([]Partition, len(d.Partitions))
		copy(out.Partitions, d.Partitions)
	}
	if d.Gaps != nil {
		out.Gaps = make([]Gap, len(d.Gaps))
		copy(out.Gaps, d.Gaps)
	}
	return out
}

// DisplayName returns a concise human-readable label for a partition.
func (p Partition) DisplayName() string {
	if p.DriveLetter != "" && p.Label != "" {
		return fmt.Sprintf("%s (%s)", p.Label, p.DriveLetter)
	}
	if p.DriveLetter != "" {
		return p.DriveLetter
	}
	if p.Label != "" {
		return p.Label
	}
	if p.GPTName != "" {
		return p.GPTName
	}
	if p.OSName != "" {
		return p.OSName
	}
	return fmt.Sprintf("Partição %d", p.Index)
}
