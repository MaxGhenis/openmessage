package whatsapplive

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/gif"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

var errStopRIFFWalk = errors.New("stop RIFF walk")

type preparedWhatsAppGIF struct {
	mp4Data       []byte
	jpegThumbnail []byte
	width         uint32
	height        uint32
	seconds       uint32
}

var transcodeGIFToWhatsAppMP4 = transcodeGIFToMP4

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
	if isAnimatedWebP(data) {
		return preparedWhatsAppGIF{}, fmt.Errorf("%w: animated WebP transcoding is not supported on WhatsApp", ErrMediaUnsupported)
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return preparedWhatsAppGIF{}, fmt.Errorf("%w: %v", ErrMediaTranscoderUnavailable, err)
	}

	tmpDir, err := os.MkdirTemp("", "openmessage-wa-gif-*")
	if err != nil {
		return preparedWhatsAppGIF{}, fmt.Errorf("create GIF transcode temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	outputPath := filepath.Join(tmpDir, "output.mp4")
	thumbPath := filepath.Join(tmpDir, "thumb.jpg")

	inputExt := ".gif"
	if normalizeMIMEType(mime) == "image/webp" || isWebPBytes(data) {
		inputExt = ".webp"
	}
	inputPath := filepath.Join(tmpDir, "input"+inputExt)
	if err := os.WriteFile(inputPath, data, 0o600); err != nil {
		return preparedWhatsAppGIF{}, fmt.Errorf("write GIF temp input: %w", err)
	}
	if err := encodeWhatsAppMP4(ctx, ffmpegPath, []string{"-i", inputPath}, outputPath, thumbPath, "transcode GIF to WhatsApp MP4"); err != nil {
		return preparedWhatsAppGIF{}, err
	}

	mp4Data, err := os.ReadFile(outputPath)
	if err != nil {
		return preparedWhatsAppGIF{}, fmt.Errorf("read transcoded WhatsApp MP4: %w", err)
	}
	if len(mp4Data) == 0 {
		return preparedWhatsAppGIF{}, fmt.Errorf("%w: ffmpeg produced an empty MP4", ErrMediaUnsupported)
	}

	thumbData, _ := os.ReadFile(thumbPath)
	width, height, seconds := probeMP4Metadata(ctx, outputPath, data, 0, 0, 0)
	return preparedWhatsAppGIF{
		mp4Data:       mp4Data,
		jpegThumbnail: thumbData,
		width:         width,
		height:        height,
		seconds:       seconds,
	}, nil
}

// encodeWhatsAppMP4 encodes inputArgs to silent H.264/YUV420p MP4 plus a 320px
// JPEG thumbnail, compositing transparency onto black before pixel conversion.
func encodeWhatsAppMP4(ctx context.Context, ffmpegPath string, inputArgs []string, outputPath, thumbPath, op string) error {
	args := []string{"-y", "-v", "error"}
	args = append(args, inputArgs...)
	args = append(args,
		"-filter_complex",
		"[0:v]format=rgba,split[fg][bg];[bg]drawbox=c=black@1:t=fill:replace=1[bg2];[bg2][fg]overlay=format=auto,scale=ceil(iw/2)*2:ceil(ih/2)*2:flags=lanczos,split[vout][tout];[tout]scale='min(320,iw)':-1[thumb]",
		"-map", "[vout]",
		"-an",
		"-c:v", "libx264",
		"-profile:v", "main",
		"-pix_fmt", "yuv420p",
		"-movflags", "+faststart",
		"-f", "mp4",
		outputPath,
		"-map", "[thumb]",
		"-frames:v", "1",
		"-q:v", "6",
		"-f", "mjpeg",
		thumbPath,
	)

	var stderr boundedBuffer
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			detail = ": " + detail
		}
		return fmt.Errorf("%w: %s: %v%s", ErrMediaUnsupported, op, err, detail)
	}
	return nil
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

func probeMP4Metadata(ctx context.Context, mp4Path string, fallbackInput []byte, fallbackW, fallbackH, fallbackSec uint32) (width, height, seconds uint32) {
	width, height, seconds = ffprobeVideoMetadata(ctx, mp4Path)
	if width == 0 {
		width = fallbackW
	}
	if height == 0 {
		height = fallbackH
	}
	if seconds == 0 {
		seconds = fallbackSec
	}
	if width > 0 && height > 0 && seconds > 0 {
		return width, height, seconds
	}

	if decoded, err := gif.DecodeAll(bytes.NewReader(fallbackInput)); err == nil {
		if width == 0 && decoded.Config.Width > 0 {
			width = uint32(((decoded.Config.Width + 1) / 2) * 2)
		}
		if height == 0 && decoded.Config.Height > 0 {
			height = uint32(((decoded.Config.Height + 1) / 2) * 2)
		}
		if seconds == 0 {
			totalHundredths := 0
			for _, delay := range decoded.Delay {
				if delay > 0 {
					totalHundredths += delay
				}
			}
			seconds = roundedVideoSeconds(float64(totalHundredths) / 100.0)
		}
	}
	return width, height, seconds
}

func ffprobeVideoMetadata(ctx context.Context, mp4Path string) (width, height, seconds uint32) {
	if ctx.Err() != nil {
		return 0, 0, 0
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		return 0, 0, 0
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	out, err := exec.CommandContext(probeCtx, ffprobePath,
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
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
