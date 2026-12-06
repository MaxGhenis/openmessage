package media

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"strings"
	"sync"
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
)

const (
	defaultVideoCompatMaxBytes   = 512 << 20
	defaultVideoCompatMaxEntries = 128
	defaultVideoCompatMaxRefs    = 512
	defaultVideoCompatMaxPass    = 1024
	maxConcurrentVideoTranscodes = 2
	videoProbeTimeout            = 15 * time.Second
	videoTranscodeTimeout        = 120 * time.Second
	videoCompatDirMode           = 0o700
	videoCompatFileMode          = 0o600
	videoCompatScaleFilter       = "scale=w='min(1920,iw)':h='min(1920,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2,format=yuv420p"
)

var (
	ffmpegVideoCapMu    sync.Mutex
	ffmpegVideoCapCache = make(map[videoToolCapKey]bool)
)

type videoToolCapKey struct {
	path        string
	size        int64
	modTimeNano int64
}

// VideoStreamInfo describes the demuxed primary video/audio tracks of a media file.
type VideoStreamInfo struct {
	HasVideo    bool
	HasAudio    bool
	VideoCodec  string
	VideoPixFmt string
	AudioCodec  string
	Container   string
}

// VideoCompatResult describes the outcome of resolving a video for playback.
type VideoCompatResult struct {
	Passthrough bool
	FilePath    string
	ETag        string
	Size        int64
}

// VideoCompatLegacyResolved caches legacy v1 source resolution results in memory.
type VideoCompatLegacyResolved struct {
	Passthrough bool
	FilePath    string
	ETag        string
	Size        int64
	RawData     []byte
	MIME        string
}

type videoCompatRefEntry struct {
	sourceHash  string
	passthrough bool
}

// VideoCompatCache probes and transcodes incompatible video payloads into a
// bounded, private on-disk cache of faststart H.264/AAC MP4 files.
type VideoCompatCache struct {
	dir           string
	maxBytes      int64
	maxEntries    int
	maxInputBytes int64

	initOnce sync.Once
	initErr  error

	group    singleflight.Group
	refGroup singleflight.Group
	sem      chan struct{}

	mu            sync.RWMutex
	passthrough   map[string]struct{}
	hashETags     map[string]string
	refIndex      map[string]videoCompatRefEntry
	refTranscoded map[string]string
}

// NewVideoCompatCache constructs a cache rooted at dir. When dir is empty, a
// private temporary directory is created lazily on first transcode.
func NewVideoCompatCache(dir string) *VideoCompatCache {
	return &VideoCompatCache{
		dir:           strings.TrimSpace(dir),
		maxBytes:      defaultVideoCompatMaxBytes,
		maxEntries:    defaultVideoCompatMaxEntries,
		maxInputBytes: messaging.DefaultMaxMediaBytes,
		sem:           make(chan struct{}, maxConcurrentVideoTranscodes),
		passthrough:   make(map[string]struct{}),
		hashETags:     make(map[string]string),
		refIndex:      make(map[string]videoCompatRefEntry),
		refTranscoded: make(map[string]string),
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

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-encoders").Output()
	supported := false
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[1] == "libx264" {
				supported = true
				break
			}
		}
	}
	ffmpegVideoCapMu.Lock()
	ffmpegVideoCapCache[key] = supported
	ffmpegVideoCapMu.Unlock()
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

type ffprobeJSONOutput struct {
	Streams []struct {
		CodecType   string `json:"codec_type"`
		CodecName   string `json:"codec_name"`
		PixFmt      string `json:"pix_fmt"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Format struct {
		FormatName string `json:"format_name"`
	} `json:"format"`
}

func probeVideoFile(ctx context.Context, ffprobePath, ffmpegPath, inputPath string) (VideoStreamInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, videoProbeTimeout)
	defer cancel()

	if ffprobePath != "" {
		cmd := exec.CommandContext(probeCtx, ffprobePath,
			"-v", "quiet",
			"-print_format", "json",
			"-show_streams",
			"-show_format",
			inputPath,
		)
		out, err := cmd.Output()
		if err != nil {
			return VideoStreamInfo{}, fmt.Errorf("%w: ffprobe: %v", ErrVideoTranscodeFailed, err)
		}
		var parsed ffprobeJSONOutput
		if err := json.Unmarshal(out, &parsed); err != nil {
			return VideoStreamInfo{}, fmt.Errorf("%w: parse ffprobe output: %v", ErrVideoTranscodeFailed, err)
		}
		var info VideoStreamInfo
		info.Container = strings.ToLower(strings.TrimSpace(parsed.Format.FormatName))
		for _, s := range parsed.Streams {
			switch strings.ToLower(s.CodecType) {
			case "video":
				if s.Disposition.AttachedPic != 0 {
					continue
				}
				if !info.HasVideo {
					info.HasVideo = true
					info.VideoCodec = strings.ToLower(strings.TrimSpace(s.CodecName))
					info.VideoPixFmt = strings.ToLower(strings.TrimSpace(s.PixFmt))
				}
			case "audio":
				if !info.HasAudio {
					info.HasAudio = true
					info.AudioCodec = strings.ToLower(strings.TrimSpace(s.CodecName))
				}
			}
		}
		return info, nil
	}

	// Fallback when only ffmpeg (without ffprobe) is present.
	cmd := exec.CommandContext(probeCtx, ffmpegPath, "-hide_banner", "-i", inputPath)
	out, _ := cmd.CombinedOutput()
	return parseFFmpegInspectOutput(string(out))
}

var (
	reFFmpegInput = regexp.MustCompile(`(?m)^Input #0,\s*([^,]+(?:,[^,\s]+)*),\s*from\b`)
	reFFmpegVideo = regexp.MustCompile(`(?m)^\s*Stream #\d+:\d+[^:]*:\s*Video:\s*([A-Za-z0-9_.-]+)(?:[^,]*),\s*([A-Za-z0-9_]+)`)
	reFFmpegAudio = regexp.MustCompile(`(?m)^\s*Stream #\d+:\d+[^:]*:\s*Audio:\s*([A-Za-z0-9_.-]+)`)
)

func parseFFmpegInspectOutput(text string) (VideoStreamInfo, error) {
	var info VideoStreamInfo
	if m := reFFmpegInput.FindStringSubmatch(text); len(m) >= 2 {
		info.Container = strings.ToLower(strings.TrimSpace(m[1]))
	}
	if m := reFFmpegVideo.FindStringSubmatch(text); len(m) >= 3 {
		info.HasVideo = true
		info.VideoCodec = strings.ToLower(strings.TrimSpace(m[1]))
		info.VideoPixFmt = strings.ToLower(strings.TrimSpace(m[2]))
	}
	if m := reFFmpegAudio.FindStringSubmatch(text); len(m) >= 2 {
		info.HasAudio = true
		info.AudioCodec = strings.ToLower(strings.TrimSpace(m[1]))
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

// NeedsTranscode determines whether a probed video should be transcoded (or
// remuxed) for the requested compatibility mode.
func NeedsTranscode(mode VideoCompatMode, info VideoStreamInfo, resolvedMIME string) (needs bool, copyVideo bool, copyAudio bool, err error) {
	if !info.HasVideo {
		return false, false, false, ErrNoVideoStream
	}
	normMIME := NormalizeMIME(resolvedMIME)
	isMP4 := containerHasToken(info.Container, "mp4")
	isWebM := containerHasToken(info.Container, "webm")

	isH264Safe := info.VideoCodec == "h264" && is8Bit420PixFmt(info.VideoPixFmt)
	isMP4AudioSafe := info.AudioCodec == "" || info.AudioCodec == "aac" || info.AudioCodec == "mp3"
	canCopyAudio := (info.AudioCodec == "aac" && isMP4) || info.AudioCodec == "mp3"

	switch mode {
	case VideoCompatAuto:
		isWebAudioSafe := isMP4AudioSafe ||
			((info.AudioCodec == "opus" || info.AudioCodec == "vorbis" || info.AudioCodec == "flac") && isWebM)
		isWebVideoSafe := isH264Safe ||
			((info.VideoCodec == "vp8" || info.VideoCodec == "vp9" || info.VideoCodec == "av1") &&
				(isWebM || (isMP4 && normMIME == "video/mp4")))
		if isWebVideoSafe && isWebAudioSafe && (normMIME == "video/mp4" || normMIME == "video/webm") {
			return false, false, false, nil
		}
		if isH264Safe && isMP4AudioSafe && isMP4 {
			return true, true, canCopyAudio, nil
		}
		return true, false, canCopyAudio, nil
	case VideoCompatH264:
		if isH264Safe && isMP4AudioSafe && isMP4 && normMIME == "video/mp4" {
			return false, false, false, nil
		}
		if isH264Safe && isMP4AudioSafe && isMP4 {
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
		if info, err := os.Lstat(abs); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				c.initErr = fmt.Errorf("video compat cache root %q must be a real directory", abs)
				return
			}
			if err := os.Chmod(abs, videoCompatDirMode); err != nil {
				c.initErr = err
				return
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(abs, videoCompatDirMode); err != nil {
				c.initErr = err
				return
			}
			if err := os.Chmod(abs, videoCompatDirMode); err != nil {
				c.initErr = err
				return
			}
		} else {
			c.initErr = err
			return
		}
		c.mu.Lock()
		c.dir = abs
		c.mu.Unlock()
	})
	if c.initErr != nil {
		return "", c.initErr
	}
	return c.currentDir(), nil
}

func (c *VideoCompatCache) cacheFilePath(dir, sourceHash string) (string, error) {
	if !isValidSHA256Hex(sourceHash) {
		return "", fmt.Errorf("invalid source hash")
	}
	return filepath.Join(dir, sourceHash+".mp4"), nil
}

// LookupCachedByHash returns an existing cached transcoded MP4 if present on disk.
func (c *VideoCompatCache) LookupCachedByHash(sourceHash string) (VideoCompatResult, bool) {
	if c == nil || !isValidSHA256Hex(sourceHash) {
		return VideoCompatResult{}, false
	}
	dir := c.currentDir()
	if dir == "" {
		return VideoCompatResult{}, false
	}
	path, err := c.cacheFilePath(dir, sourceHash)
	if err != nil {
		return VideoCompatResult{}, false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return VideoCompatResult{}, false
	}
	etag := c.getOrComputeFileETag(sourceHash, path)
	if etag == "" {
		return VideoCompatResult{}, false
	}
	return VideoCompatResult{
		FilePath: path,
		ETag:     etag,
		Size:     info.Size(),
	}, true
}

func (c *VideoCompatCache) getOrComputeFileETag(sourceHash, path string) string {
	c.mu.RLock()
	etag := c.hashETags[sourceHash]
	c.mu.RUnlock()
	if etag != "" {
		return etag
	}
	sum, _, err := hashFileSHA256(path)
	if err != nil {
		return ""
	}
	c.mu.Lock()
	c.hashETags[sourceHash] = sum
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

func (c *VideoCompatCache) isPassthrough(sourceHash string, mode VideoCompatMode) bool {
	c.mu.RLock()
	_, ok := c.passthrough[sourceHash+":"+string(mode)]
	c.mu.RUnlock()
	return ok
}

func (c *VideoCompatCache) markPassthrough(sourceHash string, mode VideoCompatMode) {
	key := sourceHash + ":" + string(mode)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.passthrough) >= defaultVideoCompatMaxPass {
		c.passthrough = make(map[string]struct{})
	}
	c.passthrough[key] = struct{}{}
}

// LookupLegacyRef checks the bounded in-memory v1 ref index for a previously
// resolved legacy attachment.
func (c *VideoCompatCache) LookupLegacyRef(refKey string, mode VideoCompatMode) (VideoCompatResult, bool) {
	if c == nil || refKey == "" {
		return VideoCompatResult{}, false
	}
	c.mu.RLock()
	transcodedHash, hasTranscoded := c.refTranscoded[refKey]
	entry, ok := c.refIndex[refKey+":"+string(mode)]
	c.mu.RUnlock()
	if hasTranscoded {
		if res, hit := c.LookupCachedByHash(transcodedHash); hit {
			return res, true
		}
	}
	if !ok {
		return VideoCompatResult{}, false
	}
	if entry.passthrough {
		return VideoCompatResult{Passthrough: true}, true
	}
	return c.LookupCachedByHash(entry.sourceHash)
}

// StoreLegacyRef records a legacy v1 ref resolution in the bounded in-memory index.
func (c *VideoCompatCache) StoreLegacyRef(refKey string, mode VideoCompatMode, sourceHash string, passthrough bool) {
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
		passthrough: passthrough,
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
// sourceHash must be the lowercase hex SHA-256 of the source bytes.
func (c *VideoCompatCache) ResolveReader(
	ctx context.Context,
	openSource func() (io.ReadCloser, error),
	sourceHash, resolvedMIME string,
	mode VideoCompatMode,
) (VideoCompatResult, error) {
	if mode == VideoCompatNone {
		return VideoCompatResult{Passthrough: true}, nil
	}
	if !isValidSHA256Hex(sourceHash) {
		return VideoCompatResult{}, fmt.Errorf("invalid video source hash")
	}
	if cached, ok := c.LookupCachedByHash(sourceHash); ok {
		return cached, nil
	}
	if c.isPassthrough(sourceHash, mode) {
		return VideoCompatResult{Passthrough: true}, nil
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
	key := sourceHash + ":" + string(mode)
	ch := c.group.DoChan(key, func() (any, error) {
		workCtx, cancel := context.WithTimeout(workBase, videoTranscodeTimeout)
		defer cancel()
		return c.resolveUncached(workCtx, openSource, sourceHash, resolvedMIME, mode, ffmpegPath, ffprobePath)
	})
	select {
	case <-ctx.Done():
		return VideoCompatResult{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return VideoCompatResult{}, res.Err
		}
		return res.Val.(VideoCompatResult), nil
	}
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
		mode,
	)
}

func (c *VideoCompatCache) resolveUncached(
	ctx context.Context,
	openSource func() (io.ReadCloser, error),
	sourceHash, resolvedMIME string,
	mode VideoCompatMode,
	ffmpegPath, ffprobePath string,
) (VideoCompatResult, error) {
	if cached, ok := c.LookupCachedByHash(sourceHash); ok {
		return cached, nil
	}
	if c.isPassthrough(sourceHash, mode) {
		return VideoCompatResult{Passthrough: true}, nil
	}

	cacheDir, err := c.ensureDir()
	if err != nil {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, err
	}
	finalPath, err := c.cacheFilePath(cacheDir, sourceHash)
	if err != nil {
		return VideoCompatResult{}, err
	}

	rc, err := openSource()
	if err != nil {
		return VideoCompatResult{}, err
	}
	tmpIn, err := os.CreateTemp(cacheDir, ".compat-in-*.tmp")
	if err != nil {
		_ = rc.Close()
		return VideoCompatResult{}, err
	}
	inPath := tmpIn.Name()
	defer os.Remove(inPath)

	_ = tmpIn.Chmod(videoCompatFileMode)
	limited := io.LimitReader(rc, c.maxInputBytes+1)
	written, copyErr := io.Copy(tmpIn, limited)
	closeErr := tmpIn.Close()
	_ = rc.Close()
	if copyErr != nil {
		return VideoCompatResult{}, copyErr
	}
	if closeErr != nil {
		return VideoCompatResult{}, closeErr
	}
	if written > c.maxInputBytes {
		return VideoCompatResult{}, ErrTooLarge
	}

	info, probeErr := probeVideoFile(ctx, ffprobePath, ffmpegPath, inPath)
	if probeErr != nil {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, probeErr
	}

	needs, copyVideo, copyAudio, err := NeedsTranscode(mode, info, resolvedMIME)
	if err != nil {
		if mode == VideoCompatAuto {
			c.markPassthrough(sourceHash, mode)
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, err
	}
	if !needs {
		c.markPassthrough(sourceHash, mode)
		return VideoCompatResult{Passthrough: true}, nil
	}

	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return VideoCompatResult{}, ctx.Err()
	}

	if cached, ok := c.LookupCachedByHash(sourceHash); ok {
		return cached, nil
	}

	tmpOut, err := os.CreateTemp(cacheDir, ".compat-out-*.tmp")
	if err != nil {
		return VideoCompatResult{}, err
	}
	outPath := tmpOut.Name()
	_ = tmpOut.Chmod(videoCompatFileMode)
	_ = tmpOut.Close()
	defer os.Remove(outPath)

	args := buildFFmpegCompatArgs(inPath, outPath, copyVideo, copyAudio)
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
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
	if err != nil || outSize <= 0 {
		if mode == VideoCompatAuto {
			return VideoCompatResult{Passthrough: true}, nil
		}
		return VideoCompatResult{}, fmt.Errorf("%w: invalid transcoded output", ErrVideoTranscodeFailed)
	}
	if err := os.Chmod(outPath, videoCompatFileMode); err != nil {
		return VideoCompatResult{}, err
	}
	if err := os.Rename(outPath, finalPath); err != nil {
		return VideoCompatResult{}, err
	}

	c.mu.Lock()
	c.hashETags[sourceHash] = outETag
	c.mu.Unlock()
	c.pruneCacheDir(cacheDir, filepath.Base(finalPath))

	return VideoCompatResult{
		FilePath: finalPath,
		ETag:     outETag,
		Size:     outSize,
	}, nil
}

func buildFFmpegCompatArgs(inPath, outPath string, copyVideo, copyAudio bool) []string {
	args := []string{
		"-y",
		"-v", "error",
		"-i", inPath,
		"-map", "0:v:0",
		"-map", "0:a:0?",
		"-sn",
		"-dn",
	}
	if copyVideo {
		args = append(args, "-c:v", "copy")
	} else {
		args = append(args,
			"-c:v", "libx264",
			"-preset", "veryfast",
			"-crf", "23",
			"-vf", videoCompatScaleFilter,
			"-threads", "2",
		)
	}
	if copyAudio {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "128k")
	}
	args = append(args,
		"-movflags", "+faststart",
		"-f", "mp4",
		outPath,
	)
	return args
}

func (c *VideoCompatCache) pruneCacheDir(cacheDir, keepBase string) {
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
		if !strings.HasSuffix(name, ".mp4") || strings.HasPrefix(name, ".") {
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
		}
	}
}

// HashBytesSHA256 returns the lowercase hex SHA-256 digest of data.
func HashBytesSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
