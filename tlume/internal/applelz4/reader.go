package applelz4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/pierrec/lz4/v4"
)

const (
	magicCompressed   = "bv41"
	magicUncompressed = "bv4-"
	magicEnd          = "bv4$"

	// windowSize is the LZ4 64 KiB sliding dictionary size shared across blocks
	// in an Apple libcompression LZ4 stream.
	windowSize = 64 * 1024

	// maxBlockSize caps a single Apple LZ4 block allocation to guard against
	// corrupted or malicious streams.
	maxBlockSize = 64 * 1024 * 1024
)

// Reader decompresses an Apple Compression framework LZ4 stream
// (bv41 compressed blocks, bv4- raw blocks, bv4$ end-of-stream marker).
type Reader struct {
	r      io.Reader
	eof    bool
	outBuf []byte
	outPos int
	cmpBuf []byte
	dict   []byte
}

// NewReader returns a streaming decompressor for an Apple LZ4 stream.
func NewReader(r io.Reader) *Reader {
	return &Reader{
		r:    r,
		dict: make([]byte, 0, 2*windowSize),
	}
}

// Read implements io.Reader.
func (r *Reader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.outPos >= len(r.outBuf) {
		if r.eof {
			return 0, io.EOF
		}
		if err := r.nextBlock(); err != nil {
			if errors.Is(err, io.EOF) {
				r.eof = true
				return 0, io.EOF
			}
			return 0, err
		}
	}

	n := copy(p, r.outBuf[r.outPos:])
	r.outPos += n
	return n, nil
}

func (r *Reader) nextBlock() error {
	var magic [4]byte
	if _, err := io.ReadFull(r.r, magic[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return io.EOF
		}
		return fmt.Errorf("applelz4: reading block magic: %w", err)
	}

	switch string(magic[:]) {
	case magicCompressed:
		var header [8]byte
		if _, err := io.ReadFull(r.r, header[:]); err != nil {
			return fmt.Errorf("applelz4: reading bv41 header: %w", err)
		}
		uncompressedSize := int(binary.LittleEndian.Uint32(header[0:4]))
		compressedSize := int(binary.LittleEndian.Uint32(header[4:8]))
		if uncompressedSize < 0 || uncompressedSize > maxBlockSize {
			return fmt.Errorf("applelz4: invalid uncompressed block size %d", uncompressedSize)
		}
		if compressedSize < 0 || compressedSize > maxBlockSize {
			return fmt.Errorf("applelz4: invalid compressed block size %d", compressedSize)
		}

		if cap(r.cmpBuf) < compressedSize {
			r.cmpBuf = make([]byte, compressedSize)
		}
		src := r.cmpBuf[:compressedSize]
		if _, err := io.ReadFull(r.r, src); err != nil {
			return fmt.Errorf("applelz4: reading bv41 payload: %w", err)
		}

		if cap(r.outBuf) < uncompressedSize {
			r.outBuf = make([]byte, uncompressedSize)
		}
		dst := r.outBuf[:uncompressedSize]

		n, err := lz4.UncompressBlockWithDict(src, dst, r.dict)
		if err != nil {
			return fmt.Errorf("applelz4: decompressing bv41 block: %w", err)
		}
		if n != uncompressedSize {
			return fmt.Errorf("applelz4: decompressed %d bytes, expected %d", n, uncompressedSize)
		}

		r.outBuf = dst
		r.outPos = 0
		r.updateDict(dst)
		return nil

	case magicUncompressed:
		var sizeBuf [4]byte
		if _, err := io.ReadFull(r.r, sizeBuf[:]); err != nil {
			return fmt.Errorf("applelz4: reading bv4- header: %w", err)
		}
		uncompressedSize := int(binary.LittleEndian.Uint32(sizeBuf[:]))
		if uncompressedSize < 0 || uncompressedSize > maxBlockSize {
			return fmt.Errorf("applelz4: invalid uncompressed block size %d", uncompressedSize)
		}

		if cap(r.outBuf) < uncompressedSize {
			r.outBuf = make([]byte, uncompressedSize)
		}
		dst := r.outBuf[:uncompressedSize]
		if _, err := io.ReadFull(r.r, dst); err != nil {
			return fmt.Errorf("applelz4: reading bv4- payload: %w", err)
		}

		r.outBuf = dst
		r.outPos = 0
		r.updateDict(dst)
		return nil

	case magicEnd:
		// Reset sliding window in case another Apple LZ4 frame follows.
		r.dict = r.dict[:0]
		r.outBuf = r.outBuf[:0]
		r.outPos = 0
		return nil

	default:
		return fmt.Errorf("applelz4: unknown block magic %q (%x)", magic, magic)
	}
}

func (r *Reader) updateDict(block []byte) {
	if len(block) >= windowSize {
		r.dict = append(r.dict[:0], block[len(block)-windowSize:]...)
		return
	}
	if len(r.dict)+len(block) > 2*windowSize {
		keep := windowSize - len(block)
		copy(r.dict, r.dict[len(r.dict)-keep:])
		r.dict = r.dict[:keep]
	}
	r.dict = append(r.dict, block...)
}
