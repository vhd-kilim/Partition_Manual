package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// Journal step phase values persisted across execution checkpoints.
const (
	PhasePending        = "pending"
	PhaseFSShrunk       = "fs_shrunk"
	PhaseCopying        = "copying"
	PhaseCopied         = "copied"
	PhaseTableCommitted = "table_committed"
	PhaseFSExtended     = "fs_extended"
	PhaseDone           = "done"
)

// Journal records plan state, binary GPT/MBR backups, and execution progress
// for atomic crash recovery and resume.
type Journal struct {
	PlanID           string     `json:"plan_id"`
	PlanHash         string     `json:"plan_hash"`
	StartedAt        time.Time  `json:"started_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	PrimaryBackup    []byte     `json:"primary_backup"`
	BackupOffset     uint64     `json:"backup_offset"`
	BackupData       []byte     `json:"backup_data"`
	SectorSize       uint64     `json:"sector_size"`
	Plan             model.Plan `json:"plan"`
	CurrentStepIndex int        `json:"current_step_index"`
	StepPhase        string     `json:"step_phase"`
	CopiedBytes      uint64     `json:"copied_bytes"`
	Completed        bool       `json:"completed"`
	LastError        string     `json:"last_error,omitempty"`
	// BootSector is the first sector of the partition being moved, blanked on disk
	// at the old location until the move is committed.
	BootSector []byte `json:"boot_sector,omitempty"`
}

// SaveJournalAtomic persists j to path by writing path+".tmp", syncing, closing,
// and atomically renaming into place.
func SaveJournalAtomic(path string, j *Journal) error {
	if path == "" {
		return errors.New("journal: empty path")
	}
	if j == nil {
		return errors.New("journal: nil journal")
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("journal: create directory %q: %w", dir, err)
	}

	j.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return fmt.Errorf("journal: marshal: %w", err)
	}

	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("journal: open temp file %q: %w", tmpPath, err)
	}

	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	if _, err := f.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("journal: write temp file %q: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("journal: sync temp file %q: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("journal: close temp file %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("journal: rename %q -> %q: %w", tmpPath, path, err)
	}

	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

// LoadJournal reads and decodes a Journal JSON file from path.
func LoadJournal(path string) (*Journal, error) {
	if path == "" {
		return nil, errors.New("journal: empty path")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("journal: read %q: %w", path, err)
	}
	var j Journal
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("journal: decode %q: %w", path, err)
	}
	return &j, nil
}

// CaptureTableBackup snapshots LBA 0..min(34, totalSectors) and the trailing
// min(33, totalSectors) sectors of dev into j before any disk modification.
func CaptureTableBackup(dev BlockDevice, j *Journal) error {
	if dev == nil {
		return errors.New("journal: nil block device")
	}
	if j == nil {
		return errors.New("journal: nil journal")
	}

	sectorSize := dev.SectorSize()
	if sectorSize == 0 {
		return errors.New("journal: device sector size is zero")
	}
	totalSectors := dev.SizeBytes() / sectorSize
	if totalSectors == 0 {
		return errors.New("journal: device has zero sectors")
	}

	primarySectors := uint64(34)
	if totalSectors < primarySectors {
		primarySectors = totalSectors
	}
	backupSectors := uint64(33)
	if totalSectors < backupSectors {
		backupSectors = totalSectors
	}

	primaryBuf := make([]byte, primarySectors*sectorSize)
	if err := readFullAt(dev, primaryBuf, 0); err != nil {
		return fmt.Errorf("journal: read primary table backup: %w", err)
	}

	backupOffset := (totalSectors - backupSectors) * sectorSize
	backupBuf := make([]byte, backupSectors*sectorSize)
	if err := readFullAt(dev, backupBuf, int64(backupOffset)); err != nil {
		return fmt.Errorf("journal: read backup table region: %w", err)
	}

	j.SectorSize = sectorSize
	j.PrimaryBackup = primaryBuf
	j.BackupOffset = backupOffset
	j.BackupData = backupBuf
	return nil
}

// RestoreTableBackup writes the captured primary and backup GPT/MBR sectors
// from j back to dev and flushes the device.
func RestoreTableBackup(dev BlockDevice, j *Journal) error {
	if dev == nil {
		return errors.New("journal: nil block device")
	}
	if j == nil {
		return errors.New("journal: nil journal")
	}
	if len(j.PrimaryBackup) == 0 && len(j.BackupData) == 0 {
		return errors.New("journal: backup data is empty")
	}

	sectorSize := dev.SectorSize()
	if sectorSize == 0 {
		return errors.New("journal: device sector size is zero")
	}
	devSize := dev.SizeBytes()

	if len(j.PrimaryBackup) > 0 {
		if uint64(len(j.PrimaryBackup))%sectorSize != 0 {
			return fmt.Errorf("%w: primary backup length %d not aligned to %d", ErrUnalignedAccess, len(j.PrimaryBackup), sectorSize)
		}
		if uint64(len(j.PrimaryBackup)) > devSize {
			return fmt.Errorf("%w: primary backup exceeds device size", ErrOutOfBounds)
		}
		if err := writeFullAt(dev, j.PrimaryBackup, 0); err != nil {
			return fmt.Errorf("journal: restore primary backup: %w", err)
		}
	}

	if len(j.BackupData) > 0 {
		if j.BackupOffset%sectorSize != 0 || uint64(len(j.BackupData))%sectorSize != 0 {
			return fmt.Errorf("%w: backup region offset/length not aligned to %d", ErrUnalignedAccess, sectorSize)
		}
		if j.BackupOffset > devSize || uint64(len(j.BackupData)) > devSize-j.BackupOffset {
			return fmt.Errorf("%w: backup region exceeds device size", ErrOutOfBounds)
		}
		if err := writeFullAt(dev, j.BackupData, int64(j.BackupOffset)); err != nil {
			return fmt.Errorf("journal: restore backup region: %w", err)
		}
	}

	return dev.Sync()
}
