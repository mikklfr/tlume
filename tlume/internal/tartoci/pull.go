package tartoci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/aktech/tlume/tlume/internal/applelz4"
	"github.com/aktech/tlume/tlume/internal/sparse"
)

const (
	MediaTypeConfigV1 = "application/vnd.cirruslabs.tart.config.v1"
	MediaTypeNVRAMV1  = "application/vnd.cirruslabs.tart.nvram.v1"
	MediaTypeDiskV1   = "application/vnd.cirruslabs.tart.disk.v1"
	MediaTypeDiskV2   = "application/vnd.cirruslabs.tart.disk.v2"

	AnnotationUncompressedSize          = "org.cirruslabs.tart.uncompressed-size"
	AnnotationUncompressedContentDigest = "org.cirruslabs.tart.uncompressed-content-digest"
	AnnotationUncompressedDiskSize      = "org.cirruslabs.tart.uncompressed-disk-size"

	defaultConcurrency = 4
)

// ProgressCallbacks reports download progress to the caller.
type ProgressCallbacks struct {
	// OnStart is called once the manifest is parsed with the total compressed
	// bytes that need to be downloaded (after excluding zero-only chunks).
	OnStart func(totalDownloadBytes int64, totalChunks int, skippedZeroChunks int)
	// OnBytes is called concurrently as compressed bytes are read from the registry.
	OnBytes func(n int64)
}

// PullOptions configures a Tart OCI image pull.
type PullOptions struct {
	Keychain    authn.Keychain
	Concurrency int
	Insecure    bool
	Progress    ProgressCallbacks
	// RemoteOptions allows tests to inject custom transports or options.
	RemoteOptions []remote.Option
}

// PullResult summarizes what was extracted into the destination directory.
type PullResult struct {
	ConfigJSON        []byte
	DiskSizeBytes     int64
	HasNVRAM          bool
	TotalDiskChunks   int
	SkippedZeroChunks int
}

type diskChunk struct {
	index            int
	desc             v1.Descriptor
	offset           int64
	uncompressedSize int64
	expectedDigest   string
	skipZero         bool
}

// Pull downloads a Tart OCI image directly into destDir (creating config.json,
// disk.img, and nvram.bin if present) without requiring the tart binary.
func Pull(ctx context.Context, imageRef string, destDir string, opts PullOptions) (*PullResult, error) {
	if opts.Keychain == nil {
		opts.Keychain = DefaultKeychain()
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = defaultConcurrency
	}

	var nameOpts []name.Option
	if opts.Insecure {
		nameOpts = append(nameOpts, name.Insecure)
	}
	ref, err := name.ParseReference(imageRef, nameOpts...)
	if err != nil {
		return nil, fmt.Errorf("invalid OCI image reference %q: %w", imageRef, err)
	}

	remoteOpts := make([]remote.Option, 0, len(opts.RemoteOptions)+2)
	remoteOpts = append(remoteOpts,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(opts.Keychain),
	)
	remoteOpts = append(remoteOpts, opts.RemoteOptions...)

	manifest, err := fetchManifest(ref, remoteOpts)
	if err != nil {
		return nil, err
	}

	var (
		configDesc   *v1.Descriptor
		nvramDesc    *v1.Descriptor
		diskV2Layers []v1.Descriptor
		diskV1Layers []v1.Descriptor
	)

	for i := range manifest.Layers {
		layer := manifest.Layers[i]
		switch string(layer.MediaType) {
		case MediaTypeConfigV1:
			l := layer
			configDesc = &l
		case MediaTypeNVRAMV1:
			l := layer
			nvramDesc = &l
		case MediaTypeDiskV2:
			diskV2Layers = append(diskV2Layers, layer)
		case MediaTypeDiskV1:
			diskV1Layers = append(diskV1Layers, layer)
		}
	}

	if configDesc == nil {
		return nil, fmt.Errorf("image %q is not a valid Tart OCI image: missing %s layer", imageRef, MediaTypeConfigV1)
	}
	if len(diskV2Layers) == 0 && len(diskV1Layers) == 0 {
		return nil, fmt.Errorf("image %q is not a valid Tart OCI image: missing disk layer (%s or %s)", imageRef, MediaTypeDiskV2, MediaTypeDiskV1)
	}

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return nil, fmt.Errorf("creating destination directory: %w", err)
	}

	var manifestDiskSize int64
	if rawSize := manifest.Annotations[AnnotationUncompressedDiskSize]; rawSize != "" {
		parsed, err := strconv.ParseInt(rawSize, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid %s annotation %q: %w", AnnotationUncompressedDiskSize, rawSize, err)
		}
		manifestDiskSize = parsed
	}

	if len(diskV2Layers) > 0 {
		return pullV2(ctx, ref, remoteOpts, destDir, *configDesc, nvramDesc, diskV2Layers, manifestDiskSize, opts)
	}
	return pullV1(ctx, ref, remoteOpts, destDir, *configDesc, nvramDesc, diskV1Layers, manifestDiskSize, opts)
}

func fetchManifest(ref name.Reference, remoteOpts []remote.Option) (*v1.Manifest, error) {
	desc, err := remote.Get(ref, remoteOpts...)
	if err != nil {
		return nil, fmt.Errorf("fetching OCI manifest for %q: %w", ref.String(), err)
	}

	if desc.MediaType.IsIndex() {
		idx, err := desc.ImageIndex()
		if err != nil {
			return nil, fmt.Errorf("reading OCI image index: %w", err)
		}
		idxManifest, err := idx.IndexManifest()
		if err != nil {
			return nil, fmt.Errorf("parsing OCI image index: %w", err)
		}
		if len(idxManifest.Manifests) == 0 {
			return nil, fmt.Errorf("OCI image index %q contains no manifests", ref.String())
		}
		chosen := pickManifestFromIndex(idxManifest.Manifests)
		img, err := idx.Image(chosen.Digest)
		if err != nil {
			return nil, fmt.Errorf("loading manifest %s from index: %w", chosen.Digest, err)
		}
		return img.Manifest()
	}

	img, err := desc.Image()
	if err != nil {
		return nil, fmt.Errorf("loading OCI image manifest: %w", err)
	}
	return img.Manifest()
}

func pickManifestFromIndex(manifests []v1.Descriptor) v1.Descriptor {
	for _, m := range manifests {
		if m.Platform != nil && m.Platform.Architecture == runtime.GOARCH {
			return m
		}
	}
	return manifests[0]
}

func pullV2(
	ctx context.Context,
	ref name.Reference,
	remoteOpts []remote.Option,
	destDir string,
	configDesc v1.Descriptor,
	nvramDesc *v1.Descriptor,
	diskLayers []v1.Descriptor,
	manifestDiskSize int64,
	opts PullOptions,
) (*PullResult, error) {
	chunks := make([]diskChunk, len(diskLayers))
	zeroDigests := make(map[int64]string)

	var (
		offset            int64
		totalDownload     int64 = configDesc.Size
		skippedZeroChunks int
		allHaveSize       = true
	)
	if nvramDesc != nil {
		totalDownload += nvramDesc.Size
	}

	for i, l := range diskLayers {
		var uSize int64
		if raw := l.Annotations[AnnotationUncompressedSize]; raw != "" {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("chunk %d: invalid %s %q: %w", i, AnnotationUncompressedSize, raw, err)
			}
			uSize = parsed
		} else {
			allHaveSize = false
		}

		expectedDigest := l.Annotations[AnnotationUncompressedContentDigest]
		skipZero := false
		if uSize > 0 && expectedDigest != "" {
			zDigest, ok := zeroDigests[uSize]
			if !ok {
				zDigest = sha256OfZeros(uSize)
				zeroDigests[uSize] = zDigest
			}
			if expectedDigest == zDigest {
				skipZero = true
				skippedZeroChunks++
			}
		}

		chunks[i] = diskChunk{
			index:            i,
			desc:             l,
			offset:           offset,
			uncompressedSize: uSize,
			expectedDigest:   expectedDigest,
			skipZero:         skipZero,
		}
		offset += uSize
		if !skipZero {
			totalDownload += l.Size
		}
	}

	totalDiskSize := manifestDiskSize
	if totalDiskSize == 0 && allHaveSize {
		totalDiskSize = offset
	}

	if opts.Progress.OnStart != nil {
		opts.Progress.OnStart(totalDownload, len(chunks), skippedZeroChunks)
	}

	// Download config.json
	configBytes, err := fetchBlobBytes(ref, configDesc, remoteOpts, opts.Progress.OnBytes)
	if err != nil {
		return nil, fmt.Errorf("downloading Tart config: %w", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "config.json"), configBytes, 0644); err != nil {
		return nil, fmt.Errorf("writing config.json: %w", err)
	}

	// Download nvram.bin if present
	hasNVRAM := false
	if nvramDesc != nil {
		nvramBytes, err := fetchBlobBytes(ref, *nvramDesc, remoteOpts, opts.Progress.OnBytes)
		if err != nil {
			return nil, fmt.Errorf("downloading Tart NVRAM: %w", err)
		}
		if err := os.WriteFile(filepath.Join(destDir, "nvram.bin"), nvramBytes, 0644); err != nil {
			return nil, fmt.Errorf("writing nvram.bin: %w", err)
		}
		hasNVRAM = true
	}

	// Create sparse disk.img
	diskPath := filepath.Join(destDir, "disk.img")
	diskFile, err := os.Create(diskPath)
	if err != nil {
		return nil, fmt.Errorf("creating disk.img: %w", err)
	}
	defer diskFile.Close()

	if allHaveSize && totalDiskSize > 0 {
		if err := diskFile.Truncate(totalDiskSize); err != nil {
			return nil, fmt.Errorf("pre-sizing sparse disk.img: %w", err)
		}
		if err := pullV2Parallel(ctx, ref, remoteOpts, diskFile, chunks, opts); err != nil {
			return nil, err
		}
	} else {
		// Fallback when uncompressed-size annotations are missing: extract sequentially.
		written, err := pullV2Sequential(ctx, ref, remoteOpts, diskFile, chunks, opts)
		if err != nil {
			return nil, err
		}
		if totalDiskSize == 0 {
			totalDiskSize = written
		}
		if err := diskFile.Truncate(totalDiskSize); err != nil {
			return nil, fmt.Errorf("setting final disk.img size: %w", err)
		}
	}

	if err := diskFile.Close(); err != nil {
		return nil, fmt.Errorf("closing disk.img: %w", err)
	}

	return &PullResult{
		ConfigJSON:        configBytes,
		DiskSizeBytes:     totalDiskSize,
		HasNVRAM:          hasNVRAM,
		TotalDiskChunks:   len(chunks),
		SkippedZeroChunks: skippedZeroChunks,
	}, nil
}

func pullV2Parallel(
	ctx context.Context,
	ref name.Reference,
	remoteOpts []remote.Option,
	diskFile *os.File,
	chunks []diskChunk,
	opts PullOptions,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Replace context option with our cancellable child context.
	workerRemoteOpts := append(append([]remote.Option(nil), remoteOpts...), remote.WithContext(ctx))

	jobs := make(chan diskChunk)
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)

	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	workers := opts.Concurrency
	if workers > len(chunks) {
		workers = len(chunks)
	}
	if workers < 1 {
		workers = 1
	}

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for chunk := range jobs {
				if ctx.Err() != nil {
					return
				}
				if err := extractV2Chunk(ref, workerRemoteOpts, diskFile, chunk, opts.Progress.OnBytes); err != nil {
					recordErr(err)
					return
				}
			}
		}()
	}

sendLoop:
	for _, chunk := range chunks {
		if chunk.skipZero {
			continue
		}
		select {
		case <-ctx.Done():
			break sendLoop
		case jobs <- chunk:
		}
	}
	close(jobs)
	wg.Wait()

	return firstErr
}

func pullV2Sequential(
	ctx context.Context,
	ref name.Reference,
	remoteOpts []remote.Option,
	diskFile *os.File,
	chunks []diskChunk,
	opts PullOptions,
) (int64, error) {
	var offset int64
	for _, chunk := range chunks {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		chunk.offset = offset
		written, err := extractV2ChunkAt(ref, remoteOpts, diskFile, chunk, opts.Progress.OnBytes)
		if err != nil {
			return 0, err
		}
		offset += written
	}
	return offset, nil
}

func extractV2Chunk(
	ref name.Reference,
	remoteOpts []remote.Option,
	diskFile *os.File,
	chunk diskChunk,
	onBytes func(int64),
) error {
	_, err := extractV2ChunkAt(ref, remoteOpts, diskFile, chunk, onBytes)
	return err
}

func extractV2ChunkAt(
	ref name.Reference,
	remoteOpts []remote.Option,
	diskFile *os.File,
	chunk diskChunk,
	onBytes func(int64),
) (int64, error) {
	layer, err := remote.Layer(ref.Context().Digest(chunk.desc.Digest.String()), remoteOpts...)
	if err != nil {
		return 0, fmt.Errorf("chunk %d (%s): opening layer: %w", chunk.index, chunk.desc.Digest, err)
	}
	rc, err := layer.Compressed()
	if err != nil {
		return 0, fmt.Errorf("chunk %d (%s): streaming layer: %w", chunk.index, chunk.desc.Digest, err)
	}
	defer rc.Close()

	var compressedReader io.Reader = rc
	if onBytes != nil {
		compressedReader = &countingReader{r: rc, onRead: onBytes}
	}

	var cmpHasher = sha256.New()
	verifyCompressed := chunk.expectedDigest == "" && chunk.desc.Digest.Algorithm == "sha256" && chunk.desc.Digest.Hex != ""
	if verifyCompressed {
		compressedReader = io.TeeReader(compressedReader, cmpHasher)
	}

	lz4Reader := applelz4.NewReader(compressedReader)
	sw := sparse.NewOffsetWriter(diskFile, chunk.offset)

	var dst io.Writer = sw
	hasher := sha256.New()
	if chunk.expectedDigest != "" {
		dst = io.MultiWriter(sw, hasher)
	}

	buf := make([]byte, 256*1024)
	written, err := io.CopyBuffer(dst, lz4Reader, buf)
	if err != nil {
		return 0, fmt.Errorf("chunk %d (%s): decompressing: %w", chunk.index, chunk.desc.Digest, err)
	}
	if err := sw.Flush(); err != nil {
		return 0, fmt.Errorf("chunk %d (%s): flushing disk write: %w", chunk.index, chunk.desc.Digest, err)
	}

	if chunk.uncompressedSize > 0 && written != chunk.uncompressedSize {
		return 0, fmt.Errorf("chunk %d (%s): uncompressed size %d, expected %d", chunk.index, chunk.desc.Digest, written, chunk.uncompressedSize)
	}

	if chunk.expectedDigest != "" {
		got := "sha256:" + hex.EncodeToString(hasher.Sum(nil))
		if got != chunk.expectedDigest {
			return 0, fmt.Errorf("chunk %d (%s): uncompressed digest mismatch: got %s, expected %s", chunk.index, chunk.desc.Digest, got, chunk.expectedDigest)
		}
	} else if verifyCompressed {
		got := hex.EncodeToString(cmpHasher.Sum(nil))
		if got != chunk.desc.Digest.Hex {
			return 0, fmt.Errorf("chunk %d (%s): compressed digest mismatch: got sha256:%s", chunk.index, chunk.desc.Digest, got)
		}
	}

	return written, nil
}

func pullV1(
	ctx context.Context,
	ref name.Reference,
	remoteOpts []remote.Option,
	destDir string,
	configDesc v1.Descriptor,
	nvramDesc *v1.Descriptor,
	diskLayers []v1.Descriptor,
	manifestDiskSize int64,
	opts PullOptions,
) (*PullResult, error) {
	var totalDownload int64 = configDesc.Size
	if nvramDesc != nil {
		totalDownload += nvramDesc.Size
	}
	for _, l := range diskLayers {
		totalDownload += l.Size
	}

	if opts.Progress.OnStart != nil {
		opts.Progress.OnStart(totalDownload, len(diskLayers), 0)
	}

	configBytes, err := fetchBlobBytes(ref, configDesc, remoteOpts, opts.Progress.OnBytes)
	if err != nil {
		return nil, fmt.Errorf("downloading Tart config: %w", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "config.json"), configBytes, 0644); err != nil {
		return nil, fmt.Errorf("writing config.json: %w", err)
	}

	hasNVRAM := false
	if nvramDesc != nil {
		nvramBytes, err := fetchBlobBytes(ref, *nvramDesc, remoteOpts, opts.Progress.OnBytes)
		if err != nil {
			return nil, fmt.Errorf("downloading Tart NVRAM: %w", err)
		}
		if err := os.WriteFile(filepath.Join(destDir, "nvram.bin"), nvramBytes, 0644); err != nil {
			return nil, fmt.Errorf("writing nvram.bin: %w", err)
		}
		hasNVRAM = true
	}

	diskPath := filepath.Join(destDir, "disk.img")
	diskFile, err := os.Create(diskPath)
	if err != nil {
		return nil, fmt.Errorf("creating disk.img: %w", err)
	}
	defer diskFile.Close()

	// Legacy disk.v1 layers form a single continuous Apple LZ4 stream.
	streamReader := &multiLayerReader{
		ctx:        ctx,
		ref:        ref,
		remoteOpts: remoteOpts,
		layers:     diskLayers,
		onBytes:    opts.Progress.OnBytes,
	}
	defer streamReader.Close()

	sw := sparse.NewOffsetWriter(diskFile, 0)
	buf := make([]byte, 256*1024)
	written, err := io.CopyBuffer(sw, applelz4.NewReader(streamReader), buf)
	if err != nil {
		return nil, fmt.Errorf("decompressing disk.v1 stream: %w", err)
	}
	if err := sw.Flush(); err != nil {
		return nil, fmt.Errorf("flushing disk.img: %w", err)
	}

	totalDiskSize := manifestDiskSize
	if totalDiskSize == 0 {
		totalDiskSize = written
	}
	if err := diskFile.Truncate(totalDiskSize); err != nil {
		return nil, fmt.Errorf("setting final disk.img size: %w", err)
	}
	if err := diskFile.Close(); err != nil {
		return nil, fmt.Errorf("closing disk.img: %w", err)
	}

	return &PullResult{
		ConfigJSON:      configBytes,
		DiskSizeBytes:   totalDiskSize,
		HasNVRAM:        hasNVRAM,
		TotalDiskChunks: len(diskLayers),
	}, nil
}

func fetchBlobBytes(ref name.Reference, desc v1.Descriptor, remoteOpts []remote.Option, onBytes func(int64)) ([]byte, error) {
	layer, err := remote.Layer(ref.Context().Digest(desc.Digest.String()), remoteOpts...)
	if err != nil {
		return nil, err
	}
	rc, err := layer.Compressed()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	var r io.Reader = rc
	if onBytes != nil {
		r = &countingReader{r: rc, onRead: onBytes}
	}

	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}

	if desc.Digest.Algorithm == "sha256" && desc.Digest.Hex != "" {
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if got != desc.Digest.Hex {
			return nil, fmt.Errorf("digest mismatch for %s: got sha256:%s", desc.Digest, got)
		}
	}
	return data, nil
}

func sha256OfZeros(size int64) string {
	h := sha256.New()
	zeros := make([]byte, 1024*1024)
	remaining := size
	for remaining > 0 {
		n := int64(len(zeros))
		if remaining < n {
			n = remaining
		}
		_, _ = h.Write(zeros[:n])
		remaining -= n
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

type countingReader struct {
	r      io.Reader
	onRead func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && c.onRead != nil {
		c.onRead(int64(n))
	}
	return n, err
}

// multiLayerReader streams a sequence of OCI blobs one by one on demand.
type multiLayerReader struct {
	ctx        context.Context
	ref        name.Reference
	remoteOpts []remote.Option
	layers     []v1.Descriptor
	onBytes    func(int64)
	idx        int
	current    io.ReadCloser
}

func (m *multiLayerReader) Read(p []byte) (int, error) {
	for {
		if m.current == nil {
			if m.idx >= len(m.layers) {
				return 0, io.EOF
			}
			if err := m.ctx.Err(); err != nil {
				return 0, err
			}
			desc := m.layers[m.idx]
			m.idx++
			layer, err := remote.Layer(m.ref.Context().Digest(desc.Digest.String()), m.remoteOpts...)
			if err != nil {
				return 0, err
			}
			rc, err := layer.Compressed()
			if err != nil {
				return 0, err
			}
			m.current = rc
		}

		n, err := m.current.Read(p)
		if n > 0 && m.onBytes != nil {
			m.onBytes(int64(n))
		}
		if errors.Is(err, io.EOF) {
			_ = m.current.Close()
			m.current = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (m *multiLayerReader) Close() error {
	if m.current != nil {
		err := m.current.Close()
		m.current = nil
		return err
	}
	return nil
}
