package applelz4

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/pierrec/lz4/v4"
)

func encodeAppleLZ4Compressed(t *testing.T, blocks [][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var comp lz4.Compressor
	for _, blk := range blocks {
		dst := make([]byte, lz4.CompressBlockBound(len(blk)))
		n, err := comp.CompressBlock(blk, dst)
		if err != nil {
			t.Fatalf("CompressBlock: %v", err)
		}
		if n == 0 {
			// Incompressible: emit bv4-
			buf.WriteString(magicUncompressed)
			_ = binary.Write(&buf, binary.LittleEndian, uint32(len(blk)))
			buf.Write(blk)
			continue
		}
		buf.WriteString(magicCompressed)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(blk)))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(n))
		buf.Write(dst[:n])
	}
	buf.WriteString(magicEnd)
	return buf.Bytes()
}

func TestReaderCompressedAndUncompressedBlocks(t *testing.T) {
	b1 := bytes.Repeat([]byte("tart-to-lume-block-1-"), 4000) // compressible (~84KB)
	b2 := []byte("raw-stored-block-payload")                  // stored via bv4-
	b3 := bytes.Repeat([]byte{0x00}, 65536)                   // zero block

	var stream bytes.Buffer
	// Write b1 as bv41
	var comp lz4.Compressor
	c1 := make([]byte, lz4.CompressBlockBound(len(b1)))
	n1, err := comp.CompressBlock(b1, c1)
	if err != nil || n1 == 0 {
		t.Fatalf("compress b1: n=%d err=%v", n1, err)
	}
	stream.WriteString(magicCompressed)
	_ = binary.Write(&stream, binary.LittleEndian, uint32(len(b1)))
	_ = binary.Write(&stream, binary.LittleEndian, uint32(n1))
	stream.Write(c1[:n1])

	// Write b2 as bv4-
	stream.WriteString(magicUncompressed)
	_ = binary.Write(&stream, binary.LittleEndian, uint32(len(b2)))
	stream.Write(b2)

	// Write b3 as bv41
	c3 := make([]byte, lz4.CompressBlockBound(len(b3)))
	n3, err := comp.CompressBlock(b3, c3)
	if err != nil || n3 == 0 {
		t.Fatalf("compress b3: n=%d err=%v", n3, err)
	}
	stream.WriteString(magicCompressed)
	_ = binary.Write(&stream, binary.LittleEndian, uint32(len(b3)))
	_ = binary.Write(&stream, binary.LittleEndian, uint32(n3))
	stream.Write(c3[:n3])

	stream.WriteString(magicEnd)

	got, err := io.ReadAll(NewReader(&stream))
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	var want bytes.Buffer
	want.Write(b1)
	want.Write(b2)
	want.Write(b3)

	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("mismatch: got %d bytes, want %d bytes", len(got), want.Len())
	}
}

func TestReaderConcatenatedFrames(t *testing.T) {
	part1 := bytes.Repeat([]byte("frame-one-data-"), 500)
	part2 := bytes.Repeat([]byte("frame-two-data-"), 700)

	var combined bytes.Buffer
	combined.Write(encodeAppleLZ4Compressed(t, [][]byte{part1}))
	combined.Write(encodeAppleLZ4Compressed(t, [][]byte{part2}))

	got, err := io.ReadAll(NewReader(&combined))
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	want := append(append([]byte(nil), part1...), part2...)
	if !bytes.Equal(got, want) {
		t.Fatalf("concatenated frames mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
}

func TestReaderSmallBufferReads(t *testing.T) {
	payload := bytes.Repeat([]byte("abcdefghij"), 10000)
	encoded := encodeAppleLZ4Compressed(t, [][]byte{payload[:50000], payload[50000:]})

	r := NewReader(bytes.NewReader(encoded))
	var out bytes.Buffer
	buf := make([]byte, 37) // prime small read buffer
	for {
		n, err := r.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
	}
	if !bytes.Equal(out.Bytes(), payload) {
		t.Fatalf("small buffer read mismatch: got %d bytes, want %d bytes", out.Len(), len(payload))
	}
}

func TestReaderInvalidMagic(t *testing.T) {
	_, err := io.ReadAll(NewReader(bytes.NewReader([]byte("NOPE1234"))))
	if err == nil {
		t.Fatal("expected error for invalid magic, got nil")
	}
}

func TestLiveTartChunkDecompression(t *testing.T) {
	if os.Getenv("TLUME_TEST_LIVE") != "1" {
		t.Skip("set TLUME_TEST_LIVE=1 to run live GHCR Tart chunk verification")
	}

	resp, err := http.Get("https://ghcr.io/token?scope=repository:cirruslabs/ubuntu:pull")
	if err != nil {
		t.Fatalf("token request: %v", err)
	}
	var tok struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		t.Fatalf("decode token: %v", err)
	}
	resp.Body.Close()

	cases := []struct {
		digest   string
		wantSHA  string
		wantSize int64
	}{
		{
			digest:   "sha256:f683996427a7833c26ba5fce341fd024a3a7545d704d147f3dfae73d720ab1a5",
			wantSHA:  "sha256:3c6085677b775bcc47d4640755187846e7a3f9ed462b46c9c0c85e3006de9e10",
			wantSize: 135776256,
		},
		{
			digest:   "sha256:49a4be65cd5804145dbeaba2d29a42e8dbaf24e93a53705142aac426677d6d33",
			wantSHA:  "sha256:47805f61fafa141f4a1f361dc750a75971e53061f0f0c5e0ce74ced3952d31ef",
			wantSize: 536870912,
		},
	}

	for _, tc := range cases {
		req, err := http.NewRequest("GET", "https://ghcr.io/v2/cirruslabs/ubuntu/blobs/"+tc.digest, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok.Token)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		n, err := io.Copy(h, NewReader(r.Body))
		r.Body.Close()
		if err != nil {
			t.Fatalf("decompress %s: %v", tc.digest, err)
		}
		gotSHA := "sha256:" + hex.EncodeToString(h.Sum(nil))
		if n != tc.wantSize {
			t.Fatalf("%s: got size %d, want %d", tc.digest, n, tc.wantSize)
		}
		if gotSHA != tc.wantSHA {
			t.Fatalf("%s: got sha %s, want %s", tc.digest, gotSHA, tc.wantSHA)
		}
	}
}
