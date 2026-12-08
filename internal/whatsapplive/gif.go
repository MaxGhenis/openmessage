package whatsapplive

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// ErrMediaUnsupported marks media inputs that cannot be converted or packaged
// for WhatsApp delivery even if retried.
var ErrMediaUnsupported = errors.New("unsupported WhatsApp media")

// ErrMediaTranscoderUnavailable marks a host configuration missing the ffmpeg
// binary required to transcode WhatsApp GIFs.
var ErrMediaTranscoderUnavailable = errors.New("WhatsApp GIF transcoder (ffmpeg) unavailable")

// ErrMediaTranscodeTransient marks temporary transcoding failures (temp-dir I/O,
// process signal kills, resource exhaustion) that are safe to retry.
var ErrMediaTranscodeTransient = errors.New("WhatsApp GIF transcoding failed temporarily")

var (
	// whatsappGIFSlotWaitTimeout bounds waiting for an FFmpeg worker slot so
	// concurrent GIF traffic fails transiently instead of consuming encoding time.
	whatsappGIFSlotWaitTimeout = 15 * time.Second
	// whatsappGIFTranscodeTimeout bounds a single FFmpeg encode once a worker
	// slot is acquired so one slow GIF does not stall the outbox dispatcher loop.
	whatsappGIFTranscodeTimeout = 30 * time.Second
)

const (
	maxGIFDimension           = 4096
	maxGIFCanvasPixels        = int64(maxGIFDimension * maxGIFDimension)
	maxGIFFrameCount          = 1500
	maxGIFTotalDecodedPixels  = int64(200_000_000)
	maxGIFDurationSeconds     = 120
	maxWhatsAppGIFInputBytes  = 64 << 20
	maxWhatsAppMP4Bytes       = 64 << 20
	maxWhatsAppThumbnailBytes = 2 << 20
	maxFFmpegConcurrency      = 2
)

var (
	errStopRIFFWalk = errors.New("stop RIFF walk")
	// gifTranscodeSem bounds concurrent FFmpeg transcodes to keep memory and CPU
	// spikes controlled under concurrent WhatsApp GIF sends.
	gifTranscodeSem    = make(chan struct{}, maxFFmpegConcurrency)
	ffmpegCapMu        sync.Mutex
	ffmpegCapCache     = make(map[ffmpegCapKey]bool)
	ffmpegWebPCapCache = make(map[ffmpegCapKey]bool)
)

type ffmpegCapKey struct {
	path        string
	size        int64
	modTimeNano int64
}

type preparedWhatsAppGIF struct {
	mp4Data       []byte
	jpegThumbnail []byte
	width         uint32
	height        uint32
	seconds       uint32
}

type gifPreflightMetadata struct {
	evenWidth       uint32
	evenHeight      uint32
	durationSeconds uint32
	frameCount      int
	endOffset       int
}

var transcodeGIFToWhatsAppMP4 = transcodeGIFToMP4

// HasGIFTranscoder reports whether an executable ffmpeg binary with libx264
// support is available to transcode animated GIFs for WhatsApp.
func HasGIFTranscoder() bool {
	path, err := findFFmpegBinary()
	if err != nil {
		return false
	}
	return ffmpegSupportsLibx264(path)
}

// HasAnimatedWebPTranscoder reports whether the host ffmpeg supports decoding
// animated WebPs and encoding WhatsApp MP4s.
func HasAnimatedWebPTranscoder() bool {
	path, err := findFFmpegBinary()
	if err != nil {
		return false
	}
	return ffmpegSupportsLibx264(path) && ffmpegSupportsAnimatedWebP(path)
}

// HasMediaTranscoder reports whether the host ffmpeg supports transcoding the
// given WhatsApp GIF or animated WebP payload.
func HasMediaTranscoder(mime string, data []byte) bool {
	if isAnimatedWebP(data) {
		return HasAnimatedWebPTranscoder()
	}
	return HasGIFTranscoder()
}

// RequiresGIFTranscoder reports whether sending the given payload to WhatsApp
// requires an ffmpeg GIF or animated-WebP transcode on this host.
func RequiresGIFTranscoder(mime string, data []byte) bool {
	return isWhatsAppGIFInput(mime, data)
}

// IsAnimatedWebP reports whether data is an animated WebP container.
func IsAnimatedWebP(data []byte) bool {
	return isAnimatedWebP(data)
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func findFFmpegBinary() (string, error) {
	if override := strings.TrimSpace(os.Getenv("OPENMESSAGE_FFMPEG_PATH")); override != "" {
		if isExecutableFile(override) {
			return override, nil
		}
		return "", fmt.Errorf("%w: OPENMESSAGE_FFMPEG_PATH %q is not an executable file", ErrMediaTranscoderUnavailable, override)
	}
	if exePath, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(exePath), "ffmpeg")
		if isExecutableFile(sibling) {
			return sibling, nil
		}
	}
	if path, err := exec.LookPath("ffmpeg"); err == nil {
		return path, nil
	}
	if runtime.GOOS == "darwin" {
		for _, candidate := range []string{"/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg"} {
			if isExecutableFile(candidate) {
				return candidate, nil
			}
		}
	}
	return "", fmt.Errorf("%w: ffmpeg executable not found on PATH", ErrMediaTranscoderUnavailable)
}

func ffmpegSupportsLibx264(ffmpegPath string) bool {
	info, err := os.Stat(ffmpegPath)
	if err != nil || info.IsDir() {
		return false
	}
	key := ffmpegCapKey{
		path:        ffmpegPath,
		size:        info.Size(),
		modTimeNano: info.ModTime().UnixNano(),
	}
	ffmpegCapMu.Lock()
	if cached, ok := ffmpegCapCache[key]; ok {
		ffmpegCapMu.Unlock()
		return cached
	}
	ffmpegCapMu.Unlock()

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

	ffmpegCapMu.Lock()
	ffmpegCapCache[key] = supported
	ffmpegCapMu.Unlock()
	return supported
}

func ffmpegOutputHasTokens(ffmpegPath string, queryFlag string, required ...string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffmpegPath, "-v", "error", queryFlag).Output()
	if err != nil {
		return false
	}
	found := make(map[string]bool, len(required))
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		for _, tok := range strings.Split(fields[1], ",") {
			for _, want := range required {
				if tok == want {
					found[want] = true
				}
			}
		}
	}
	for _, want := range required {
		if !found[want] {
			return false
		}
	}
	return true
}

func ffmpegSupportsAnimatedWebP(ffmpegPath string) bool {
	info, err := os.Stat(ffmpegPath)
	if err != nil || info.IsDir() {
		return false
	}
	key := ffmpegCapKey{
		path:        ffmpegPath,
		size:        info.Size(),
		modTimeNano: info.ModTime().UnixNano(),
	}
	ffmpegCapMu.Lock()
	if cached, ok := ffmpegWebPCapCache[key]; ok {
		ffmpegCapMu.Unlock()
		return cached
	}
	ffmpegCapMu.Unlock()

	supported := ffmpegOutputHasTokens(ffmpegPath, "-decoders", "webp") &&
		ffmpegOutputHasTokens(ffmpegPath, "-demuxers", "webp_pipe", "matroska")

	ffmpegCapMu.Lock()
	ffmpegWebPCapCache[key] = supported
	ffmpegCapMu.Unlock()
	return supported
}

func findFFprobeBinary(ffmpegPath string) (string, bool) {
	if override := strings.TrimSpace(os.Getenv("OPENMESSAGE_FFPROBE_PATH")); override != "" && isExecutableFile(override) {
		return override, true
	}
	if ffmpegPath != "" {
		sibling := filepath.Join(filepath.Dir(ffmpegPath), "ffprobe")
		if isExecutableFile(sibling) {
			return sibling, true
		}
	}
	if path, err := exec.LookPath("ffprobe"); err == nil {
		return path, true
	}
	if runtime.GOOS == "darwin" {
		for _, candidate := range []string{"/opt/homebrew/bin/ffprobe", "/usr/local/bin/ffprobe"} {
			if isExecutableFile(candidate) {
				return candidate, true
			}
		}
	}
	return "", false
}

func normalizeMIMEType(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if idx := strings.Index(mime, ";"); idx >= 0 {
		mime = strings.TrimSpace(mime[:idx])
	}
	return mime
}

func isGIFBytes(data []byte) bool {
	return bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
}

func isWebPBytes(data []byte) bool {
	return len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP"
}

// walkRIFFChunks visits padded 4CC+uint32LE chunks starting at offset.
func walkRIFFChunks(data []byte, offset int, fn func(id string, payload []byte) error) error {
	for offset+8 <= len(data) {
		chunkID := string(data[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		payloadStart := offset + 8
		if chunkSize < 0 || payloadStart > len(data)-chunkSize {
			return fmt.Errorf("%w: truncated WebP %s chunk", ErrMediaUnsupported, chunkID)
		}
		if err := fn(chunkID, data[payloadStart:payloadStart+chunkSize]); err != nil {
			return err
		}
		next := payloadStart + chunkSize + (chunkSize & 1)
		if next <= offset {
			break
		}
		offset = next
	}
	return nil
}

// isAnimatedWebP inspects a RIFF/WEBP container for animation markers (ANIM
// chunk or VP8X animation bit).
func isAnimatedWebP(data []byte) bool {
	if !isWebPBytes(data) {
		return false
	}
	animated := false
	_ = walkRIFFChunks(data, 12, func(id string, payload []byte) error {
		if id == "ANIM" || (id == "VP8X" && len(payload) >= 1 && payload[0]&0x02 != 0) {
			animated = true
			return errStopRIFFWalk
		}
		return nil
	})
	return animated
}

func isWhatsAppGIFInput(mime string, data []byte) bool {
	normalized := normalizeMIMEType(mime)
	if normalized == "image/gif" {
		return true
	}
	if isGIFBytes(data) && (normalized == "" || normalized == "application/octet-stream" || strings.HasPrefix(normalized, "image/")) {
		return true
	}
	return (normalized == "image/webp" || isWebPBytes(data)) && isAnimatedWebP(data)
}

func skipGIFSubBlocks(data []byte, pos int) (int, error) {
	for {
		if pos >= len(data) {
			return 0, fmt.Errorf("%w: truncated GIF sub-block", ErrMediaUnsupported)
		}
		blockLen := int(data[pos])
		pos++
		if blockLen == 0 {
			return pos, nil
		}
		if blockLen > len(data)-pos {
			return 0, fmt.Errorf("%w: truncated GIF sub-block payload", ErrMediaUnsupported)
		}
		pos += blockLen
	}
}

// preflightGIF validates the GIF87a/GIF89a container structure and enforces
// dimension, frame-count, decoded-pixel, and duration bounds without LZW
// decompressing frames into memory.
func preflightGIF(data []byte) (gifPreflightMetadata, error) {
	if len(data) < 14 {
		return gifPreflightMetadata{}, fmt.Errorf("%w: truncated or empty GIF header", ErrMediaUnsupported)
	}
	if int64(len(data)) > maxWhatsAppGIFInputBytes {
		return gifPreflightMetadata{}, fmt.Errorf("%w: GIF payload exceeds %d MB limit", ErrMediaUnsupported, maxWhatsAppGIFInputBytes>>20)
	}
	if !isGIFBytes(data) {
		return gifPreflightMetadata{}, fmt.Errorf("%w: invalid GIF magic bytes", ErrMediaUnsupported)
	}

	canvasW := int(binary.LittleEndian.Uint16(data[6:8]))
	canvasH := int(binary.LittleEndian.Uint16(data[8:10]))
	if canvasW <= 0 || canvasH <= 0 || canvasW > maxGIFDimension || canvasH > maxGIFDimension || int64(canvasW)*int64(canvasH) > maxGIFCanvasPixels {
		return gifPreflightMetadata{}, fmt.Errorf("%w: GIF canvas dimensions %dx%d exceed safe limits", ErrMediaUnsupported, canvasW, canvasH)
	}

	pos := 13
	if data[10]&0x80 != 0 {
		gctBytes := 3 * (1 << (int(data[10]&0x07) + 1))
		if gctBytes > len(data)-pos {
			return gifPreflightMetadata{}, fmt.Errorf("%w: truncated GIF global color table", ErrMediaUnsupported)
		}
		pos += gctBytes
	}

	var (
		seenTrailer       bool
		frameCount        int
		totalDurationCs   int64
		totalCanvasPixels int64
		totalFramePixels  int64
		hasPendingGCE     bool
		pendingDelayCs    int
	)

	for pos < len(data) {
		intro := data[pos]
		pos++
		switch intro {
		case 0x3B:
			seenTrailer = true
		case 0x21:
			if pos >= len(data) {
				return gifPreflightMetadata{}, fmt.Errorf("%w: truncated GIF extension", ErrMediaUnsupported)
			}
			label := data[pos]
			pos++
			if label == 0xF9 && pos+5 < len(data) && data[pos] == 4 {
				pendingDelayCs = int(binary.LittleEndian.Uint16(data[pos+2 : pos+4]))
				hasPendingGCE = true
			}
			var err error
			pos, err = skipGIFSubBlocks(data, pos)
			if err != nil {
				return gifPreflightMetadata{}, err
			}
		case 0x2C:
			if pos+9 > len(data) {
				return gifPreflightMetadata{}, fmt.Errorf("%w: truncated GIF image descriptor", ErrMediaUnsupported)
			}
			left := int(binary.LittleEndian.Uint16(data[pos : pos+2]))
			top := int(binary.LittleEndian.Uint16(data[pos+2 : pos+4]))
			fw := int(binary.LittleEndian.Uint16(data[pos+4 : pos+6]))
			fh := int(binary.LittleEndian.Uint16(data[pos+6 : pos+8]))
			imgPacked := data[pos+8]
			pos += 9

			if fw <= 0 || fh <= 0 || fw > maxGIFDimension || fh > maxGIFDimension ||
				left+fw > maxGIFDimension || top+fh > maxGIFDimension ||
				int64(fw)*int64(fh) > maxGIFCanvasPixels {
				return gifPreflightMetadata{}, fmt.Errorf("%w: GIF frame bounds (%dx%d at %d,%d) exceed safe limits", ErrMediaUnsupported, fw, fh, left, top)
			}
			if imgPacked&0x80 != 0 {
				lctBytes := 3 * (1 << (int(imgPacked&0x07) + 1))
				if lctBytes > len(data)-pos {
					return gifPreflightMetadata{}, fmt.Errorf("%w: truncated GIF local color table", ErrMediaUnsupported)
				}
				pos += lctBytes
			}
			if pos >= len(data) {
				return gifPreflightMetadata{}, fmt.Errorf("%w: truncated GIF image data", ErrMediaUnsupported)
			}
			lzwMin := data[pos]
			if lzwMin < 2 || lzwMin > 8 {
				return gifPreflightMetadata{}, fmt.Errorf("%w: invalid GIF LZW minimum code size %d", ErrMediaUnsupported, lzwMin)
			}
			pos++
			var err error
			pos, err = skipGIFSubBlocks(data, pos)
			if err != nil {
				return gifPreflightMetadata{}, err
			}

			frameCount++
			if frameCount > maxGIFFrameCount {
				return gifPreflightMetadata{}, fmt.Errorf("%w: GIF frame count exceeds %d frame limit", ErrMediaUnsupported, maxGIFFrameCount)
			}
			effW := max(canvasW, left+fw)
			effH := max(canvasH, top+fh)
			totalCanvasPixels += int64(effW) * int64(effH)
			totalFramePixels += int64(fw) * int64(fh)
			if totalCanvasPixels > maxGIFTotalDecodedPixels || totalFramePixels > maxGIFTotalDecodedPixels {
				return gifPreflightMetadata{}, fmt.Errorf("%w: GIF decoded pixel area exceeds safe limit", ErrMediaUnsupported)
			}

			// Match browser and FFmpeg default frame timing: zero/10ms delays play at 100ms.
			delayCs := 10
			if hasPendingGCE && pendingDelayCs > 1 {
				delayCs = pendingDelayCs
			}
			totalDurationCs += int64(delayCs)
			hasPendingGCE = false
			pendingDelayCs = 0
			if totalDurationCs > maxGIFDurationSeconds*100 {
				return gifPreflightMetadata{}, fmt.Errorf("%w: GIF duration exceeds %d second limit", ErrMediaUnsupported, maxGIFDurationSeconds)
			}
		default:
			return gifPreflightMetadata{}, fmt.Errorf("%w: unexpected GIF block introducer 0x%02x", ErrMediaUnsupported, intro)
		}
		if seenTrailer {
			break
		}
	}

	if !seenTrailer || frameCount == 0 {
		return gifPreflightMetadata{}, fmt.Errorf("%w: invalid or incomplete GIF stream", ErrMediaUnsupported)
	}
	endOffset := pos
	for _, b := range data[endOffset:] {
		if b != 0 {
			return gifPreflightMetadata{}, fmt.Errorf("%w: unexpected trailing data after GIF trailer", ErrMediaUnsupported)
		}
	}

	seconds := roundedVideoSeconds(float64(totalDurationCs) / 100.0)
	if seconds == 0 {
		seconds = 1
	}
	return gifPreflightMetadata{
		evenWidth:       uint32((canvasW + 1) &^ 1),
		evenHeight:      uint32((canvasH + 1) &^ 1),
		durationSeconds: seconds,
		frameCount:      frameCount,
		endOffset:       endOffset,
	}, nil
}

func readBoundedTempFile(path, label string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: stat %s: %v", ErrMediaTranscodeTransient, label, err)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d byte limit", ErrMediaUnsupported, label, maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: open %s: %v", ErrMediaTranscodeTransient, label, err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read %s: %v", ErrMediaTranscodeTransient, label, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d byte limit", ErrMediaUnsupported, label, maxBytes)
	}
	return data, nil
}

func transcodeGIFToMP4(ctx context.Context, data []byte, mime string) (preparedWhatsAppGIF, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return preparedWhatsAppGIF{}, err
	}
	if len(data) == 0 {
		return preparedWhatsAppGIF{}, fmt.Errorf("%w: empty GIF payload", ErrMediaUnsupported)
	}
	isAnimatedWebPInput := isAnimatedWebP(data)
	var meta gifPreflightMetadata
	var parsedWebP parsedAnimatedWebP
	if isAnimatedWebPInput {
		if int64(len(data)) > maxWhatsAppGIFInputBytes {
			return preparedWhatsAppGIF{}, fmt.Errorf("%w: animated WebP payload exceeds %d MB limit", ErrMediaUnsupported, maxWhatsAppGIFInputBytes>>20)
		}
		var err error
		parsedWebP, err = parseAnimatedWebP(data)
		if err != nil {
			return preparedWhatsAppGIF{}, err
		}
	} else {
		var err error
		meta, err = preflightGIF(data)
		if err != nil {
			return preparedWhatsAppGIF{}, err
		}
	}
	ffmpegPath, err := findFFmpegBinary()
	if err != nil {
		return preparedWhatsAppGIF{}, err
	}

	slotCtx, cancelSlot := context.WithTimeout(ctx, whatsappGIFSlotWaitTimeout)
	select {
	case gifTranscodeSem <- struct{}{}:
		cancelSlot()
		defer func() { <-gifTranscodeSem }()
	case <-slotCtx.Done():
		slotErr := slotCtx.Err()
		cancelSlot()
		if ctx.Err() != nil {
			return preparedWhatsAppGIF{}, ctx.Err()
		}
		return preparedWhatsAppGIF{}, fmt.Errorf("%w: busy waiting for GIF transcoder slot: %v", ErrMediaTranscodeTransient, slotErr)
	}

	encodeCtx, cancelEncode := context.WithTimeout(ctx, whatsappGIFTranscodeTimeout)
	defer cancelEncode()

	tmpDir, err := os.MkdirTemp("", "openmessage-wa-gif-*")
	if err != nil {
		return preparedWhatsAppGIF{}, fmt.Errorf("%w: create GIF transcode temp dir: %v", ErrMediaTranscodeTransient, err)
	}
	defer os.RemoveAll(tmpDir)

	outputPath := filepath.Join(tmpDir, "output.mp4")
	thumbPath := filepath.Join(tmpDir, "thumb.jpg")

	var fallbackW, fallbackH, fallbackSec uint32
	if isAnimatedWebPInput {
		fallbackW, fallbackH, fallbackSec, err = transcodeAnimatedWebPToMP4(encodeCtx, ffmpegPath, parsedWebP, outputPath, thumbPath)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return preparedWhatsAppGIF{}, fmt.Errorf("%w: animated WebP transcoding exceeded %s timeout", ErrMediaUnsupported, whatsappGIFTranscodeTimeout)
			}
			return preparedWhatsAppGIF{}, err
		}
	} else {
		inputPath := filepath.Join(tmpDir, "input.gif")
		if err := os.WriteFile(inputPath, data[:meta.endOffset], 0o600); err != nil {
			return preparedWhatsAppGIF{}, fmt.Errorf("%w: write GIF temp input: %v", ErrMediaTranscodeTransient, err)
		}
		inputArgs := []string{"-protocol_whitelist", "file", "-f", "gif", "-i", inputPath}
		if err := encodeWhatsAppMP4(encodeCtx, ffmpegPath, inputArgs, outputPath, thumbPath, "transcode GIF to WhatsApp MP4"); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return preparedWhatsAppGIF{}, fmt.Errorf("%w: GIF transcoding exceeded %s timeout", ErrMediaUnsupported, whatsappGIFTranscodeTimeout)
			}
			return preparedWhatsAppGIF{}, err
		}
		fallbackW, fallbackH, fallbackSec = meta.evenWidth, meta.evenHeight, meta.durationSeconds
	}

	mp4Data, err := readBoundedTempFile(outputPath, "transcoded WhatsApp MP4", maxWhatsAppMP4Bytes)
	if err != nil {
		return preparedWhatsAppGIF{}, err
	}
	if len(mp4Data) == 0 {
		return preparedWhatsAppGIF{}, fmt.Errorf("%w: ffmpeg produced an empty MP4", ErrMediaUnsupported)
	}

	thumbData, _ := readBoundedTempFile(thumbPath, "WhatsApp GIF thumbnail", maxWhatsAppThumbnailBytes)
	width, height, seconds := probeMP4Metadata(encodeCtx, ffmpegPath, outputPath, fallbackW, fallbackH, fallbackSec)
	return preparedWhatsAppGIF{
		mp4Data:       mp4Data,
		jpegThumbnail: thumbData,
		width:         width,
		height:        height,
		seconds:       seconds,
	}, nil
}

func whatsAppMP4EncodeArgs(inputArgs []string, filterPrefix string, videoOutArgs []string, outputPath, thumbPath string) []string {
	filter := "[0:v]" + filterPrefix + "format=rgba,split[fg][bg];[bg]drawbox=c=black@1:t=fill:replace=1[bg2];[bg2][fg]overlay=format=auto,scale=ceil(iw/2)*2:ceil(ih/2)*2:flags=lanczos,split[vout][tout];[tout]scale='max(2,trunc(iw*min(1,min(320/iw,320/ih))/2)*2)':'max(2,trunc(ih*min(1,min(320/iw,320/ih))/2)*2)':flags=lanczos[thumb]"
	args := []string{"-y", "-v", "error", "-xerror"}
	args = append(args, inputArgs...)
	args = append(args,
		"-filter_complex", filter,
		"-map", "[vout]",
	)
	args = append(args, videoOutArgs...)
	args = append(args,
		"-an",
		"-c:v", "libx264",
		"-profile:v", "main",
		"-pix_fmt", "yuv420p",
		"-movflags", "+faststart",
		"-fs", strconv.FormatInt(maxWhatsAppMP4Bytes, 10),
		"-f", "mp4",
		outputPath,
		"-map", "[thumb]",
		"-frames:v", "1",
		"-q:v", "6",
		"-update", "1",
		"-f", "mjpeg",
		thumbPath,
	)
	return args
}

// encodeWhatsAppMP4 encodes inputArgs to silent H.264/YUV420p MP4 plus a 320px
// JPEG thumbnail, compositing transparency onto black before pixel conversion.
func encodeWhatsAppMP4(ctx context.Context, ffmpegPath string, inputArgs []string, outputPath, thumbPath, op string) error {
	args := whatsAppMP4EncodeArgs(inputArgs, "", nil, outputPath, thumbPath)

	var stderr boundedBuffer
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return classifyFFmpegError(err, stderr.String(), ctx.Err(), op)
	}
	return nil
}

func classifyFFmpegError(err error, rawStderr string, ctxErr error, op string) error {
	if ctxErr != nil {
		return ctxErr
	}
	detail := strings.TrimSpace(rawStderr)
	suffix := ""
	if detail != "" {
		suffix = ": " + detail
	}
	msg := strings.ToLower(detail)

	switch {
	case strings.Contains(msg, "unknown encoder"),
		strings.Contains(msg, "unknown decoder"),
		strings.Contains(msg, "codec not currently supported"),
		strings.Contains(msg, "not found") && (strings.Contains(msg, "encoder") || strings.Contains(msg, "decoder") || strings.Contains(msg, "filter") || strings.Contains(msg, "protocol")),
		strings.Contains(msg, "no such filter"),
		strings.Contains(msg, "option not found"),
		strings.Contains(msg, "unrecognized option"):
		return fmt.Errorf("%w: %s: %v%s", ErrMediaTranscoderUnavailable, op, err, suffix)
	}

	var exitErr *exec.ExitError
	var pathErr *os.PathError
	if (errors.As(err, &exitErr) && (!exitErr.Exited() || exitErr.ExitCode() >= 128)) ||
		errors.As(err, &pathErr) ||
		strings.Contains(msg, "no space left on device") ||
		strings.Contains(msg, "disk quota exceeded") ||
		strings.Contains(msg, "cannot allocate memory") ||
		strings.Contains(msg, "out of memory") ||
		strings.Contains(msg, "resource temporarily unavailable") ||
		strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "read-only file system") ||
		strings.Contains(msg, "input/output error") ||
		strings.Contains(msg, "too many open files") ||
		strings.Contains(msg, "text file busy") {
		return fmt.Errorf("%w: %s: %v%s", ErrMediaTranscodeTransient, op, err, suffix)
	}

	if strings.Contains(msg, "invalid") ||
		strings.Contains(msg, "corrupt") ||
		strings.Contains(msg, "truncat") ||
		strings.Contains(msg, "end of file") ||
		strings.Contains(msg, "header") ||
		strings.Contains(msg, "does not contain any stream") ||
		strings.Contains(msg, "decod") ||
		strings.Contains(msg, "picture size") ||
		strings.Contains(msg, "moov") {
		return fmt.Errorf("%w: %s: %v%s", ErrMediaUnsupported, op, err, suffix)
	}

	return fmt.Errorf("%w: %s: %v%s", ErrMediaTranscodeTransient, op, err, suffix)
}

func parsePositiveFloat(raw string) (float64, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "N/A") {
		return 0, false
	}
	v, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func probeMP4Metadata(ctx context.Context, ffmpegPath, mp4Path string, fallbackW, fallbackH, fallbackSec uint32) (width, height, seconds uint32) {
	width, height, seconds = ffprobeVideoMetadata(ctx, ffmpegPath, mp4Path)
	if width == 0 {
		width = fallbackW
	}
	if height == 0 {
		height = fallbackH
	}
	if seconds == 0 {
		seconds = fallbackSec
	}
	return width, height, seconds
}

func ffprobeVideoMetadata(ctx context.Context, ffmpegPath, mp4Path string) (width, height, seconds uint32) {
	if ctx.Err() != nil {
		return 0, 0, 0
	}
	ffprobePath, ok := findFFprobeBinary(ffmpegPath)
	if !ok {
		return 0, 0, 0
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	out, err := exec.CommandContext(probeCtx, ffprobePath,
		"-v", "error",
		"-protocol_whitelist", "file",
		"-f", "mp4",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-i",
		mp4Path,
	).Output()
	if err != nil {
		return 0, 0, 0
	}

	var probed struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
			Duration  string `json:"duration"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &probed) != nil {
		return 0, 0, 0
	}

	durationSec, hasDuration := parsePositiveFloat(probed.Format.Duration)
	for _, stream := range probed.Streams {
		if stream.CodecType != "video" {
			continue
		}
		if stream.Width > 0 {
			width = uint32(stream.Width)
		}
		if stream.Height > 0 {
			height = uint32(stream.Height)
		}
		if !hasDuration {
			durationSec, hasDuration = parsePositiveFloat(stream.Duration)
		}
		break
	}
	if hasDuration {
		seconds = roundedVideoSeconds(durationSec)
	}
	return width, height, seconds
}

func roundedVideoSeconds(durationSeconds float64) uint32 {
	if durationSeconds <= 0 || math.IsNaN(durationSeconds) || math.IsInf(durationSeconds, 0) {
		return 0
	}
	rounded := uint32(math.Round(durationSeconds))
	if rounded == 0 {
		return 1
	}
	return rounded
}

func outgoingGIFMessage(upload whatsmeow.UploadResponse, gif preparedWhatsAppGIF, caption, replyToID string) *waE2E.Message {
	video := &waE2E.VideoMessage{
		Mimetype:      proto.String("video/mp4"),
		Caption:       optionalProtoString(caption),
		GifPlayback:   proto.Bool(true),
		URL:           proto.String(upload.URL),
		DirectPath:    proto.String(upload.DirectPath),
		MediaKey:      upload.MediaKey,
		FileEncSHA256: upload.FileEncSHA256,
		FileSHA256:    upload.FileSHA256,
		FileLength:    proto.Uint64(upload.FileLength),
		JPEGThumbnail: cloneBytes(gif.jpegThumbnail),
		ContextInfo:   outgoingReplyContext(replyToID),
	}
	if gif.width > 0 {
		video.Width = proto.Uint32(gif.width)
	}
	if gif.height > 0 {
		video.Height = proto.Uint32(gif.height)
	}
	if gif.seconds > 0 {
		video.Seconds = proto.Uint32(gif.seconds)
	}
	return &waE2E.Message{VideoMessage: video}
}

type boundedBuffer struct {
	buf bytes.Buffer
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	const maxStderrBytes = 4096
	if remaining := maxStderrBytes - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	return b.buf.String()
}
