package sparse

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

type recordedWrite struct {
	offset int64
	length int
}

type trackingWriterAt struct {
	mu     sync.Mutex
	buf    []byte
	writes []recordedWrite
}

func (tw *trackingWriterAt) WriteAt(p []byte, off int64) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	copy(tw.buf[off:], p)
	tw.writes = append(tw.writes, recordedWrite{offset: off, length: len(p)})
	return len(p), nil
}

func TestOffsetWriterSkipsZeroBlocks(t *testing.T) {
	// 5 blocks: [zero, data, zero, data, data]
	total := 5 * BlockSize
	tw := &trackingWriterAt{buf: make([]byte, total)}

	want := make([]byte, total)
	copy(want[1*BlockSize:], bytes.Repeat([]byte{0xAB}, BlockSize))
	copy(want[3*BlockSize:], bytes.Repeat([]byte{0xCD}, 2*BlockSize))

	w := NewOffsetWriter(tw, 0)
	// Write in awkward non-aligned pieces to exercise buffering and coalescing.
	for i := 0; i < len(want); i += 1000 {
		end := i + 1000
		if end > len(want) {
			end = len(want)
		}
		n, err := w.Write(want[i:end])
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
		if n != end-i {
			t.Fatalf("Write returned %d, want %d", n, end-i)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	if !bytes.Equal(tw.buf, want) {
		t.Fatal("reconstructed buffer does not match expected content")
	}
	if w.Offset() != int64(total) {
		t.Fatalf("Offset() = %d, want %d", w.Offset(), total)
	}

	// Ensure zero blocks (block 0 and block 2) were never written.
	for _, rw := range tw.writes {
		if rw.offset == 0 || rw.offset == 2*BlockSize {
			t.Fatalf("unexpected write at zero-block offset %d (len %d)", rw.offset, rw.length)
		}
	}
}

func TestOffsetWriterConcurrentNonOverlapping(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "disk.img")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	chunkSize := int64(4 * BlockSize)
	chunks := 4
	if err := f.Truncate(chunkSize * int64(chunks)); err != nil {
		t.Fatal(err)
	}

	want := make([]byte, chunkSize*int64(chunks))
	var wg sync.WaitGroup
	errs := make(chan error, chunks)
	for i := 0; i < chunks; i++ {
		i := i
		// Leave chunk 1 all zeros, populate others.
		if i != 1 {
			fill := bytes.Repeat([]byte{byte(i + 1)}, int(chunkSize))
			copy(want[int64(i)*chunkSize:], fill)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ow := NewOffsetWriter(f, int64(i)*chunkSize)
			if _, err := ow.Write(want[int64(i)*chunkSize : int64(i+1)*chunkSize]); err != nil {
				errs <- err
				return
			}
			if err := ow.Flush(); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write error: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("concurrent sparse file content mismatch")
	}
}
