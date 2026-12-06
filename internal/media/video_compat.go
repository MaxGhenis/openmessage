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
)

const (
	defaultVideoCompatMaxBytes   = 512 << 20
	defaultVideoCompatMaxEntries = 128
	defaultVideoCompatMaxRefs    = 512
	defaultVideoCompatMaxPass    = 1024
	defaultMaxOutputBytes        = 128 << 20
	maxConcurrentVideoTranscodes = 2
	maxQueuedVideoJobs           = 8
	maxConcurrentLegacyFetches   = 4
	maxQueuedLegacyFetches       = 16
	workerWaitTimeout            = 15 * time.Second
	videoProbeTimeout            = 15 * time.Second
	videoTranscodeTimeout        = 120 * time.Second
	maxProbeStdoutBytes          = 256 << 10
	maxFFmpegStderrBytes         = 16 << 10
	staleTempAge                 = 10 * time.Minute
	videoCompatDirMode           = 0o700
	videoCompatFileMode          = 0o600
	videoCompatScaleFilter       = "scale=w='min(1920,iw)':h='min(1920,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2,format=yuv420p"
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
	AudioCodec       string
	Container        string
	Demuxer          string
}

// VideoCompatResult describes the outcome of resolving a video for playback.
// When File is non-nil, the caller owns it and must Close it after serving.
type VideoCompatResult struct {
	Passthrough bool
	File        *os.File
	FilePath    string
	ETag        string
	Size        int64
	MIME        string
}

// VideoCompatLegacyResolved caches legacy v1 source resolution results in memory.
type VideoCompatLegacyResolved struct {
	Passthrough bool
	SourceHash  string
	ETag        string
	Size        int64
	RawData     []byte
	MIME        string
}

type videoCompatRefEntry struct {
	sourceHash  string
	mime        string
	passthrough bool
}

// VideoCompatCache probes and transcodes incompatible video payloads into a
// bounded, private on-disk cache of faststart H.264/AAC MP4 files.
type VideoCompatCache struct {
	dir            string
	maxBytes       int64
	maxEntries     int
	maxInputBytes  int64
	maxOutputBytes int64

	initOnce sync.Once
	initErr  error

	group    singleflight.Group
	refGroup singleflight.Group

	sem         chan struct{}
	queuedJobs  atomic.Int32
	fetchSem    chan struct{}
	queuedFetch atomic.Int32

	mu            sync.RWMutex
	passthrough   map[string]struct{}
	hashETags     map[string]string
	refIndex      map[string]videoCompatRefEntry
	refTranscoded map[string]string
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
		dir:            strings.TrimSpace(dir),
		maxBytes:       defaultVideoCompatMaxBytes,
		maxEntries:     defaultVideoCompatMaxEntries,
		maxInputBytes:  maxIn,
		maxOutputBytes: maxOut,
		sem:            make(chan struct{}, maxConcurrentVideoTranscodes),
		fetchSem:       make(chan struct{}, maxConcurrentLegacyFetches),
		passthrough:    make(map[string]struct{}),
		hashETags:      make(map[string]string),
		refIndex:       make(map[string]videoCompatRefEntry),
		refTranscoded:  make(map[string]string),
	}
}

// MaxInputBytes returns the configured source byte cap for transcoding and
// legacy compatibility caching.
func (c *VideoCompatCache) MaxInputBytes() int64 {
	if c == nil || c.maxInputBytes <= 0 {
		return messaging.DefaultMaxMediaBytes
	}
	return c.maxInputBytes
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
	if len(header) >= 12 {
		if bytes.Equal(header[4:8], []byte("ftyp")) {
			boxSize := binary.BigEndian.Uint32(header[:4])
			if boxSize >= 12 && isPrintableASCII(header[8:12]) {
				return "mov,mp4,m4a,3gp,3g2,mj2", true
			}
		}
		// Classic QuickTime MOV files without an initial ftyp atom begin with a
		// binary 32-bit big-endian size and a known top-level atom tag.
		if header[0] == 0 && header[1] == 0 {
			boxSize := binary.BigEndian.Uint32(header[:4])
			tag := string(header[4:8])
			if boxSize >= 8 && (tag == "wide" || tag == "moov" || tag == "mdat" || tag == "free") {
				return "mov,mp4,m4a,3gp,3g2,mj2", true
			}
		}
	}
	// Matroska / WebM EBML header
	if len(header) >= 4 && bytes.Equal(header[:4], []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		return "matroska,webm", true
	}
	// RIFF AVI
	if len(header) >= 12 && bytes.Equal(header[0:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("AVI ")) {
		return "avi", true
	}
	// Ogg
	if len(header) >= 4 && bytes.Equal(header[:4], []byte("OggS")) {
		return "ogg", true
	}
	// ASF / WMV GUID
	if len(header) >= 16 && bytes.Equal(header[:16], []byte{
		0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11,
		0xa6, 0xd9, 0x00, 0xaa, 0x00, 0x62, 0xce, 0x6c,
	}) {
		return "asf", true
	}
	// FLV
	if len(header) >= 4 && bytes.Equal(header[:4], []byte{'F', 'L', 'V', 0x01}) {
		return "flv", true
	}
	return "", false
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
		Index       int    `json:"index"`
		CodecType   string `json:"codec_type"`
		CodecName   string `json:"codec_name"`
		Profile     string `json:"profile"`
		Level       int    `json:"level"`
		PixFmt      string `json:"pix_fmt"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Format struct {
		FormatName string `json:"format_name"`
	} `json:"format"`
}

func probeVideoFile(ctx context.Context, ffprobePath, ffmpegPath, demuxer, inputPath string) (VideoStreamInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, videoProbeTimeout)
	defer cancel()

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
		info := VideoStreamInfo{
			VideoStreamIndex: -1,
			AudioStreamIndex: -1,
			Container:        strings.ToLower(strings.TrimSpace(parsed.Format.FormatName)),
			Demuxer:          demuxer,
		}
		for _, s := range parsed.Streams {
			switch strings.ToLower(s.CodecType) {
			case "video":
				if s.Disposition.AttachedPic != 0 {
					continue
				}
				if !info.HasVideo {
					info.HasVideo = true
					info.VideoStreamIndex = s.Index
					info.VideoCodec = strings.ToLower(strings.TrimSpace(s.CodecName))
					info.VideoProfile = strings.ToLower(strings.TrimSpace(s.Profile))
					info.VideoLevel = s.Level
					info.VideoPixFmt = strings.ToLower(strings.TrimSpace(s.PixFmt))
					info.Width = s.Width
					info.Height = s.Height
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
	info.Demuxer = demuxer
	return info, nil
}

var (
	reFFmpegInput = regexp.MustCompile(`(?m)^Input #0,\s*([^,]+(?:,[^,\s]+)*),\s*from\b`)
	reFFmpegVideo = regexp.MustCompile(`^\s*Stream #0:(\d+)[^:]*:\s*Video:\s*([A-Za-z0-9_.-]+)(?:\s*\(([^)]+)\))?[^,]*,\s*([A-Za-z0-9_]+)(?:\s*\([^)]*\))?(?:[^,]*,\s*(\d+)x(\d+))?`)
	reFFmpegAudio = regexp.MustCompile(`^\s*Stream #0:(\d+)[^:]*:\s*Audio:\s*([A-Za-z0-9_.-]+)`)
)

func parseFFmpegInspectOutput(text string) (VideoStreamInfo, error) {
	info := VideoStreamInfo{
		VideoStreamIndex: -1,
		AudioStreamIndex: -1,
	}
	if m := reFFmpegInput.FindStringSubmatch(text); len(m) >= 2 {
		info.Container = strings.ToLower(strings.TrimSpace(m[1]))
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
	return true
}

// NeedsTranscode determines whether a probed video should be transcoded (or
// remuxed) for the requested compatibility mode.
func NeedsTranscode(mode VideoCompatMode, info VideoStreamInfo, resolvedMIME string) (needs bool, copyVideo bool, copyAudio bool, err error) {
	if !info.HasVideo {
		return false, false, false, ErrNoVideoStream
	}
	normMIME := NormalizeMIME(resolvedMIME)
	isMP4 := containerHasToken(info.Container, "mp4")
	isWebM := containerHasToken(info.Container, "webm")

	isMP4AudioSafe := info.AudioCodec == "" || info.AudioCodec == "aac" || info.AudioCodec == "mp3"
	canCopyAudio := (info.AudioCodec == "aac" && isMP4) || info.AudioCodec == "mp3"

	switch mode {
	case VideoCompatAuto:
		isH264Auto := isSafeH264ForAuto(info)
		isWebAudioSafe := isMP4AudioSafe ||
			((info.AudioCodec == "opus" || info.AudioCodec == "vorbis" || info.AudioCodec == "flac") && isWebM)
		isWebVideoSafe := isH264Auto ||
			((info.VideoCodec == "vp8" || info.VideoCodec == "vp9" || info.VideoCodec == "av1") &&
				(isWebM || (isMP4 && normMIME == "video/mp4")))
		if isWebVideoSafe && isWebAudioSafe && (normMIME == "video/mp4" || normMIME == "video/webm") {
			return false, false, false, nil
		}
		if isH264Auto && isMP4AudioSafe && isMP4 {
			return true, true, canCopyAudio, nil
		}
		return true, false, canCopyAudio, nil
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
		sweepStaleTempFiles(abs, staleTempAge)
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
	return abs, nil
}

func sweepStaleTempFiles(cacheDir string, maxAge time.Duration) {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return
	}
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
			_ = os.Remove(filepath.Join(cacheDir, name))
		}
	}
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

func (c *VideoCompatCache) cacheFileName(sourceHash, ext string) (string, error) {
	if !isValidSHA256Hex(sourceHash) {
		return "", fmt.Errorf("invalid source hash")
	}
	if ext != ".mp4" && ext != ".orig" {
		return "", fmt.Errorf("invalid cache extension %q", ext)
	}
	return sourceHash + ext, nil
}

// OpenCachedByHash opens an existing cached transcoded MP4 with an independent
// file descriptor, validating cache root and file identity without following symlinks.
func (c *VideoCompatCache) OpenCachedByHash(sourceHash string) (VideoCompatResult, bool) {
	return c.openCachedEntry(sourceHash, ".mp4", "video/mp4")
}

func (c *VideoCompatCache) openCachedEntry(sourceHash, ext, mime string) (VideoCompatResult, bool) {
	if c == nil || !isValidSHA256Hex(sourceHash) {
		return VideoCompatResult{}, false
	}
	dir := c.currentDir()
	if dir == "" {
		return VideoCompatResult{}, false
	}
	baseName, err := c.cacheFileName(sourceHash, ext)
	if err != nil {
		return VideoCompatResult{}, false
	}
	f, info, err := openRegularNoSymlink(dir, baseName)
	if err != nil {
		return VideoCompatResult{}, false
	}
	if info.Size() <= 0 {
		_ = f.Close()
		return VideoCompatResult{}, false
	}
	etagKey := sourceHash + ext
	etag := c.getOrComputeFileETag(etagKey, f, sourceHash, ext)
	if etag == "" {
		_ = f.Close()
		return VideoCompatResult{}, false
	}
	if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
		_ = f.Close()
		return VideoCompatResult{}, false
	}
	return VideoCompatResult{
		File:     f,
		FilePath: filepath.Join(dir, baseName),
		ETag:     etag,
		Size:     info.Size(),
		MIME:     mime,
	}, true
}

func (c *VideoCompatCache) getOrComputeFileETag(etagKey string, f *os.File, sourceHash, ext string) string {
	c.mu.RLock()
	etag := c.hashETags[etagKey]
	c.mu.RUnlock()
	if etag != "" {
		return etag
	}
	if ext == ".orig" {
		c.mu.Lock()
		c.hashETags[etagKey] = sourceHash
		c.mu.Unlock()
		return sourceHash
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return ""
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	sum := hex.EncodeToString(h.Sum(nil))
	c.mu.Lock()
	c.hashETags[etagKey] = sum
	c.mu.Unlock()
	return sum
}

func hashFileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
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
	if c == nil || !isValidSHA256Hex(sourceHash) {
		return fmt.Errorf("invalid source hash")
	}
	if int64(len(data)) <= 0 || int64(len(data)) > c.maxInputBytes || int64(len(data)) > c.maxBytes {
		return ErrTooLarge
	}
	cacheDir, err := c.ensureDir()
	if err != nil {
		return err
	}
	baseName, err := c.cacheFileName(sourceHash, ".orig")
	if err != nil {
		return err
	}
	finalPath := filepath.Join(cacheDir, baseName)
	if f, info, err := openRegularNoSymlink(cacheDir, baseName); err == nil {
		_ = f.Close()
		if info.Size() == int64(len(data)) {
			return nil
		}
	}
	tmpOut, err := os.CreateTemp(cacheDir, ".compat-orig-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpOut.Name()
	defer os.Remove(tmpPath)
	_ = tmpOut.Chmod(videoCompatFileMode)
	if _, err := tmpOut.Write(data); err != nil {
		_ = tmpOut.Close()
		return err
	}
	if err := tmpOut.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, videoCompatFileMode); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return err
	}
	c.mu.Lock()
	c.hashETags[sourceHash+".orig"] = sourceHash
	c.mu.Unlock()
	c.pruneCacheDir(cacheDir, baseName)
	return nil
}

// LookupLegacyRef checks the bounded in-memory v1 ref index for a previously
// resolved legacy attachment and returns an independent pinned FD when cached.
func (c *VideoCompatCache) LookupLegacyRef(refKey string, mode VideoCompatMode) (VideoCompatResult, bool) {
	if c == nil || refKey == "" {
		return VideoCompatResult{}, false
	}
	c.mu.RLock()
	transcodedHash, hasTranscoded := c.refTranscoded[refKey]
	entry, ok := c.refIndex[refKey+":"+string(mode)]
	c.mu.RUnlock()
	if hasTranscoded {
		if res, hit := c.OpenCachedByHash(transcodedHash); hit {
			return res, true
		}
	}
	if !ok {
		return VideoCompatResult{}, false
	}
	if entry.passthrough {
		if res, hit := c.openCachedEntry(entry.sourceHash, ".orig", entry.mime); hit {
			res.Passthrough = true
			return res, true
		}
	}
	return VideoCompatResult{}, false
}

// StoreLegacyRef records a legacy v1 ref resolution in the bounded in-memory index.
func (c *VideoCompatCache) StoreLegacyRef(refKey string, mode VideoCompatMode, sourceHash, resolvedMIME string, passthrough bool) {
	if c == nil || refKey == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !passthrough {
		if len(c.refTranscoded) >= defaultVideoCompatMaxRefs {
			c.refTranscoded = make(map[string]string)
		}
		c.refTranscoded[refKey] = sourceHash
		return
	}
	if len(c.refIndex) >= defaultVideoCompatMaxRefs {
		c.refIndex = make(map[string]videoCompatRefEntry)
	}
	c.refIndex[refKey+":"+string(mode)] = videoCompatRefEntry{
		sourceHash:  sourceHash,
		mime:        resolvedMIME,
		passthrough: true,
	}
}

// AcquireLegacyFetch bounds concurrent legacy transport media downloads.
func (c *VideoCompatCache) AcquireLegacyFetch(ctx context.Context) (func(), error) {
	if c == nil {
		return func() {}, nil
	}
	if c.queuedFetch.Add(1) > maxQueuedLegacyFetches {
		c.queuedFetch.Add(-1)
		return nil, ErrVideoTranscodeBusy
	}
	defer c.queuedFetch.Add(-1)

	waitCtx, cancel := context.WithTimeout(ctx, workerWaitTimeout)
	defer cancel()
	select {
	case c.fetchSem <- struct{}{}:
		return func() { <-c.fetchSem }, nil
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrVideoTranscodeBusy
	}
}

func (c *VideoCompatCache) acquireWorkerSlot(ctx context.Context) (func(), error) {
	if c.queuedJobs.Add(1) > maxQueuedVideoJobs {
		c.queuedJobs.Add(-1)
		return nil, ErrVideoTranscodeBusy
	}
	defer c.queuedJobs.Add(-1)

	waitCtx, cancel := context.WithTimeout(ctx, workerWaitTimeout)
	defer cancel()
	select {
	case c.sem <- struct{}{}:
		return func() { <-c.sem }, nil
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrVideoTranscodeBusy
	}
}

// DoLegacyRef coalesces concurrent legacy v1 attachment fetches/transcodes for
// the same message reference while respecting caller cancellation.
func (c *VideoCompatCache) DoLegacyRef(
	ctx context.Context,
	key string,
	fn func(context.Context) (VideoCompatLegacyResolved, error),
) (VideoCompatLegacyResolved, error) {
	if err := ctx.Err(); err != nil {
		return VideoCompatLegacyResolved{}, err
	}
	workBase := context.WithoutCancel(ctx)
	ch := c.refGroup.DoChan(key, func() (any, error) {
		workCtx, cancel := context.WithTimeout(workBase, videoTranscodeTimeout)
		defer cancel()
		return fn(workCtx)
	})
	select {
	case <-ctx.Done():
		return VideoCompatLegacyResolved{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return VideoCompatLegacyResolved{}, res.Err
		}
		return res.Val.(VideoCompatLegacyResolved), nil
	}
}

// ResolveReader inspects and, if needed, transcodes a video opened via openSource.
// sourceHash must be the lowercase hex SHA-256 of the source bytes, and
// sourceSizeHint is the known byte size (or <0 if unknown). When a transcoded
// file is returned, VideoCompatResult.File is an open, caller-owned *os.File.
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
	if cached, ok := c.OpenCachedByHash(sourceHash); ok {
		return cached, nil
	}
	normMIME := NormalizeMIME(resolvedMIME)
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
		return VideoCompatResult{Passthrough: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return VideoCompatResult{}, err
	}

	workBase := context.WithoutCancel(ctx)
	key := passthroughCacheKey(sourceHash, mode, normMIME)
	ch := c.group.DoChan(key, func() (any, error) {
		workCtx, cancel := context.WithTimeout(workBase, videoTranscodeTimeout)
		defer cancel()
		return c.resolveUncached(workCtx, openSource, sourceHash, normMIME, mode, ffmpegPath, ffprobePath)
	})
	var sfRes VideoCompatResult
	select {
	case <-ctx.Done():
		return VideoCompatResult{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return VideoCompatResult{}, res.Err
		}
		sfRes = res.Val.(VideoCompatResult)
	}
	if sfRes.Passthrough {
		return VideoCompatResult{Passthrough: true}, nil
	}
	// Open an independent pinned file descriptor per caller so concurrent HTTP
	// Range callers never share one seek offset, and fail cleanly if evicted.
	if pinned, ok := c.OpenCachedByHash(sourceHash); ok {
		return pinned, nil
	}
	return VideoCompatResult{}, os.ErrNotExist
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
	mode VideoCompatMode,
	ffmpegPath, ffprobePath string,
) (VideoCompatResult, error) {
	if cached, ok := c.OpenCachedByHash(sourceHash); ok {
		_ = cached.File.Close()
		cached.File = nil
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

	if cached, ok := c.OpenCachedByHash(sourceHash); ok {
		_ = cached.File.Close()
		cached.File = nil
		return cached, nil
	}
	if c.isPassthrough(sourceHash, mode, normMIME) {
		return VideoCompatResult{Passthrough: true}, nil
	}

	cacheDir, err := c.ensureDir()
	if err != nil {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, err
	}
	finalBase, err := c.cacheFileName(sourceHash, ".mp4")
	if err != nil {
		return VideoCompatResult{}, err
	}
	finalPath := filepath.Join(cacheDir, finalBase)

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

	tmpIn, err := os.CreateTemp(cacheDir, ".compat-in-*.tmp")
	if err != nil {
		_ = rc.Close()
		return VideoCompatResult{}, err
	}
	inPath := tmpIn.Name()
	defer os.Remove(inPath)

	_ = tmpIn.Chmod(videoCompatFileMode)
	if _, err := tmpIn.Write(headBuf[:headN]); err != nil {
		_ = tmpIn.Close()
		_ = rc.Close()
		return VideoCompatResult{}, err
	}
	remainingCap := c.maxInputBytes - int64(headN)
	if remainingCap < 0 {
		remainingCap = 0
	}
	limited := io.LimitReader(rc, remainingCap+1)
	copied, copyErr := io.Copy(tmpIn, limited)
	closeErr := tmpIn.Close()
	_ = rc.Close()
	if copyErr != nil {
		return VideoCompatResult{}, copyErr
	}
	if closeErr != nil {
		return VideoCompatResult{}, closeErr
	}
	if copied > remainingCap {
		if mode == VideoCompatAuto {
			c.markPassthrough(sourceHash, mode, normMIME)
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, ErrTooLarge
	}

	info, probeErr := probeVideoFile(ctx, ffprobePath, ffmpegPath, demuxer, inPath)
	if probeErr != nil {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, probeErr
	}

	needs, copyVideo, copyAudio, err := NeedsTranscode(mode, info, normMIME)
	if err != nil {
		if mode == VideoCompatAuto {
			c.markPassthrough(sourceHash, mode, normMIME)
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, err
	}
	if !needs {
		c.markPassthrough(sourceHash, mode, normMIME)
		return VideoCompatResult{Passthrough: true}, nil
	}

	tmpOut, err := os.CreateTemp(cacheDir, ".compat-out-*.tmp")
	if err != nil {
		return VideoCompatResult{}, err
	}
	outPath := tmpOut.Name()
	_ = tmpOut.Chmod(videoCompatFileMode)
	_ = tmpOut.Close()
	defer os.Remove(outPath)

	args := buildFFmpegCompatArgs(demuxer, inPath, outPath, info.VideoStreamIndex, info.AudioStreamIndex, copyVideo, copyAudio, c.maxOutputBytes)
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	stderr := newLimitedBuffer(maxFFmpegStderrBytes)
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true}, nil
		}
		errMsg := strings.TrimSpace(stderr.String())
		if len(errMsg) > 256 {
			errMsg = errMsg[len(errMsg)-256:]
		}
		if errMsg != "" {
			return VideoCompatResult{}, fmt.Errorf("%w: %v (%s)", ErrVideoTranscodeFailed, err, errMsg)
		}
		return VideoCompatResult{}, fmt.Errorf("%w: %v", ErrVideoTranscodeFailed, err)
	}

	outETag, outSize, err := hashFileSHA256(outPath)
	if err != nil || outSize <= 0 || outSize > c.maxOutputBytes || outSize > c.maxBytes {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, fmt.Errorf("%w: invalid or oversized transcoded output", ErrVideoTranscodeFailed)
	}
	if err := os.Chmod(outPath, videoCompatFileMode); err != nil {
		return VideoCompatResult{}, err
	}
	if err := os.Rename(outPath, finalPath); err != nil {
		return VideoCompatResult{}, err
	}

	c.mu.Lock()
	c.hashETags[sourceHash+".mp4"] = outETag
	c.mu.Unlock()
	c.pruneCacheDir(cacheDir, finalBase)

	return VideoCompatResult{
		FilePath: finalPath,
		ETag:     outETag,
		Size:     outSize,
		MIME:     "video/mp4",
	}, nil
}

func buildFFmpegCompatArgs(
	demuxer, inPath, outPath string,
	videoStreamIndex, audioStreamIndex int,
	copyVideo, copyAudio bool,
	maxOutputBytes int64,
) []string {
	args := []string{"-y", "-v", "error"}
	args = append(args, demuxerInputFlags(demuxer)...)
	args = append(args, "-i", inPath)
	if videoStreamIndex >= 0 {
		args = append(args, "-map", fmt.Sprintf("0:%d", videoStreamIndex))
	} else {
		args = append(args, "-map", "0:V:0")
	}
	if audioStreamIndex >= 0 {
		args = append(args, "-map", fmt.Sprintf("0:%d", audioStreamIndex))
	}
	args = append(args, "-sn", "-dn")
	if copyVideo {
		args = append(args, "-c:v", "copy")
	} else {
		args = append(args,
			"-c:v", "libx264",
			"-profile:v", "high",
			"-level:v", "4.1",
			"-preset", "veryfast",
			"-crf", "23",
			"-vf", videoCompatScaleFilter,
			"-threads", "2",
		)
	}
	if audioStreamIndex >= 0 {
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

func (c *VideoCompatCache) pruneCacheDir(cacheDir, keepBase string) {
	sweepStaleTempFiles(cacheDir, staleTempAge)
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return
	}
	type cacheFile struct {
		name    string
		size    int64
		modTime time.Time
	}
	var files []cacheFile
	var totalBytes int64
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || (!strings.HasSuffix(name, ".mp4") && !strings.HasSuffix(name, ".orig")) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		totalBytes += info.Size()
		files = append(files, cacheFile{
			name:    name,
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	}
	if totalBytes <= c.maxBytes && len(files) <= c.maxEntries {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})
	remaining := len(files)
	for _, f := range files {
		if totalBytes <= c.maxBytes && remaining <= c.maxEntries {
			break
		}
		if f.name == keepBase {
			continue
		}
		if err := os.Remove(filepath.Join(cacheDir, f.name)); err == nil {
			totalBytes -= f.size
			remaining--
			c.mu.Lock()
			delete(c.hashETags, f.name)
			c.mu.Unlock()
		}
	}
}

// HashBytesSHA256 returns the lowercase hex SHA-256 digest of data.
func HashBytesSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
