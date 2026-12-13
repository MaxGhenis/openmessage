package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maxghenis/openmessage/internal/messaging"
	"golang.org/x/sync/singleflight"
)

// VideoCompatMode controls how /api/media/ ensures browser-playable video.
type VideoCompatMode string

const (
	// VideoCompatNone serves the original attachment bytes unmodified.
	VideoCompatNone VideoCompatMode = ""
	// VideoCompatAuto transcodes codecs/containers that commonly lack browser
	// support (such as HEVC/H.265 or QuickTime .mov) to H.264/AAC MP4 when
	// ffmpeg is available, and falls back to the original bytes otherwise.
	VideoCompatAuto VideoCompatMode = "auto"
	// VideoCompatH264 requires an 8-bit H.264/AAC MP4 compatible with all modern
	// browsers, returning ErrVideoTranscoderUnavailable when ffmpeg is missing.
	VideoCompatH264 VideoCompatMode = "h264"
)

// ParseVideoCompatMode parses a compat query parameter value.
func ParseVideoCompatMode(raw string) VideoCompatMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto", "web":
		return VideoCompatAuto
	case "h264":
		return VideoCompatH264
	default:
		return VideoCompatNone
	}
}

var (
	// ErrVideoTranscoderUnavailable indicates no usable ffmpeg+libx264 binary
	// is available on the host.
	ErrVideoTranscoderUnavailable = errors.New("video transcoder (ffmpeg with libx264) unavailable")
	// ErrNoVideoStream indicates the payload has no decodable video track.
	ErrNoVideoStream = errors.New("attachment does not contain a video stream")
	// ErrVideoTranscodeFailed indicates probing or ffmpeg transcoding failed.
	ErrVideoTranscodeFailed = errors.New("video transcode failed")
	// ErrVideoTranscodeBusy indicates transcode or legacy download capacity is saturated.
	ErrVideoTranscodeBusy = errors.New("video transcoder queue is busy")
	// ErrInsufficientCacheSpace indicates the cache volume lacks the required free-space margin.
	ErrInsufficientCacheSpace = errors.New("insufficient storage space in video compatibility cache")
)

const (
	defaultVideoCompatMaxBytes     = 512 << 20
	defaultVideoCompatMaxEntries   = 128
	defaultVideoCompatMaxRefs      = 512
	defaultVideoCompatMaxPass      = 1024
	defaultMaxOutputBytes          = 128 << 20
	defaultMinCacheFreeBytes       = 256 << 20
	freeSpaceWriteChunk            = 256 << 10
	maxFreeSpaceGrowthRetries      = 8
	maxConcurrentVideoTranscodes   = 2
	maxQueuedVideoJobs             = 8
	maxConcurrentLegacyFetches     = 4
	maxQueuedLegacyFetches         = 16
	maxConcurrentBufferedResponses = 4
	maxQueuedBufferedResponses     = 16
	workerWaitTimeout              = 15 * time.Second
	videoProbeTimeout              = 15 * time.Second
	videoTranscodeTimeout          = 120 * time.Second
	maxProbeStdoutBytes            = 256 << 10
	maxFFmpegStderrBytes           = 16 << 10
	staleTempAge                   = 10 * time.Minute
	videoCompatDirMode             = 0o700
	videoCompatFileMode            = 0o600
	videoCompatScaleFilter         = "scale=w='min(1920,iw)':h='min(1920,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2,format=yuv420p"
	h264Level41MaxMacroblocks      = 8192
	h264Level41MaxMBPerSec         = 245760
	h264Level41MaxBitrateBPS       = 50_000_000
	h264EncodeMaxBitrateArg        = "25M"
	h264EncodeBufSizeArg           = "50M"
)

var (
	ffmpegVideoCapMu    sync.Mutex
	ffmpegVideoCapGroup singleflight.Group
	ffmpegVideoCapCache = make(map[videoToolCapKey]bool)
)

type videoToolCapKey struct {
	path        string
	size        int64
	modTimeNano int64
}

type limitedBuffer struct {
	buf       bytes.Buffer
	remaining int
}

func newLimitedBuffer(maxBytes int) *limitedBuffer {
	return &limitedBuffer{remaining: maxBytes}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.remaining > 0 {
		chunk := p
		if len(chunk) > b.remaining {
			chunk = chunk[:b.remaining]
		}
		_, _ = b.buf.Write(chunk)
		b.remaining -= len(chunk)
	}
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

// VideoStreamInfo describes the demuxed primary video/audio tracks of a media file.
type VideoStreamInfo struct {
	HasVideo         bool
	HasAudio         bool
	VideoStreamIndex int
	AudioStreamIndex int
	VideoCodec       string
	VideoProfile     string
	VideoLevel       int
	VideoPixFmt      string
	Width            int
	Height           int
	VideoFPS         float64
	VideoBitRate     int64
	AudioCodec       string
	Container        string
	ContainerBrand   string
	Demuxer          string
}

type sharedPinnedHandle struct {
	file    *os.File
	size    int64
	onClose func()
	refs    atomic.Int32
}

// PinnedMediaFile wraps an open cache file descriptor and keeps unlinked cache
// bytes accounted against the cache disk budget until Close is called.
// File is a named field (not embedded) so *os.File's SyscallConn, WriteTo, and
// ReadFrom are not promoted: SectionReader uses ReadAt/pread without advancing
// the kernel FD offset, so net.TCPConn.ReadFrom/sendfile would otherwise read
// from FD offset 0 after http.ServeContent's initial sniffLen read.
type PinnedMediaFile struct {
	File      *os.File
	shared    *sharedPinnedHandle
	reader    io.ReadSeeker
	closeOnce sync.Once
	onClose   func()
}

var _ io.ReadSeekCloser = (*PinnedMediaFile)(nil)

// Read reads from an independent SectionReader view when present so cloned
// handles never contend on the underlying kernel file offset.
func (p *PinnedMediaFile) Read(b []byte) (int, error) {
	if p == nil {
		return 0, os.ErrInvalid
	}
	if p.reader != nil {
		return p.reader.Read(b)
	}
	if p.File == nil {
		return 0, os.ErrInvalid
	}
	return p.File.Read(b)
}

// Seek updates the independent SectionReader offset when present.
func (p *PinnedMediaFile) Seek(offset int64, whence int) (int64, error) {
	if p == nil {
		return 0, os.ErrInvalid
	}
	if p.reader != nil {
		return p.reader.Seek(offset, whence)
	}
	if p.File == nil {
		return 0, os.ErrInvalid
	}
	return p.File.Seek(offset, whence)
}

// Clone returns an independent readable/seekable handle sharing the same open
// pinned cache descriptor without reopening by path.
func (p *PinnedMediaFile) Clone() (*PinnedMediaFile, bool) {
	if p == nil || p.shared == nil || p.shared.file == nil {
		return nil, false
	}
	for {
		cur := p.shared.refs.Load()
		if cur <= 0 {
			return nil, false
		}
		if p.shared.refs.CompareAndSwap(cur, cur+1) {
			return &PinnedMediaFile{
				File:   p.shared.file,
				shared: p.shared,
				reader: io.NewSectionReader(p.shared.file, 0, p.shared.size),
			}, true
		}
	}
}

// Close closes the underlying file descriptor and releases its cache pin
// reservation once the final shared handle closes.
func (p *PinnedMediaFile) Close() error {
	if p == nil {
		return nil
	}
	var err error
	p.closeOnce.Do(func() {
		if p.shared != nil {
			if p.shared.refs.Add(-1) == 0 {
				if p.shared.file != nil {
					err = p.shared.file.Close()
				}
				if p.shared.onClose != nil {
					p.shared.onClose()
				}
			}
			return
		}
		if p.File != nil {
			err = p.File.Close()
		}
		if p.onClose != nil {
			p.onClose()
		}
	})
	return err
}

// VideoCompatResult describes the outcome of resolving a video for playback.
// When File is non-nil, the caller owns it and must Close it after serving.
type VideoCompatResult struct {
	Passthrough       bool
	TransientFallback bool
	SourceHash        string
	SourceMIME        string
	File              *PinnedMediaFile
	FilePath          string
	ETag              string
	Size              int64
	MIME              string
}

// VideoCompatLegacyResolved caches legacy v1 source resolution results in memory.
type VideoCompatLegacyResolved struct {
	Passthrough       bool
	TransientFallback bool
	SourceHash        string
	SourceMIME        string
	ETag              string
	Size              int64
	RawData           []byte
	MIME              string
	HoldPin           *PinnedMediaFile
	cloneHoldPin      func() (*PinnedMediaFile, bool)
}

// CloneHoldPin returns an independent pinned handle duplicated from the
// in-flight worker's held descriptor without reopening by path.
func (r VideoCompatLegacyResolved) CloneHoldPin() (*PinnedMediaFile, bool) {
	if r.cloneHoldPin != nil {
		return r.cloneHoldPin()
	}
	if r.HoldPin != nil {
		return r.HoldPin.Clone()
	}
	return nil, false
}

type videoCompatRefEntry struct {
	sourceHash  string
	mime        string
	passthrough bool
}

type activePin struct {
	id            uint64
	baseName      string
	size          int64
	unlinkedGroup *unlinkedPinGroup
}

type unlinkedPinGroup struct {
	size          int64
	remainingRefs int
}

type legacyRefFlight struct {
	done     chan struct{}
	res      VideoCompatLegacyResolved
	err      error
	finished bool
	waiters  int
}

type resolveFlight struct {
	done     chan struct{}
	res      VideoCompatResult
	err      error
	finished bool
	waiters  int
}

type inFlightOutputSpace struct {
	path     string
	reserved int64
}

// VideoCompatCache probes and transcodes incompatible video payloads into a
// bounded, private on-disk cache of faststart H.264/AAC MP4 files.
type VideoCompatCache struct {
	dir              string
	maxBytes         int64
	maxEntries       int
	maxInputBytes    int64
	maxOutputBytes   int64
	minFreeBytes     int64
	availableSpaceFn func(string) (uint64, error)

	initOnce  sync.Once
	initErr   error
	cleanOnce sync.Once

	resolveMu      sync.Mutex
	resolveFlights map[string]*resolveFlight
	refMu          sync.Mutex
	refFlights     map[string]*legacyRefFlight

	sem         chan struct{}
	queuedJobs  atomic.Int32
	fetchSem    chan struct{}
	queuedFetch atomic.Int32
	respSem     chan struct{}
	queuedResp  atomic.Int32

	pruneMu               sync.Mutex
	mu                    sync.RWMutex
	spaceMu               sync.RWMutex
	pendingMu             sync.Mutex
	pendingFreeSpaceBytes int64
	inFlightOutputSpaces  map[uint64]*inFlightOutputSpace
	nextOutputSpaceID     uint64

	passthrough          map[string]struct{}
	hashETags            map[string]string
	variantFiles         map[string]string
	refIndex             map[string]videoCompatRefEntry
	nextPinID            uint64
	linkedPins           map[string]map[uint64]*activePin
	unlinkedPinnedBytes  int64
	reservedStagingBytes int64
}

// NewVideoCompatCache constructs a cache rooted at dir. When dir is empty, a
// private temporary directory is created lazily on first transcode.
func NewVideoCompatCache(dir string) *VideoCompatCache {
	maxIn := messaging.DefaultMaxMediaBytes
	maxOut := int64(defaultMaxOutputBytes)
	if maxIn > 0 && maxIn < maxOut {
		maxOut = maxIn
	}
	return &VideoCompatCache{
		dir:              strings.TrimSpace(dir),
		maxBytes:         defaultVideoCompatMaxBytes,
		maxEntries:       defaultVideoCompatMaxEntries,
		maxInputBytes:    maxIn,
		maxOutputBytes:   maxOut,
		minFreeBytes:     defaultMinCacheFreeBytes,
		availableSpaceFn: cacheAvailableBytes,
		sem:              make(chan struct{}, maxConcurrentVideoTranscodes),
		fetchSem:         make(chan struct{}, maxConcurrentLegacyFetches),
		respSem:          make(chan struct{}, maxConcurrentBufferedResponses),
		resolveFlights:   make(map[string]*resolveFlight),
		passthrough:      make(map[string]struct{}),
		hashETags:        make(map[string]string),
		variantFiles:     make(map[string]string),
		refIndex:         make(map[string]videoCompatRefEntry),
		linkedPins:       make(map[string]map[uint64]*activePin),
	}
}

// MaxCacheBytes returns the configured total disk cache budget.
func (c *VideoCompatCache) MaxCacheBytes() int64 {
	if c == nil || c.maxBytes <= 0 {
		return defaultVideoCompatMaxBytes
	}
	return c.maxBytes
}

// MaxInputBytes returns the configured source byte cap for transcoding and
// legacy compatibility caching.
func (c *VideoCompatCache) MaxInputBytes() int64 {
	if c == nil || c.maxInputBytes <= 0 {
		return messaging.DefaultMaxMediaBytes
	}
	return c.maxInputBytes
}

// SetMaxInputBytesForTest overrides the input size cap in unit tests.
func (c *VideoCompatCache) SetMaxInputBytesForTest(n int64) {
	if c != nil && n > 0 {
		c.maxInputBytes = n
	}
}

// SetMaxCacheBytesForTest overrides the total disk budget in unit tests.
func (c *VideoCompatCache) SetMaxCacheBytesForTest(n int64) {
	if c != nil && n > 0 {
		c.maxBytes = n
	}
}

// SetMaxOutputBytesForTest overrides the output size cap in unit tests.
func (c *VideoCompatCache) SetMaxOutputBytesForTest(n int64) {
	if c != nil && n > 0 {
		c.maxOutputBytes = n
	}
}

// SetFreeSpaceCheckForTest overrides the cache volume free-space margin and
// stat function in unit tests.
func (c *VideoCompatCache) SetFreeSpaceCheckForTest(minFree int64, fn func(string) (uint64, error)) {
	if c == nil {
		return
	}
	c.minFreeBytes = minFree
	if fn != nil {
		c.availableSpaceFn = fn
	}
}

var (
	beforeFreeSpaceWriteHook     func(pending int64)
	afterFreeSpaceChunkWriteHook func()
	beforeResolveCallerOpenHook  func()
	afterTranscodePublishHook    func()
	fileAllocatedBytesFn         = fileAllocatedBytes
)

type outputSpaceSnapshot struct {
	path string
	size int64
}

func (c *VideoCompatCache) checkCacheFreeMarginWithNeedLocked(dir string, pendingWrite int64) (bool, uint64) {
	if c == nil || c.minFreeBytes <= 0 || c.availableSpaceFn == nil {
		return true, 0
	}
	for attempt := 0; attempt <= maxFreeSpaceGrowthRetries; attempt++ {
		c.pendingMu.Lock()
		pendingTotal := c.pendingFreeSpaceBytes
		c.pendingMu.Unlock()

		var snapshots []outputSpaceSnapshot
		overflow := false
		for _, entry := range c.inFlightOutputSpaces {
			if entry == nil || entry.reserved <= 0 {
				continue
			}
			rem := entry.reserved
			var observedSize int64
			if entry.path != "" {
				if info, err := os.Stat(entry.path); err == nil {
					if sz := info.Size(); sz > 0 {
						observedSize = sz
						rem -= sz
					}
					if rem < 0 {
						rem = 0
					}
				}
			}
			if rem > 0 {
				if pendingTotal > math.MaxInt64-rem {
					overflow = true
					break
				}
				pendingTotal += rem
				if entry.path != "" {
					snapshots = append(snapshots, outputSpaceSnapshot{
						path: entry.path,
						size: observedSize,
					})
				}
			}
		}
		if overflow {
			return false, math.MaxUint64
		}
		if pendingWrite > 0 {
			if pendingTotal > math.MaxInt64-pendingWrite {
				return false, math.MaxUint64
			}
			pendingTotal += pendingWrite
		}
		// Stat in-flight output files before checking available space so any bytes
		// written between the two calls reduce avail conservatively. If the check
		// fails because an output file grew in that gap, re-stat and retry.
		avail, err := c.availableSpaceFn(dir)
		if err != nil {
			return true, 0
		}
		margin := uint64(c.minFreeBytes)
		if pendingTotal > 0 {
			need := uint64(pendingTotal)
			if margin > math.MaxUint64-need {
				return false, math.MaxUint64
			}
			margin += need
		}
		if avail >= margin {
			return true, 0
		}
		if attempt < maxFreeSpaceGrowthRetries && len(snapshots) > 0 {
			grew := false
			for _, snap := range snapshots {
				if info, err := os.Stat(snap.path); err == nil && info.Size() > snap.size {
					grew = true
					break
				}
			}
			if grew {
				continue
			}
		}
		return false, margin - avail
	}
	return false, math.MaxUint64
}

func (c *VideoCompatCache) ensureCacheFreeMarginLocked(dir string, pendingWrite int64) bool {
	if c == nil || c.minFreeBytes <= 0 || c.availableSpaceFn == nil {
		return true
	}
	ok, shortfall := c.checkCacheFreeMarginWithNeedLocked(dir, pendingWrite)
	if ok {
		return true
	}
	if shortfall == math.MaxUint64 {
		return false
	}

	// Take pruneMu once after spaceMu, sweep stale crash-leftover temp files,
	// and always recheck free space in case a concurrent prune already freed enough.
	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()
	sweepStaleTempFiles(dir, staleTempAge)
	ok, shortfall = c.checkCacheFreeMarginWithNeedLocked(dir, pendingWrite)
	if ok {
		return true
	}
	if shortfall == math.MaxUint64 {
		return false
	}

	// Evict idle unpinned entries oldest-first only when doing so can actually
	// free enough space for this write; otherwise leave warm entries intact.
	for shortfall > 0 {
		files, _ := c.scanDiskUsage(dir)
		if len(files) == 0 {
			return false
		}
		c.mu.RLock()
		var unpinned []cacheDiskFile
		var reclaimable uint64
		for _, f := range files {
			reclaimBytes := max(f.size, f.allocSize)
			if len(c.linkedPins[f.name]) == 0 && reclaimBytes > 0 {
				unpinned = append(unpinned, f)
				if uint64(reclaimBytes) > math.MaxUint64-reclaimable {
					reclaimable = math.MaxUint64
				} else {
					reclaimable += uint64(reclaimBytes)
				}
			}
		}
		c.mu.RUnlock()
		if len(unpinned) == 0 || reclaimable < shortfall {
			return false
		}
		sort.SliceStable(unpinned, func(i, j int) bool {
			return unpinned[i].modTime.Before(unpinned[j].modTime)
		})
		var freed uint64
		remainingReclaimable := reclaimable
		evictedAny := false
		for _, f := range unpinned {
			if freed >= shortfall {
				break
			}
			if remainingReclaimable < math.MaxUint64 && freed+remainingReclaimable < shortfall {
				break
			}
			removed, _ := c.removeCacheEntryWithPinCheck(dir, f.name, f.size, false)
			reclaimBytes := max(f.size, f.allocSize)
			if remainingReclaimable < math.MaxUint64 && reclaimBytes > 0 {
				if uint64(reclaimBytes) >= remainingReclaimable {
					remainingReclaimable = 0
				} else {
					remainingReclaimable -= uint64(reclaimBytes)
				}
			}
			if removed {
				evictedAny = true
				if reclaimBytes > 0 {
					freed += uint64(reclaimBytes)
				}
			}
		}
		if !evictedAny {
			return false
		}
		ok, shortfall = c.checkCacheFreeMarginWithNeedLocked(dir, pendingWrite)
		if ok {
			return true
		}
		if shortfall == math.MaxUint64 {
			return false
		}
	}
	return true
}

func (c *VideoCompatCache) reserveCacheFreeMargin(dir string, pendingWrite int64) (int64, bool) {
	if c == nil || c.minFreeBytes <= 0 || c.availableSpaceFn == nil {
		return 0, true
	}
	c.spaceMu.Lock()
	defer c.spaceMu.Unlock()
	if !c.ensureCacheFreeMarginLocked(dir, pendingWrite) {
		return 0, false
	}
	if pendingWrite > 0 {
		c.pendingMu.Lock()
		c.pendingFreeSpaceBytes += pendingWrite
		c.pendingMu.Unlock()
		return pendingWrite, true
	}
	return 0, true
}

func (c *VideoCompatCache) reserveOutputCacheFreeMargin(dir string, pendingOutput int64) (uint64, int64, bool) {
	if c == nil || c.minFreeBytes <= 0 || c.availableSpaceFn == nil || pendingOutput <= 0 {
		return 0, 0, true
	}
	c.spaceMu.Lock()
	defer c.spaceMu.Unlock()
	if !c.ensureCacheFreeMarginLocked(dir, pendingOutput) {
		return 0, 0, false
	}
	if c.inFlightOutputSpaces == nil {
		c.inFlightOutputSpaces = make(map[uint64]*inFlightOutputSpace)
	}
	c.nextOutputSpaceID++
	id := c.nextOutputSpaceID
	c.inFlightOutputSpaces[id] = &inFlightOutputSpace{reserved: pendingOutput}
	return id, pendingOutput, true
}

func (c *VideoCompatCache) setOutputCacheFreeMarginPath(id uint64, path string) {
	if c == nil || id == 0 {
		return
	}
	c.spaceMu.Lock()
	if entry := c.inFlightOutputSpaces[id]; entry != nil {
		entry.path = path
	}
	c.spaceMu.Unlock()
}

func (c *VideoCompatCache) releaseOutputCacheFreeMargin(id uint64) {
	if c == nil || id == 0 {
		return
	}
	c.spaceMu.Lock()
	delete(c.inFlightOutputSpaces, id)
	c.spaceMu.Unlock()
}

func (c *VideoCompatCache) releaseCacheFreeMargin(reserved int64) {
	if c == nil || reserved <= 0 {
		return
	}
	c.pendingMu.Lock()
	c.pendingFreeSpaceBytes -= reserved
	if c.pendingFreeSpaceBytes < 0 {
		c.pendingFreeSpaceBytes = 0
	}
	c.pendingMu.Unlock()
}

func compatFreeSpaceShortfall(mode VideoCompatMode) (VideoCompatResult, error) {
	if mode == VideoCompatAuto {
		return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
	}
	return VideoCompatResult{}, ErrInsufficientCacheSpace
}

func (c *VideoCompatCache) writeChunkedReleasingFreeSpace(w io.Writer, data []byte, reservedSpace *int64) (int64, error) {
	var total int64
	for len(data) > 0 {
		chunk := data
		if len(chunk) > freeSpaceWriteChunk {
			chunk = chunk[:freeSpaceWriteChunk]
		}
		if c != nil {
			c.spaceMu.RLock()
		}
		n, err := w.Write(chunk)
		if n > 0 {
			total += int64(n)
			if reservedSpace != nil && *reservedSpace > 0 {
				release := min(int64(n), *reservedSpace)
				c.releaseCacheFreeMargin(release)
				*reservedSpace -= release
			}
		}
		if c != nil {
			c.spaceMu.RUnlock()
		}
		if err != nil {
			return total, err
		}
		if n != len(chunk) {
			return total, io.ErrShortWrite
		}
		data = data[n:]
		if len(data) > 0 && afterFreeSpaceChunkWriteHook != nil {
			afterFreeSpaceChunkWriteHook()
		}
	}
	return total, nil
}

func (c *VideoCompatCache) copyReaderReleasingFreeSpace(
	ctx context.Context,
	dst io.Writer,
	src io.Reader,
	cacheDir string,
	remainingCap int64,
	reservedSpace *int64,
) (int64, error) {
	buf := make([]byte, freeSpaceWriteChunk)
	var copied int64
	for {
		if err := ctx.Err(); err != nil {
			return copied, err
		}
		maxRead := (remainingCap - copied) + 1
		if maxRead > int64(len(buf)) {
			maxRead = int64(len(buf))
		}
		nr, rErr := src.Read(buf[:maxRead])
		if nr > 0 {
			if copied+int64(nr) > remainingCap {
				return copied + int64(nr), ErrTooLarge
			}
			if int64(nr) > *reservedSpace {
				need := int64(nr) - *reservedSpace
				chunkSpace, ok := c.reserveCacheFreeMargin(cacheDir, need)
				if !ok {
					return copied, ErrInsufficientCacheSpace
				}
				*reservedSpace += chunkSpace
				if beforeFreeSpaceWriteHook != nil {
					beforeFreeSpaceWriteHook(*reservedSpace)
				}
			}
			nw, wErr := c.writeChunkedReleasingFreeSpace(dst, buf[:nr], reservedSpace)
			copied += nw
			if wErr != nil {
				return copied, wErr
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return copied, nil
			}
			return copied, rErr
		}
	}
}

// HasVideoTranscoder reports whether ffmpeg with libx264 encoding is available.
func HasVideoTranscoder() bool {
	path, err := findVideoFFmpegBinary()
	if err != nil {
		return false
	}
	return videoFFmpegSupportsLibx264(path)
}

func isExecutableRegularFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func findVideoFFmpegBinary() (string, error) {
	if override := strings.TrimSpace(os.Getenv("OPENMESSAGE_FFMPEG_PATH")); override != "" {
		if isExecutableRegularFile(override) {
			return override, nil
		}
		return "", fmt.Errorf("%w: OPENMESSAGE_FFMPEG_PATH %q is not an executable file", ErrVideoTranscoderUnavailable, override)
	}
	if exePath, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(exePath), "ffmpeg")
		if isExecutableRegularFile(sibling) {
			return sibling, nil
		}
	}
	if path, err := exec.LookPath("ffmpeg"); err == nil {
		return path, nil
	}
	if runtime.GOOS == "darwin" {
		for _, candidate := range []string{"/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg"} {
			if isExecutableRegularFile(candidate) {
				return candidate, nil
			}
		}
	}
	return "", fmt.Errorf("%w: ffmpeg executable not found on PATH", ErrVideoTranscoderUnavailable)
}

func findVideoFFprobeBinary(ffmpegPath string) string {
	if override := strings.TrimSpace(os.Getenv("OPENMESSAGE_FFPROBE_PATH")); override != "" {
		if isExecutableRegularFile(override) {
			return override
		}
		return ""
	}
	if ffmpegPath != "" {
		sibling := filepath.Join(filepath.Dir(ffmpegPath), "ffprobe")
		if isExecutableRegularFile(sibling) {
			return sibling
		}
	}
	if exePath, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(exePath), "ffprobe")
		if isExecutableRegularFile(sibling) {
			return sibling
		}
	}
	if path, err := exec.LookPath("ffprobe"); err == nil {
		return path
	}
	if runtime.GOOS == "darwin" {
		for _, candidate := range []string{"/opt/homebrew/bin/ffprobe", "/usr/local/bin/ffprobe"} {
			if isExecutableRegularFile(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func videoFFmpegSupportsLibx264(ffmpegPath string) bool {
	info, err := os.Stat(ffmpegPath)
	if err != nil || info.IsDir() {
		return false
	}
	key := videoToolCapKey{
		path:        ffmpegPath,
		size:        info.Size(),
		modTimeNano: info.ModTime().UnixNano(),
	}
	ffmpegVideoCapMu.Lock()
	if cached, ok := ffmpegVideoCapCache[key]; ok {
		ffmpegVideoCapMu.Unlock()
		return cached
	}
	ffmpegVideoCapMu.Unlock()

	sfKey := fmt.Sprintf("%s:%d:%d", key.path, key.size, key.modTimeNano)
	v, err, _ := ffmpegVideoCapGroup.Do(sfKey, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-encoders")
		outBuf := newLimitedBuffer(maxProbeStdoutBytes)
		cmd.Stdout = outBuf
		if runErr := cmd.Run(); runErr != nil {
			// Do not cache transient failures/timeouts as permanently unsupported.
			return false, runErr
		}
		supported := false
		for _, line := range strings.Split(outBuf.String(), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[1] == "libx264" {
				supported = true
				break
			}
		}
		ffmpegVideoCapMu.Lock()
		ffmpegVideoCapCache[key] = supported
		ffmpegVideoCapMu.Unlock()
		return supported, nil
	})
	if err != nil {
		return false
	}
	supported, _ := v.(bool)
	return supported
}

func findVideoTranscoder() (ffmpegPath, ffprobePath string, err error) {
	ffmpegPath, err = findVideoFFmpegBinary()
	if err != nil {
		return "", "", err
	}
	if !videoFFmpegSupportsLibx264(ffmpegPath) {
		return "", "", fmt.Errorf("%w: %s lacks libx264 encoder support", ErrVideoTranscoderUnavailable, ffmpegPath)
	}
	return ffmpegPath, findVideoFFprobeBinary(ffmpegPath), nil
}

// SniffBinaryVideoDemuxer validates that header matches a known self-contained
// binary video container and returns its explicit FFmpeg demuxer name. Text
// playlists (e.g. #EXTM3U, ffconcat) and unknown formats are rejected before any
// subprocess is spawned.
func SniffBinaryVideoDemuxer(header []byte) (string, bool) {
	demuxer, _, _, ok := InspectBinaryVideoContainer(header)
	return demuxer, ok
}

// InspectBinaryVideoContainer validates header as a self-contained binary video
// container and extracts its FFmpeg demuxer, concrete container ("mp4", "mov",
// "webm", "matroska", ...), and ISO major brand when applicable.
func InspectBinaryVideoContainer(header []byte) (demuxer, container, brand string, ok bool) {
	if len(header) >= 12 {
		if bytes.Equal(header[4:8], []byte("ftyp")) {
			boxSize := binary.BigEndian.Uint32(header[:4])
			if boxSize >= 12 && isPrintableASCII(header[8:12]) {
				brand = strings.ToLower(string(header[8:12]))
				if brand == "qt  " {
					container = "mov"
				} else if isMP4Brand(brand) {
					container = "mp4"
				} else if strings.HasPrefix(brand, "3g") {
					container = "3gp"
				} else {
					container = "mov"
				}
				return "mov,mp4,m4a,3gp,3g2,mj2", container, brand, true
			}
		}
		// Classic QuickTime MOV files without an initial ftyp atom begin with a
		// 32-bit big-endian size and a known top-level atom tag (even when mdat/moov
		// exceeds 64 KiB). Reject text/playlists safely.
		if isClassicQuickTimeHeader(header) {
			return "mov,mp4,m4a,3gp,3g2,mj2", "mov", "qt  ", true
		}
	}
	// Matroska / WebM EBML header
	if len(header) >= 4 && bytes.Equal(header[:4], []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		docType := inspectEBMLDocType(header)
		if docType == "webm" {
			container = "webm"
		} else if docType != "" {
			container = docType
		} else {
			container = "matroska"
		}
		return "matroska,webm", container, "", true
	}
	// RIFF AVI
	if len(header) >= 12 && bytes.Equal(header[0:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("AVI ")) {
		return "avi", "avi", "", true
	}
	// Ogg
	if len(header) >= 4 && bytes.Equal(header[:4], []byte("OggS")) {
		return "ogg", "ogg", "", true
	}
	// ASF / WMV GUID
	if len(header) >= 16 && bytes.Equal(header[:16], []byte{
		0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11,
		0xa6, 0xd9, 0x00, 0xaa, 0x00, 0x62, 0xce, 0x6c,
	}) {
		return "asf", "asf", "", true
	}
	// FLV
	if len(header) >= 4 && bytes.Equal(header[:4], []byte{'F', 'L', 'V', 0x01}) {
		return "flv", "flv", "", true
	}
	return "", "", "", false
}

func isClassicQuickTimeHeader(header []byte) bool {
	if len(header) < 8 {
		return false
	}
	boxSize := binary.BigEndian.Uint32(header[:4])
	tag := string(header[4:8])
	switch tag {
	case "wide", "moov", "mdat", "free", "skip", "pnot":
	default:
		return false
	}
	if boxSize != 1 && (boxSize < 8 || boxSize > (1<<31)) {
		return false
	}
	if boxSize == 1 && len(header) < 16 {
		return false
	}
	// Any real big-endian atom size under 536 MiB begins with byte < 0x20 (non-ASCII),
	// or a valid QuickTime structure carries a binary/child atom rather than plain text.
	if header[0] < 0x20 {
		return true
	}
	if tag == "moov" && len(header) >= 16 && isPrintableASCII(header[12:16]) {
		childSize := binary.BigEndian.Uint32(header[8:12])
		if childSize >= 8 {
			return true
		}
	}
	return hasControlOrNonASCII(header[:min(len(header), 64)])
}

func hasControlOrNonASCII(b []byte) bool {
	for _, c := range b {
		if (c < 0x20 && c != '\t' && c != '\n' && c != '\r') || c >= 0x7f {
			return true
		}
	}
	return false
}

func inspectEBMLDocType(header []byte) string {
	// Search within the leading EBML header for element ID 0x42 0x82 (DocType).
	limit := min(len(header), 256)
	for i := 4; i+3 < limit; i++ {
		if header[i] != 0x42 || header[i+1] != 0x82 {
			continue
		}
		vint := header[i+2]
		if vint&0x80 == 0 {
			continue
		}
		strLen := int(vint & 0x7f)
		if strLen <= 0 || strLen > 32 || i+3+strLen > len(header) {
			continue
		}
		raw := strings.TrimRight(string(header[i+3:i+3+strLen]), "\x00")
		if isPrintableASCII([]byte(raw)) {
			return strings.ToLower(strings.TrimSpace(raw))
		}
	}
	return ""
}

func isMP4Brand(brand string) bool {
	switch strings.ToLower(strings.TrimSpace(brand)) {
	case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "mp41", "mp42", "avc1", "m4v", "m4v ", "dash":
		return true
	default:
		return false
	}
}

func isPrintableASCII(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

func demuxerInputFlags(demuxer string) []string {
	flags := []string{"-protocol_whitelist", "file", "-f", demuxer}
	if demuxer == "mov,mp4,m4a,3gp,3g2,mj2" {
		flags = append(flags, "-enable_drefs", "0")
	}
	return flags
}

type ffprobeJSONOutput struct {
	Streams []struct {
		Index        int    `json:"index"`
		CodecType    string `json:"codec_type"`
		CodecName    string `json:"codec_name"`
		Profile      string `json:"profile"`
		Level        int    `json:"level"`
		PixFmt       string `json:"pix_fmt"`
		Width        int    `json:"width"`
		Height       int    `json:"height"`
		AvgFrameRate string `json:"avg_frame_rate"`
		RFrameRate   string `json:"r_frame_rate"`
		BitRate      string `json:"bit_rate"`
		Disposition  struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Format struct {
		FormatName string            `json:"format_name"`
		BitRate    string            `json:"bit_rate"`
		Tags       map[string]string `json:"tags"`
	} `json:"format"`
}

func parseFFprobeRate(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if numStr, denStr, ok := strings.Cut(raw, "/"); ok {
		num, err1 := strconv.ParseFloat(strings.TrimSpace(numStr), 64)
		den, err2 := strconv.ParseFloat(strings.TrimSpace(denStr), 64)
		if err1 != nil || err2 != nil || den <= 0 || num <= 0 {
			return 0
		}
		return num / den
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func inspectFileBinaryContainer(inputPath string) (actualContainer, brand string) {
	f, err := os.Open(inputPath)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", ""
	}
	_, actualContainer, brand, ok := InspectBinaryVideoContainer(buf[:n])
	if !ok {
		return "", ""
	}
	return actualContainer, brand
}

func probeVideoFile(ctx context.Context, ffprobePath, ffmpegPath, demuxer, inputPath string) (VideoStreamInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, videoProbeTimeout)
	defer cancel()

	actualContainer, sniffBrand := inspectFileBinaryContainer(inputPath)

	if ffprobePath != "" {
		args := []string{"-v", "quiet"}
		args = append(args, demuxerInputFlags(demuxer)...)
		args = append(args, "-print_format", "json", "-show_streams", "-show_format", inputPath)
		cmd := exec.CommandContext(probeCtx, ffprobePath, args...)
		outBuf := newLimitedBuffer(maxProbeStdoutBytes)
		cmd.Stdout = outBuf
		if err := cmd.Run(); err != nil {
			return VideoStreamInfo{}, fmt.Errorf("%w: ffprobe: %v", ErrVideoTranscodeFailed, err)
		}
		var parsed ffprobeJSONOutput
		if err := json.Unmarshal(outBuf.Bytes(), &parsed); err != nil {
			return VideoStreamInfo{}, fmt.Errorf("%w: parse ffprobe output: %v", ErrVideoTranscodeFailed, err)
		}
		container := actualContainer
		if container == "" {
			container = strings.ToLower(strings.TrimSpace(parsed.Format.FormatName))
		}
		brand := sniffBrand
		if tagBrand := strings.ToLower(strings.TrimSpace(parsed.Format.Tags["major_brand"])); tagBrand != "" {
			brand = tagBrand
			if brand == "qt  " {
				container = "mov"
			} else if isMP4Brand(brand) {
				container = "mp4"
			}
		}
		formatBitRate, _ := strconv.ParseInt(strings.TrimSpace(parsed.Format.BitRate), 10, 64)
		info := VideoStreamInfo{
			VideoStreamIndex: -1,
			AudioStreamIndex: -1,
			Container:        container,
			ContainerBrand:   brand,
			Demuxer:          demuxer,
		}
		for _, s := range parsed.Streams {
			switch strings.ToLower(s.CodecType) {
			case "video":
				if s.Disposition.AttachedPic != 0 {
					continue
				}
				if !info.HasVideo {
					fps := max(parseFFprobeRate(s.AvgFrameRate), parseFFprobeRate(s.RFrameRate))
					br, _ := strconv.ParseInt(strings.TrimSpace(s.BitRate), 10, 64)
					if br <= 0 {
						br = formatBitRate
					}
					info.HasVideo = true
					info.VideoStreamIndex = s.Index
					info.VideoCodec = strings.ToLower(strings.TrimSpace(s.CodecName))
					info.VideoProfile = strings.ToLower(strings.TrimSpace(s.Profile))
					info.VideoLevel = s.Level
					info.VideoPixFmt = strings.ToLower(strings.TrimSpace(s.PixFmt))
					info.Width = s.Width
					info.Height = s.Height
					info.VideoFPS = fps
					info.VideoBitRate = br
				}
			case "audio":
				if !info.HasAudio {
					info.HasAudio = true
					info.AudioStreamIndex = s.Index
					info.AudioCodec = strings.ToLower(strings.TrimSpace(s.CodecName))
				}
			}
		}
		return info, nil
	}

	// Fallback when only ffmpeg (without ffprobe) is present.
	args := []string{"-hide_banner"}
	args = append(args, demuxerInputFlags(demuxer)...)
	args = append(args, "-i", inputPath)
	cmd := exec.CommandContext(probeCtx, ffmpegPath, args...)
	errBuf := newLimitedBuffer(maxFFmpegStderrBytes)
	cmd.Stderr = errBuf
	_ = cmd.Run()
	info, err := parseFFmpegInspectOutput(errBuf.String())
	if err != nil {
		return VideoStreamInfo{}, err
	}
	if actualContainer != "" {
		info.Container = actualContainer
	}
	if sniffBrand != "" && info.ContainerBrand == "" {
		info.ContainerBrand = sniffBrand
	}
	if info.ContainerBrand == "qt  " {
		info.Container = "mov"
	} else if isMP4Brand(info.ContainerBrand) {
		info.Container = "mp4"
	}
	info.Demuxer = demuxer
	return info, nil
}

var (
	reFFmpegInput         = regexp.MustCompile(`(?m)^Input #0,\s*([^,]+(?:,[^,\s]+)*),\s*from\b`)
	reFFmpegMajorBrand    = regexp.MustCompile(`(?m)^\s*major_brand\s*:\s*([^\r\n]+)`)
	reFFmpegFormatBitrate = regexp.MustCompile(`bitrate:\s*(\d+)\s*kb/s\b`)
	reFFmpegVideo         = regexp.MustCompile(`^\s*Stream #0:(\d+)[^:]*:\s*Video:\s*([A-Za-z0-9_.-]+)(?:\s*\(([^)]+)\))?[^,]*,\s*([A-Za-z0-9_]+)(?:\s*\([^)]*\))?(?:[^,]*,\s*(\d+)x(\d+))?`)
	reFFmpegVideoFPS      = regexp.MustCompile(`,\s*(\d+(?:\.\d+)?)\s*fps\b`)
	reFFmpegVideoTBR      = regexp.MustCompile(`,\s*(\d+(?:\.\d+)?)\s*tbr\b`)
	reFFmpegStreamBitrate = regexp.MustCompile(`,\s*(\d+)\s*kb/s\b`)
	reFFmpegAudio         = regexp.MustCompile(`^\s*Stream #0:(\d+)[^:]*:\s*Audio:\s*([A-Za-z0-9_.-]+)`)
)

func parseFFmpegInspectOutput(text string) (VideoStreamInfo, error) {
	info := VideoStreamInfo{
		VideoStreamIndex: -1,
		AudioStreamIndex: -1,
	}
	if m := reFFmpegInput.FindStringSubmatch(text); len(m) >= 2 {
		info.Container = strings.ToLower(strings.TrimSpace(m[1]))
	}
	if m := reFFmpegMajorBrand.FindStringSubmatch(text); len(m) >= 2 {
		info.ContainerBrand = strings.ToLower(strings.TrimSpace(m[1]))
		if info.ContainerBrand == "qt  " {
			info.Container = "mov"
		} else if isMP4Brand(info.ContainerBrand) {
			info.Container = "mp4"
		}
	}
	var formatBitrate int64
	if m := reFFmpegFormatBitrate.FindStringSubmatch(text); len(m) >= 2 {
		if kbps, err := strconv.ParseInt(m[1], 10, 64); err == nil && kbps > 0 {
			formatBitrate = kbps * 1000
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if !info.HasVideo {
			if m := reFFmpegVideo.FindStringSubmatch(line); len(m) >= 5 {
				if strings.Contains(strings.ToLower(line), "(attached pic)") {
					continue
				}
				idx, err := strconv.Atoi(m[1])
				if err != nil {
					idx = -1
				}
				info.HasVideo = true
				info.VideoStreamIndex = idx
				info.VideoCodec = strings.ToLower(strings.TrimSpace(m[2]))
				info.VideoProfile = strings.ToLower(strings.TrimSpace(m[3]))
				info.VideoPixFmt = strings.ToLower(strings.TrimSpace(m[4]))
				if len(m) >= 7 && m[5] != "" && m[6] != "" {
					info.Width, _ = strconv.Atoi(m[5])
					info.Height, _ = strconv.Atoi(m[6])
				}
				if fm := reFFmpegVideoFPS.FindStringSubmatch(line); len(fm) >= 2 {
					info.VideoFPS, _ = strconv.ParseFloat(fm[1], 64)
				}
				if tm := reFFmpegVideoTBR.FindStringSubmatch(line); len(tm) >= 2 {
					if tbr, err := strconv.ParseFloat(tm[1], 64); err == nil && tbr > info.VideoFPS {
						info.VideoFPS = tbr
					}
				}
				if bm := reFFmpegStreamBitrate.FindStringSubmatch(line); len(bm) >= 2 {
					if kbps, err := strconv.ParseInt(bm[1], 10, 64); err == nil && kbps > 0 {
						info.VideoBitRate = kbps * 1000
					}
				} else if formatBitrate > 0 {
					info.VideoBitRate = formatBitrate
				}
				continue
			}
		}
		if !info.HasAudio {
			if m := reFFmpegAudio.FindStringSubmatch(line); len(m) >= 3 {
				idx, err := strconv.Atoi(m[1])
				if err != nil {
					idx = -1
				}
				info.HasAudio = true
				info.AudioStreamIndex = idx
				info.AudioCodec = strings.ToLower(strings.TrimSpace(m[2]))
			}
		}
	}
	if !info.HasVideo && !info.HasAudio && info.Container == "" {
		return VideoStreamInfo{}, fmt.Errorf("%w: could not inspect media streams", ErrVideoTranscodeFailed)
	}
	return info, nil
}

func containerHasToken(container, token string) bool {
	for _, part := range strings.Split(container, ",") {
		if strings.TrimSpace(part) == token {
			return true
		}
	}
	return false
}

func is8Bit420PixFmt(pixFmt string) bool {
	return pixFmt == "yuv420p" || pixFmt == "yuvj420p"
}

func isSafeH264Profile(profile string) bool {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "constrained baseline", "baseline", "main", "high":
		return true
	default:
		return false
	}
}

func isSafeH264ForAuto(info VideoStreamInfo) bool {
	if info.VideoCodec != "h264" || !is8Bit420PixFmt(info.VideoPixFmt) {
		return false
	}
	if info.VideoProfile != "" && !isSafeH264Profile(info.VideoProfile) {
		return false
	}
	if info.VideoLevel > 51 {
		return false
	}
	if info.Width > 3840 || info.Height > 3840 {
		return false
	}
	return true
}

func macroblocksForDimensions(width, height int) int {
	if width <= 0 || height <= 0 {
		return 0
	}
	mbW := (width + 15) / 16
	mbH := (height + 15) / 16
	return mbW * mbH
}

func maxLevel41FPS(width, height int) int {
	mbPerFrame := macroblocksForDimensions(width, height)
	if mbPerFrame <= 0 {
		return 30
	}
	maxFPS := h264Level41MaxMBPerSec / mbPerFrame
	if maxFPS < 1 {
		return 1
	}
	if maxFPS > 60 {
		return 60
	}
	return maxFPS
}

func level41TargetDimensions(width, height int) (int, int) {
	if width <= 0 || height <= 0 {
		return 0, 0
	}
	w, h := width, height
	if w > 1920 || h > 1920 {
		if w >= h {
			h = h * 1920 / w
			w = 1920
		} else {
			w = w * 1920 / h
			h = 1920
		}
	}
	w &= ^1
	h &= ^1
	if w < 2 {
		w = 2
	}
	if h < 2 {
		h = 2
	}
	for macroblocksForDimensions(w, h) > h264Level41MaxMacroblocks && (w > 2 || h > 2) {
		w -= 2
		h -= 2
		if w < 2 {
			w = 2
		}
		if h < 2 {
			h = 2
		}
	}
	return w, h
}

func isUniversalH264ForStrict(info VideoStreamInfo) bool {
	if info.VideoCodec != "h264" || !is8Bit420PixFmt(info.VideoPixFmt) {
		return false
	}
	if !isSafeH264Profile(info.VideoProfile) {
		return false
	}
	if info.VideoLevel <= 0 || info.VideoLevel > 41 {
		return false
	}
	if info.Width <= 0 || info.Height <= 0 || info.Width > 1920 || info.Height > 1920 {
		return false
	}
	if info.Width%2 != 0 || info.Height%2 != 0 {
		return false
	}
	mbPerFrame := macroblocksForDimensions(info.Width, info.Height)
	if mbPerFrame <= 0 || mbPerFrame > h264Level41MaxMacroblocks {
		return false
	}
	if info.VideoFPS <= 0 || info.VideoFPS > 60 || info.VideoFPS*float64(mbPerFrame) > float64(h264Level41MaxMBPerSec) {
		return false
	}
	if info.VideoBitRate > h264Level41MaxBitrateBPS {
		return false
	}
	return true
}

func isVerifiedMP4Container(info VideoStreamInfo) bool {
	c := strings.ToLower(strings.TrimSpace(info.Container))
	if c == "mp4" {
		return true
	}
	// Never treat FFprobe's generic "mov,mp4,..." demuxer string as MP4 without an explicit MP4 major brand.
	return containerHasToken(c, "mp4") && isMP4Brand(info.ContainerBrand)
}

func isVerifiedWebMContainer(info VideoStreamInfo) bool {
	return strings.ToLower(strings.TrimSpace(info.Container)) == "webm"
}

// NeedsTranscode determines whether a probed video should be transcoded (or
// remuxed) for the requested compatibility mode.
func NeedsTranscode(mode VideoCompatMode, info VideoStreamInfo, resolvedMIME string) (needs bool, copyVideo bool, copyAudio bool, err error) {
	if !info.HasVideo {
		return false, false, false, ErrNoVideoStream
	}
	normMIME := NormalizeMIME(resolvedMIME)
	isMP4 := isVerifiedMP4Container(info)
	isMOV := strings.ToLower(strings.TrimSpace(info.Container)) == "mov"
	isWebM := isVerifiedWebMContainer(info)

	isMP4AudioSafe := info.AudioCodec == "" || info.AudioCodec == "aac" || info.AudioCodec == "mp3"
	canCopyAudio := (info.AudioCodec == "aac" && isMP4) || info.AudioCodec == "mp3"
	canCopyAudioAuto := (info.AudioCodec == "aac" && (isMP4 || isMOV)) || info.AudioCodec == "mp3"

	switch mode {
	case VideoCompatAuto:
		isH264Auto := isSafeH264ForAuto(info)
		isWebAudioSafe := isMP4AudioSafe ||
			((info.AudioCodec == "opus" || info.AudioCodec == "vorbis" || info.AudioCodec == "flac") && isWebM)
		isWebVideoSafe := isH264Auto ||
			((info.VideoCodec == "vp8" || info.VideoCodec == "vp9" || info.VideoCodec == "av1") &&
				(isWebM || (isMP4 && normMIME == "video/mp4")))
		if isWebVideoSafe && isWebAudioSafe && ((isMP4 && normMIME == "video/mp4") || (isWebM && normMIME == "video/webm")) {
			return false, false, false, nil
		}
		if isH264Auto && isMP4AudioSafe && (isMP4 || isMOV) {
			return true, true, canCopyAudioAuto, nil
		}
		return true, false, canCopyAudioAuto, nil
	case VideoCompatH264:
		if isUniversalH264ForStrict(info) && isMP4AudioSafe && isMP4 && normMIME == "video/mp4" {
			return false, false, false, nil
		}
		if isUniversalH264ForStrict(info) && isMP4AudioSafe && isMP4 {
			return true, true, canCopyAudio, nil
		}
		return true, false, canCopyAudio, nil
	default:
		return false, false, false, nil
	}
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (c *VideoCompatCache) currentDir() string {
	c.mu.RLock()
	dir := c.dir
	c.mu.RUnlock()
	return dir
}

func validateCacheRootDir(abs string) error {
	info, err := os.Lstat(abs)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("video compat cache root %q must be a real directory", abs)
	}
	return os.Chmod(abs, videoCompatDirMode)
}

func (c *VideoCompatCache) ensureDir() (string, error) {
	c.initOnce.Do(func() {
		dir := c.currentDir()
		if dir == "" {
			tmpDir, err := os.MkdirTemp("", "openmessage-video-compat-*")
			if err != nil {
				c.initErr = err
				return
			}
			dir = tmpDir
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			c.initErr = err
			return
		}
		if err := validateCacheRootDir(abs); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if mkErr := os.MkdirAll(abs, videoCompatDirMode); mkErr != nil {
					c.initErr = mkErr
					return
				}
				if chErr := os.Chmod(abs, videoCompatDirMode); chErr != nil {
					c.initErr = chErr
					return
				}
			} else {
				c.initErr = err
				return
			}
		}
		c.mu.Lock()
		c.dir = abs
		c.mu.Unlock()
	})
	if c.initErr != nil {
		return "", c.initErr
	}
	abs := c.currentDir()
	if err := validateCacheRootDir(abs); err != nil {
		return "", err
	}
	c.cleanOnce.Do(func() {
		sweepStaleTempFiles(abs, staleTempAge)
	})
	return abs, nil
}

func (c *VideoCompatCache) ensureStartupCleaned(dir string) {
	if c == nil || dir == "" {
		return
	}
	c.cleanOnce.Do(func() {
		sweepStaleTempFiles(dir, staleTempAge)
	})
}

func sweepStaleTempFiles(cacheDir string, maxAge time.Duration) int64 {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return 0
	}
	var removedBytes int64
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".compat-") || !strings.HasSuffix(name, ".tmp") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if os.Remove(filepath.Join(cacheDir, name)) == nil && info.Size() > 0 {
				removedBytes += info.Size()
			}
		}
	}
	return removedBytes
}

func openRegularNoSymlink(cacheDir, baseName string) (*os.File, os.FileInfo, error) {
	if err := validateCacheRootDir(cacheDir); err != nil {
		return nil, nil, err
	}
	fullPath := filepath.Join(cacheDir, baseName)
	linfo, err := os.Lstat(fullPath)
	if err != nil {
		return nil, nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("cache entry %q is not a regular file", baseName)
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, nil, err
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		_ = f.Close()
		return nil, nil, fmt.Errorf("cache entry %q changed during open", baseName)
	}
	return f, finfo, nil
}

// VariantCacheKey returns the stable cache namespace key for a
// (sourceHash, mode, normalizedMIME) policy tuple.
func VariantCacheKey(sourceHash string, mode VideoCompatMode, normMIME string) string {
	return HashBytesSHA256([]byte(sourceHash + "\x00" + string(mode) + "\x00" + NormalizeMIME(normMIME)))
}

func publishedMP4FileName(variantKey, outETag string) (string, error) {
	if !isValidSHA256Hex(variantKey) || !isValidSHA256Hex(outETag) {
		return "", fmt.Errorf("invalid published mp4 cache key")
	}
	return variantKey + "-" + outETag + ".mp4", nil
}

func parsePublishedMP4FileName(name string) (variantKey, outETag string, ok bool) {
	if !strings.HasSuffix(name, ".mp4") {
		return "", "", false
	}
	stem := strings.TrimSuffix(name, ".mp4")
	if len(stem) != 129 || stem[64] != '-' {
		return "", "", false
	}
	vk, et := stem[:64], stem[65:]
	if !isValidSHA256Hex(vk) || !isValidSHA256Hex(et) {
		return "", "", false
	}
	return vk, et, true
}

func isManagedCacheFileName(name string) bool {
	if strings.HasPrefix(name, ".") {
		return false
	}
	if _, _, ok := parsePublishedMP4FileName(name); ok {
		return true
	}
	if strings.HasSuffix(name, ".orig") {
		return isValidSHA256Hex(strings.TrimSuffix(name, ".orig"))
	}
	if strings.HasSuffix(name, ".mp4") {
		return isValidSHA256Hex(strings.TrimSuffix(name, ".mp4"))
	}
	return false
}

func (c *VideoCompatCache) origFileName(sourceHash string) (string, error) {
	if !isValidSHA256Hex(sourceHash) {
		return "", fmt.Errorf("invalid source hash")
	}
	return sourceHash + ".orig", nil
}

func (c *VideoCompatCache) pinFileIfSameFile(cacheDir, baseName string, f *os.File, openInfo os.FileInfo) (*PinnedMediaFile, bool) {
	return c.pinFileIfSameFileReleasing(cacheDir, baseName, f, openInfo, nil)
}

func (c *VideoCompatCache) pinFileIfSameFileReleasing(cacheDir, baseName string, f *os.File, openInfo os.FileInfo, releaseStaging *int64) (*PinnedMediaFile, bool) {
	c.mu.Lock()
	curInfo, err := os.Lstat(filepath.Join(cacheDir, baseName))
	if err != nil || !os.SameFile(curInfo, openInfo) {
		c.mu.Unlock()
		_ = f.Close()
		return nil, false
	}
	c.nextPinID++
	pinID := c.nextPinID
	pin := &activePin{id: pinID, baseName: baseName, size: openInfo.Size()}
	byName := c.linkedPins[baseName]
	if byName == nil {
		byName = make(map[uint64]*activePin)
		c.linkedPins[baseName] = byName
	}
	byName[pinID] = pin
	if releaseStaging != nil && *releaseStaging > 0 {
		c.releaseReservationLocked(*releaseStaging)
		*releaseStaging = 0
	}
	c.mu.Unlock()

	shared := &sharedPinnedHandle{
		file: f,
		size: openInfo.Size(),
		onClose: func() {
			c.releasePin(pin)
		},
	}
	shared.refs.Store(1)
	return &PinnedMediaFile{
		File:   f,
		shared: shared,
		reader: io.NewSectionReader(f, 0, openInfo.Size()),
	}, true
}

func (c *VideoCompatCache) releasePin(pin *activePin) {
	if c == nil || pin == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if pin.unlinkedGroup != nil {
		pin.unlinkedGroup.remainingRefs--
		if pin.unlinkedGroup.remainingRefs <= 0 {
			c.unlinkedPinnedBytes -= pin.unlinkedGroup.size
			if c.unlinkedPinnedBytes < 0 {
				c.unlinkedPinnedBytes = 0
			}
		}
		pin.unlinkedGroup = nil
		return
	}
	byName := c.linkedPins[pin.baseName]
	if byName != nil {
		delete(byName, pin.id)
		if len(byName) == 0 {
			delete(c.linkedPins, pin.baseName)
		}
	}
}

// OpenCached opens an existing cached transcoded MP4 matching (sourceHash, mode,
// resolvedMIME) with an independent pinned file descriptor, verifying root/identity
// and ensuring the ETag matches the file's content hash.
func (c *VideoCompatCache) OpenCached(sourceHash string, mode VideoCompatMode, resolvedMIME string) (VideoCompatResult, bool) {
	if c == nil || !isValidSHA256Hex(sourceHash) || mode == VideoCompatNone {
		return VideoCompatResult{}, false
	}
	dir := c.currentDir()
	if dir == "" {
		return VideoCompatResult{}, false
	}
	c.ensureStartupCleaned(dir)

	normMIME := NormalizeMIME(resolvedMIME)
	variantKey := VariantCacheKey(sourceHash, mode, normMIME)

	c.mu.RLock()
	knownBase := c.variantFiles[variantKey]
	c.mu.RUnlock()

	if knownBase != "" {
		if _, outETag, ok := parsePublishedMP4FileName(knownBase); ok {
			if res, hit := c.openPinnedImmutableMP4(dir, knownBase, outETag, false); hit {
				return res, true
			}
		}
		c.mu.Lock()
		if c.variantFiles[variantKey] == knownBase {
			delete(c.variantFiles, variantKey)
		}
		c.mu.Unlock()
	}

	// Fallback disk discovery (e.g. warm cache across daemon restarts) scans for
	// <variantKey>-<outETag>.mp4 and verifies its content hash matches outETag.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return VideoCompatResult{}, false
	}
	type candidate struct {
		name    string
		etag    string
		modTime time.Time
	}
	var matches []candidate
	prefix := variantKey + "-"
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		vk, etag, ok := parsePublishedMP4FileName(name)
		if !ok || vk != variantKey {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		matches = append(matches, candidate{name: name, etag: etag, modTime: info.ModTime()})
	}
	sort.Slice(matches, func(i, j int) bool {
		return matches[i].modTime.After(matches[j].modTime)
	})
	for _, m := range matches {
		if res, hit := c.openPinnedImmutableMP4(dir, m.name, m.etag, true); hit {
			c.mu.Lock()
			c.variantFiles[variantKey] = m.name
			c.mu.Unlock()
			return res, true
		}
	}
	return VideoCompatResult{}, false
}

func (c *VideoCompatCache) openPinnedImmutableMP4(dir, baseName, outETag string, verifyHash bool) (VideoCompatResult, bool) {
	for attempt := 0; attempt < 2; attempt++ {
		f, info, err := openRegularNoSymlink(dir, baseName)
		if err != nil {
			return VideoCompatResult{}, false
		}
		if info.Size() <= 0 {
			_ = f.Close()
			c.removeCacheEntryIfSameFile(dir, baseName, info)
			return VideoCompatResult{}, false
		}
		// Pin the descriptor before hashing so a concurrent prune/replace cannot
		// unlink the inode unseen or account the wrong file version.
		pinned, ok := c.pinFileIfSameFile(dir, baseName, f, info)
		if !ok {
			continue
		}
		if verifyHash {
			h := sha256.New()
			if _, err := io.Copy(h, f); err != nil {
				_ = pinned.Close()
				return VideoCompatResult{}, false
			}
			if hex.EncodeToString(h.Sum(nil)) != outETag {
				_ = pinned.Close()
				c.removeCacheEntryIfSameFile(dir, baseName, info)
				return VideoCompatResult{}, false
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				_ = pinned.Close()
				return VideoCompatResult{}, false
			}
		}
		return VideoCompatResult{
			File:     pinned,
			FilePath: filepath.Join(dir, baseName),
			ETag:     outETag,
			Size:     info.Size(),
			MIME:     "video/mp4",
		}, true
	}
	return VideoCompatResult{}, false
}

// OpenCachedOrig opens an independent pinned descriptor for an already-cached
// .orig payload when present and non-empty.
func (c *VideoCompatCache) OpenCachedOrig(sourceHash, mime string) (VideoCompatResult, bool) {
	return c.openCachedOrig(sourceHash, mime)
}

func (c *VideoCompatCache) openCachedOrig(sourceHash, mime string) (VideoCompatResult, bool) {
	if c == nil || !isValidSHA256Hex(sourceHash) {
		return VideoCompatResult{}, false
	}
	dir := c.currentDir()
	if dir == "" {
		return VideoCompatResult{}, false
	}
	c.ensureStartupCleaned(dir)
	baseName, err := c.origFileName(sourceHash)
	if err != nil {
		return VideoCompatResult{}, false
	}
	for attempt := 0; attempt < 2; attempt++ {
		f, info, err := openRegularNoSymlink(dir, baseName)
		if err != nil {
			return VideoCompatResult{}, false
		}
		if info.Size() <= 0 {
			_ = f.Close()
			c.removeCacheEntryIfSameFile(dir, baseName, info)
			return VideoCompatResult{}, false
		}
		pinned, ok := c.pinFileIfSameFile(dir, baseName, f, info)
		if !ok {
			continue
		}
		return VideoCompatResult{
			Passthrough: true,
			SourceHash:  sourceHash,
			File:        pinned,
			FilePath:    filepath.Join(dir, baseName),
			ETag:        sourceHash,
			Size:        info.Size(),
			MIME:        mime,
		}, true
	}
	return VideoCompatResult{}, false
}

func hashRegularFileSHA256(cacheDir, baseName string) (string, os.FileInfo, error) {
	f, info, err := openRegularNoSymlink(cacheDir, baseName)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", nil, err
	}
	if n != info.Size() {
		return "", nil, io.ErrUnexpectedEOF
	}
	return hex.EncodeToString(h.Sum(nil)), info, nil
}

var publishPinHashHook func()

func (c *VideoCompatCache) pinAndMatchSHA256(cacheDir, baseName, expectedHash string, expectedSize int64) (os.FileInfo, *PinnedMediaFile, bool) {
	for attempt := 0; attempt < 2; attempt++ {
		f, info, err := openRegularNoSymlink(cacheDir, baseName)
		if err != nil {
			return nil, nil, false
		}
		if expectedSize >= 0 && info.Size() != expectedSize {
			_ = f.Close()
			return nil, nil, false
		}
		// Hold a pin while hashing outside pruneMu so concurrent reserveBudget/prune
		// cannot unlink the open inode unseen and overcommit the cache disk budget.
		pinned, ok := c.pinFileIfSameFile(cacheDir, baseName, f, info)
		if !ok {
			continue
		}
		if publishPinHashHook != nil {
			publishPinHashHook()
		}
		h := sha256.New()
		n, err := io.Copy(h, pinned)
		if err != nil || n != info.Size() || hex.EncodeToString(h.Sum(nil)) != expectedHash {
			_ = pinned.Close()
			return nil, nil, false
		}
		return info, pinned, true
	}
	return nil, nil, false
}

func (c *VideoCompatCache) publishCacheTempFile(
	cacheDir, tmpPath, finalBase, expectedHash string,
	expectedSize int64,
	verifyExistingHash bool,
) (bool, error) {
	reused, _, err := c.publishAndPinCacheTempFile(cacheDir, tmpPath, finalBase, expectedHash, expectedSize, verifyExistingHash, false, nil)
	return reused, err
}

func (c *VideoCompatCache) releasePublishedStaging(releaseStaging *int64) {
	if releaseStaging == nil || *releaseStaging <= 0 {
		return
	}
	c.mu.Lock()
	c.releaseReservationLocked(*releaseStaging)
	*releaseStaging = 0
	c.mu.Unlock()
}

func (c *VideoCompatCache) publishAndPinCacheTempFile(
	cacheDir, tmpPath, finalBase, expectedHash string,
	expectedSize int64,
	verifyExistingHash bool,
	pinResult bool,
	releaseStaging *int64,
) (reused bool, pinned *PinnedMediaFile, err error) {
	var preInfo os.FileInfo
	var prePinned *PinnedMediaFile
	var preHashMatched bool
	if verifyExistingHash {
		preInfo, prePinned, preHashMatched = c.pinAndMatchSHA256(cacheDir, finalBase, expectedHash, expectedSize)
		if prePinned != nil {
			defer func() {
				if prePinned != nil {
					_ = prePinned.Close()
				}
			}()
		}
	}

	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()

	if verifyExistingHash {
		if preHashMatched {
			if f, curInfo, openErr := openRegularNoSymlink(cacheDir, finalBase); openErr == nil {
				_ = f.Close()
				if os.SameFile(preInfo, curInfo) && curInfo.Size() == expectedSize {
					_ = os.Remove(tmpPath)
					if pinResult && prePinned != nil {
						if _, seekErr := prePinned.Seek(0, io.SeekStart); seekErr == nil {
							pinned = prePinned
							prePinned = nil
						}
					}
					c.releasePublishedStaging(releaseStaging)
					return true, pinned, nil
				}
			}
		}
	} else if f, info, openErr := openRegularNoSymlink(cacheDir, finalBase); openErr == nil {
		if info.Size() == expectedSize {
			_ = os.Remove(tmpPath)
			if pinResult {
				if p, ok := c.pinFileIfSameFileReleasing(cacheDir, finalBase, f, info, releaseStaging); ok {
					pinned = p
					return true, pinned, nil
				}
			} else {
				_ = f.Close()
			}
			c.releasePublishedStaging(releaseStaging)
			return true, nil, nil
		}
		_ = f.Close()
	}

	if err := os.Chmod(tmpPath, videoCompatFileMode); err != nil {
		return false, nil, err
	}
	finalPath := filepath.Join(cacheDir, finalBase)
	c.mu.Lock()
	c.detachLinkedPinsLocked(finalBase, 0)
	renameErr := os.Rename(tmpPath, finalPath)
	c.mu.Unlock()
	if renameErr != nil {
		return false, nil, renameErr
	}
	if pinResult {
		if f, info, openErr := openRegularNoSymlink(cacheDir, finalBase); openErr == nil {
			if p, ok := c.pinFileIfSameFileReleasing(cacheDir, finalBase, f, info, releaseStaging); ok {
				pinned = p
			}
		}
	}
	c.releasePublishedStaging(releaseStaging)
	return false, pinned, nil
}

func passthroughCacheKey(sourceHash string, mode VideoCompatMode, normMIME string) string {
	return sourceHash + ":" + string(mode) + ":" + normMIME
}

func (c *VideoCompatCache) isPassthrough(sourceHash string, mode VideoCompatMode, normMIME string) bool {
	c.mu.RLock()
	_, ok := c.passthrough[passthroughCacheKey(sourceHash, mode, normMIME)]
	c.mu.RUnlock()
	return ok
}

func (c *VideoCompatCache) markPassthrough(sourceHash string, mode VideoCompatMode, normMIME string) {
	key := passthroughCacheKey(sourceHash, mode, normMIME)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.passthrough) >= defaultVideoCompatMaxPass {
		c.passthrough = make(map[string]struct{})
	}
	c.passthrough[key] = struct{}{}
}

// StoreLegacyRaw persists verified legacy passthrough video bytes into the bounded
// disk cache so subsequent HEAD/Range requests do not re-fetch from remote transports.
func (c *VideoCompatCache) StoreLegacyRaw(sourceHash string, data []byte) error {
	pinned, err := c.StoreLegacyRawPinned(sourceHash, data)
	if pinned != nil {
		_ = pinned.Close()
	}
	return err
}

// StoreLegacyRawPinned persists verified legacy passthrough video bytes into the
// bounded disk cache and returns an open pinned file descriptor held from publish.
func (c *VideoCompatCache) StoreLegacyRawPinned(sourceHash string, data []byte) (*PinnedMediaFile, error) {
	if c == nil || !isValidSHA256Hex(sourceHash) {
		return nil, fmt.Errorf("invalid source hash")
	}
	if int64(len(data)) <= 0 || int64(len(data)) > c.maxBytes {
		return nil, ErrTooLarge
	}
	cacheDir, err := c.ensureDir()
	if err != nil {
		return nil, err
	}
	baseName, err := c.origFileName(sourceHash)
	if err != nil {
		return nil, err
	}
	if _, pinned, matched := c.pinAndMatchSHA256(cacheDir, baseName, sourceHash, int64(len(data))); matched {
		if _, seekErr := pinned.Seek(0, io.SeekStart); seekErr == nil {
			return pinned, nil
		}
		_ = pinned.Close()
	}
	reservedSpace, ok := c.reserveCacheFreeMargin(cacheDir, int64(len(data)))
	if !ok {
		return nil, ErrInsufficientCacheSpace
	}
	defer func() {
		if reservedSpace > 0 {
			c.releaseCacheFreeMargin(reservedSpace)
		}
	}()
	reservedBudget := int64(len(data))
	if !c.reserveBudget(cacheDir, "", reservedBudget) {
		return nil, ErrVideoTranscodeBusy
	}
	defer func() {
		if reservedBudget > 0 {
			c.releaseReservation(reservedBudget)
		}
	}()
	if beforeFreeSpaceWriteHook != nil {
		beforeFreeSpaceWriteHook(reservedSpace)
	}

	tmpOut, err := os.CreateTemp(cacheDir, ".compat-orig-*.tmp")
	if err != nil {
		return nil, err
	}
	tmpPath := tmpOut.Name()
	defer os.Remove(tmpPath)
	_ = tmpOut.Chmod(videoCompatFileMode)
	_, writeErr := c.writeChunkedReleasingFreeSpace(tmpOut, data, &reservedSpace)
	closeErr := tmpOut.Close()
	if reservedSpace > 0 {
		c.releaseCacheFreeMargin(reservedSpace)
		reservedSpace = 0
	}
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	_, pinned, err := c.publishAndPinCacheTempFile(cacheDir, tmpPath, baseName, sourceHash, int64(len(data)), true, true, &reservedBudget)
	if err != nil {
		return nil, err
	}
	c.pruneCacheDir(cacheDir, baseName)
	return pinned, nil
}

// StoreLegacyRawStream spools prefix + rest into the bounded .orig cache up to
// MaxCacheBytes while reserving cache budget incrementally as the stream grows,
// returning the computed SHA-256 hash and size, or ErrTooLarge when exceeded.
func (c *VideoCompatCache) StoreLegacyRawStream(ctx context.Context, prefix []byte, rest io.Reader) (sourceHash string, totalSize int64, err error) {
	sourceHash, totalSize, pinned, err := c.StoreLegacyRawStreamPinned(ctx, prefix, rest)
	if pinned != nil {
		_ = pinned.Close()
	}
	return sourceHash, totalSize, err
}

// StoreLegacyRawStreamPinned behaves like StoreLegacyRawStream and returns an
// open pinned file descriptor held from publish until the caller closes it.
func (c *VideoCompatCache) StoreLegacyRawStreamPinned(ctx context.Context, prefix []byte, rest io.Reader) (sourceHash string, totalSize int64, pinned *PinnedMediaFile, err error) {
	if c == nil {
		return "", 0, nil, fmt.Errorf("video compat cache unavailable")
	}
	cacheDir, err := c.ensureDir()
	if err != nil {
		return "", 0, nil, err
	}
	maxCap := c.MaxCacheBytes()
	if int64(len(prefix)) > maxCap {
		return "", 0, nil, ErrTooLarge
	}

	const streamReserveChunk int64 = 8 << 20
	chunk := min(streamReserveChunk, max(maxCap/8, min(64<<10, maxCap)))
	var reserved int64
	defer func() {
		if reserved > 0 {
			c.releaseReservation(reserved)
		}
	}()
	ensureReserved := func(neededTotal int64) error {
		if neededTotal > maxCap {
			return ErrTooLarge
		}
		if neededTotal <= reserved {
			return nil
		}
		optimistic := min(max(neededTotal, reserved+chunk), maxCap)
		if delta := optimistic - reserved; delta > 0 && c.reserveBudget(cacheDir, "", delta) {
			reserved += delta
			return nil
		}
		exactDelta := neededTotal - reserved
		if !c.reserveBudget(cacheDir, "", exactDelta) {
			return ErrVideoTranscodeBusy
		}
		reserved += exactDelta
		return nil
	}

	var reservedSpace int64
	defer func() {
		if reservedSpace > 0 {
			c.releaseCacheFreeMargin(reservedSpace)
		}
	}()
	prefixSpace, ok := c.reserveCacheFreeMargin(cacheDir, int64(len(prefix)))
	if !ok {
		return "", 0, nil, ErrInsufficientCacheSpace
	}
	reservedSpace += prefixSpace
	if err := ensureReserved(int64(len(prefix))); err != nil {
		return "", 0, nil, err
	}
	if beforeFreeSpaceWriteHook != nil && len(prefix) > 0 {
		beforeFreeSpaceWriteHook(prefixSpace)
	}

	tmpOut, err := os.CreateTemp(cacheDir, ".compat-orig-*.tmp")
	if err != nil {
		return "", 0, nil, err
	}
	tmpPath := tmpOut.Name()
	defer os.Remove(tmpPath)
	_ = tmpOut.Chmod(videoCompatFileMode)

	h := sha256.New()
	mw := io.MultiWriter(tmpOut, h)
	if len(prefix) > 0 {
		n, wErr := c.writeChunkedReleasingFreeSpace(mw, prefix, &reservedSpace)
		totalSize += n
		if wErr != nil {
			_ = tmpOut.Close()
			return "", 0, nil, wErr
		}
	}
	if rest != nil {
		buf := make([]byte, freeSpaceWriteChunk)
		for {
			if err := ctx.Err(); err != nil {
				_ = tmpOut.Close()
				return "", 0, nil, err
			}
			maxRead := (maxCap - totalSize) + 1
			if maxRead > int64(len(buf)) {
				maxRead = int64(len(buf))
			}
			nr, rErr := rest.Read(buf[:maxRead])
			if nr > 0 {
				if totalSize+int64(nr) > maxCap {
					_ = tmpOut.Close()
					return "", totalSize + int64(nr), nil, ErrTooLarge
				}
				chunkSpace, ok := c.reserveCacheFreeMargin(cacheDir, int64(nr))
				if !ok {
					_ = tmpOut.Close()
					return "", 0, nil, ErrInsufficientCacheSpace
				}
				reservedSpace += chunkSpace
				if resErr := ensureReserved(totalSize + int64(nr)); resErr != nil {
					_ = tmpOut.Close()
					return "", 0, nil, resErr
				}
				if beforeFreeSpaceWriteHook != nil {
					beforeFreeSpaceWriteHook(chunkSpace)
				}
				nw, wErr := c.writeChunkedReleasingFreeSpace(mw, buf[:nr], &reservedSpace)
				totalSize += nw
				if wErr != nil {
					_ = tmpOut.Close()
					return "", 0, nil, wErr
				}
			}
			if rErr != nil {
				if errors.Is(rErr, io.EOF) {
					break
				}
				_ = tmpOut.Close()
				return "", 0, nil, rErr
			}
		}
	}
	if closeErr := tmpOut.Close(); closeErr != nil {
		return "", 0, nil, closeErr
	}
	if totalSize <= 0 {
		return "", 0, nil, ErrNoVideoStream
	}
	if reserved > totalSize {
		c.releaseReservation(reserved - totalSize)
		reserved = totalSize
	}
	sourceHash = hex.EncodeToString(h.Sum(nil))
	baseName, err := c.origFileName(sourceHash)
	if err != nil {
		return "", 0, nil, err
	}
	_, pinned, err = c.publishAndPinCacheTempFile(cacheDir, tmpPath, baseName, sourceHash, totalSize, true, true, &reserved)
	if err != nil {
		return "", 0, nil, err
	}
	c.pruneCacheDir(cacheDir, baseName)
	return sourceHash, totalSize, pinned, nil
}

// LookupLegacyRef checks the bounded in-memory v1 ref index for a previously
// resolved legacy attachment and returns an independent pinned FD when cached.
func (c *VideoCompatCache) LookupLegacyRef(refKey string, mode VideoCompatMode) (VideoCompatResult, bool) {
	if c == nil || refKey == "" || mode == VideoCompatNone {
		return VideoCompatResult{}, false
	}
	c.mu.RLock()
	entry, ok := c.refIndex[refKey+":"+string(mode)]
	c.mu.RUnlock()
	if !ok {
		return VideoCompatResult{}, false
	}
	if entry.passthrough {
		if res, hit := c.openCachedOrig(entry.sourceHash, entry.mime); hit {
			res.Passthrough = true
			res.SourceMIME = entry.mime
			return res, true
		}
		return VideoCompatResult{}, false
	}
	if res, hit := c.OpenCached(entry.sourceHash, mode, entry.mime); hit {
		res.SourceHash = entry.sourceHash
		res.SourceMIME = entry.mime
		return res, true
	}
	return VideoCompatResult{}, false
}

// StoreLegacyRef records a legacy v1 ref resolution in the bounded in-memory index.
func (c *VideoCompatCache) StoreLegacyRef(refKey string, mode VideoCompatMode, sourceHash, resolvedMIME string, passthrough bool) {
	if c == nil || refKey == "" || mode == VideoCompatNone {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.refIndex) >= defaultVideoCompatMaxRefs {
		c.refIndex = make(map[string]videoCompatRefEntry)
	}
	c.refIndex[refKey+":"+string(mode)] = videoCompatRefEntry{
		sourceHash:  sourceHash,
		mime:        NormalizeMIME(resolvedMIME),
		passthrough: passthrough,
	}
}

func acquirePermit(ctx context.Context, sem chan struct{}, queued *atomic.Int32, maxQueued int32) (func(), error) {
	if queued.Add(1) > maxQueued {
		queued.Add(-1)
		return nil, ErrVideoTranscodeBusy
	}
	defer queued.Add(-1)

	waitCtx, cancel := context.WithTimeout(ctx, workerWaitTimeout)
	defer cancel()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrVideoTranscodeBusy
	}
}

// AcquireLegacyFetch bounds concurrent legacy transport media downloads.
func (c *VideoCompatCache) AcquireLegacyFetch(ctx context.Context) (func(), error) {
	if c == nil {
		return func() {}, nil
	}
	return acquirePermit(ctx, c.fetchSem, &c.queuedFetch, maxQueuedLegacyFetches)
}

// AcquireBufferedResponse bounds concurrent uncached in-memory media responses
// independently of legacy fetch permits so slow HTTP readers cannot starve fetches.
func (c *VideoCompatCache) AcquireBufferedResponse(ctx context.Context) (func(), error) {
	if c == nil {
		return func() {}, nil
	}
	return acquirePermit(ctx, c.respSem, &c.queuedResp, maxQueuedBufferedResponses)
}

func (c *VideoCompatCache) acquireWorkerSlot(ctx context.Context) (func(), error) {
	return acquirePermit(ctx, c.sem, &c.queuedJobs, maxQueuedVideoJobs)
}

// DoLegacyRef coalesces concurrent legacy v1 attachment fetches/transcodes for
// the same message reference while respecting caller cancellation and keeping any
// HoldPin alive until callers finish opening their own pinned descriptors.
func (c *VideoCompatCache) DoLegacyRef(
	ctx context.Context,
	key string,
	fn func(context.Context) (VideoCompatLegacyResolved, error),
) (VideoCompatLegacyResolved, func(), error) {
	if err := ctx.Err(); err != nil {
		return VideoCompatLegacyResolved{}, func() {}, err
	}
	c.refMu.Lock()
	if c.refFlights == nil {
		c.refFlights = make(map[string]*legacyRefFlight)
	}
	flight, ok := c.refFlights[key]
	if !ok {
		flight = &legacyRefFlight{
			done:    make(chan struct{}),
			waiters: 1,
		}
		c.refFlights[key] = flight
		go c.runLegacyRefFlight(key, flight, fn)
	} else {
		flight.waiters++
	}
	c.refMu.Unlock()

	releaseWaiter := func() {
		var pinToClose *PinnedMediaFile
		c.refMu.Lock()
		flight.waiters--
		if flight.finished && flight.waiters == 0 && flight.res.HoldPin != nil {
			pinToClose = flight.res.HoldPin
			flight.res.HoldPin = nil
		}
		c.refMu.Unlock()
		if pinToClose != nil {
			_ = pinToClose.Close()
		}
	}

	select {
	case <-ctx.Done():
		releaseWaiter()
		return VideoCompatLegacyResolved{}, func() {}, ctx.Err()
	case <-flight.done:
		if flight.err != nil {
			releaseWaiter()
			return VideoCompatLegacyResolved{}, func() {}, flight.err
		}
		var releaseOnce sync.Once
		res := flight.res
		res.HoldPin = nil
		res.cloneHoldPin = func() (*PinnedMediaFile, bool) {
			c.refMu.Lock()
			defer c.refMu.Unlock()
			if flight.res.HoldPin == nil {
				return nil, false
			}
			return flight.res.HoldPin.Clone()
		}
		return res, func() { releaseOnce.Do(releaseWaiter) }, nil
	}
}

func (c *VideoCompatCache) runLegacyRefFlight(
	key string,
	flight *legacyRefFlight,
	fn func(context.Context) (VideoCompatLegacyResolved, error),
) {
	workCtx, cancel := context.WithTimeout(context.Background(), videoTranscodeTimeout)
	defer cancel()

	var (
		res VideoCompatLegacyResolved
		err error
	)
	defer func() {
		var pinToClose *PinnedMediaFile
		c.refMu.Lock()
		if c.refFlights[key] == flight {
			delete(c.refFlights, key)
		}
		flight.res = res
		flight.err = err
		flight.finished = true
		if (flight.waiters == 0 || err != nil) && flight.res.HoldPin != nil {
			pinToClose = flight.res.HoldPin
			flight.res.HoldPin = nil
		}
		c.refMu.Unlock()
		close(flight.done)
		if pinToClose != nil {
			_ = pinToClose.Close()
		}
	}()

	res, err = fn(workCtx)
}

// ResolveReader inspects and, if needed, transcodes a video opened via openSource.
// sourceHash must be the lowercase hex SHA-256 of the source bytes, and
// sourceSizeHint is the known byte size (or <0 if unknown). When a transcoded
// file is returned, VideoCompatResult.File is an open, caller-owned *PinnedMediaFile.
func (c *VideoCompatCache) ResolveReader(
	ctx context.Context,
	openSource func() (io.ReadCloser, error),
	sourceHash, resolvedMIME string,
	sourceSizeHint int64,
	mode VideoCompatMode,
) (VideoCompatResult, error) {
	if mode == VideoCompatNone {
		return VideoCompatResult{Passthrough: true}, nil
	}
	if !isValidSHA256Hex(sourceHash) {
		return VideoCompatResult{}, fmt.Errorf("invalid video source hash")
	}
	normMIME := NormalizeMIME(resolvedMIME)
	if cached, ok := c.OpenCached(sourceHash, mode, normMIME); ok {
		return cached, nil
	}
	if c.isPassthrough(sourceHash, mode, normMIME) {
		return VideoCompatResult{Passthrough: true}, nil
	}
	if sourceSizeHint > c.maxInputBytes {
		if mode == VideoCompatAuto {
			c.markPassthrough(sourceHash, mode, normMIME)
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, ErrTooLarge
	}

	ffmpegPath, ffprobePath, toolErr := findVideoTranscoder()
	if toolErr != nil {
		if mode == VideoCompatH264 {
			return VideoCompatResult{}, toolErr
		}
		return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return VideoCompatResult{}, err
	}

	workBase := context.WithoutCancel(ctx)
	key := passthroughCacheKey(sourceHash, mode, normMIME)

	c.resolveMu.Lock()
	if c.resolveFlights == nil {
		c.resolveFlights = make(map[string]*resolveFlight)
	}
	flight, ok := c.resolveFlights[key]
	if !ok {
		flight = &resolveFlight{
			done:    make(chan struct{}),
			waiters: 1,
		}
		c.resolveFlights[key] = flight
		go c.runResolveFlight(workBase, key, flight, func(workCtx context.Context) (VideoCompatResult, error) {
			return c.resolveUncached(workCtx, openSource, sourceHash, normMIME, sourceSizeHint, mode, ffmpegPath, ffprobePath)
		})
	} else {
		flight.waiters++
	}
	c.resolveMu.Unlock()

	var releaseOnce sync.Once
	releaseWaiter := func() {
		releaseOnce.Do(func() {
			var pinToClose *PinnedMediaFile
			c.resolveMu.Lock()
			flight.waiters--
			if flight.finished && flight.waiters == 0 && flight.res.File != nil {
				pinToClose = flight.res.File
				flight.res.File = nil
			}
			c.resolveMu.Unlock()
			if pinToClose != nil {
				_ = pinToClose.Close()
			}
		})
	}

	select {
	case <-ctx.Done():
		releaseWaiter()
		return VideoCompatResult{}, ctx.Err()
	case <-flight.done:
		if flight.err != nil {
			releaseWaiter()
			return VideoCompatResult{}, flight.err
		}
		if flight.res.Passthrough {
			releaseWaiter()
			return VideoCompatResult{Passthrough: true, TransientFallback: flight.res.TransientFallback}, nil
		}
		// Open an independent pinned descriptor per caller while the flight holds
		// its pin so concurrent HTTP Range callers never share one seek offset
		// and eviction cannot drop the result before the caller opens it.
		if beforeResolveCallerOpenHook != nil {
			beforeResolveCallerOpenHook()
		}
		var out VideoCompatResult
		if pinned, ok := c.OpenCached(sourceHash, mode, normMIME); ok && pinned.File != nil {
			out = pinned
		} else {
			c.resolveMu.Lock()
			if flight.res.File != nil {
				if cloned, ok := flight.res.File.Clone(); ok {
					out = flight.res
					out.File = cloned
				}
			}
			c.resolveMu.Unlock()
		}
		releaseWaiter()
		if out.File != nil {
			return out, nil
		}
		return VideoCompatResult{}, os.ErrNotExist
	}
}

func (c *VideoCompatCache) runResolveFlight(
	workBase context.Context,
	key string,
	flight *resolveFlight,
	fn func(context.Context) (VideoCompatResult, error),
) {
	workCtx, cancel := context.WithTimeout(workBase, videoTranscodeTimeout)
	defer cancel()

	var (
		res VideoCompatResult
		err error
	)
	defer func() {
		var pinToClose *PinnedMediaFile
		c.resolveMu.Lock()
		if c.resolveFlights[key] == flight {
			delete(c.resolveFlights, key)
		}
		flight.res = res
		flight.err = err
		flight.finished = true
		if (flight.waiters == 0 || err != nil) && flight.res.File != nil {
			pinToClose = flight.res.File
			flight.res.File = nil
		}
		c.resolveMu.Unlock()
		close(flight.done)
		if pinToClose != nil {
			_ = pinToClose.Close()
		}
	}()

	res, err = fn(workCtx)
}

// ResolveBytes inspects and, if needed, transcodes an in-memory video payload.
func (c *VideoCompatCache) ResolveBytes(
	ctx context.Context,
	data []byte,
	sourceHash, resolvedMIME string,
	mode VideoCompatMode,
) (VideoCompatResult, error) {
	return c.ResolveReader(
		ctx,
		func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		},
		sourceHash,
		resolvedMIME,
		int64(len(data)),
		mode,
	)
}

func (c *VideoCompatCache) resolveUncached(
	ctx context.Context,
	openSource func() (io.ReadCloser, error),
	sourceHash, normMIME string,
	sourceSizeHint int64,
	mode VideoCompatMode,
	ffmpegPath, ffprobePath string,
) (VideoCompatResult, error) {
	if cached, ok := c.OpenCached(sourceHash, mode, normMIME); ok {
		return cached, nil
	}
	if c.isPassthrough(sourceHash, mode, normMIME) {
		return VideoCompatResult{Passthrough: true}, nil
	}

	releaseWorker, err := c.acquireWorkerSlot(ctx)
	if err != nil {
		return VideoCompatResult{}, err
	}
	defer releaseWorker()

	if cached, ok := c.OpenCached(sourceHash, mode, normMIME); ok {
		return cached, nil
	}
	if c.isPassthrough(sourceHash, mode, normMIME) {
		return VideoCompatResult{Passthrough: true}, nil
	}

	cacheDir, err := c.ensureDir()
	if err != nil {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
		}
		return VideoCompatResult{}, err
	}

	rc, err := openSource()
	if err != nil {
		return VideoCompatResult{}, err
	}
	var headBuf [512]byte
	headN, headErr := io.ReadFull(rc, headBuf[:])
	if headErr != nil && !errors.Is(headErr, io.EOF) && !errors.Is(headErr, io.ErrUnexpectedEOF) {
		_ = rc.Close()
		return VideoCompatResult{}, headErr
	}
	demuxer, ok := SniffBinaryVideoDemuxer(headBuf[:headN])
	if !ok {
		_ = rc.Close()
		if mode == VideoCompatAuto {
			c.markPassthrough(sourceHash, mode, normMIME)
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, ErrNoVideoStream
	}

	inReserve := c.maxInputBytes
	if sourceSizeHint > 0 && sourceSizeHint < inReserve {
		inReserve = sourceSizeHint
	}
	if inReserve > c.maxBytes {
		inReserve = c.maxBytes
	}

	var inSpaceReserve int64
	defer func() {
		if inSpaceReserve > 0 {
			c.releaseCacheFreeMargin(inSpaceReserve)
		}
	}()
	initialSpaceNeed := int64(headN)
	if sourceSizeHint > 0 && inReserve > initialSpaceNeed {
		initialSpaceNeed = inReserve
	}
	if initialSpaceNeed > 0 {
		reservedSpace, ok := c.reserveCacheFreeMargin(cacheDir, initialSpaceNeed)
		if !ok {
			_ = rc.Close()
			return compatFreeSpaceShortfall(mode)
		}
		inSpaceReserve = reservedSpace
	}
	if !c.reserveBudget(cacheDir, "", inReserve) {
		_ = rc.Close()
		return VideoCompatResult{}, ErrVideoTranscodeBusy
	}
	defer func() {
		if inReserve > 0 {
			c.releaseReservation(inReserve)
		}
	}()
	if initialSpaceNeed > 0 && beforeFreeSpaceWriteHook != nil {
		beforeFreeSpaceWriteHook(inSpaceReserve)
	}

	tmpIn, err := os.CreateTemp(cacheDir, ".compat-in-*.tmp")
	if err != nil {
		_ = rc.Close()
		return VideoCompatResult{}, err
	}
	inPath := tmpIn.Name()
	defer os.Remove(inPath)

	_ = tmpIn.Chmod(videoCompatFileMode)
	if headN > 0 {
		if _, err := c.writeChunkedReleasingFreeSpace(tmpIn, headBuf[:headN], &inSpaceReserve); err != nil {
			_ = tmpIn.Close()
			_ = rc.Close()
			return VideoCompatResult{}, err
		}
	}
	remainingCap := c.maxInputBytes - int64(headN)
	if remainingCap < 0 {
		remainingCap = 0
	}
	copied, copyErr := c.copyReaderReleasingFreeSpace(ctx, tmpIn, rc, cacheDir, remainingCap, &inSpaceReserve)
	closeErr := tmpIn.Close()
	_ = rc.Close()
	if inSpaceReserve > 0 {
		c.releaseCacheFreeMargin(inSpaceReserve)
		inSpaceReserve = 0
	}
	if copyErr != nil {
		if errors.Is(copyErr, ErrTooLarge) {
			if mode == VideoCompatAuto {
				c.markPassthrough(sourceHash, mode, normMIME)
				return VideoCompatResult{Passthrough: true}, nil
			}
			return VideoCompatResult{}, ErrTooLarge
		}
		if errors.Is(copyErr, ErrInsufficientCacheSpace) {
			return compatFreeSpaceShortfall(mode)
		}
		return VideoCompatResult{}, copyErr
	}
	if closeErr != nil {
		return VideoCompatResult{}, closeErr
	}

	actualInSize := int64(headN) + copied
	if actualInSize < inReserve {
		c.releaseReservation(inReserve - actualInSize)
		inReserve = actualInSize
	}

	info, probeErr := probeVideoFile(ctx, ffprobePath, ffmpegPath, demuxer, inPath)
	if probeErr != nil {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
		}
		return VideoCompatResult{}, probeErr
	}

	needs, copyVideo, copyAudio, err := NeedsTranscode(mode, info, normMIME)
	if err != nil {
		if mode == VideoCompatAuto {
			if errors.Is(err, ErrNoVideoStream) {
				c.markPassthrough(sourceHash, mode, normMIME)
				return VideoCompatResult{Passthrough: true}, nil
			}
			return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
		}
		return VideoCompatResult{}, err
	}
	if !needs {
		c.markPassthrough(sourceHash, mode, normMIME)
		return VideoCompatResult{Passthrough: true}, nil
	}

	// Reserve bounded output staging space alongside live + unlinked pinned + input staging bytes.
	outBudgetCap := c.maxOutputBytes
	if rem := c.remainingBudgetForOutput(cacheDir); rem < outBudgetCap {
		outBudgetCap = rem
	}
	if outBudgetCap <= 0 {
		return VideoCompatResult{}, ErrVideoTranscodeBusy
	}
	outSpaceID, outSpaceReserved, ok := c.reserveOutputCacheFreeMargin(cacheDir, outBudgetCap)
	if !ok {
		return compatFreeSpaceShortfall(mode)
	}
	defer func() {
		if outSpaceID != 0 {
			c.releaseOutputCacheFreeMargin(outSpaceID)
		}
	}()
	if !c.reserveBudget(cacheDir, "", outBudgetCap) {
		return VideoCompatResult{}, ErrVideoTranscodeBusy
	}
	outReserve := outBudgetCap
	defer func() {
		if outReserve > 0 {
			c.releaseReservation(outReserve)
		}
	}()
	if beforeFreeSpaceWriteHook != nil && outSpaceReserved > 0 {
		beforeFreeSpaceWriteHook(outSpaceReserved)
	}

	tmpOut, err := os.CreateTemp(cacheDir, ".compat-out-*.tmp")
	if err != nil {
		return VideoCompatResult{}, err
	}
	outPath := tmpOut.Name()
	_ = tmpOut.Chmod(videoCompatFileMode)
	_ = tmpOut.Close()
	defer os.Remove(outPath)
	c.setOutputCacheFreeMarginPath(outSpaceID, outPath)

	args := buildFFmpegCompatArgs(demuxer, inPath, outPath, info, copyVideo, copyAudio, outBudgetCap)
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	stderr := newLimitedBuffer(maxFFmpegStderrBytes)
	cmd.Stderr = stderr
	runErr := cmd.Run()
	c.releaseOutputCacheFreeMargin(outSpaceID)
	outSpaceID = 0
	if runErr != nil {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
		}
		errMsg := strings.TrimSpace(stderr.String())
		if len(errMsg) > 256 {
			errMsg = errMsg[len(errMsg)-256:]
		}
		if errMsg != "" {
			return VideoCompatResult{}, fmt.Errorf("%w: %v (%s)", ErrVideoTranscodeFailed, runErr, errMsg)
		}
		return VideoCompatResult{}, fmt.Errorf("%w: %v", ErrVideoTranscodeFailed, runErr)
	}

	outETag, outFileInfo, err := hashRegularFileSHA256(cacheDir, filepath.Base(outPath))
	var outSize int64
	if err == nil && outFileInfo != nil {
		outSize = outFileInfo.Size()
	}
	if err != nil || outSize <= 0 || outSize > c.maxOutputBytes || outSize > c.maxBytes {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
		}
		return VideoCompatResult{}, fmt.Errorf("%w: invalid or oversized transcoded output", ErrVideoTranscodeFailed)
	}
	if outSize > outBudgetCap {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
		}
		return VideoCompatResult{}, ErrVideoTranscodeBusy
	}

	// Validate transcoded/remuxed container & output stream before publishing.
	outDemuxer, outContainer, _, outSniffOK := inspectPathBinaryContainer(outPath)
	if !outSniffOK || outContainer != "mp4" {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
		}
		return VideoCompatResult{}, fmt.Errorf("%w: transcoded output is not a valid mp4 container", ErrVideoTranscodeFailed)
	}
	outInfo, outProbeErr := probeVideoFile(ctx, ffprobePath, ffmpegPath, outDemuxer, outPath)
	if outProbeErr == nil && ffprobePath == "" && !copyVideo && outInfo.HasVideo && outInfo.VideoCodec == "h264" && outInfo.VideoLevel <= 0 {
		// FFmpeg's -i summary omits H.264 level; re-encoded outputs carry -level:v 4.1 explicitly.
		outInfo.VideoLevel = 41
	}
	if outProbeErr != nil || !outInfo.HasVideo || outInfo.VideoCodec != "h264" || !is8Bit420PixFmt(outInfo.VideoPixFmt) ||
		(mode == VideoCompatH264 && !isUniversalH264ForStrict(outInfo)) {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true, TransientFallback: true}, nil
		}
		return VideoCompatResult{}, fmt.Errorf("%w: transcoded output failed stream validation", ErrVideoTranscodeFailed)
	}

	variantKey := VariantCacheKey(sourceHash, mode, normMIME)
	finalBase, err := publishedMP4FileName(variantKey, outETag)
	if err != nil {
		return VideoCompatResult{}, err
	}
	finalPath := filepath.Join(cacheDir, finalBase)
	_, pinnedOut, err := c.publishAndPinCacheTempFile(cacheDir, outPath, finalBase, outETag, outSize, true, true, &outReserve)
	if err != nil {
		return VideoCompatResult{}, err
	}
	if afterTranscodePublishHook != nil {
		afterTranscodePublishHook()
	}

	c.mu.Lock()
	prevBase := c.variantFiles[variantKey]
	c.variantFiles[variantKey] = finalBase
	c.mu.Unlock()
	if pinnedOut == nil {
		if cached, ok := c.OpenCached(sourceHash, mode, normMIME); ok {
			pinnedOut = cached.File
		}
	}
	if prevBase != "" && prevBase != finalBase {
		c.removeCacheEntry(cacheDir, prevBase)
	}
	_ = os.Remove(inPath)
	c.releaseReservation(inReserve)
	inReserve = 0
	c.pruneCacheDir(cacheDir, finalBase)
	if pinnedOut == nil {
		return VideoCompatResult{}, os.ErrNotExist
	}

	return VideoCompatResult{
		File:     pinnedOut,
		FilePath: finalPath,
		ETag:     outETag,
		Size:     outSize,
		MIME:     "video/mp4",
	}, nil
}

func inspectPathBinaryContainer(inputPath string) (demuxer, container, brand string, ok bool) {
	f, err := os.Open(inputPath)
	if err != nil {
		return "", "", "", false
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", "", "", false
	}
	return InspectBinaryVideoContainer(buf[:n])
}

func buildFFmpegCompatArgs(
	demuxer, inPath, outPath string,
	info VideoStreamInfo,
	copyVideo, copyAudio bool,
	maxOutputBytes int64,
) []string {
	args := []string{"-y", "-v", "error"}
	args = append(args, demuxerInputFlags(demuxer)...)
	args = append(args, "-i", inPath)
	if info.VideoStreamIndex >= 0 {
		args = append(args, "-map", fmt.Sprintf("0:%d", info.VideoStreamIndex))
	} else {
		args = append(args, "-map", "0:V:0")
	}
	if info.AudioStreamIndex >= 0 {
		args = append(args, "-map", fmt.Sprintf("0:%d", info.AudioStreamIndex))
	}
	args = append(args, "-sn", "-dn")
	if copyVideo {
		args = append(args, "-c:v", "copy")
	} else {
		outW, outH := level41TargetDimensions(info.Width, info.Height)
		vf := videoCompatScaleFilter
		if outW > 0 && outH > 0 {
			vf = fmt.Sprintf("scale=%d:%d,format=yuv420p", outW, outH)
		}
		maxFPS := maxLevel41FPS(outW, outH)
		if info.VideoFPS <= 0 || info.VideoFPS > float64(maxFPS) {
			vf = fmt.Sprintf("%s,fps=%d", vf, maxFPS)
		}
		args = append(args,
			"-c:v", "libx264",
			"-profile:v", "high",
			"-level:v", "4.1",
			"-maxrate", h264EncodeMaxBitrateArg,
			"-bufsize", h264EncodeBufSizeArg,
			"-preset", "veryfast",
			"-crf", "23",
			"-vf", vf,
			"-threads", "2",
		)
	}
	if info.AudioStreamIndex >= 0 {
		if copyAudio {
			args = append(args, "-c:a", "copy")
		} else {
			args = append(args, "-c:a", "aac", "-b:a", "128k")
		}
	}
	if maxOutputBytes > 0 {
		args = append(args, "-fs", strconv.FormatInt(maxOutputBytes, 10))
	}
	args = append(args,
		"-movflags", "+faststart",
		"-f", "mp4",
		outPath,
	)
	return args
}

func (c *VideoCompatCache) scanDiskUsage(cacheDir string) (files []cacheDiskFile, diskBytes int64) {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil, 0
	}
	for _, entry := range entries {
		name := entry.Name()
		if !isManagedCacheFileName(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		sz := info.Size()
		allocSz := fileAllocatedBytesFn(info)
		if allocSz < sz {
			allocSz = sz
		}
		diskBytes += sz
		files = append(files, cacheDiskFile{
			name:      name,
			size:      sz,
			allocSize: allocSz,
			modTime:   info.ModTime(),
		})
	}
	return files, diskBytes
}

type cacheDiskFile struct {
	name      string
	size      int64
	allocSize int64
	modTime   time.Time
}

func (c *VideoCompatCache) detachLinkedPinsLocked(fileName string, fallbackSize int64) {
	pins := c.linkedPins[fileName]
	if len(pins) == 0 {
		return
	}
	size := fallbackSize
	if size <= 0 {
		for _, p := range pins {
			size = p.size
			break
		}
	}
	group := &unlinkedPinGroup{
		size:          size,
		remainingRefs: len(pins),
	}
	for _, p := range pins {
		p.unlinkedGroup = group
	}
	c.unlinkedPinnedBytes += size
	delete(c.linkedPins, fileName)
}

var pruneBeforeRemoveHook func(fileName string)

func (c *VideoCompatCache) removeCacheEntryWithPinCheck(cacheDir, fileName string, fileSize int64, allowPinned bool) (removed bool, skippedPinned bool) {
	if pruneBeforeRemoveHook != nil {
		pruneBeforeRemoveHook(fileName)
	}
	c.mu.Lock()
	if !allowPinned && len(c.linkedPins[fileName]) > 0 {
		c.mu.Unlock()
		return false, true
	}
	if err := os.Remove(filepath.Join(cacheDir, fileName)); err != nil {
		c.mu.Unlock()
		return false, false
	}
	delete(c.hashETags, fileName)
	for vk, mapped := range c.variantFiles {
		if mapped == fileName {
			delete(c.variantFiles, vk)
		}
	}
	c.detachLinkedPinsLocked(fileName, fileSize)
	c.mu.Unlock()
	return true, false
}

func (c *VideoCompatCache) removeCacheEntryLocked(cacheDir, fileName string, fileSize int64) bool {
	removed, _ := c.removeCacheEntryWithPinCheck(cacheDir, fileName, fileSize, true)
	return removed
}

func (c *VideoCompatCache) removeCacheEntryIfSameFile(cacheDir, fileName string, expectedInfo os.FileInfo) {
	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()
	curInfo, err := os.Lstat(filepath.Join(cacheDir, fileName))
	if err != nil || !os.SameFile(curInfo, expectedInfo) {
		return
	}
	_ = c.removeCacheEntryLocked(cacheDir, fileName, curInfo.Size())
}

func (c *VideoCompatCache) removeCacheEntry(cacheDir, fileName string) {
	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()
	info, err := os.Lstat(filepath.Join(cacheDir, fileName))
	if err != nil {
		return
	}
	_ = c.removeCacheEntryLocked(cacheDir, fileName, info.Size())
}

func (c *VideoCompatCache) remainingBudgetLocked(cacheDir string) int64 {
	files, _ := c.scanDiskUsage(cacheDir)
	c.mu.RLock()
	var pinnedLinkedBytes int64
	for _, f := range files {
		if len(c.linkedPins[f.name]) > 0 {
			pinnedLinkedBytes += f.size
		}
	}
	nonReclaimable := pinnedLinkedBytes + c.unlinkedPinnedBytes + c.reservedStagingBytes
	c.mu.RUnlock()
	rem := c.maxBytes - nonReclaimable
	if rem < 0 {
		return 0
	}
	return rem
}

func (c *VideoCompatCache) remainingBudgetForOutput(cacheDir string) int64 {
	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()
	c.pruneWithTargetLocked(cacheDir, "", c.maxBytes, c.maxEntries)
	return c.remainingBudgetLocked(cacheDir)
}

func (c *VideoCompatCache) reserveBudget(cacheDir, keepBase string, bytesToReserve int64) bool {
	if bytesToReserve <= 0 {
		return true
	}
	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()
	c.mu.Lock()
	if c.maxBytes-bytesToReserve-c.reservedStagingBytes-c.unlinkedPinnedBytes < 0 {
		c.mu.Unlock()
		return false
	}
	targetDisk := c.maxBytes - bytesToReserve - c.reservedStagingBytes - c.unlinkedPinnedBytes
	c.mu.Unlock()

	if !c.pruneWithTargetLocked(cacheDir, keepBase, targetDisk, c.maxEntries) {
		return false
	}
	c.mu.Lock()
	c.reservedStagingBytes += bytesToReserve
	c.mu.Unlock()
	return true
}

func (c *VideoCompatCache) releaseReservationLocked(bytesReserved int64) {
	if bytesReserved <= 0 {
		return
	}
	c.reservedStagingBytes -= bytesReserved
	if c.reservedStagingBytes < 0 {
		c.reservedStagingBytes = 0
	}
}

func (c *VideoCompatCache) releaseReservation(bytesReserved int64) {
	if bytesReserved <= 0 {
		return
	}
	c.mu.Lock()
	c.releaseReservationLocked(bytesReserved)
	c.mu.Unlock()
}

func (c *VideoCompatCache) pruneCacheDir(cacheDir, keepBase string) {
	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()
	c.mu.RLock()
	targetDisk := c.maxBytes - c.unlinkedPinnedBytes - c.reservedStagingBytes
	c.mu.RUnlock()
	if targetDisk < 0 {
		targetDisk = 0
	}
	c.pruneWithTargetLocked(cacheDir, keepBase, targetDisk, c.maxEntries)
}

func (c *VideoCompatCache) pruneWithTargetLocked(cacheDir, keepBase string, maxDiskBytes int64, maxEntries int) bool {
	sweepStaleTempFiles(cacheDir, staleTempAge)
	files, totalDisk := c.scanDiskUsage(cacheDir)
	if totalDisk <= maxDiskBytes && len(files) <= maxEntries {
		return true
	}
	c.mu.RLock()
	pinned := make(map[string]bool, len(files))
	for _, f := range files {
		if len(c.linkedPins[f.name]) > 0 {
			pinned[f.name] = true
		}
	}
	c.mu.RUnlock()

	// Evict unpinned idle files first before unlinking any open pinned FD, because
	// removing an open FD does not free OS inode space until its HTTP transfer completes.
	sort.Slice(files, func(i, j int) bool {
		pi := pinned[files[i].name]
		pj := pinned[files[j].name]
		if pi != pj {
			return !pi
		}
		return files[i].modTime.Before(files[j].modTime)
	})
	remaining := len(files)
	for _, f := range files {
		if totalDisk <= maxDiskBytes && remaining <= maxEntries {
			break
		}
		if f.name == keepBase {
			continue
		}
		// Skip pinned files during prune (both for disk budget and entry count) so
		// active HTTP transfers and in-flight HoldPin descriptors remain accessible.
		// Recheck pins under c.mu atomically with os.Remove so a concurrent
		// publisher pin is never unlinked.
		removed, skippedPinned := c.removeCacheEntryWithPinCheck(cacheDir, f.name, f.size, false)
		if removed {
			totalDisk -= f.size
			remaining--
		} else if skippedPinned {
			continue
		}
	}
	return totalDisk <= maxDiskBytes
}

// HashBytesSHA256 returns the lowercase hex SHA-256 digest of data.
func HashBytesSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
