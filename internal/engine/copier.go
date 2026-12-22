package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

const hashChunkSize uint64 = 1024 * 1024

// SelectCopyDirection returns CopyBackward iff [dstOffset, dstOffset+length)
// overlaps the tail of [srcOffset, srcOffset+length) from the right.
func SelectCopyDirection(srcOffset, dstOffset, length uint64) model.CopyDirection {
	if dstOffset > srcOffset && length > 0 && dstOffset-srcOffset < length {
		return model.CopyBackward
	}
	return model.CopyForward
}

// OverlapSafeCopy copies length bytes from srcOffset to dstOffset on dev,
// automatically selecting backward or forward order so overlapping moves never
// clobber unread source bytes. resumeCopied resumes from a prior checkpoint.
func OverlapSafeCopy(
	dev BlockDevice,
	srcOffset, dstOffset, length, chunkSize, resumeCopied uint64,
	onCheckpoint func(copied uint64) error,
	onProgress func(copied, total uint64),
) error {
	return overlapSafeCopy(dev, srcOffset, dstOffset, length, chunkSize, resumeCopied, nil, onCheckpoint, onProgress)
}

// overlapSafeCopy is OverlapSafeCopy with a hook that runs after each chunk is read
// and before it is written; done is how much of the move precedes that chunk.
func overlapSafeCopy(
	dev BlockDevice,
	srcOffset, dstOffset, length, chunkSize, resumeCopied uint64,
	beforeWrite func(done uint64, chunk []byte) error,
	onCheckpoint func(copied uint64) error,
	onProgress func(copied, total uint64),
) error {
	if dev == nil {
		return errors.New("copier: nil block device")
	}
	sectorSize := dev.SectorSize()
	if sectorSize == 0 {
		return errors.New("copier: device sector size is zero")
	}
	if srcOffset%sectorSize != 0 {
		return fmt.Errorf("%w: srcOffset %d not aligned to sector size %d", ErrUnalignedAccess, srcOffset, sectorSize)
	}
	if dstOffset%sectorSize != 0 {
		return fmt.Errorf("%w: dstOffset %d not aligned to sector size %d", ErrUnalignedAccess, dstOffset, sectorSize)
	}
	if chunkSize == 0 {
		chunkSize = DefaultChunkSize
		if chunkSize < sectorSize {
			chunkSize = sectorSize
		} else {
			chunkSize -= chunkSize % sectorSize
		}
	}
	if chunkSize%sectorSize != 0 {
		return fmt.Errorf("%w: chunkSize %d not aligned to sector size %d", ErrUnalignedAccess, chunkSize, sectorSize)
	}

	devSize := dev.SizeBytes()
	if length > devSize || srcOffset > devSize-length || dstOffset > devSize-length {
		return fmt.Errorf("%w: copy range (src=%d, dst=%d, len=%d) exceeds device size %d", ErrOutOfBounds, srcOffset, dstOffset, length, devSize)
	}
	if srcOffset+length > math.MaxInt64 || dstOffset+length > math.MaxInt64 {
		return fmt.Errorf("%w: copy offset exceeds int64 max", ErrOutOfBounds)
	}
	if resumeCopied > length {
		return fmt.Errorf("copier: resumeCopied %d exceeds length %d", resumeCopied, length)
	}

	if length == 0 || srcOffset == dstOffset {
		if resumeCopied < length && onCheckpoint != nil {
			if err := onCheckpoint(length); err != nil {
				return err
			}
		}
		if onProgress != nil {
			onProgress(length, length)
		}
		return nil
	}

	if resumeCopied == length {
		if onProgress != nil {
			onProgress(length, length)
		}
		return nil
	}

	bufSize := chunkSize
	if rem := length - resumeCopied; rem < bufSize {
		bufSize = rem
	}
	buf := make([]byte, bufSize)

	if SelectCopyDirection(srcOffset, dstOffset, length) == model.CopyBackward {
		remaining := length - resumeCopied
		for remaining > 0 {
			step := chunkSize
			if remaining < step {
				step = remaining
			}
			readOff := srcOffset + remaining - step
			writeOff := dstOffset + remaining - step
			if err := readFullAt(dev, buf[:step], int64(readOff)); err != nil {
				return fmt.Errorf("copier: read backward at offset %d (%d bytes): %w", readOff, step, err)
			}
			if beforeWrite != nil {
				if err := beforeWrite(length-remaining, buf[:step]); err != nil {
					return err
				}
			}
			if err := writeFullAt(dev, buf[:step], int64(writeOff)); err != nil {
				return fmt.Errorf("copier: write backward at offset %d (%d bytes): %w", writeOff, step, err)
			}
			remaining -= step
			copied := length - remaining
			if onCheckpoint != nil {
				if err := onCheckpoint(copied); err != nil {
					return err
				}
			}
			if onProgress != nil {
				onProgress(copied, length)
			}
		}
		return nil
	}

	copied := resumeCopied
	for copied < length {
		step := chunkSize
		if left := length - copied; left < step {
			step = left
		}
		readOff := srcOffset + copied
		writeOff := dstOffset + copied
		if err := readFullAt(dev, buf[:step], int64(readOff)); err != nil {
			return fmt.Errorf("copier: read forward at offset %d (%d bytes): %w", readOff, step, err)
		}
		if beforeWrite != nil {
			if err := beforeWrite(copied, buf[:step]); err != nil {
				return err
			}
		}
		if err := writeFullAt(dev, buf[:step], int64(writeOff)); err != nil {
			return fmt.Errorf("copier: write forward at offset %d (%d bytes): %w", writeOff, step, err)
		}
		copied += step
		if onCheckpoint != nil {
			if err := onCheckpoint(copied); err != nil {
				return err
			}
		}
		if onProgress != nil {
			onProgress(copied, length)
		}
	}
	return nil
}

// HashRange computes the lowercase hex SHA-256 digest of [offset, offset+length) from r.
func HashRange(r io.ReaderAt, offset, length uint64) (string, error) {
	if r == nil {
		return "", errors.New("copier: nil reader")
	}
	if length > math.MaxInt64 || offset > math.MaxInt64-length {
		return "", fmt.Errorf("%w: hash range exceeds int64 max", ErrOutOfBounds)
	}

	h := sha256.New()
	if length == 0 {
		return hex.EncodeToString(h.Sum(nil)), nil
	}

	bufSize := hashChunkSize
	if length < bufSize {
		bufSize = length
	}
	buf := make([]byte, bufSize)

	var done uint64
	for done < length {
		step := hashChunkSize
		if left := length - done; left < step {
			step = left
		}
		if err := readFullAt(r, buf[:step], int64(offset+done)); err != nil {
			return "", fmt.Errorf("copier: hash read at offset %d (%d bytes): %w", offset+done, step, err)
		}
		_, _ = h.Write(buf[:step])
		done += step
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func readFullAt(r io.ReaderAt, buf []byte, off int64) error {
	done := 0
	for done < len(buf) {
		n, err := r.ReadAt(buf[done:], off+int64(done))
		done += n
		if err != nil {
			if errors.Is(err, io.EOF) && done == len(buf) {
				return nil
			}
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func writeFullAt(w io.WriterAt, buf []byte, off int64) error {
	done := 0
	for done < len(buf) {
		n, err := w.WriteAt(buf[done:], off+int64(done))
		done += n
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
