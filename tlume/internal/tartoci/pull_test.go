package tartoci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/pierrec/lz4/v4"
)

func TestIsRemoteRef(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"macos-ventura", false},
		{"my_vm-1", false},
		{"ghcr.io/cirruslabs/macos-sequoia-base:latest", true},
		{"ghcr.io/cirruslabs/ubuntu", true},
		{"localhost:5000/vm:v1", true},
		{"ghcr.io/cirruslabs/ubuntu@sha256:abcdef", true},
	}
	for _, tc := range cases {
		if got := IsRemoteRef(tc.in); got != tc.want {
			t.Errorf("IsRemoteRef(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestDefaultVMName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ghcr.io/cirruslabs/macos-sequoia-base:latest", "macos-sequoia-base"},
		{"ghcr.io/cirruslabs/macos-sequoia-base", "macos-sequoia-base"},
		{"ghcr.io/cirruslabs/ubuntu:24.04", "ubuntu-24.04"},
		{"ghcr.io/cirruslabs/ubuntu@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "ubuntu"},
	}
	for _, tc := range cases {
		if got := DefaultVMName(tc.in); got != tc.want {
			t.Errorf("DefaultVMName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEnvKeychain(t *testing.T) {
	t.Setenv(EnvRegistryUsername, "alice")
	t.Setenv(EnvRegistryPassword, "secret")

	ref, err := name.ParseReference("ghcr.io/cirruslabs/ubuntu:latest")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := DefaultKeychain().Resolve(ref.Context().Registry)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := auth.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Username != "alice" || cfg.Password != "secret" {
		t.Fatalf("got (%q, %q), want (alice, secret)", cfg.Username, cfg.Password)
	}
}

func appleLZ4Compress(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var comp lz4.Compressor
	const blockSize = 64 * 1024
	for off := 0; off < len(raw); off += blockSize {
		end := off + blockSize
		if end > len(raw) {
			end = len(raw)
		}
		blk := raw[off:end]
		dst := make([]byte, lz4.CompressBlockBound(len(blk)))
		n, err := comp.CompressBlock(blk, dst)
		if err != nil {
			t.Fatalf("CompressBlock: %v", err)
		}
		if n == 0 {
			buf.WriteString("bv4-")
			_ = binary.Write(&buf, binary.LittleEndian, uint32(len(blk)))
			buf.Write(blk)
		} else {
			buf.WriteString("bv41")
			_ = binary.Write(&buf, binary.LittleEndian, uint32(len(blk)))
			_ = binary.Write(&buf, binary.LittleEndian, uint32(n))
			buf.Write(dst[:n])
		}
	}
	buf.WriteString("bv4$")
	return buf.Bytes()
}

func sha256Hash(data []byte) v1.Hash {
	sum := sha256.Sum256(data)
	return v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(sum[:])}
}

func TestPullV2WithZeroChunkSkipAndBasicAuth(t *testing.T) {
	configPayload := []byte(`{"os":"darwin","cpuCount":4,"memorySize":8589934592,"macAddress":"aa:bb:cc:dd:ee:ff","display":{"width":1024,"height":768},"ecid":"ZXhhbXBsZQ==","hardwareModel":"aHdt"}`)
	nvramPayload := []byte("NVRAM-STATE-DATA")

	chunk0Raw := bytes.Repeat([]byte("CHUNK0-DATA-"), 4096) // 49152 bytes
	chunk1Raw := make([]byte, 32768)                        // all zeros -> must be skipped!
	chunk2Raw := bytes.Repeat([]byte{0x5A}, 16384)          // 16384 bytes

	chunk0Cmp := appleLZ4Compress(t, chunk0Raw)
	chunk1Cmp := appleLZ4Compress(t, chunk1Raw)
	chunk2Cmp := appleLZ4Compress(t, chunk2Raw)
	ociConfig := []byte(`{"architecture":"arm64","os":"darwin"}`)

	blobs := map[string][]byte{
		sha256Hash(ociConfig).String():     ociConfig,
		sha256Hash(configPayload).String(): configPayload,
		sha256Hash(nvramPayload).String():  nvramPayload,
		sha256Hash(chunk0Cmp).String():     chunk0Cmp,
		sha256Hash(chunk1Cmp).String():     chunk1Cmp,
		sha256Hash(chunk2Cmp).String():     chunk2Cmp,
	}

	totalDiskSize := int64(len(chunk0Raw) + len(chunk1Raw) + len(chunk2Raw))
	manifest := v1.Manifest{
		SchemaVersion: 2,
		MediaType:     types.OCIManifestSchema1,
		Annotations: map[string]string{
			AnnotationUncompressedDiskSize: fmt.Sprintf("%d", totalDiskSize),
		},
		Config: v1.Descriptor{
			MediaType: types.OCIConfigJSON,
			Size:      int64(len(ociConfig)),
			Digest:    sha256Hash(ociConfig),
		},
		Layers: []v1.Descriptor{
			{
				MediaType: types.MediaType(MediaTypeConfigV1),
				Size:      int64(len(configPayload)),
				Digest:    sha256Hash(configPayload),
			},
			{
				MediaType: types.MediaType(MediaTypeDiskV2),
				Size:      int64(len(chunk0Cmp)),
				Digest:    sha256Hash(chunk0Cmp),
				Annotations: map[string]string{
					AnnotationUncompressedSize:          fmt.Sprintf("%d", len(chunk0Raw)),
					AnnotationUncompressedContentDigest: sha256Hash(chunk0Raw).String(),
				},
			},
			{
				MediaType: types.MediaType(MediaTypeDiskV2),
				Size:      int64(len(chunk1Cmp)),
				Digest:    sha256Hash(chunk1Cmp),
				Annotations: map[string]string{
					AnnotationUncompressedSize:          fmt.Sprintf("%d", len(chunk1Raw)),
					AnnotationUncompressedContentDigest: sha256Hash(chunk1Raw).String(),
				},
			},
			{
				MediaType: types.MediaType(MediaTypeDiskV2),
				Size:      int64(len(chunk2Cmp)),
				Digest:    sha256Hash(chunk2Cmp),
				Annotations: map[string]string{
					AnnotationUncompressedSize:          fmt.Sprintf("%d", len(chunk2Raw)),
					AnnotationUncompressedContentDigest: sha256Hash(chunk2Raw).String(),
				},
			},
			{
				MediaType: types.MediaType(MediaTypeNVRAMV1),
				Size:      int64(len(nvramPayload)),
				Digest:    sha256Hash(nvramPayload),
			},
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}

	var zeroChunkDownloads atomic.Int32
	zeroChunkDigest := sha256Hash(chunk1Cmp).String()
	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("testuser:testpass"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			if r.Header.Get("Authorization") != expectedAuth {
				w.Header().Set("WWW-Authenticate", `Basic realm="tart-test"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Header.Get("Authorization") != expectedAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="tart-test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/manifests/latest") {
			w.Header().Set("Content-Type", string(types.OCIManifestSchema1))
			_, _ = w.Write(manifestBytes)
			return
		}
		if idx := strings.Index(r.URL.Path, "/blobs/"); idx >= 0 {
			dgst := r.URL.Path[idx+len("/blobs/"):]
			if dgst == zeroChunkDigest {
				zeroChunkDownloads.Add(1)
			}
			data, ok := blobs[dgst]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv(EnvRegistryUsername, "testuser")
	t.Setenv(EnvRegistryPassword, "testpass")

	destDir := t.TempDir()
	var reportedBytes atomic.Int64
	res, err := Pull(context.Background(), u.Host+"/cirruslabs/macos-test:latest", destDir, PullOptions{
		Concurrency: 2,
		Insecure:    true,
		Progress: ProgressCallbacks{
			OnBytes: func(n int64) { reportedBytes.Add(n) },
		},
	})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}

	if res.DiskSizeBytes != totalDiskSize {
		t.Fatalf("DiskSizeBytes = %d, want %d", res.DiskSizeBytes, totalDiskSize)
	}
	if !res.HasNVRAM {
		t.Fatal("expected HasNVRAM=true")
	}
	if res.SkippedZeroChunks != 1 {
		t.Fatalf("SkippedZeroChunks = %d, want 1", res.SkippedZeroChunks)
	}
	if zeroChunkDownloads.Load() != 0 {
		t.Fatalf("zero chunk was downloaded %d times, want 0", zeroChunkDownloads.Load())
	}

	gotDisk, err := os.ReadFile(filepath.Join(destDir, "disk.img"))
	if err != nil {
		t.Fatal(err)
	}
	var wantDisk bytes.Buffer
	wantDisk.Write(chunk0Raw)
	wantDisk.Write(chunk1Raw)
	wantDisk.Write(chunk2Raw)
	if !bytes.Equal(gotDisk, wantDisk.Bytes()) {
		t.Fatal("extracted disk.img content mismatch")
	}

	gotNVRAM, err := os.ReadFile(filepath.Join(destDir, "nvram.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotNVRAM, nvramPayload) {
		t.Fatalf("nvram.bin mismatch: got %q, want %q", gotNVRAM, nvramPayload)
	}

	if reportedBytes.Load() == 0 {
		t.Fatal("expected progress callback to receive downloaded bytes")
	}
}

func TestPullLegacyDiskV1(t *testing.T) {
	configPayload := []byte(`{"os":"linux","cpuCount":2,"memorySize":2147483648}`)
	rawDisk := append(bytes.Repeat([]byte("V1DISK-"), 4096), make([]byte, 16384)...)
	compressed := appleLZ4Compress(t, rawDisk)
	// Split compressed stream across two disk.v1 layers just like Tart 1.x.
	mid := len(compressed) / 2
	part1, part2 := compressed[:mid], compressed[mid:]
	ociConfig := []byte(`{"architecture":"arm64","os":"linux"}`)

	blobs := map[string][]byte{
		sha256Hash(ociConfig).String():     ociConfig,
		sha256Hash(configPayload).String(): configPayload,
		sha256Hash(part1).String():         part1,
		sha256Hash(part2).String():         part2,
	}

	manifest := v1.Manifest{
		SchemaVersion: 2,
		MediaType:     types.OCIManifestSchema1,
		Config: v1.Descriptor{
			MediaType: types.OCIConfigJSON,
			Size:      int64(len(ociConfig)),
			Digest:    sha256Hash(ociConfig),
		},
		Layers: []v1.Descriptor{
			{
				MediaType: types.MediaType(MediaTypeConfigV1),
				Size:      int64(len(configPayload)),
				Digest:    sha256Hash(configPayload),
			},
			{
				MediaType: types.MediaType(MediaTypeDiskV1),
				Size:      int64(len(part1)),
				Digest:    sha256Hash(part1),
			},
			{
				MediaType: types.MediaType(MediaTypeDiskV1),
				Size:      int64(len(part2)),
				Digest:    sha256Hash(part2),
			},
		},
	}
	manifestBytes, _ := json.Marshal(manifest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/manifests/v1") {
			w.Header().Set("Content-Type", string(types.OCIManifestSchema1))
			_, _ = w.Write(manifestBytes)
			return
		}
		if idx := strings.Index(r.URL.Path, "/blobs/"); idx >= 0 {
			dgst := r.URL.Path[idx+len("/blobs/"):]
			_, _ = w.Write(blobs[dgst])
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	destDir := t.TempDir()
	res, err := Pull(context.Background(), u.Host+"/org/legacy:v1", destDir, PullOptions{
		Keychain: authn.DefaultKeychain,
		Insecure: true,
	})
	if err != nil {
		t.Fatalf("Pull v1: %v", err)
	}
	if res.DiskSizeBytes != int64(len(rawDisk)) {
		t.Fatalf("DiskSizeBytes = %d, want %d", res.DiskSizeBytes, len(rawDisk))
	}

	gotDisk, err := os.ReadFile(filepath.Join(destDir, "disk.img"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotDisk, rawDisk) {
		t.Fatal("v1 extracted disk.img content mismatch")
	}
}
