package sparse

import (
	"encoding/binary"
	"io"
)

// BlockSize is the alignment granularity used when deciding whether a region
// can be left as a sparse hole. 4 KiB matches APFS and standard filesystem pages.
const BlockSize = 4096

// OffsetWriter writes a sequential stream starting at a fixed offset in an
// io.WriterAt (typically a pre-truncated *os.File), skipping all-zero aligned
// blocks so the underlying filesystem can preserve sparse holes.
//
// Multiple OffsetWriters targeting non-overlapping ranges of the same *os.File
// are safe to use concurrently.
type OffsetWriter struct {
	w      io.WriterAt
	offset int64
	buf    []byte
}

// NewOffsetWriter creates an OffsetWriter writing at startOffset.
func NewOffsetWriter(w io.WriterAt, startOffset int64) *OffsetWriter {
	return &OffsetWriter{
		w:      w,
		offset: startOffset,
		buf:    make([]byte, 0, BlockSize),
	}
}

// Write implements io.Writer.
func (sw *OffsetWriter) Write(p []byte) (int, error) {
	total := len(p)

	// If we have buffered partial data, fill it to BlockSize first.
	if len(sw.buf) > 0 {
		need := BlockSize - len(sw.buf)
		if len(p) < need {
			sw.buf = append(sw.buf, p...)
			return total, nil
		}
		sw.buf = append(sw.buf, p[:need]...)
		if err := sw.flushBlock(sw.buf); err != nil {
			return 0, err
		}
		sw.buf = sw.buf[:0]
		p = p[need:]
	}

	// Process full BlockSize chunks directly without extra copies.
	// Coalesce consecutive non-zero blocks into a single WriteAt syscall.
	runStart := -1
	for i := 0; i+BlockSize <= len(p); i += BlockSize {
		block := p[i : i+BlockSize]
		if IsAllZero(block) {
			if runStart >= 0 {
				if err := sw.writeRaw(p[runStart:i]); err != nil {
					return 0, err
				}
				runStart = -1
			}
			sw.offset += BlockSize
		} else if runStart < 0 {
			runStart = i
		}
	}
	fullEnd := (len(p) / BlockSize) * BlockSize
	if runStart >= 0 {
		if err := sw.writeRaw(p[runStart:fullEnd]); err != nil {
			return 0, err
		}
	}

	// Buffer any remaining tail (< BlockSize).
	if fullEnd < len(p) {
		sw.buf = append(sw.buf, p[fullEnd:]...)
	}

	return total, nil
}

// Flush writes any remaining buffered partial block (unless it is all zeros).
func (sw *OffsetWriter) Flush() error {
	if len(sw.buf) == 0 {
		return nil
	}
	err := sw.flushBlock(sw.buf)
	sw.buf = sw.buf[:0]
	return err
}

// Offset returns the current byte offset after all written (and skipped) bytes,
// including buffered bytes not yet flushed.
func (sw *OffsetWriter) Offset() int64 {
	return sw.offset + int64(len(sw.buf))
}

func (sw *OffsetWriter) flushBlock(b []byte) error {
	if IsAllZero(b) {
		sw.offset += int64(len(b))
		return nil
	}
	return sw.writeRaw(b)
}

func (sw *OffsetWriter) writeRaw(b []byte) error {
	n, err := sw.w.WriteAt(b, sw.offset)
	sw.offset += int64(n)
	if err != nil {
		return err
	}
	if n != len(b) {
		return io.ErrShortWrite
	}
	return nil
}

// IsAllZero reports whether every byte in b is zero, scanning 8 bytes at a time.
func IsAllZero(b []byte) bool {
	i := 0
	for ; i+8 <= len(b); i += 8 {
		if binary.LittleEndian.Uint64(b[i:]) != 0 {
			return false
		}
	}
	for ; i < len(b); i++ {
		if b[i] != 0 {
			return false
		}
	}
	return true
}
