package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestParseVideoCompatMode(t *testing.T) {
	cases := []struct {
		raw  string
		want VideoCompatMode
	}{
		{"", VideoCompatNone},
		{"  ", VideoCompatNone},
		{"auto", VideoCompatAuto},
		{"AUTO", VideoCompatAuto},
		{"web", VideoCompatAuto},
		{"h264", VideoCompatH264},
		{"H264", VideoCompatH264},
		{"unknown", VideoCompatNone},
	}
	for _, tc := range cases {
		if got := ParseVideoCompatMode(tc.raw); got != tc.want {
			t.Errorf("ParseVideoCompatMode(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestNeedsTranscode(t *testing.T) {
	cases := []struct {
		name      string
		mode      VideoCompatMode
		info      VideoStreamInfo
		mime      string
		wantNeed  bool
		wantCopyV bool
		wantCopyA bool
		wantErr   error
	}{
		{
			name:    "no video stream",
			mode:    VideoCompatH264,
			info:    VideoStreamInfo{HasVideo: false, HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:    "video/mp4",
			wantErr: ErrNoVideoStream,
		},
		{
			name:     "h264 aac mp4 passes through in auto",
			mode:     VideoCompatAuto,
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 31, VideoPixFmt: "yuv420p", Width: 1280, Height: 720, VideoFPS: 30, HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:     "video/mp4",
			wantNeed: false,
		},
		{
			name:     "h264 aac mp4 passes through in h264",
			mode:     VideoCompatH264,
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 40, VideoPixFmt: "yuvj420p", Width: 1080, Height: 1920, VideoFPS: 30, HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:     "video/mp4",
			wantNeed: false,
		},
		{
			name:      "h264 1080p60 exceeds level 4.1 mbps in strict h264",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 41, VideoPixFmt: "yuv420p", Width: 1920, Height: 1080, VideoFPS: 60, HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: true,
		},
		{
			name:      "h264 1920x1920 exceeds level 4.1 max macroblocks in strict h264",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 41, VideoPixFmt: "yuv420p", Width: 1920, Height: 1920, VideoFPS: 15, HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: true,
		},
		{
			name:      "h264 in ambiguous mov,mp4 format without mp4 brand does not bypass strict passthrough",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 40, VideoPixFmt: "yuv420p", Width: 1280, Height: 720, VideoFPS: 30, HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: false,
		},
		{
			name:      "h264 in mov container disguised as video/mp4 remuxes in strict h264",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 40, VideoPixFmt: "yuv420p", Width: 1280, Height: 720, VideoFPS: 30, HasAudio: true, AudioCodec: "aac", Container: "mov", ContainerBrand: "qt  "},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: false,
		},
		{
			name:      "h264 4k high level transcodes in strict h264 but passes auto",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 51, VideoPixFmt: "yuv420p", Width: 3840, Height: 2160, VideoFPS: 30, HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: true,
		},
		{
			name:     "h264 4k high level passes auto",
			mode:     VideoCompatAuto,
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 51, VideoPixFmt: "yuv420p", Width: 3840, Height: 2160, VideoFPS: 30, HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:     "video/mp4",
			wantNeed: false,
		},
		{
			name:      "h264 odd dimensions transcodes in strict h264",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "main", VideoLevel: 30, VideoPixFmt: "yuv420p", Width: 127, Height: 96, VideoFPS: 30, HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: true,
		},
		{
			name:      "hevc aac mp4 transcodes video copies audio",
			mode:      VideoCompatAuto,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "hevc", VideoPixFmt: "yuvj420p", HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: true,
		},
		{
			name:      "hevc without audio transcodes video",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "hevc", VideoPixFmt: "yuv420p", Container: "mp4"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: false,
		},
		{
			name:      "quicktime h264 aac remuxes without reencode",
			mode:      VideoCompatAuto,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 31, VideoPixFmt: "yuv420p", Width: 1280, Height: 720, VideoFPS: 30, HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:      "video/quicktime",
			wantNeed:  true,
			wantCopyV: true,
			wantCopyA: true,
		},
		{
			name:     "webm vp9 opus passes through in auto",
			mode:     VideoCompatAuto,
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "vp9", VideoPixFmt: "yuv420p", HasAudio: true, AudioCodec: "opus", Container: "webm"},
			mime:     "video/webm",
			wantNeed: false,
		},
		{
			name:      "matroska disguised as video/webm remuxes/transcodes",
			mode:      VideoCompatAuto,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "vp9", VideoPixFmt: "yuv420p", HasAudio: true, AudioCodec: "opus", Container: "matroska"},
			mime:      "video/webm",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: false,
		},
		{
			name:      "webm vp9 opus transcodes in h264 mode",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "vp9", VideoPixFmt: "yuv420p", HasAudio: true, AudioCodec: "opus", Container: "webm"},
			mime:      "video/webm",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: false,
		},
		{
			name:      "h264 10bit transcodes to 8bit",
			mode:      VideoCompatAuto,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoPixFmt: "yuv420p10le", HasAudio: true, AudioCodec: "aac", Container: "mp4"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			need, copyV, copyA, err := NeedsTranscode(tc.mode, tc.info, tc.mime)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if need != tc.wantNeed || copyV != tc.wantCopyV || copyA != tc.wantCopyA {
				t.Fatalf("got (need=%v, copyV=%v, copyA=%v), want (%v, %v, %v)", need, copyV, copyA, tc.wantNeed, tc.wantCopyV, tc.wantCopyA)
			}
		})
	}
}

func TestParseFFmpegInspectOutput(t *testing.T) {
	sample := `Input #0, mov,mp4,m4a,3gp,3g2,mj2, from '/tmp/clip.mp4':
  Metadata:
    major_brand     : isom
  Duration: 00:00:05.60, start: 0.000000, bitrate: 20287 kb/s
  Stream #0:0[0x1](eng): Video: mjpeg (Baseline), yuvj420p(pc), 32x32 (attached pic)
  Stream #0:1[0x2](eng): Video: hevc (Main) (hvc1 / 0x31637668), yuvj420p(pc, bt709), 1920x1080, 19875 kb/s, 30 fps (default)
  Stream #0:2[0x3](eng): Audio: aac (LC) (mp4a / 0x6134706D), 48000 Hz, stereo, fltp, 192 kb/s (default)
`
	info, err := parseFFmpegInspectOutput(sample)
	if err != nil {
		t.Fatalf("parseFFmpegInspectOutput: %v", err)
	}
	if !info.HasVideo || info.VideoStreamIndex != 1 || info.VideoCodec != "hevc" || info.VideoPixFmt != "yuvj420p" || info.Width != 1920 || info.Height != 1080 || info.VideoFPS != 30 || info.VideoBitRate != 19875000 {
		t.Fatalf("unexpected video info: %+v", info)
	}
	if !info.HasAudio || info.AudioStreamIndex != 2 || info.AudioCodec != "aac" {
		t.Fatalf("unexpected audio info: %+v", info)
	}
	if info.Container != "mp4" || info.ContainerBrand != "isom" {
		t.Fatalf("container = %q brand = %q, want mp4 / isom", info.Container, info.ContainerBrand)
	}
}

func requireTestFFmpegWithCodecs(t *testing.T) (ffmpegPath, ffprobePath string) {
	t.Helper()
	ffmpegPath, ffprobePath, err := findVideoTranscoder()
	if err != nil {
		t.Skipf("video transcoder unavailable: %v", err)
	}
	encoders, err := exec.Command(ffmpegPath, "-v", "error", "-encoders").Output()
	if err != nil || !strings.Contains(string(encoders), "libx265") {
		t.Skip("libx265 encoder not available in test ffmpeg")
	}
	return ffmpegPath, ffprobePath
}

func generateTestVideo(t *testing.T, ffmpegPath string, args ...string) []byte {
	t.Helper()
	outPath := filepath.Join(t.TempDir(), "sample.mp4")
	fullArgs := append([]string{"-y", "-v", "error"}, args...)
	fullArgs = append(fullArgs, outPath)
	out, err := exec.Command(ffmpegPath, fullArgs...).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg generate sample failed: %v\n%s", err, string(out))
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read generated sample: %v", err)
	}
	return data
}

func TestVideoCompatCache_TranscodesHEVCToH264AndCaches(t *testing.T) {
	ffmpegPath, ffprobePath := requireTestFFmpegWithCodecs(t)

	// Synthesize an HEVC + AAC MP4 without faststart (moov at EOF), matching modern phone output.
	hevcMP4 := generateTestVideo(t, ffmpegPath,
		"-f", "lavfi", "-i", "testsrc=size=128x96:rate=15:duration=0.4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-c:v", "libx265", "-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "mp4",
	)
	hevcHash := HashBytesSHA256(hevcMP4)

	cacheDir := filepath.Join(t.TempDir(), "compat-cache")
	cache := NewVideoCompatCache(cacheDir)

	var opens atomic.Int32
	openHEVC := func() (io.ReadCloser, error) {
		opens.Add(1)
		return os.Open(func() string {
			p := filepath.Join(t.TempDir(), "in.mp4")
			if err := os.WriteFile(p, hevcMP4, 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}())
	}

	res, err := cache.ResolveReader(context.Background(), openHEVC, hevcHash, "video/mp4", int64(len(hevcMP4)), VideoCompatAuto)
	if err != nil {
		t.Fatalf("ResolveReader(hevc, auto): %v", err)
	}
	if res.Passthrough || res.File == nil || res.FilePath == "" || res.Size <= 0 || res.ETag == "" {
		t.Fatalf("unexpected compat result: %+v", res)
	}
	_ = res.File.Close()
	if opens.Load() != 1 {
		t.Fatalf("openSource calls = %d, want 1", opens.Load())
	}

	info, err := probeVideoFile(context.Background(), ffprobePath, ffmpegPath, "mov,mp4,m4a,3gp,3g2,mj2", res.FilePath)
	if err != nil {
		t.Fatalf("probeVideoFile(transcoded): %v", err)
	}
	if !info.HasVideo || info.VideoCodec != "h264" || !is8Bit420PixFmt(info.VideoPixFmt) {
		t.Fatalf("unexpected transcoded video stream: %+v", info)
	}
	if !info.HasAudio || info.AudioCodec != "aac" {
		t.Fatalf("unexpected transcoded audio stream: %+v", info)
	}

	// Second resolution with the same policy must hit disk cache directly without reopening the source.
	res2, err := cache.ResolveReader(context.Background(), openHEVC, hevcHash, "video/mp4", int64(len(hevcMP4)), VideoCompatAuto)
	if err != nil {
		t.Fatalf("ResolveReader(cached): %v", err)
	}
	if res2.File == nil {
		t.Fatalf("expected pinned open file on cached hit")
	}
	_ = res2.File.Close()
	if opens.Load() != 1 {
		t.Fatalf("expected cached hit without reopening source; opens=%d", opens.Load())
	}
	if res2.FilePath != res.FilePath || res2.ETag != res.ETag {
		t.Fatalf("cached result mismatch: got %+v, want %+v", res2, res)
	}

	// Already-H.264 MP4 should pass through without transcoding in auto mode,
	// while serving the exact same bytes as video/quicktime remuxes cleanly.
	h264MP4 := generateTestVideo(t, ffmpegPath,
		"-f", "lavfi", "-i", "testsrc=size=64x64:rate=15:duration=0.3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.3",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k",
		"-movflags", "+faststart",
		"-f", "mp4",
	)
	h264Hash := HashBytesSHA256(h264MP4)
	passRes, err := cache.ResolveBytes(context.Background(), h264MP4, h264Hash, "video/mp4", VideoCompatAuto)
	if err != nil {
		t.Fatalf("ResolveBytes(h264, auto): %v", err)
	}
	if !passRes.Passthrough {
		t.Fatalf("expected h264 mp4 passthrough, got %+v", passRes)
	}
	movRes, err := cache.ResolveBytes(context.Background(), h264MP4, h264Hash, "video/quicktime", VideoCompatAuto)
	if err != nil {
		t.Fatalf("ResolveBytes(h264 quicktime, auto): %v", err)
	}
	if movRes.Passthrough || movRes.File == nil {
		t.Fatalf("expected quicktime bytes to remux instead of reusing mp4 passthrough: %+v", movRes)
	}
	_ = movRes.File.Close()

	// Audio-only MP4 must return ErrNoVideoStream in strict h264 mode, and passthrough in auto mode.
	audioOnly := generateTestVideo(t, ffmpegPath,
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.3",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "mp4",
	)
	audioHash := HashBytesSHA256(audioOnly)
	autoAudioRes, err := cache.ResolveBytes(context.Background(), audioOnly, audioHash, "video/mp4", VideoCompatAuto)
	if err != nil || !autoAudioRes.Passthrough {
		t.Fatalf("ResolveBytes(audio-only, auto) = (%+v, %v), want passthrough", autoAudioRes, err)
	}
	if _, err := cache.ResolveBytes(context.Background(), audioOnly, audioHash, "video/mp4", VideoCompatH264); !errors.Is(err, ErrNoVideoStream) {
		t.Fatalf("ResolveBytes(audio-only, h264) err = %v, want ErrNoVideoStream", err)
	}
}

func TestVideoCompatCache_MissingFFmpegBehavior(t *testing.T) {
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", filepath.Join(t.TempDir(), "missing-ffmpeg"))
	cache := NewVideoCompatCache(filepath.Join(t.TempDir(), "cache"))
	payload := []byte("fake video payload")
	hash := HashBytesSHA256(payload)

	autoRes, err := cache.ResolveBytes(context.Background(), payload, hash, "video/mp4", VideoCompatAuto)
	if err != nil || !autoRes.Passthrough {
		t.Fatalf("auto mode without ffmpeg = (%+v, %v), want passthrough", autoRes, err)
	}
	if _, err := cache.ResolveBytes(context.Background(), payload, hash, "video/mp4", VideoCompatH264); !errors.Is(err, ErrVideoTranscoderUnavailable) {
		t.Fatalf("h264 mode without ffmpeg err = %v, want ErrVideoTranscoderUnavailable", err)
	}
}

func TestVideoCompatCache_PruneOldest(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "prune-cache")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := NewVideoCompatCache(dir)
	cache.maxEntries = 2
	cache.maxBytes = 1024

	oldest := filepath.Join(dir, HashBytesSHA256([]byte("old"))+".mp4")
	middle := filepath.Join(dir, HashBytesSHA256([]byte("mid"))+".mp4")
	newest := filepath.Join(dir, HashBytesSHA256([]byte("new"))+".mp4")
	for _, p := range []string{oldest, middle, newest} {
		if err := os.WriteFile(p, make([]byte, 100), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	_ = os.Chtimes(oldest, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(middle, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(newest, now.Add(-1*time.Hour), now.Add(-1*time.Hour))

	cache.pruneCacheDir(dir, filepath.Base(newest))

	if _, err := os.Stat(oldest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected oldest cache file to be evicted, stat err=%v", err)
	}
	if _, err := os.Stat(middle); err != nil {
		t.Fatalf("expected middle cache file retained, stat err=%v", err)
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("expected newest cache file retained, stat err=%v", err)
	}
}

func TestSniffBinaryVideoDemuxerAndRejectsDisguisedPlaylists(t *testing.T) {
	if d, ok := SniffBinaryVideoDemuxer([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom")); !ok || d != "mov,mp4,m4a,3gp,3g2,mj2" {
		t.Fatalf("MP4 sniff = (%q, %v)", d, ok)
	}
	if d, ok := SniffBinaryVideoDemuxer([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x01, 0x00}); !ok || d != "matroska,webm" {
		t.Fatalf("WebM sniff = (%q, %v)", d, ok)
	}
	for _, bad := range [][]byte{
		[]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:1.0,\n/etc/passwd\n"),
		[]byte("ffconcat version 1.0\nfile '/etc/passwd'\n"),
		[]byte("<svg xmlns='http://www.w3.org/2000/svg'></svg>"),
		[]byte("just plain text"),
	} {
		if d, ok := SniffBinaryVideoDemuxer(bad); ok {
			t.Fatalf("unexpectedly accepted non-video header %q as %q", string(bad), d)
		}
	}

	// Prove ffprobe/ffmpeg are never spawned for a disguised playlist declared as video/mp4.
	binDir := t.TempDir()
	marker := filepath.Join(binDir, "invoked")
	fakeTool := filepath.Join(binDir, "ffmpeg")
	fakeProbe := filepath.Join(binDir, "ffprobe")
	script := "#!/bin/sh\nif [ \"$1\" = \"-v\" ] && [ \"$2\" = \"error\" ] && [ \"$3\" = \"-encoders\" ]; then\n  echo \" V..... libx264\"\n  exit 0\nfi\ntouch \"" + marker + "\"\nexit 1\n"
	if err := os.WriteFile(fakeTool, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeProbe, []byte("#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", fakeTool)
	t.Setenv("OPENMESSAGE_FFPROBE_PATH", fakeProbe)

	playlist := []byte("#EXTM3U\n#EXTINF:5,\n/etc/passwd\n")
	cache := NewVideoCompatCache(filepath.Join(t.TempDir(), "cache"))
	if _, err := cache.ResolveBytes(context.Background(), playlist, HashBytesSHA256(playlist), "video/mp4", VideoCompatH264); !errors.Is(err, ErrNoVideoStream) {
		t.Fatalf("playlist ResolveBytes err = %v, want ErrNoVideoStream", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ffmpeg/ffprobe was invoked for disguised playlist")
	}
}

func TestVideoCompatCache_AttachedPicStreamSelection(t *testing.T) {
	ffmpegPath, ffprobePath := requireTestFFmpegWithCodecs(t)
	// Stream 0 is cover art (32x32 mjpeg attached_pic), stream 1 is real HEVC video (128x96).
	mp4WithCover := generateTestVideo(t, ffmpegPath,
		"-f", "lavfi", "-i", "color=c=red:s=32x32:d=0.1",
		"-f", "lavfi", "-i", "testsrc=size=128x96:rate=15:duration=0.4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-map", "0:v:0", "-map", "1:v:0", "-map", "2:a:0",
		"-c:v:0", "mjpeg", "-disposition:v:0", "attached_pic",
		"-c:v:1", "libx265", "-pix_fmt:v:1", "yuv420p",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "mp4",
	)
	cache := NewVideoCompatCache(filepath.Join(t.TempDir(), "cache"))
	res, err := cache.ResolveBytes(context.Background(), mp4WithCover, HashBytesSHA256(mp4WithCover), "video/mp4", VideoCompatAuto)
	if err != nil {
		t.Fatalf("ResolveBytes(attached_pic): %v", err)
	}
	if res.Passthrough || res.File == nil {
		t.Fatalf("expected transcoded MP4 result, got %+v", res)
	}
	_ = res.File.Close()
	info, err := probeVideoFile(context.Background(), ffprobePath, ffmpegPath, "mov,mp4,m4a,3gp,3g2,mj2", res.FilePath)
	if err != nil {
		t.Fatalf("probe transcoded output: %v", err)
	}
	if info.VideoCodec != "h264" || info.Width != 128 || info.Height != 96 {
		t.Fatalf("expected 128x96 h264 video stream (not 32x32 attached_pic), got %+v", info)
	}
}

func TestVideoCompatCache_QueueAdmissionOutputCapOversizeAndSymlink(t *testing.T) {
	ffmpegPath, _ := requireTestFFmpegWithCodecs(t)
	hevcMP4 := generateTestVideo(t, ffmpegPath,
		"-f", "lavfi", "-i", "testsrc=size=128x96:rate=15:duration=0.4",
		"-c:v", "libx265", "-pix_fmt", "yuv420p",
		"-f", "mp4",
	)

	// 1. Admission check happens before openSource when worker queue is saturated.
	dir := filepath.Join(t.TempDir(), "cache")
	cache := NewVideoCompatCache(dir)
	cache.sem <- struct{}{}
	cache.sem <- struct{}{}
	cache.queuedJobs.Store(maxQueuedVideoJobs)
	var opened atomic.Bool
	_, err := cache.ResolveReader(context.Background(), func() (io.ReadCloser, error) {
		opened.Store(true)
		return nil, errors.New("should not open")
	}, HashBytesSHA256(hevcMP4), "video/mp4", int64(len(hevcMP4)), VideoCompatH264)
	if !errors.Is(err, ErrVideoTranscodeBusy) {
		t.Fatalf("saturated queue err = %v, want ErrVideoTranscodeBusy", err)
	}
	if opened.Load() {
		t.Fatal("openSource called despite saturated worker queue")
	}
	<-cache.sem
	<-cache.sem
	cache.queuedJobs.Store(0)

	// 2. Output size cap rejects oversized encodes before caching.
	capped := NewVideoCompatCache(filepath.Join(t.TempDir(), "capped"))
	capped.maxOutputBytes = 128
	if _, err := capped.ResolveBytes(context.Background(), hevcMP4, HashBytesSHA256(hevcMP4), "video/mp4", VideoCompatH264); !errors.Is(err, ErrVideoTranscodeFailed) {
		t.Fatalf("oversize output h264 err = %v, want ErrVideoTranscodeFailed", err)
	}
	autoCap, err := capped.ResolveBytes(context.Background(), hevcMP4, HashBytesSHA256(hevcMP4), "video/mp4", VideoCompatAuto)
	if err != nil || !autoCap.Passthrough {
		t.Fatalf("oversize output auto = (%+v, %v), want passthrough", autoCap, err)
	}

	// 3. Oversized input passes through in auto mode and returns ErrTooLarge in h264 mode.
	inCap := NewVideoCompatCache(filepath.Join(t.TempDir(), "incap"))
	inCap.maxInputBytes = 100
	autoIn, err := inCap.ResolveBytes(context.Background(), hevcMP4, HashBytesSHA256(hevcMP4), "video/mp4", VideoCompatAuto)
	if err != nil || !autoIn.Passthrough {
		t.Fatalf("oversize input auto = (%+v, %v), want passthrough", autoIn, err)
	}
	if _, err := inCap.ResolveBytes(context.Background(), hevcMP4, HashBytesSHA256(hevcMP4), "video/mp4", VideoCompatH264); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize input h264 err = %v, want ErrTooLarge", err)
	}

	// 4. Symlink cache entry is refused, and eviction removes variant mapping + stale temp files.
	symDir := filepath.Join(t.TempDir(), "sym")
	if err := os.MkdirAll(symDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	symHash := HashBytesSHA256([]byte("sym"))
	symVariant := VariantCacheKey(symHash, VideoCompatH264, "video/mp4")
	if err := os.Symlink(target, filepath.Join(symDir, symVariant+"-"+symHash+".mp4")); err != nil {
		t.Fatal(err)
	}
	symCache := NewVideoCompatCache(symDir)
	if _, ok := symCache.OpenCached(symHash, VideoCompatH264, "video/mp4"); ok {
		t.Fatal("expected symlink cache entry to be rejected")
	}

	staleTmp := filepath.Join(symDir, ".compat-out-stale.tmp")
	if err := os.WriteFile(staleTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Hour)
	_ = os.Chtimes(staleTmp, oldTime, oldTime)
	evictFile := filepath.Join(symDir, symHash+".orig")
	if err := os.WriteFile(evictFile, bytes.Repeat([]byte("a"), 64), 0o600); err != nil {
		t.Fatal(err)
	}
	keepHash := HashBytesSHA256([]byte("keep"))
	keepFile := filepath.Join(symDir, keepHash+"-"+keepHash+".mp4")
	if err := os.WriteFile(keepFile, bytes.Repeat([]byte("b"), 64), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(evictFile, oldTime, oldTime)
	symCache.maxBytes = 64
	symCache.maxEntries = 1
	symCache.variantFiles[symHash] = filepath.Base(evictFile)
	symCache.pruneCacheDir(symDir, filepath.Base(keepFile))
	if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected stale temp file to be swept")
	}
	symCache.mu.RLock()
	_, stillHasMapping := symCache.variantFiles[symHash]
	symCache.mu.RUnlock()
	if stillHasMapping {
		t.Fatal("expected evicted entry mapping to be removed from variantFiles")
	}
}

func TestInspectBinaryVideoContainer_ClassicQuickTimeLargeAtomAndBrands(t *testing.T) {
	// Classic QuickTime MOV with mdat > 64 KiB (0x00050000 = 327,680 bytes).
	largeMdat := []byte{0x00, 0x05, 0x00, 0x00, 'm', 'd', 'a', 't', 0x00, 0x00, 0x01, 0x02}
	demuxer, container, _, ok := InspectBinaryVideoContainer(largeMdat)
	if !ok || demuxer != "mov,mp4,m4a,3gp,3g2,mj2" || container != "mov" {
		t.Fatalf("large classic mdat = (%q, %q, %v), want mov", demuxer, container, ok)
	}

	// QuickTime ftypqt  must classify as mov, not mp4.
	qtHeader := []byte("\x00\x00\x00\x14ftypqt  \x00\x00\x00\x00qt  ")
	_, qtContainer, qtBrand, ok := InspectBinaryVideoContainer(qtHeader)
	if !ok || qtContainer != "mov" || qtBrand != "qt  " {
		t.Fatalf("qt ftyp = (%q, %q, %v)", qtContainer, qtBrand, ok)
	}

	// EBML DocType distinguishing webm vs matroska.
	ebmlWebM := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x86, 0x81, 0x01, 0x42, 0x82, 0x84, 'w', 'e', 'b', 'm'}
	_, webmCont, _, ok := InspectBinaryVideoContainer(ebmlWebM)
	if !ok || webmCont != "webm" {
		t.Fatalf("ebml webm = (%q, %v)", webmCont, ok)
	}
	ebmlMKV := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x86, 0x81, 0x01, 0x42, 0x82, 0x88, 'm', 'a', 't', 'r', 'o', 's', 'k', 'a'}
	_, mkvCont, _, ok := InspectBinaryVideoContainer(ebmlMKV)
	if !ok || mkvCont != "matroska" {
		t.Fatalf("ebml matroska = (%q, %v)", mkvCont, ok)
	}
}

func TestVideoCompatCache_PolicyIsolationAndStrictLevel41Bounds(t *testing.T) {
	ffmpegPath, ffprobePath := requireTestFFmpegWithCodecs(t)
	// Level 5.1 High H.264 MOV: compat=auto copies/remuxes (retaining level 51),
	// whereas strict compat=h264 must NOT reuse auto's level-5.1 MP4 and must encode <= level 4.1.
	high51MOV := generateTestVideo(t, ffmpegPath,
		"-f", "lavfi", "-i", "testsrc=size=128x96:rate=60:duration=0.2",
		"-c:v", "libx264", "-profile:v", "high", "-x264-params", "level=5.1", "-pix_fmt", "yuv420p",
		"-f", "mov",
	)
	movHash := HashBytesSHA256(high51MOV)
	cache := NewVideoCompatCache(filepath.Join(t.TempDir(), "policy-iso"))

	autoRes, err := cache.ResolveBytes(context.Background(), high51MOV, movHash, "video/quicktime", VideoCompatAuto)
	if err != nil || autoRes.Passthrough || autoRes.File == nil {
		t.Fatalf("auto resolve = (%+v, %v)", autoRes, err)
	}
	_ = autoRes.File.Close()
	autoInfo, err := probeVideoFile(context.Background(), ffprobePath, ffmpegPath, "mov,mp4,m4a,3gp,3g2,mj2", autoRes.FilePath)
	if err != nil || autoInfo.VideoLevel != 51 {
		t.Fatalf("expected auto remux to retain level 51; info=%+v err=%v", autoInfo, err)
	}

	strictRes, err := cache.ResolveBytes(context.Background(), high51MOV, movHash, "video/mp4", VideoCompatH264)
	if err != nil || strictRes.Passthrough || strictRes.File == nil {
		t.Fatalf("strict resolve = (%+v, %v)", strictRes, err)
	}
	_ = strictRes.File.Close()
	if strictRes.FilePath == autoRes.FilePath || strictRes.ETag == autoRes.ETag {
		t.Fatalf("strict mode reused auto cache artifact: %s == %s", strictRes.FilePath, autoRes.FilePath)
	}
	strictInfo, err := probeVideoFile(context.Background(), ffprobePath, ffmpegPath, "mov,mp4,m4a,3gp,3g2,mj2", strictRes.FilePath)
	if err != nil || !isUniversalH264ForStrict(strictInfo) {
		t.Fatalf("strict output failed Level 4.1 verification: %+v err=%v", strictInfo, err)
	}

	// 1080p60 must be capped to <= 30fps on strict transcode to stay within Level 4.1 MaxMBPS.
	clip1080p60 := generateTestVideo(t, ffmpegPath,
		"-f", "lavfi", "-i", "color=c=blue:s=1920x1080:r=60:d=0.1",
		"-c:v", "libx264", "-profile:v", "high", "-level:v", "4.2", "-pix_fmt", "yuv420p",
		"-f", "mp4",
	)
	strict1080, err := cache.ResolveBytes(context.Background(), clip1080p60, HashBytesSHA256(clip1080p60), "video/mp4", VideoCompatH264)
	if err != nil || strict1080.Passthrough || strict1080.File == nil {
		t.Fatalf("strict 1080p60 resolve = (%+v, %v)", strict1080, err)
	}
	_ = strict1080.File.Close()
	info1080, err := probeVideoFile(context.Background(), ffprobePath, ffmpegPath, "mov,mp4,m4a,3gp,3g2,mj2", strict1080.FilePath)
	if err != nil || !isUniversalH264ForStrict(info1080) || info1080.VideoFPS > 30.1 {
		t.Fatalf("strict 1080p60 output exceeded Level 4.1 FPS/bounds: %+v err=%v", info1080, err)
	}
}

func TestVideoCompatCache_WarmCleanupUnlinkedPinBudgetAndTransientFallback(t *testing.T) {
	// 1. Warm cache hit must sweep stale temp files left across restarts.
	dir := filepath.Join(t.TempDir(), "warm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, ".compat-in-abandoned.tmp")
	if err := os.WriteFile(stale, []byte("abandoned"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Hour)
	_ = os.Chtimes(stale, oldTime, oldTime)

	srcHash := HashBytesSHA256([]byte("warm-src"))
	payload := []byte("fake mp4 payload")
	outETag := HashBytesSHA256(payload)
	vk := VariantCacheKey(srcHash, VideoCompatH264, "video/mp4")
	baseName, _ := publishedMP4FileName(vk, outETag)
	if err := os.WriteFile(filepath.Join(dir, baseName), payload, 0o600); err != nil {
		t.Fatal(err)
	}

	warmCache := NewVideoCompatCache(dir)
	pinnedRes, ok := warmCache.OpenCached(srcHash, VideoCompatH264, "video/mp4")
	if !ok || pinnedRes.File == nil || pinnedRes.ETag != outETag {
		t.Fatalf("warm OpenCached = (%+v, %v)", pinnedRes, ok)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected warm OpenCached to sweep stale temp file, stat err=%v", err)
	}

	// 2. Unlinked pinned FD continues reserving its size against cache budget until closed.
	warmCache.maxBytes = int64(len(payload))
	warmCache.pruneMu.Lock()
	unlinked := warmCache.removeCacheEntryLocked(dir, baseName, pinnedRes.Size)
	warmCache.pruneMu.Unlock()
	if !unlinked {
		t.Fatal("expected removeCacheEntryLocked to unlink active pinned entry")
	}
	if warmCache.reserveBudget(dir, "", int64(len(payload))) {
		t.Fatal("expected reserveBudget to fail while unlinked pinned FD still holds full maxBytes")
	}
	_ = pinnedRes.File.Close()
	if !warmCache.reserveBudget(dir, "", int64(len(payload))) {
		t.Fatal("expected reserveBudget to succeed after pinned FD closed")
	}
	warmCache.releaseReservation(int64(len(payload)))

	// 3. Probe failure in auto mode sets TransientFallback and does NOT poison passthrough cache.
	binDir := t.TempDir()
	failFlag := filepath.Join(binDir, "fail_probe")
	if err := os.WriteFile(failFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeFFmpeg := filepath.Join(binDir, "ffmpeg")
	fakeFFprobe := filepath.Join(binDir, "ffprobe")
	if err := os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\nif [ \"$1\" = \"-v\" ] && [ \"$2\" = \"error\" ] && [ \"$3\" = \"-encoders\" ]; then\n  echo \" V..... libx264\"\n  exit 0\nfi\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeFFprobe, []byte("#!/bin/sh\nif [ -f \""+failFlag+"\" ]; then\n  exit 1\nfi\necho '{\"streams\":[],\"format\":{\"format_name\":\"mov,mp4,m4a,3gp,3g2,mj2\"}}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", fakeFFmpeg)
	t.Setenv("OPENMESSAGE_FFPROBE_PATH", fakeFFprobe)

	mp4Bytes := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom\x00\x00\x00\x00")
	transCache := NewVideoCompatCache(filepath.Join(t.TempDir(), "transient"))
	tRes, err := transCache.ResolveBytes(context.Background(), mp4Bytes, HashBytesSHA256(mp4Bytes), "video/mp4", VideoCompatAuto)
	if err != nil || !tRes.Passthrough || !tRes.TransientFallback {
		t.Fatalf("transient auto fallback = (%+v, %v), want Passthrough+TransientFallback", tRes, err)
	}
	if transCache.isPassthrough(HashBytesSHA256(mp4Bytes), VideoCompatAuto, "video/mp4") {
		t.Fatal("transient probe failure must not poison passthrough cache")
	}
}

func TestVideoFFmpegCapTransientFailureNotCached(t *testing.T) {
	dir := t.TempDir()
	flagFile := filepath.Join(dir, "ran")
	fakeFFmpeg := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nif [ ! -f \"" + flagFile + "\" ]; then\n  touch \"" + flagFile + "\"\n  exit 1\nfi\necho \" V..... libx264\"\nexit 0\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", fakeFFmpeg)
	if HasVideoTranscoder() {
		t.Fatal("expected first transient error call to report false")
	}
	if !HasVideoTranscoder() {
		t.Fatal("expected second call after recovery to report true (not cached as false)")
	}
}

func TestProbeUsesHigherOfAvgAndRFrameRateAndFFmpegOnlyStrictLevel41(t *testing.T) {
	// 1. VFR 1080p clip averaging 30fps with 60fps peak must surface 60fps so
	// NeedsTranscode and buildFFmpegCompatArgs enforce Level 4.1 fps=30.
	binDir := t.TempDir()
	fakeFFmpeg := filepath.Join(binDir, "ffmpeg")
	fakeFFprobe := filepath.Join(binDir, "ffprobe")
	if err := os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\nif [ \"$1\" = \"-v\" ] && [ \"$2\" = \"error\" ] && [ \"$3\" = \"-encoders\" ]; then\n  echo \" V..... libx264\"\n  exit 0\nfi\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeFFprobe, []byte("#!/bin/sh\necho '{\"streams\":[{\"index\":0,\"codec_type\":\"video\",\"codec_name\":\"h264\",\"profile\":\"High\",\"level\":41,\"pix_fmt\":\"yuv420p\",\"width\":1920,\"height\":1080,\"avg_frame_rate\":\"30/1\",\"r_frame_rate\":\"60/1\",\"bit_rate\":\"4000000\"}],\"format\":{\"format_name\":\"mov,mp4,m4a,3gp,3g2,mj2\",\"tags\":{\"major_brand\":\"isom\"}}}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	mp4File := filepath.Join(t.TempDir(), "vfr.mp4")
	if err := os.WriteFile(mp4File, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom\x00\x00\x00\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := probeVideoFile(context.Background(), fakeFFprobe, fakeFFmpeg, "mov,mp4,m4a,3gp,3g2,mj2", mp4File)
	if err != nil {
		t.Fatalf("probeVideoFile: %v", err)
	}
	if info.VideoFPS != 60 {
		t.Fatalf("VideoFPS = %v, want 60 (max of avg_frame_rate=30 and r_frame_rate=60)", info.VideoFPS)
	}
	need, copyV, _, err := NeedsTranscode(VideoCompatH264, info, "video/mp4")
	if err != nil || !need || copyV {
		t.Fatalf("NeedsTranscode(VFR 1080p60) = (%v, %v, %v), want re-encode", need, copyV, err)
	}
	args := buildFFmpegCompatArgs("mov,mp4,m4a,3gp,3g2,mj2", mp4File, mp4File+".out.mp4", info, false, false, 10<<20)
	if !strings.Contains(strings.Join(args, " "), "fps=30") {
		t.Fatalf("expected fps=30 filter for 1080p VFR clip, args=%v", args)
	}

	// 2. Host with ffmpeg but no ffprobe: parseFFmpegInspectOutput uses max(fps, tbr),
	// and strict compat=h264 assumes Level 4.1 on re-encoded output rather than failing 422.
	parsed, err := parseFFmpegInspectOutput("Input #0, mov,mp4,m4a,3gp,3g2,mj2, from 'in.mp4':\n  Metadata:\n    major_brand     : isom\n  Stream #0:0: Video: h264 (High), yuv420p, 1920x1080, 30 fps, 60 tbr, 4000 kb/s\n")
	if err != nil || parsed.VideoFPS != 60 {
		t.Fatalf("parseFFmpegInspectOutput VFR = (%+v, %v), want VideoFPS=60", parsed, err)
	}

	ffmpegOnlyBin := t.TempDir()
	ffmpegOnlyPath := filepath.Join(ffmpegOnlyBin, "ffmpeg")
	srcPayload := []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x02\x00qt  \x00\x00\x00\x00")
	ffmpegOnlyScript := `#!/bin/sh
if [ "$1" = "-v" ] && [ "$2" = "error" ] && [ "$3" = "-encoders" ]; then
  echo " V..... libx264"
  exit 0
fi
if [ "$1" = "-hide_banner" ]; then
  echo "Input #0, mov,mp4,m4a,3gp,3g2,mj2, from 'clip':" >&2
  echo "  Metadata:" >&2
  echo "    major_brand     : isom" >&2
  echo "  Stream #0:0: Video: h264 (High), yuv420p, 1280x720, 24 fps, 24 tbr, 800 kb/s" >&2
  exit 1
fi
out=""
for arg in "$@"; do out="$arg"; done
printf '\000\000\000\030ftypisom\000\000\002\000isom\000\000\000\000' > "$out"
exit 0
`
	if err := os.WriteFile(ffmpegOnlyPath, []byte(ffmpegOnlyScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", ffmpegOnlyPath)
	t.Setenv("OPENMESSAGE_FFPROBE_PATH", filepath.Join(ffmpegOnlyBin, "missing-ffprobe"))
	c := NewVideoCompatCache(filepath.Join(t.TempDir(), "ffmpeg-only"))
	res, err := c.ResolveBytes(context.Background(), srcPayload, HashBytesSHA256(srcPayload), "video/quicktime", VideoCompatH264)
	if err != nil || res.Passthrough || res.File == nil {
		t.Fatalf("ffmpeg-only strict ResolveBytes = (%+v, %v), want cached transcoded file", res, err)
	}
	_ = res.File.Close()
}

func TestVideoCompatIncrementalStreamReserveAndCorruptEviction(t *testing.T) {
	// 1. StoreLegacyRawStream reserves incrementally rather than claiming all MaxCacheBytes upfront.
	dir := filepath.Join(t.TempDir(), "stream")
	c := NewVideoCompatCache(dir)
	c.maxBytes = 1024 * 1024 // 1 MiB
	if _, err := c.ensureDir(); err != nil {
		t.Fatal(err)
	}

	pinnedBytes := bytes.Repeat([]byte("P"), 200*1024)
	pinnedETag := HashBytesSHA256(pinnedBytes)
	pinnedVK := VariantCacheKey(HashBytesSHA256([]byte("p")), VideoCompatH264, "video/mp4")
	pinnedBase, _ := publishedMP4FileName(pinnedVK, pinnedETag)
	if err := os.WriteFile(filepath.Join(dir, pinnedBase), pinnedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	pinnedRes, ok := c.OpenCached(HashBytesSHA256([]byte("p")), VideoCompatH264, "video/mp4")
	if !ok || pinnedRes.File == nil {
		t.Fatal("expected initial OpenCached hit")
	}

	idleBytes := bytes.Repeat([]byte("I"), 100*1024)
	idleHash := HashBytesSHA256(idleBytes)
	idleVK := VariantCacheKey(idleHash, VideoCompatH264, "video/mp4")
	idleBase, _ := publishedMP4FileName(idleVK, HashBytesSHA256(idleBytes))
	if err := os.WriteFile(filepath.Join(dir, idleBase), idleBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Stream 128 KiB: succeeds while 200 KiB is pinned AND leaves 100 KiB idle file intact.
	streamPrefix := bytes.Repeat([]byte("S"), 32*1024)
	streamRest := bytes.Repeat([]byte("R"), 96*1024)
	if _, sz, err := c.StoreLegacyRawStream(context.Background(), streamPrefix, bytes.NewReader(streamRest)); err != nil || sz != 128*1024 {
		t.Fatalf("StoreLegacyRawStream = (%d, %v), want 128 KiB success", sz, err)
	}
	if _, err := os.Stat(filepath.Join(dir, idleBase)); err != nil {
		t.Fatalf("expected idle cached file to survive bounded incremental stream, stat err=%v", err)
	}
	_ = pinnedRes.File.Close()

	// 2. Corrupt cached MP4 is deleted on warm discovery so subsequent rebuild replaces it cleanly.
	corruptVK := VariantCacheKey(HashBytesSHA256([]byte("corrupt-src")), VideoCompatH264, "video/mp4")
	goodPayload := []byte("valid-h264-output")
	goodETag := HashBytesSHA256(goodPayload)
	corruptBase, _ := publishedMP4FileName(corruptVK, goodETag)
	if err := os.WriteFile(filepath.Join(dir, corruptBase), []byte("corrupted-bytes!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	freshCache := NewVideoCompatCache(dir)
	if res, hit := freshCache.OpenCached(HashBytesSHA256([]byte("corrupt-src")), VideoCompatH264, "video/mp4"); hit || res.File != nil {
		t.Fatalf("expected corrupt MP4 miss, got hit=%v", hit)
	}
	if _, err := os.Stat(filepath.Join(dir, corruptBase)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected corrupt cached MP4 deleted during discovery, stat err=%v", err)
	}
}

func TestVideoCompatPublishSameFileAndSymlinkSafety(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "publish-safety")
	c := NewVideoCompatCache(dir)
	if _, err := c.ensureDir(); err != nil {
		t.Fatal(err)
	}

	vk := VariantCacheKey(HashBytesSHA256([]byte("pub-src")), VideoCompatH264, "video/mp4")
	goodPayload := []byte("fresh-replacement-mp4-payload")
	goodETag := HashBytesSHA256(goodPayload)
	baseName, _ := publishedMP4FileName(vk, goodETag)
	finalPath := filepath.Join(dir, baseName)

	// 1. removeCacheEntryIfSameFile does not delete a freshly published replacement inode.
	oldCorrupt := []byte("corrupt-old-inode")
	if err := os.WriteFile(finalPath, oldCorrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	oldInfo, err := os.Lstat(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	oldOpen, oldPinInfo, err := openRegularNoSymlink(dir, baseName)
	if err != nil {
		t.Fatal(err)
	}
	pinnedOld, ok := c.pinFileIfSameFile(dir, baseName, oldOpen, oldPinInfo)
	if !ok || pinnedOld == nil {
		t.Fatal("expected initial pin on old inode")
	}

	tmpFresh := filepath.Join(dir, ".compat-out-fresh.tmp")
	if err := os.WriteFile(tmpFresh, goodPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	reused, err := c.publishCacheTempFile(dir, tmpFresh, baseName, goodETag, int64(len(goodPayload)), true)
	if err != nil || reused {
		t.Fatalf("publishCacheTempFile = (%v, %v), want replaced", reused, err)
	}

	// Old pinned bytes must now sit in unlinkedPinnedBytes until pinnedOld.Close().
	c.mu.RLock()
	unlinkedNow := c.unlinkedPinnedBytes
	linkedLeft := len(c.linkedPins[baseName])
	c.mu.RUnlock()
	if unlinkedNow != int64(len(oldCorrupt)) || linkedLeft != 0 {
		t.Fatalf("pin state after replace: unlinkedPinnedBytes=%d want %d, linkedLeft=%d want 0", unlinkedNow, len(oldCorrupt), linkedLeft)
	}

	// Calling removeCacheEntryIfSameFile with stale oldInfo must keep fresh replacement intact.
	c.removeCacheEntryIfSameFile(dir, baseName, oldInfo)
	gotBytes, err := os.ReadFile(finalPath)
	if err != nil || !bytes.Equal(gotBytes, goodPayload) {
		t.Fatalf("expected fresh replacement preserved after stale removeCacheEntryIfSameFile, err=%v", err)
	}

	_ = pinnedOld.Close()
	c.mu.RLock()
	unlinkedAfterClose := c.unlinkedPinnedBytes
	c.mu.RUnlock()
	if unlinkedAfterClose != 0 {
		t.Fatalf("expected unlinkedPinnedBytes=0 after Close, got %d", unlinkedAfterClose)
	}

	// 2. publishCacheTempFile skips symlinked targets via openRegularNoSymlink and replaces them safely.
	symTarget := filepath.Join(t.TempDir(), "outside.dat")
	if err := os.WriteFile(symTarget, goodPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	symBase := HashBytesSHA256([]byte("sym-orig")) + ".orig"
	symPath := filepath.Join(dir, symBase)
	if err := os.Symlink(symTarget, symPath); err != nil {
		t.Fatal(err)
	}
	tmpOrig := filepath.Join(dir, ".compat-orig-sym.tmp")
	if err := os.WriteFile(tmpOrig, goodPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	reusedSym, err := c.publishCacheTempFile(dir, tmpOrig, symBase, goodETag, int64(len(goodPayload)), true)
	if err != nil || reusedSym {
		t.Fatalf("publishCacheTempFile(symlink) = (%v, %v), want replaced", reusedSym, err)
	}
	linfo, err := os.Lstat(symPath)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		t.Fatalf("expected regular file after replacing symlink, mode=%v err=%v", linfo, err)
	}

	// 3. publishCacheTempFile pins target during hash outside pruneMu so concurrent prune/reserve
	// cannot evict it as free space or overrun the budget, then reuses matching inode.
	reuseBase := HashBytesSHA256([]byte("reuse-orig")) + ".orig"
	reusePath := filepath.Join(dir, reuseBase)
	if err := os.WriteFile(reusePath, goodPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	tmpReuse := filepath.Join(dir, ".compat-orig-reuse.tmp")
	if err := os.WriteFile(tmpReuse, goodPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	prevMaxBytes := c.maxBytes
	c.maxBytes = int64(len(goodPayload))*2 + 10
	if !c.reserveBudget(dir, "", int64(len(goodPayload))) {
		t.Fatal("reserveBudget for tmpReuse failed")
	}
	var hookSawPin bool
	var overBudgetReserveOK bool
	publishPinHashHook = func() {
		c.mu.RLock()
		hookSawPin = len(c.linkedPins[reuseBase]) > 0
		c.mu.RUnlock()
		// A concurrent reservation needing reuseBase's bytes must fail rather than pruning mid-hash.
		overBudgetReserveOK = c.reserveBudget(dir, "", int64(len(goodPayload))+1)
	}
	t.Cleanup(func() { publishPinHashHook = nil })
	reusedMatch, err := c.publishCacheTempFile(dir, tmpReuse, reuseBase, goodETag, int64(len(goodPayload)), true)
	publishPinHashHook = nil
	c.releaseReservation(int64(len(goodPayload)))
	c.maxBytes = prevMaxBytes
	if err != nil || !reusedMatch {
		t.Fatalf("publishCacheTempFile(match) = (%v, %v), want (true, nil)", reusedMatch, err)
	}
	if !hookSawPin || overBudgetReserveOK {
		t.Fatalf("during publish hash: hookSawPin=%v overBudgetReserveOK=%v, want (true, false)", hookSawPin, overBudgetReserveOK)
	}
	if _, statErr := os.Stat(tmpReuse); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp file removed on reuse, statErr=%v", statErr)
	}

	// 4. Concurrent prune by entry count during publish hash skips the pinned file and preserves it for reuse.
	evictPayload := []byte("evict-during-hash-payload-123456")
	evictETag := HashBytesSHA256(evictPayload)
	evictBase := evictETag + ".orig"
	evictPath := filepath.Join(dir, evictBase)
	if err := os.WriteFile(evictPath, evictPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	tmpEvict := filepath.Join(dir, ".compat-orig-evict.tmp")
	if err := os.WriteFile(tmpEvict, evictPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	var unlinkedDuringHook int64
	var pinCountDuringHook int
	publishPinHashHook = func() {
		c.pruneMu.Lock()
		c.pruneWithTargetLocked(dir, "", c.maxBytes, 0)
		c.pruneMu.Unlock()
		c.mu.RLock()
		unlinkedDuringHook = c.unlinkedPinnedBytes
		pinCountDuringHook = len(c.linkedPins[evictBase])
		c.mu.RUnlock()
	}
	reusedEvicted, err := c.publishCacheTempFile(dir, tmpEvict, evictBase, evictETag, int64(len(evictPayload)), true)
	publishPinHashHook = nil
	if err != nil || !reusedEvicted {
		t.Fatalf("publishCacheTempFile(pinned during entry-count prune) = (%v, %v), want (true, nil)", reusedEvicted, err)
	}
	if unlinkedDuringHook != 0 || pinCountDuringHook != 1 {
		t.Fatalf("mid-hash entry-count prune state: unlinked=%d pins=%d, want (0, 1)", unlinkedDuringHook, pinCountDuringHook)
	}
	c.mu.RLock()
	unlinkedAfterEvict := c.unlinkedPinnedBytes
	c.mu.RUnlock()
	if unlinkedAfterEvict != 0 {
		t.Fatalf("expected unlinkedPinnedBytes=0 after publishCacheTempFile returns, got %d", unlinkedAfterEvict)
	}
	if got, err := os.ReadFile(evictPath); err != nil || !bytes.Equal(got, evictPayload) {
		t.Fatalf("expected preserved entry at %s, err=%v", evictPath, err)
	}

	// 5. StoreLegacyRaw verifies hash on existing same-size .orig and replaces corrupt bytes.
	freshOrig := []byte("fresh-orig-bytes-1234567890")
	freshHash := HashBytesSHA256(freshOrig)
	corruptOrig := bytes.Repeat([]byte("X"), len(freshOrig))
	origBase, err := c.origFileName(freshHash)
	if err != nil {
		t.Fatal(err)
	}
	origPath := filepath.Join(dir, origBase)
	if err := os.WriteFile(origPath, corruptOrig, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.StoreLegacyRaw(freshHash, freshOrig); err != nil {
		t.Fatalf("StoreLegacyRaw(replace corrupt same-size .orig): %v", err)
	}
	if got, err := os.ReadFile(origPath); err != nil || !bytes.Equal(got, freshOrig) {
		t.Fatalf("StoreLegacyRaw did not overwrite same-size corrupt .orig: got=%q err=%v", got, err)
	}
}

func TestPruneRechecksPinsUnderLockBeforeUnlink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "prune-recheck")
	c := NewVideoCompatCache(dir)
	c.maxBytes = 500
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	targetPayload := bytes.Repeat([]byte("A"), 200)
	targetHash := HashBytesSHA256(targetPayload)
	targetBase, err := c.origFileName(targetHash)
	if err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(dir, targetBase)
	if err := os.WriteFile(targetPath, targetPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	idlePayload := bytes.Repeat([]byte("B"), 200)
	idleHash := HashBytesSHA256(idlePayload)
	idleBase, err := c.origFileName(idleHash)
	if err != nil {
		t.Fatal(err)
	}
	idlePath := filepath.Join(dir, idleBase)
	if err := os.WriteFile(idlePath, idlePayload, 0o600); err != nil {
		t.Fatal(err)
	}

	// Ensure targetBase sorts ahead of idleBase by modTime so prune visits targetBase first.
	now := time.Now()
	_ = os.Chtimes(targetPath, now.Add(-2*time.Minute), now.Add(-2*time.Minute))
	_ = os.Chtimes(idlePath, now.Add(-1*time.Minute), now.Add(-1*time.Minute))

	var midPrunePin *PinnedMediaFile
	t.Cleanup(func() {
		pruneBeforeRemoveHook = nil
		if midPrunePin != nil {
			_ = midPrunePin.Close()
		}
	})
	pruneBeforeRemoveHook = func(fileName string) {
		if fileName != targetBase || midPrunePin != nil {
			return
		}
		f, info, openErr := openRegularNoSymlink(dir, targetBase)
		if openErr != nil {
			return
		}
		if p, ok := c.pinFileIfSameFile(dir, targetBase, f, info); ok {
			midPrunePin = p
		}
	}

	// Reserving 300 bytes needs totalDisk <= 200. targetBase becomes pinned mid-prune,
	// so prune must skip targetBase and evict idleBase instead.
	if !c.reserveBudget(dir, "", 300) {
		t.Fatal("expected reserveBudget(300) to succeed by evicting idleBase instead of newly-pinned targetBase")
	}
	pruneBeforeRemoveHook = nil
	if midPrunePin == nil {
		t.Fatal("expected hook to pin targetBase mid-prune")
	}
	if _, statErr := os.Stat(targetPath); statErr != nil {
		t.Fatalf("expected newly-pinned targetBase to remain on disk, statErr=%v", statErr)
	}
	if _, statErr := os.Stat(idlePath); !os.IsNotExist(statErr) {
		t.Fatalf("expected idleBase to be evicted, statErr=%v", statErr)
	}
	c.mu.RLock()
	unlinked := c.unlinkedPinnedBytes
	reserved := c.reservedStagingBytes
	c.mu.RUnlock()
	if unlinked != 0 || reserved != 300 {
		t.Fatalf("cache accounting = unlinked:%d reserved:%d, want (0, 300)", unlinked, reserved)
	}
	c.releaseReservation(300)

	// Trying to reserve 350 bytes while targetBase (200 bytes) is pinned must fail
	// rather than unlinking targetBase and overcommitting maxBytes.
	if c.reserveBudget(dir, "", 350) {
		t.Fatal("expected reserveBudget(350) to fail while pinned 200-byte targetBase is on disk")
	}
	if _, statErr := os.Stat(targetPath); statErr != nil {
		t.Fatalf("expected pinned targetBase to survive failed reserveBudget, statErr=%v", statErr)
	}
}

func TestDoLegacyRefHoldPinReleaseAndCancel(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ref-hold")
	c := NewVideoCompatCache(dir)
	payload := []byte("legacy-hold-pin-test-payload-0123456789")
	hash := HashBytesSHA256(payload)
	origBase, err := c.origFileName(hash)
	if err != nil {
		t.Fatal(err)
	}

	// 1. All waiters cancelling mid-flight closes HoldPin automatically when fn completes.
	entered := make(chan struct{})
	proceed := make(chan struct{})
	pinnedInWorker := make(chan struct{})
	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, rel, doErr := c.DoLegacyRef(ctx1, "cancel-key", func(context.Context) (VideoCompatLegacyResolved, error) {
			close(entered)
			<-proceed
			pin, storeErr := c.StoreLegacyRawPinned(hash, payload)
			close(pinnedInWorker)
			if storeErr != nil {
				return VideoCompatLegacyResolved{}, storeErr
			}
			return VideoCompatLegacyResolved{
				Passthrough: true,
				SourceHash:  hash,
				ETag:        hash,
				Size:        int64(len(payload)),
				MIME:        "video/mp4",
				HoldPin:     pin,
			}, nil
		})
		if rel != nil {
			rel()
		}
		errCh <- doErr
	}()
	<-entered
	cancel1()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled DoLegacyRef err = %v, want context.Canceled", err)
	}
	close(proceed)
	<-pinnedInWorker
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.refMu.Lock()
		flightsLeft := len(c.refFlights)
		c.refMu.Unlock()
		c.mu.RLock()
		pinsLeft := len(c.linkedPins[origBase])
		c.mu.RUnlock()
		if flightsLeft == 0 && pinsLeft == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.mu.RLock()
	pinsAfterCancel := len(c.linkedPins[origBase])
	c.mu.RUnlock()
	if pinsAfterCancel != 0 {
		t.Fatalf("expected HoldPin released after cancelled waiter, got %d pins", pinsAfterCancel)
	}

	// 2. Active waiter keeps HoldPin alive until release() is called.
	res, rel, err := c.DoLegacyRef(context.Background(), "active-key", func(context.Context) (VideoCompatLegacyResolved, error) {
		pin, storeErr := c.StoreLegacyRawPinned(hash, payload)
		if storeErr != nil {
			return VideoCompatLegacyResolved{}, storeErr
		}
		return VideoCompatLegacyResolved{
			Passthrough: true,
			SourceHash:  hash,
			ETag:        hash,
			Size:        int64(len(payload)),
			MIME:        "video/mp4",
			HoldPin:     pin,
		}, nil
	})
	if err != nil || res.SourceHash != hash {
		t.Fatalf("DoLegacyRef = (%+v, %v)", res, err)
	}
	c.mu.RLock()
	pinsWhileHeld := len(c.linkedPins[origBase])
	c.mu.RUnlock()
	if pinsWhileHeld != 1 {
		t.Fatalf("expected 1 HoldPin before release(), got %d", pinsWhileHeld)
	}
	rel()
	c.mu.RLock()
	pinsAfterRel := len(c.linkedPins[origBase])
	c.mu.RUnlock()
	if pinsAfterRel != 0 {
		t.Fatalf("expected 0 pins after release(), got %d", pinsAfterRel)
	}
}

func TestRound8CacheHardening(t *testing.T) {
	// 1. StoreLegacyRawStreamPinned checks volume free-space margin before and during stream copy.
	spaceDir := filepath.Join(t.TempDir(), "stream-space")
	sc := NewVideoCompatCache(spaceDir)
	sc.SetFreeSpaceCheckForTest(100, func(string) (uint64, error) { return 90, nil })
	if _, _, p, err := sc.StoreLegacyRawStreamPinned(context.Background(), []byte("prefix"), nil); !errors.Is(err, ErrInsufficientCacheSpace) || p != nil {
		t.Fatalf("pre-stream low space = (%v, %v), want ErrInsufficientCacheSpace", p, err)
	}
	sc.mu.RLock()
	if sc.reservedStagingBytes != 0 {
		t.Fatalf("reservedStagingBytes after pre-stream fail = %d, want 0", sc.reservedStagingBytes)
	}
	sc.mu.RUnlock()

	var calls atomic.Int32
	sc.SetFreeSpaceCheckForTest(100, func(string) (uint64, error) {
		if calls.Add(1) <= 1 {
			return 200, nil // enough for prefix (10B) + margin (100B)
		}
		return 110, nil // 110 < 100 + 32B chunk
	})
	if _, _, p, err := sc.StoreLegacyRawStreamPinned(context.Background(), bytes.Repeat([]byte("A"), 10), bytes.NewReader(bytes.Repeat([]byte("B"), 32))); !errors.Is(err, ErrInsufficientCacheSpace) || p != nil {
		t.Fatalf("mid-stream low space = (%v, %v), want ErrInsufficientCacheSpace", p, err)
	}
	sc.mu.RLock()
	if sc.reservedStagingBytes != 0 {
		t.Fatalf("reservedStagingBytes after mid-stream fail = %d, want 0", sc.reservedStagingBytes)
	}
	sc.mu.RUnlock()
	sc.spaceMu.Lock()
	if sc.pendingFreeSpaceBytes != 0 {
		sc.spaceMu.Unlock()
		t.Fatalf("pendingFreeSpaceBytes after mid-stream fail = %d, want 0", sc.pendingFreeSpaceBytes)
	}
	sc.spaceMu.Unlock()
	if entries, err := os.ReadDir(spaceDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected no temp/cache files after low-space abort, entries=%v err=%v", entries, err)
	}

	// 1b. StoreLegacyRawPinned enforces minFreeBytes margin before writing.
	bufPayload := bytes.Repeat([]byte("Q"), 60)
	bufHash := HashBytesSHA256(bufPayload)
	sc.SetFreeSpaceCheckForTest(100, func(string) (uint64, error) { return 150, nil }) // 150 < 100 + 60
	if p, err := sc.StoreLegacyRawPinned(bufHash, bufPayload); !errors.Is(err, ErrInsufficientCacheSpace) || p != nil {
		t.Fatalf("buffered low space = (%v, %v), want ErrInsufficientCacheSpace", p, err)
	}
	sc.mu.RLock()
	if sc.reservedStagingBytes != 0 {
		t.Fatalf("reservedStagingBytes after buffered low-space = %d, want 0", sc.reservedStagingBytes)
	}
	sc.mu.RUnlock()
	sc.spaceMu.Lock()
	if sc.pendingFreeSpaceBytes != 0 {
		sc.spaceMu.Unlock()
		t.Fatalf("pendingFreeSpaceBytes after buffered low-space = %d, want 0", sc.pendingFreeSpaceBytes)
	}
	sc.spaceMu.Unlock()
	if entries, err := os.ReadDir(spaceDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected no temp/cache files after buffered low-space abort, entries=%v err=%v", entries, err)
	}

	// 1c. Concurrent stream and buffered writers account for each other's pending writes.
	sc.SetFreeSpaceCheckForTest(256, func(string) (uint64, error) { return 385, nil })
	enteredWrite := make(chan struct{}, 1)
	releaseWrite := make(chan struct{})
	var hookBlocked atomic.Bool
	t.Cleanup(func() { beforeFreeSpaceWriteHook = nil })
	beforeFreeSpaceWriteHook = func(pending int64) {
		if hookBlocked.CompareAndSwap(false, true) {
			enteredWrite <- struct{}{}
			<-releaseWrite
		}
	}
	var wg sync.WaitGroup
	var stream1Err error
	var stream1Pin *PinnedMediaFile
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, stream1Pin, stream1Err = sc.StoreLegacyRawStreamPinned(context.Background(), bytes.Repeat([]byte("S"), 128), nil)
	}()
	<-enteredWrite
	// 385 free - 256 margin = 129; stream1 holds 128 pending, so another 128 stream or buffered writer must fail.
	if _, _, p2, err2 := sc.StoreLegacyRawStreamPinned(context.Background(), bytes.Repeat([]byte("T"), 128), nil); !errors.Is(err2, ErrInsufficientCacheSpace) || p2 != nil {
		close(releaseWrite)
		wg.Wait()
		t.Fatalf("concurrent stream2 = (%v, %v), want ErrInsufficientCacheSpace", p2, err2)
	}
	buf128 := bytes.Repeat([]byte("B"), 128)
	if p3, err3 := sc.StoreLegacyRawPinned(HashBytesSHA256(buf128), buf128); !errors.Is(err3, ErrInsufficientCacheSpace) || p3 != nil {
		close(releaseWrite)
		wg.Wait()
		t.Fatalf("concurrent buffered while stream pending = (%v, %v), want ErrInsufficientCacheSpace", p3, err3)
	}
	close(releaseWrite)
	wg.Wait()
	beforeFreeSpaceWriteHook = nil
	if stream1Err != nil || stream1Pin == nil {
		t.Fatalf("stream1 = (%v, %v), want success", stream1Pin, stream1Err)
	}
	_ = stream1Pin.Close()

	// Reverse direction: buffered writer holds 128 pending while stream writer checks.
	enteredBuf := make(chan struct{}, 1)
	releaseBuf := make(chan struct{})
	var bufHookBlocked atomic.Bool
	beforeFreeSpaceWriteHook = func(pending int64) {
		if bufHookBlocked.CompareAndSwap(false, true) {
			enteredBuf <- struct{}{}
			<-releaseBuf
		}
	}
	buf2 := bytes.Repeat([]byte("R"), 128)
	var bufPin *PinnedMediaFile
	var bufErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		bufPin, bufErr = sc.StoreLegacyRawPinned(HashBytesSHA256(buf2), buf2)
	}()
	<-enteredBuf
	if _, _, p4, err4 := sc.StoreLegacyRawStreamPinned(context.Background(), bytes.Repeat([]byte("U"), 128), nil); !errors.Is(err4, ErrInsufficientCacheSpace) || p4 != nil {
		close(releaseBuf)
		wg.Wait()
		t.Fatalf("concurrent stream while buffered pending = (%v, %v), want ErrInsufficientCacheSpace", p4, err4)
	}
	close(releaseBuf)
	wg.Wait()
	beforeFreeSpaceWriteHook = nil
	if bufErr != nil || bufPin == nil {
		t.Fatalf("buffered1 = (%v, %v), want success", bufPin, bufErr)
	}
	_ = bufPin.Close()
	sc.spaceMu.Lock()
	if sc.pendingFreeSpaceBytes != 0 {
		sc.spaceMu.Unlock()
		t.Fatalf("pendingFreeSpaceBytes after concurrent writes = %d, want 0", sc.pendingFreeSpaceBytes)
	}
	sc.spaceMu.Unlock()

	// 2. Entry-count prune skips files pinned after snapshot, and Clone keeps independent seek offsets even after unlink.
	pruneDir := filepath.Join(t.TempDir(), "entry-prune")
	pc := NewVideoCompatCache(pruneDir)
	pc.maxEntries = 2
	pc.maxBytes = 10 << 20

	heldPayload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	heldHash := HashBytesSHA256(heldPayload)
	heldBase, _ := pc.origFileName(heldHash)
	if err := pc.StoreLegacyRaw(heldHash, heldPayload); err != nil {
		t.Fatalf("StoreLegacyRaw(held) = %v", err)
	}
	// Backdate held file so it sorts ahead of newer unpinned file in pruneWithTargetLocked.
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(filepath.Join(pruneDir, heldBase), oldTime, oldTime)

	idlePayload := []byte("idle-unpinned-file-bytes")
	idleHash := HashBytesSHA256(idlePayload)
	idleBase, _ := pc.origFileName(idleHash)
	if err := pc.StoreLegacyRaw(idleHash, idlePayload); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(pruneDir, idleBase), oldTime.Add(time.Minute), oldTime.Add(time.Minute))
	pc.maxEntries = 1

	var heldPin *PinnedMediaFile
	t.Cleanup(func() {
		pruneBeforeRemoveHook = nil
		if heldPin != nil {
			_ = heldPin.Close()
		}
	})
	pruneBeforeRemoveHook = func(fileName string) {
		if fileName != heldBase || heldPin != nil {
			return
		}
		f, info, openErr := openRegularNoSymlink(pruneDir, heldBase)
		if openErr != nil {
			return
		}
		if p, ok := pc.pinFileIfSameFile(pruneDir, heldBase, f, info); ok {
			heldPin = p
		}
	}

	newerPayload := []byte("newer-unpinned-file-bytes")
	newerHash := HashBytesSHA256(newerPayload)
	newerBase, _ := pc.origFileName(newerHash)
	if err := pc.StoreLegacyRaw(newerHash, newerPayload); err != nil {
		t.Fatal(err)
	}
	pruneBeforeRemoveHook = nil
	if heldPin == nil {
		t.Fatal("expected pruneBeforeRemoveHook to pin heldBase after snapshot")
	}
	if _, err := os.Stat(filepath.Join(pruneDir, heldBase)); err != nil {
		t.Fatalf("expected pinned %s to survive entry-count prune, stat err=%v", heldBase, err)
	}
	if _, err := os.Stat(filepath.Join(pruneDir, idleBase)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unpinned %s to be evicted for maxEntries=1, stat err=%v", idleBase, err)
	}
	if _, err := os.Stat(filepath.Join(pruneDir, newerBase)); err != nil {
		t.Fatalf("expected newest keepBase %s to remain, stat err=%v", newerBase, err)
	}

	// Clone gives independent seek offsets and keeps unlinked descriptor valid until all clones close.
	cloneA, okA := heldPin.Clone()
	cloneB, okB := heldPin.Clone()
	if !okA || !okB || cloneA == nil || cloneB == nil {
		t.Fatalf("Clone = (%v, %v), (%v, %v)", cloneA, okA, cloneB, okB)
	}
	if err := os.Remove(filepath.Join(pruneDir, heldBase)); err != nil {
		t.Fatalf("os.Remove(%s) = %v", heldBase, err)
	}
	_ = heldPin.Close()
	if _, err := cloneA.Seek(10, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := cloneB.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	bufB := make([]byte, 5)
	if _, err := io.ReadFull(cloneB, bufB); err != nil || string(bufB) != "01234" {
		t.Fatalf("cloneB read = %q, err=%v", bufB, err)
	}
	bufA := make([]byte, 5)
	if _, err := io.ReadFull(cloneA, bufA); err != nil || string(bufA) != "abcde" {
		t.Fatalf("cloneA read = %q, err=%v", bufA, err)
	}
	_ = cloneA.Close()
	_ = cloneB.Close()
	pc.mu.RLock()
	pinsLeft := len(pc.linkedPins[heldBase])
	pc.mu.RUnlock()
	if pinsLeft != 0 {
		t.Fatalf("expected 0 pins after closing all clones, got %d", pinsLeft)
	}
}

func TestRound11CacheFreeSpaceHardening(t *testing.T) {
	// 1. Chunked writes shrink pendingFreeSpaceBytes as bytes land on disk so
	// concurrent writers do not double-count landed bytes against statfs.
	dirBytes := func(dir string) uint64 {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0
		}
		var total uint64
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
				total += uint64(info.Size())
			}
		}
		return total
	}

	chunkDir := filepath.Join(t.TempDir(), "chunk-space")
	cc := NewVideoCompatCache(chunkDir)
	cc.SetMaxCacheBytesForTest(4 << 20)
	const (
		chunkTestMargin = 256 << 10
		chunkTestFree   = 1460 << 10
	)
	cc.SetFreeSpaceCheckForTest(chunkTestMargin, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		if used >= chunkTestFree {
			return 0, nil
		}
		return chunkTestFree - used, nil
	})

	// Stream1 writes a 512 KiB prefix (two 256 KiB chunks) and an 88 KiB rest (600 KiB total).
	// Between prefix chunks (after the first 256 KiB chunk lands on disk and releases),
	// pendingFreeSpaceBytes is 256 KiB (not 512 KiB), so a concurrent 600 KiB buffered write fits:
	// avail (1204 KiB) >= margin (256 KiB) + pending (256 KiB) + buffered (600 KiB) = 1112 KiB
	// (whereas double-counting the first 256 KiB chunk would need 1368 KiB > 1204 KiB and fail).
	enteredPrefixGap := make(chan struct{}, 1)
	releasePrefixGap := make(chan struct{})
	var chunkHookOnce atomic.Bool
	t.Cleanup(func() { afterFreeSpaceChunkWriteHook = nil })
	afterFreeSpaceChunkWriteHook = func() {
		if chunkHookOnce.CompareAndSwap(false, true) {
			enteredPrefixGap <- struct{}{}
			<-releasePrefixGap
		}
	}
	prefix512 := bytes.Repeat([]byte("P"), 512<<10)
	rest88 := bytes.Repeat([]byte("R"), 88<<10)
	buf600 := bytes.Repeat([]byte("B"), 600<<10)

	var stream1Err error
	var stream1Pin *PinnedMediaFile
	stream1Done := make(chan struct{})
	go func() {
		defer close(stream1Done)
		_, _, stream1Pin, stream1Err = cc.StoreLegacyRawStreamPinned(context.Background(), prefix512, bytes.NewReader(rest88))
	}()
	select {
	case <-enteredPrefixGap:
	case <-stream1Done:
		t.Fatalf("stream1 exited early before prefix chunk gap: (%v, %v)", stream1Pin, stream1Err)
	case <-time.After(5 * time.Second):
		close(releasePrefixGap)
		t.Fatal("timed out waiting for prefix chunk gap")
	}
	cc.spaceMu.Lock()
	pendingAtGap := cc.pendingFreeSpaceBytes
	cc.spaceMu.Unlock()
	if pendingAtGap != 256<<10 {
		close(releasePrefixGap)
		<-stream1Done
		t.Fatalf("pendingFreeSpaceBytes between prefix chunks = %d, want %d", pendingAtGap, 256<<10)
	}
	bufPin, bufErr := cc.StoreLegacyRawPinned(HashBytesSHA256(buf600), buf600)
	close(releasePrefixGap)
	<-stream1Done
	afterFreeSpaceChunkWriteHook = nil
	if bufErr != nil || bufPin == nil {
		t.Fatalf("concurrent StoreLegacyRawPinned(600KiB) = (%v, %v), want success without double-counting", bufPin, bufErr)
	}
	_ = bufPin.Close()
	if stream1Err != nil || stream1Pin == nil {
		t.Fatalf("stream1 = (%v, %v), want success", stream1Pin, stream1Err)
	}
	_ = stream1Pin.Close()
	cc.spaceMu.Lock()
	if cc.pendingFreeSpaceBytes != 0 {
		cc.spaceMu.Unlock()
		t.Fatalf("pendingFreeSpaceBytes after chunked writes = %d, want 0", cc.pendingFreeSpaceBytes)
	}
	cc.spaceMu.Unlock()

	// 2. resolveUncached enforces free-space checks for input copy and FFmpeg output cap.
	binDir := t.TempDir()
	ffmpegPath := filepath.Join(binDir, "ffmpeg")
	ffprobePath := filepath.Join(binDir, "ffprobe")
	ffmpegMarker := filepath.Join(binDir, "ffmpeg-transcode-ran")
	ffmpegFailFlag := filepath.Join(binDir, "ffmpeg-should-fail")
	ffmpegScript := `#!/bin/sh
if [ "$1" = "-v" ] && [ "$2" = "error" ] && [ "$3" = "-encoders" ]; then
  echo " V..... libx264"
  exit 0
fi
touch "` + ffmpegMarker + `"
if [ -f "` + ffmpegFailFlag + `" ]; then
  echo "simulated ffmpeg failure" >&2
  exit 1
fi
out=""
for arg in "$@"; do out="$arg"; done
printf '\000\000\000\030ftypisom\000\000\002\000isom\000\000\000\000' > "$out"
exit 0
`
	ffprobeScript := `#!/bin/sh
last=""
for arg in "$@"; do last="$arg"; done
case "$last" in
  *.compat-out-*)
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","level":41,"pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
  *)
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
esac
`
	if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", ffmpegPath)
	t.Setenv("OPENMESSAGE_FFPROBE_PATH", ffprobePath)

	hevcPayload := make([]byte, 600<<10)
	copy(hevcPayload, []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x02\x00qt  \x00\x00\x00\x00"))
	hevcHash := HashBytesSHA256(hevcPayload)

	rcDir := filepath.Join(t.TempDir(), "resolve-space")
	rc := NewVideoCompatCache(rcDir)
	rc.SetMaxCacheBytesForTest(4 << 20)
	rc.SetMaxInputBytesForTest(1 << 20)
	rc.SetMaxOutputBytesForTest(512 << 10)

	var availAtomic atomic.Uint64
	availAtomic.Store(200 << 10) // < margin (256 KiB) + input (600 KiB)
	rc.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		avail := availAtomic.Load()
		if used >= avail {
			return 0, nil
		}
		return avail - used, nil
	})

	// 2a. Input copy shortfall: strict returns ErrInsufficientCacheSpace, auto returns transient passthrough.
	if res, err := rc.ResolveBytes(context.Background(), hevcPayload, hevcHash, "video/quicktime", VideoCompatH264); !errors.Is(err, ErrInsufficientCacheSpace) || res.File != nil {
		t.Fatalf("strict input shortfall = (%+v, %v), want ErrInsufficientCacheSpace", res, err)
	}
	if res, err := rc.ResolveBytes(context.Background(), hevcPayload, hevcHash, "video/quicktime", VideoCompatAuto); err != nil || !res.Passthrough || !res.TransientFallback {
		t.Fatalf("auto input shortfall = (%+v, %v), want transient passthrough", res, err)
	}
	if rc.isPassthrough(hevcHash, VideoCompatAuto, "video/quicktime") {
		t.Fatal("auto input shortfall must not mark permanent passthrough")
	}
	if _, err := os.Stat(ffmpegMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ffmpeg should not run on input shortfall, stat err=%v", err)
	}
	if entries, err := os.ReadDir(rcDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected clean dir after input shortfall, entries=%v err=%v", entries, err)
	}

	// 2b. Unknown-size stream (sizeHint = -1) aborts mid-copy before breaching margin.
	availAtomic.Store(500 << 10) // 256 KiB margin + 244 KiB usable < 600 KiB
	openUnknown := func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(hevcPayload)), nil
	}
	if res, err := rc.ResolveReader(context.Background(), openUnknown, hevcHash, "video/quicktime", -1, VideoCompatH264); !errors.Is(err, ErrInsufficientCacheSpace) || res.File != nil {
		t.Fatalf("strict unknown-size input shortfall = (%+v, %v), want ErrInsufficientCacheSpace", res, err)
	}
	if res, err := rc.ResolveReader(context.Background(), openUnknown, hevcHash, "video/quicktime", -1, VideoCompatAuto); err != nil || !res.Passthrough || !res.TransientFallback {
		t.Fatalf("auto unknown-size input shortfall = (%+v, %v), want transient passthrough", res, err)
	}
	if entries, err := os.ReadDir(rcDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected clean dir after unknown-size shortfall, entries=%v err=%v", entries, err)
	}

	// 2c. Output cap shortfall: enough space for 256 KiB margin + 600 KiB input, not + 512 KiB outBudgetCap.
	availAtomic.Store(1000 << 10) // 1000 KiB < 256 + 600 + 512 = 1368 KiB
	if res, err := rc.ResolveBytes(context.Background(), hevcPayload, hevcHash, "video/quicktime", VideoCompatH264); !errors.Is(err, ErrInsufficientCacheSpace) || res.File != nil {
		t.Fatalf("strict output shortfall = (%+v, %v), want ErrInsufficientCacheSpace", res, err)
	}
	if res, err := rc.ResolveBytes(context.Background(), hevcPayload, hevcHash, "video/quicktime", VideoCompatAuto); err != nil || !res.Passthrough || !res.TransientFallback {
		t.Fatalf("auto output shortfall = (%+v, %v), want transient passthrough", res, err)
	}
	if rc.isPassthrough(hevcHash, VideoCompatAuto, "video/quicktime") {
		t.Fatal("auto output shortfall must not mark permanent passthrough")
	}
	if _, err := os.Stat(ffmpegMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ffmpeg should not run on output shortfall, stat err=%v", err)
	}

	// 2d. FFmpeg failure releases output reservation and cleans temp files.
	availAtomic.Store(2000 << 10)
	if err := os.WriteFile(ffmpegFailFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := rc.ResolveBytes(context.Background(), hevcPayload, hevcHash, "video/quicktime", VideoCompatH264); !errors.Is(err, ErrVideoTranscodeFailed) || res.File != nil {
		t.Fatalf("ffmpeg failure = (%+v, %v), want ErrVideoTranscodeFailed", res, err)
	}
	rc.spaceMu.Lock()
	if rc.pendingFreeSpaceBytes != 0 || len(rc.inFlightOutputSpaces) != 0 {
		rc.spaceMu.Unlock()
		t.Fatalf("pending free-space after ffmpeg failure = (%d, outputs=%d), want (0, 0)", rc.pendingFreeSpaceBytes, len(rc.inFlightOutputSpaces))
	}
	rc.spaceMu.Unlock()
	if entries, err := os.ReadDir(rcDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected clean dir after ffmpeg failure, entries=%v err=%v", entries, err)
	}

	// 2e. Once space recovers, VideoCompatAuto succeeds (not stuck in passthrough) and releases reservation.
	if err := os.Remove(ffmpegFailFlag); err != nil {
		t.Fatal(err)
	}
	res, err := rc.ResolveBytes(context.Background(), hevcPayload, hevcHash, "video/quicktime", VideoCompatAuto)
	if err != nil || res.Passthrough || res.File == nil {
		t.Fatalf("auto recovery ResolveBytes = (%+v, %v), want transcoded file", res, err)
	}
	_ = res.File.Close()
	rc.spaceMu.Lock()
	pendingAfterSuccess := rc.pendingFreeSpaceBytes
	outputsAfterSuccess := len(rc.inFlightOutputSpaces)
	rc.spaceMu.Unlock()
	if pendingAfterSuccess != 0 || outputsAfterSuccess != 0 {
		t.Fatalf("pending free-space after transcode publish = (%d, outputs=%d), want (0, 0)", pendingAfterSuccess, outputsAfterSuccess)
	}
	rc.mu.RLock()
	if rc.reservedStagingBytes != 0 {
		t.Fatalf("reservedStagingBytes after transcode publish = %d, want 0", rc.reservedStagingBytes)
	}
	rc.mu.RUnlock()
}

type blockingChunkWriter struct {
	onWrite func(n int64)
}

func (w *blockingChunkWriter) Write(p []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite(int64(len(p)))
	}
	return len(p), nil
}

func TestRound12FreeSpaceOutputAndChunkLockHardening(t *testing.T) {
	dirBytes := func(dir string) uint64 {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0
		}
		var total uint64
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
				total += uint64(info.Size())
			}
		}
		return total
	}

	// 1. FFmpeg in-flight .compat-out reservation subtracts already-landed output
	// bytes from pending reservation and releases immediately when FFmpeg exits.
	binDir := t.TempDir()
	ffmpegPath := filepath.Join(binDir, "ffmpeg")
	ffprobePath := filepath.Join(binDir, "ffprobe")
	wroteFlag := filepath.Join(binDir, "ffmpeg-wrote-60k")
	releaseFlag := filepath.Join(binDir, "ffmpeg-release")
	probedFlag := filepath.Join(binDir, "ffprobe-out-started")
	probeReleaseFlag := filepath.Join(binDir, "ffprobe-out-release")
	ffmpegScript := `#!/bin/sh
if [ "$1" = "-v" ] && [ "$2" = "error" ] && [ "$3" = "-encoders" ]; then
  echo " V..... libx264"
  exit 0
fi
out=""
for arg in "$@"; do out="$arg"; done
dd if=/dev/zero bs=1024 count=60 2>/dev/null > "$out"
touch "` + wroteFlag + `"
while [ ! -f "` + releaseFlag + `" ]; do
  sleep 0.01
done
printf '\000\000\000\030ftypisom\000\000\002\000isom\000\000\000\000' > "$out"
exit 0
`
	ffprobeScript := `#!/bin/sh
last=""
for arg in "$@"; do last="$arg"; done
case "$last" in
  *.compat-out-*)
    touch "` + probedFlag + `"
    while [ ! -f "` + probeReleaseFlag + `" ]; do
      sleep 0.01
    done
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","level":41,"pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
  *)
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
esac
`
	if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", ffmpegPath)
	t.Setenv("OPENMESSAGE_FFPROBE_PATH", ffprobePath)

	outDir := filepath.Join(t.TempDir(), "inflight-out")
	oc := NewVideoCompatCache(outDir)
	oc.SetMaxCacheBytesForTest(4 << 20)
	oc.SetMaxInputBytesForTest(1 << 20)
	oc.SetMaxOutputBytesForTest(128 << 10)

	const (
		outTestMargin = 256 << 10
		outTestTotal  = 630 << 10
	)
	oc.SetFreeSpaceCheckForTest(outTestMargin, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		if used >= outTestTotal {
			return 0, nil
		}
		return outTestTotal - used, nil
	})

	hevc100 := make([]byte, 100<<10)
	copy(hevc100, []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x02\x00qt  \x00\x00\x00\x00"))
	hevc100Hash := HashBytesSHA256(hevc100)

	var resolveRes VideoCompatResult
	var resolveErr error
	resolveDone := make(chan struct{})
	go func() {
		defer close(resolveDone)
		resolveRes, resolveErr = oc.ResolveBytes(context.Background(), hevc100, hevc100Hash, "video/quicktime", VideoCompatH264)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(wroteFlag); err == nil {
			break
		}
		select {
		case <-resolveDone:
			t.Fatalf("ResolveBytes exited before ffmpeg wrote 60 KiB: (%+v, %v)", resolveRes, resolveErr)
		default:
		}
		if time.Now().After(deadline) {
			_ = os.WriteFile(releaseFlag, []byte("1"), 0o600)
			_ = os.WriteFile(probeReleaseFlag, []byte("1"), 0o600)
			<-resolveDone
			t.Fatal("timed out waiting for ffmpeg to write 60 KiB")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// With 100 KiB input + 60 KiB .compat-out on disk, avail = 630 - 160 = 470 KiB.
	// Remaining unlanded output reservation is 128 - 60 = 68 KiB.
	// A 150 KiB write needs 256 + 68 + 150 = 474 KiB > 470 KiB -> fails.
	raw150 := bytes.Repeat([]byte("A"), 150<<10)
	if pin, err := oc.StoreLegacyRawPinned(HashBytesSHA256(raw150), raw150); !errors.Is(err, ErrInsufficientCacheSpace) || pin != nil {
		_ = os.WriteFile(releaseFlag, []byte("1"), 0o600)
		_ = os.WriteFile(probeReleaseFlag, []byte("1"), 0o600)
		<-resolveDone
		t.Fatalf("StoreLegacyRawPinned(150KiB) during 68KiB unlanded = (%v, %v), want ErrInsufficientCacheSpace", pin, err)
	}
	// A 130 KiB write needs 256 + 68 + 130 = 454 KiB <= 470 KiB -> succeeds
	// (would fail if all 128 KiB were double-counted: 256 + 128 + 130 = 514 > 470).
	raw130 := bytes.Repeat([]byte("B"), 130<<10)
	pin130, err130 := oc.StoreLegacyRawPinned(HashBytesSHA256(raw130), raw130)
	if err130 != nil || pin130 == nil {
		_ = os.WriteFile(releaseFlag, []byte("1"), 0o600)
		_ = os.WriteFile(probeReleaseFlag, []byte("1"), 0o600)
		<-resolveDone
		t.Fatalf("StoreLegacyRawPinned(130KiB) during 68KiB unlanded = (%v, %v), want success", pin130, err130)
	}
	_ = pin130.Close()

	if err := os.WriteFile(releaseFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Wait until ffprobe validates .compat-out (immediately after ffmpeg exits).
	probeDeadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(probedFlag); err == nil {
			break
		}
		select {
		case <-resolveDone:
			t.Fatalf("ResolveBytes exited before post-ffmpeg validation: (%+v, %v)", resolveRes, resolveErr)
		default:
		}
		if time.Now().After(probeDeadline) {
			_ = os.WriteFile(probeReleaseFlag, []byte("1"), 0o600)
			<-resolveDone
			t.Fatal("timed out waiting for post-ffmpeg ffprobe validation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	oc.spaceMu.Lock()
	inFlightAfterFFmpeg := len(oc.inFlightOutputSpaces)
	oc.spaceMu.Unlock()
	if inFlightAfterFFmpeg != 0 {
		_ = os.WriteFile(probeReleaseFlag, []byte("1"), 0o600)
		<-resolveDone
		t.Fatalf("inFlightOutputSpaces after ffmpeg exited = %d, want 0", inFlightAfterFFmpeg)
	}
	if err := os.WriteFile(probeReleaseFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	<-resolveDone
	if resolveErr != nil || resolveRes.Passthrough || resolveRes.File == nil {
		t.Fatalf("ResolveBytes = (%+v, %v), want transcoded file", resolveRes, resolveErr)
	}
	_ = resolveRes.File.Close()

	// 2. Concurrent writeChunkedReleasingFreeSpace holds spaceMu.RLock across each
	// chunk Write and its release so reserveCacheFreeMargin never double-counts a chunk.
	lockDir := filepath.Join(t.TempDir(), "chunk-lock")
	lc := NewVideoCompatCache(lockDir)
	var writtenOnDisk atomic.Int64
	const lockTotalAvail = 512<<10 + 128<<10
	lc.SetFreeSpaceCheckForTest(256<<10, func(string) (uint64, error) {
		used := writtenOnDisk.Load()
		if used >= lockTotalAvail {
			return 0, nil
		}
		return uint64(lockTotalAvail - used), nil
	})
	reserved1, ok := lc.reserveCacheFreeMargin(lockDir, 260<<10)
	if !ok || reserved1 != 260<<10 {
		t.Fatalf("initial reserveCacheFreeMargin = (%d, %v), want (260KiB, true)", reserved1, ok)
	}
	chunkLanded := make(chan struct{})
	releaseChunk := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseChunk) }) }
	t.Cleanup(closeRelease)
	var firstChunkOnce atomic.Bool
	writer := &blockingChunkWriter{
		onWrite: func(n int64) {
			writtenOnDisk.Add(n)
			if firstChunkOnce.CompareAndSwap(false, true) {
				close(chunkLanded)
				<-releaseChunk
			}
		},
	}
	var writeDoneErr error
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		_, writeDoneErr = lc.writeChunkedReleasingFreeSpace(writer, bytes.Repeat([]byte("C"), 260<<10), &reserved1)
	}()
	select {
	case <-chunkLanded:
	case <-writeDone:
		t.Fatalf("writeChunkedReleasingFreeSpace exited before chunk 1 landed: err=%v", writeDoneErr)
	case <-time.After(5 * time.Second):
		closeRelease()
		t.Fatal("timed out waiting for chunk 1 write")
	}
	// Remaining above 256 KiB margin is 640 - 256 = 384 KiB.
	// While chunk 1 holds spaceMu.RLock(), TryLock must fail and reserveCacheFreeMargin must wait;
	// once released, pendingFreeSpaceBytes has shrunk by 256 KiB so 124 KiB fits exactly (260 + 124 = 384 KiB).
	if lc.spaceMu.TryLock() {
		lc.spaceMu.Unlock()
		closeRelease()
		t.Fatal("expected spaceMu.RLock to be held mid-chunk write")
	}
	var reserved2 int64
	var ok2 bool
	reserve2Done := make(chan struct{})
	go func() {
		defer close(reserve2Done)
		reserved2, ok2 = lc.reserveCacheFreeMargin(lockDir, 124<<10)
	}()
	select {
	case <-reserve2Done:
		closeRelease()
		select {
		case <-writeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for writeChunkedReleasingFreeSpace after early reserve2Done")
		}
		t.Fatalf("reserveCacheFreeMargin returned (%d, %v) while chunk writer held spaceMu.RLock", reserved2, ok2)
	case <-time.After(20 * time.Millisecond):
	}
	closeRelease()
	select {
	case <-writeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for writeChunkedReleasingFreeSpace")
	}
	select {
	case <-reserve2Done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrent reserveCacheFreeMargin")
	}
	if writeDoneErr != nil {
		t.Fatalf("writeChunkedReleasingFreeSpace err = %v", writeDoneErr)
	}
	if !ok2 || reserved2 != 124<<10 {
		t.Fatalf("concurrent reserveCacheFreeMargin(124KiB) = (%d, %v), want (124KiB, true)", reserved2, ok2)
	}
	lc.releaseCacheFreeMargin(reserved2)

	// 3. Low-disk resolveUncached checks free space before pruning warm H.264 variants.
	pruneCacheDir := filepath.Join(t.TempDir(), "no-prune-low-disk")
	pc := NewVideoCompatCache(pruneCacheDir)
	pc.SetMaxCacheBytesForTest(700 << 10)
	pc.SetMaxInputBytesForTest(600 << 10)
	pc.SetMaxOutputBytesForTest(256 << 10)
	warmRes, err := pc.ResolveBytes(context.Background(), hevc100, hevc100Hash, "video/quicktime", VideoCompatH264)
	if err != nil || warmRes.Passthrough || warmRes.File == nil {
		t.Fatalf("warm ResolveBytes = (%+v, %v)", warmRes, err)
	}
	warmPath := warmRes.FilePath
	_ = warmRes.File.Close()
	// Add a 300 KiB .orig entry (300 KiB + warmPath <= 700 - 300 = 400 KiB, so warmPath stays),
	// then try a 500 KiB job (which would prune warmPath if reserveBudget ran before free-space check).
	pad300 := bytes.Repeat([]byte("P"), 300<<10)
	if err := pc.StoreLegacyRaw(HashBytesSHA256(pad300), pad300); err != nil {
		t.Fatalf("StoreLegacyRaw(pad300) = %v", err)
	}
	if _, err := os.Stat(warmPath); err != nil {
		t.Fatalf("expected warm variant %s after StoreLegacyRaw(pad300), stat err=%v", warmPath, err)
	}
	pc.SetFreeSpaceCheckForTest(256<<10, func(string) (uint64, error) {
		return 100 << 10, nil // below margin
	})
	hevc500 := make([]byte, 500<<10)
	copy(hevc500, []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x02\x00qt  \x00\x00\x00\x00"))
	if _, err := pc.ResolveBytes(context.Background(), hevc500, HashBytesSHA256(hevc500), "video/quicktime", VideoCompatH264); !errors.Is(err, ErrInsufficientCacheSpace) {
		t.Fatalf("low-disk ResolveBytes = %v, want ErrInsufficientCacheSpace", err)
	}
	if _, err := os.Stat(warmPath); err != nil {
		t.Fatalf("expected warm variant %s to survive low-disk failure without pruning, stat err=%v", warmPath, err)
	}
}

func TestRound13FreeSpaceEvictionSweepAndGrowthRetry(t *testing.T) {
	dirBytes := func(dir string) uint64 {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0
		}
		var total uint64
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
				total += uint64(info.Size())
			}
		}
		return total
	}

	// 1. P2#1: Failed free-space checks evict idle unpinned entries oldest-first when
	// the write fits without them, and evict nothing when even full eviction falls short.
	// 1a. StoreLegacyRawPinned: 800 KiB volume, 256 KiB margin, three 150 KiB idle entries (350 KiB free).
	evictDir := filepath.Join(t.TempDir(), "evict-idle")
	ec := NewVideoCompatCache(evictDir)
	ec.SetMaxCacheBytesForTest(2 << 20)
	const evictTotal = 800 << 10
	ec.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		if used >= evictTotal {
			return 0, nil
		}
		return evictTotal - used, nil
	})
	seedEntry := func(tag byte, size int, age time.Duration) string {
		payload := bytes.Repeat([]byte{tag}, size)
		hash := HashBytesSHA256(payload)
		if err := ec.StoreLegacyRaw(hash, payload); err != nil {
			t.Fatalf("seed StoreLegacyRaw(%c): %v", tag, err)
		}
		base, _ := ec.origFileName(hash)
		ts := time.Now().Add(-age)
		if err := os.Chtimes(filepath.Join(evictDir, base), ts, ts); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(evictDir, base)
	}
	oldestPath := seedEntry('1', 150<<10, 3*time.Hour)
	middlePath := seedEntry('2', 150<<10, 2*time.Hour)
	newestPath := seedEntry('3', 150<<10, 1*time.Hour)

	// Unrecoverable write (600 KiB needs 256+600 = 856 KiB > 800 KiB) must evict nothing.
	tooBig := bytes.Repeat([]byte("X"), 600<<10)
	if pin, err := ec.StoreLegacyRawPinned(HashBytesSHA256(tooBig), tooBig); !errors.Is(err, ErrInsufficientCacheSpace) || pin != nil {
		t.Fatalf("StoreLegacyRawPinned(tooBig) = (%v, %v), want ErrInsufficientCacheSpace", pin, err)
	}
	for _, p := range []string{oldestPath, middlePath, newestPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected %s to survive unrecoverable write, stat err=%v", p, err)
		}
	}

	// Recoverable write (128 KiB needs 384 KiB; 350 KiB free < 384 KiB) evicts only oldestPath.
	okBuf := bytes.Repeat([]byte("Y"), 128<<10)
	okPin, err := ec.StoreLegacyRawPinned(HashBytesSHA256(okBuf), okBuf)
	if err != nil || okPin == nil {
		t.Fatalf("StoreLegacyRawPinned(128KiB) = (%v, %v), want success after evicting oldest", okPin, err)
	}
	_ = okPin.Close()
	if _, err := os.Stat(oldestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected oldest %s to be evicted, stat err=%v", oldestPath, err)
	}
	for _, p := range []string{middlePath, newestPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected newer %s to remain after 150KiB eviction covered 34KiB shortfall, stat err=%v", p, err)
		}
	}

	// 1b. StoreLegacyRawStreamPinned covers both prefix and later chunk eviction.
	// Volume now has middlePath (150) + newestPath (150) + okBuf (128) = 428 KiB used, 372 KiB free.
	// Prefix of 200 KiB needs 256 + 200 = 456 KiB -> evicts middlePath (150 KiB) -> 522 KiB free.
	// After 200 KiB prefix lands (322 KiB free), chunk 2 of 150 KiB needs 256 + 150 = 406 KiB ->
	// evicts newestPath (150 KiB) -> 472 KiB free, completing the stream.
	_, _, streamPin, err := ec.StoreLegacyRawStreamPinned(
		context.Background(),
		bytes.Repeat([]byte("P"), 200<<10),
		bytes.NewReader(bytes.Repeat([]byte("R"), 150<<10)),
	)
	if err != nil || streamPin == nil {
		t.Fatalf("StoreLegacyRawStreamPinned(200KiB+150KiB) = (%v, %v), want success", streamPin, err)
	}
	_ = streamPin.Close()
	for _, p := range []string{middlePath, newestPath} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be evicted across stream prefix/chunk checks, stat err=%v", p, err)
		}
	}

	// 1c. resolveUncached input and output checks evict idle unpinned entries when needed.
	binDir := t.TempDir()
	ffmpegPath := filepath.Join(binDir, "ffmpeg")
	ffprobePath := filepath.Join(binDir, "ffprobe")
	seedFlag := filepath.Join(binDir, "seed-idle-during-probe")
	ffmpegScript := `#!/bin/sh
if [ "$1" = "-v" ] && [ "$2" = "error" ] && [ "$3" = "-encoders" ]; then
  echo " V..... libx264"
  exit 0
fi
out=""
for arg in "$@"; do out="$arg"; done
printf '\000\000\000\030ftypisom\000\000\002\000isom\000\000\000\000' > "$out"
exit 0
`
	if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o700); err != nil {
		t.Fatal(err)
	}
	ffprobeScript := `#!/bin/sh
last=""
for arg in "$@"; do last="$arg"; done
case "$last" in
  *.compat-out-*)
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","level":41,"pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
  *)
    touch "` + seedFlag + `"
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
esac
`
	if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", ffmpegPath)
	t.Setenv("OPENMESSAGE_FFPROBE_PATH", ffprobePath)

	resDir := filepath.Join(t.TempDir(), "resolve-evict")
	rc := NewVideoCompatCache(resDir)
	rc.SetMaxCacheBytesForTest(2 << 20)
	rc.SetMaxInputBytesForTest(1 << 20)
	rc.SetMaxOutputBytesForTest(200 << 10)
	const resTotal = 650 << 10
	rc.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		if used >= resTotal {
			return 0, nil
		}
		return resTotal - used, nil
	})
	idle1 := bytes.Repeat([]byte("I"), 300<<10)
	idle1Hash := HashBytesSHA256(idle1)
	if err := rc.StoreLegacyRaw(idle1Hash, idle1); err != nil {
		t.Fatal(err)
	}
	idle1Base, _ := rc.origFileName(idle1Hash)
	oldTS := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(filepath.Join(resDir, idle1Base), oldTS, oldTS)

	hevc150 := make([]byte, 150<<10)
	copy(hevc150, []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x02\x00qt  \x00\x00\x00\x00"))
	// Available before input = 650 - 300 = 350 KiB. Known input (150) needs 256+150 = 406 KiB ->
	// input check evicts idle1 (300 KiB) so 650 >= 406 (and >= 256+150+200 = 606) and transcode succeeds.
	res1, err := rc.ResolveBytes(context.Background(), hevc150, HashBytesSHA256(hevc150), "video/quicktime", VideoCompatH264)
	if err != nil || res1.Passthrough || res1.File == nil {
		t.Fatalf("ResolveBytes with evictable idle entry = (%+v, %v), want transcoded file", res1, err)
	}
	_ = res1.File.Close()
	if _, err := os.Stat(filepath.Join(resDir, idle1Base)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected idle1 %s evicted on resolveUncached input check, stat err=%v", idle1Base, err)
	}

	// Unknown-size ResolveReader (-1): input passes without evicting, then a concurrent idle entry
	// takes space before output check; reserveOutputCacheFreeMargin evicts that idle entry and succeeds.
	resOutDir := filepath.Join(t.TempDir(), "resolve-out-evict")
	roc := NewVideoCompatCache(resOutDir)
	roc.SetMaxCacheBytesForTest(2 << 20)
	roc.SetMaxInputBytesForTest(1 << 20)
	roc.SetMaxOutputBytesForTest(200 << 10)
	const rocTotal = 650 << 10
	roc.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		if used >= rocTotal {
			return 0, nil
		}
		return rocTotal - used, nil
	})
	var concurrentSeedBase string
	var seedErr error
	var seededOnce atomic.Bool
	openWithProbeIdle := func() (io.ReadCloser, error) {
		return &hookedCloseReader{
			r: bytes.NewReader(hevc150),
			onEOF: func() {
				if seededOnce.CompareAndSwap(false, true) {
					extra := bytes.Repeat([]byte("E"), 120<<10)
					eh := HashBytesSHA256(extra)
					base, err := roc.origFileName(eh)
					if err != nil {
						seedErr = err
						return
					}
					if err := os.WriteFile(filepath.Join(resOutDir, base), extra, 0o600); err != nil {
						seedErr = err
						return
					}
					concurrentSeedBase = base
				}
			},
		}, nil
	}
	// After 150 KiB input + 120 KiB idle entry = 270 KiB on disk, free = 380 KiB < 256 + 200 = 456 KiB.
	// Output check evicts concurrentSeedBase (120 KiB) -> 500 KiB free >= 456 KiB -> succeeds.
	res2, err := roc.ResolveReader(context.Background(), openWithProbeIdle, HashBytesSHA256(hevc150), "video/quicktime", -1, VideoCompatH264)
	if seedErr != nil {
		t.Fatalf("concurrent idle seed failed: %v", seedErr)
	}
	if err != nil || res2.Passthrough || res2.File == nil {
		t.Fatalf("ResolveReader(-1) output eviction = (%+v, %v), want transcoded file", res2, err)
	}
	_ = res2.File.Close()
	if concurrentSeedBase == "" {
		t.Fatal("expected concurrent idle entry to be seeded before output check")
	}
	if _, err := os.Stat(filepath.Join(resOutDir, concurrentSeedBase)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected concurrent idle %s evicted by output free-space check, stat err=%v", concurrentSeedBase, err)
	}

	// 2. P2#2: Stale crash temp file is swept on failed free-space check even after cleanOnce
	// has already run and even with 0 cache entries to evict.
	sweepDir := filepath.Join(t.TempDir(), "crash-sweep")
	swc := NewVideoCompatCache(sweepDir)
	swc.SetMaxCacheBytesForTest(2 << 20)
	const sweepTotal = 420 << 10
	swc.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		if used >= sweepTotal {
			return 0, nil
		}
		return sweepTotal - used, nil
	})
	if err := os.MkdirAll(sweepDir, 0o700); err != nil {
		t.Fatal(err)
	}
	crashTmp := filepath.Join(sweepDir, ".compat-out-crash.tmp")
	if err := os.WriteFile(crashTmp, bytes.Repeat([]byte("T"), 150<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	// First request runs cleanOnce while crashTmp is < 10 minutes old (only 270 KiB free < 256+150).
	data150 := bytes.Repeat([]byte("S"), 150<<10)
	if pin, err := swc.StoreLegacyRawPinned(HashBytesSHA256(data150), data150); !errors.Is(err, ErrInsufficientCacheSpace) || pin != nil {
		t.Fatalf("fresh temp StoreLegacyRawPinned(150KiB) = (%v, %v), want ErrInsufficientCacheSpace", pin, err)
	}
	// Age crashTmp past staleTempAge (simulating server staying up past 10 minutes).
	staleTS := time.Now().Add(-staleTempAge - time.Minute)
	if err := os.Chtimes(crashTmp, staleTS, staleTS); err != nil {
		t.Fatal(err)
	}
	swPin, err := swc.StoreLegacyRawPinned(HashBytesSHA256(data150), data150)
	if err != nil || swPin == nil {
		t.Fatalf("post-stale StoreLegacyRawPinned(150KiB) = (%v, %v), want success after sweeping crash temp", swPin, err)
	}
	_ = swPin.Close()
	if _, err := os.Stat(crashTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale crash temp %s to be swept, stat err=%v", crashTmp, err)
	}

	// 3. P2#3: Output growing between os.Stat and availableSpaceFn triggers re-stat retry.
	growDir := filepath.Join(t.TempDir(), "grow-retry")
	if err := os.MkdirAll(growDir, 0o700); err != nil {
		t.Fatal(err)
	}
	gc := NewVideoCompatCache(growDir)
	growOutPath := filepath.Join(growDir, ".compat-out-grow.tmp")
	if err := os.WriteFile(growOutPath, bytes.Repeat([]byte("G"), 60<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	gc.inFlightOutputSpaces = map[uint64]*inFlightOutputSpace{
		1: {path: growOutPath, reserved: 128 << 10},
	}
	// Volume = 490 KiB, margin = 256 KiB, reserved output = 128 KiB, new write = 100 KiB.
	// Pass 1: os.Stat sees 60 KiB (rem=68), FFmpeg appends 20 KiB before statfs -> avail = 490 - 80 = 410 < 256 + 68 + 100 (424) -> fails!
	// Pass 2 (retry): os.Stat sees 80 KiB (rem=48), avail = 410 >= 256 + 48 + 100 (404) -> succeeds!
	const growTotal = 490 << 10
	var statCalls atomic.Int32
	var appendedOnce atomic.Bool
	gc.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		statCalls.Add(1)
		if appendedOnce.CompareAndSwap(false, true) {
			f, err := os.OpenFile(growOutPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return 0, err
			}
			_, wErr := f.Write(bytes.Repeat([]byte("W"), 20<<10))
			_ = f.Close()
			if wErr != nil {
				return 0, wErr
			}
		}
		used := dirBytes(dir)
		if used >= growTotal {
			return 0, nil
		}
		return growTotal - used, nil
	})
	gc.spaceMu.Lock()
	ok, shortfall := gc.checkCacheFreeMarginWithNeedLocked(growDir, 100<<10)
	gc.spaceMu.Unlock()
	if !ok || shortfall != 0 {
		t.Fatalf("checkCacheFreeMarginWithNeedLocked during concurrent output growth = (%v, %d), want (true, 0)", ok, shortfall)
	}
	if statCalls.Load() != 2 {
		t.Fatalf("expected 2 availableSpaceFn calls (initial + growth retry), got %d", statCalls.Load())
	}

}

type hookedCloseReader struct {
	r     io.Reader
	onEOF func()
}

func (h *hookedCloseReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if errors.Is(err, io.EOF) && h.onEOF != nil {
		h.onEOF()
	}
	return n, err
}

func (h *hookedCloseReader) Close() error { return nil }

func TestRound14ReviewFixes(t *testing.T) {
	dirBytes := func(dir string) uint64 {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0
		}
		var total uint64
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
				total += uint64(info.Size())
			}
		}
		return total
	}

	// 1. P2#1: Compatible H.264 MP4 needs only margin + input before probing, not + maxOutputBytes.
	binDir := t.TempDir()
	ffmpegH264 := filepath.Join(binDir, "ffmpeg")
	ffprobeH264 := filepath.Join(binDir, "ffprobe")
	if err := os.WriteFile(ffmpegH264, []byte(`#!/bin/sh
if [ "$1" = "-v" ] && [ "$2" = "error" ] && [ "$3" = "-encoders" ]; then
  echo " V..... libx264"
  exit 0
fi
exit 1
`), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ffprobeH264, []byte(`#!/bin/sh
echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","level":41,"pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", ffmpegH264)
	t.Setenv("OPENMESSAGE_FFPROBE_PATH", ffprobeH264)

	h264Dir := filepath.Join(t.TempDir(), "compat-h264-space")
	hc := NewVideoCompatCache(h264Dir)
	hc.SetMaxCacheBytesForTest(2 << 20)
	hc.SetMaxInputBytesForTest(1 << 20)
	hc.SetMaxOutputBytesForTest(256 << 10)
	const h264Avail = 380 << 10 // >= 256+100 (356 KiB), < 256+100+256 (612 KiB)
	hc.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		if used >= h264Avail {
			return 0, nil
		}
		return h264Avail - used, nil
	})
	h264Payload := make([]byte, 100<<10)
	copy(h264Payload, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isom\x00\x00\x00\x00"))
	resH264, err := hc.ResolveBytes(context.Background(), h264Payload, HashBytesSHA256(h264Payload), "video/mp4", VideoCompatH264)
	if err != nil || !resH264.Passthrough || resH264.TransientFallback {
		t.Fatalf("compatible H.264 ResolveBytes with 380KiB free = (%+v, %v), want passthrough nil err", resH264, err)
	}

	// 2. P2#2: Newly published conversion (and resolveUncached cache hits) remain pinned
	// until every waiting caller opens its own handle or cancels.
	binDir2 := t.TempDir()
	ffmpegPin := filepath.Join(binDir2, "ffmpeg")
	ffprobePin := filepath.Join(binDir2, "ffprobe")
	ffmpegEntered := filepath.Join(binDir2, "ffmpeg-entered")
	ffmpegGate := filepath.Join(binDir2, "ffmpeg-gate")
	if err := os.WriteFile(ffmpegPin, []byte(`#!/bin/sh
if [ "$1" = "-v" ] && [ "$2" = "error" ] && [ "$3" = "-encoders" ]; then
  echo " V..... libx264"
  exit 0
fi
out=""
for arg in "$@"; do out="$arg"; done
touch "`+ffmpegEntered+`"
if [ -f "`+ffmpegGate+`.wait" ]; then
  while [ ! -f "`+ffmpegGate+`" ]; do
    sleep 0.01
  done
fi
printf '\000\000\000\030ftypisom\000\000\002\000isom\000\000\000\000' > "$out"
dd if=/dev/zero bs=1024 count=80 2>/dev/null >> "$out"
exit 0
`), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ffprobePin, []byte(`#!/bin/sh
last=""
for arg in "$@"; do last="$arg"; done
case "$last" in
  *.compat-out-*)
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","level":41,"pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
  *)
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", ffmpegPin)
	t.Setenv("OPENMESSAGE_FFPROBE_PATH", ffprobePin)

	pinDir := filepath.Join(t.TempDir(), "publish-pin")
	pc := NewVideoCompatCache(pinDir)
	pc.SetMaxCacheBytesForTest(2 << 20)
	pc.SetMaxInputBytesForTest(1 << 20)
	pc.SetMaxOutputBytesForTest(128 << 10)
	const pinTotal = 450 << 10 // 450 - 80 (out) = 370 free; 120KiB needs 256+120=376 (only fits if out evicted)
	pc.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		if used >= pinTotal {
			return 0, nil
		}
		return pinTotal - used, nil
	})

	hookEntered := make(chan struct{})
	hookRelease := make(chan struct{})
	var hookOnce sync.Once
	beforeResolveCallerOpenHook = func() {
		hookOnce.Do(func() {
			close(hookEntered)
			<-hookRelease
		})
	}
	t.Cleanup(func() { beforeResolveCallerOpenHook = nil })

	hevc60 := make([]byte, 60<<10)
	copy(hevc60, []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x02\x00qt  \x00\x00\x00\x00"))
	hevc60Hash := HashBytesSHA256(hevc60)

	type resolveOut struct {
		res VideoCompatResult
		err error
	}
	resCh := make(chan resolveOut, 1)
	go func() {
		r, rErr := pc.ResolveBytes(context.Background(), hevc60, hevc60Hash, "video/quicktime", VideoCompatH264)
		resCh <- resolveOut{res: r, err: rErr}
	}()

	select {
	case <-hookEntered:
	case out := <-resCh:
		t.Fatalf("ResolveBytes exited before caller open hook: (%+v, %v)", out.res, out.err)
	case <-time.After(5 * time.Second):
		close(hookRelease)
		t.Fatal("timed out waiting for beforeResolveCallerOpenHook")
	}

	// Output is published and pinned before the caller opens its handle; concurrent
	// 120 KiB write must NOT evict the newly published MP4.
	competing120 := bytes.Repeat([]byte("M"), 120<<10)
	if p, pErr := pc.StoreLegacyRawPinned(HashBytesSHA256(competing120), competing120); !errors.Is(pErr, ErrInsufficientCacheSpace) || p != nil {
		close(hookRelease)
		t.Fatalf("StoreLegacyRawPinned while publish pin held = (%v, %v), want ErrInsufficientCacheSpace", p, pErr)
	}
	close(hookRelease)
	beforeResolveCallerOpenHook = nil

	gotOut := <-resCh
	if gotOut.err != nil || gotOut.res.Passthrough || gotOut.res.File == nil {
		t.Fatalf("ResolveBytes = (%+v, %v), want pinned file", gotOut.res, gotOut.err)
	}
	publishedPath := gotOut.res.FilePath
	if _, statErr := os.Stat(publishedPath); statErr != nil {
		t.Fatalf("expected published MP4 %s to remain intact, stat err=%v", publishedPath, statErr)
	}
	// Once caller closes its handle, the published MP4 is unpinned and evictable.
	_ = gotOut.res.File.Close()
	pComp, pCompErr := pc.StoreLegacyRawPinned(HashBytesSHA256(competing120), competing120)
	if pCompErr != nil || pComp == nil {
		t.Fatalf("StoreLegacyRawPinned after caller closed pin = (%v, %v), want success", pComp, pCompErr)
	}
	_ = pComp.Close()
	if _, statErr := os.Stat(publishedPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected unpinned %s to be evicted, stat err=%v", publishedPath, statErr)
	}

	// 2b. Cached hit in resolveUncached returns a live pinned File != nil.
	warm2, err := pc.ResolveBytes(context.Background(), hevc60, hevc60Hash, "video/quicktime", VideoCompatH264)
	if err != nil || warm2.File == nil {
		t.Fatalf("warm ResolveBytes = (%+v, %v)", warm2, err)
	}
	_ = warm2.File.Close()
	cachedDirect, err := pc.resolveUncached(context.Background(), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(hevc60)), nil
	}, hevc60Hash, "video/quicktime", int64(len(hevc60)), VideoCompatH264, ffmpegPin, ffprobePin)
	if err != nil || cachedDirect.File == nil {
		t.Fatalf("resolveUncached cached hit = (%+v, %v), want non-nil pinned File", cachedDirect, err)
	}
	_ = cachedDirect.File.Close()
	pc.mu.RLock()
	pinsAfterCachedDirect := len(pc.linkedPins[filepath.Base(cachedDirect.FilePath)])
	pc.mu.RUnlock()
	if pinsAfterCachedDirect != 0 {
		t.Fatalf("expected 0 pins after closing resolveUncached cached hit, got %d", pinsAfterCachedDirect)
	}

	// 2c. All waiting callers cancelling mid-flight releases the publish pin when transcode completes.
	cancelDir := filepath.Join(t.TempDir(), "cancel-pin")
	cc := NewVideoCompatCache(cancelDir)
	cc.SetMaxCacheBytesForTest(2 << 20)
	cc.SetMaxInputBytesForTest(1 << 20)
	cc.SetMaxOutputBytesForTest(128 << 10)
	_ = os.Remove(ffmpegEntered)
	if err := os.WriteFile(ffmpegGate+".wait", []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(ffmpegGate, []byte("1"), 0o600)
		_ = os.Remove(ffmpegGate + ".wait")
	})

	ctxCancel, cancel := context.WithCancel(context.Background())
	cancelErrCh := make(chan error, 1)
	go func() {
		_, rErr := cc.ResolveBytes(ctxCancel, hevc60, hevc60Hash, "video/quicktime", VideoCompatH264)
		cancelErrCh <- rErr
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ffmpegEntered); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for ffmpeg to start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if rErr := <-cancelErrCh; !errors.Is(rErr, context.Canceled) {
		t.Fatalf("cancelled ResolveBytes err = %v, want context.Canceled", rErr)
	}
	if err := os.WriteFile(ffmpegGate, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(ffmpegGate + ".wait")
	drainDeadline := time.Now().Add(5 * time.Second)
	drained := false
	for time.Now().Before(drainDeadline) {
		cc.resolveMu.Lock()
		flightsLeft := len(cc.resolveFlights)
		cc.resolveMu.Unlock()
		cc.mu.RLock()
		pinsLeft := len(cc.linkedPins)
		cc.mu.RUnlock()
		if flightsLeft == 0 && pinsLeft == 0 {
			drained = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !drained {
		t.Fatal("timed out waiting for cancelled ResolveBytes flight and publish pin to drain")
	}
	cc.mu.RLock()
	remainingPins := len(cc.linkedPins)
	cc.mu.RUnlock()
	if remainingPins != 0 {
		t.Fatalf("expected 0 linkedPins after cancelled ResolveBytes finished, got %d", remainingPins)
	}
	publishedAfterCancel, ok := cc.OpenCached(hevc60Hash, VideoCompatH264, "video/quicktime")
	if !ok || publishedAfterCancel.File == nil {
		t.Fatalf("expected cancelled ResolveBytes conversion to finish and publish MP4, got (%+v, %v)", publishedAfterCancel, ok)
	}
	_ = publishedAfterCancel.File.Close()

	// 3. P2#3: Waiting on pruneMu rechecks free space even when sweep removes 0 bytes
	// (another goroutine holding pruneMu freed space while we waited).
	recheckDir := filepath.Join(t.TempDir(), "prune-recheck")
	rc := NewVideoCompatCache(recheckDir)
	const recheckTotal = 500 << 10
	var recheckAvailCalls atomic.Int32
	rc.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		used := dirBytes(dir)
		recheckAvailCalls.Add(1)
		if used >= recheckTotal {
			return 0, nil
		}
		return recheckTotal - used, nil
	})
	idle200 := bytes.Repeat([]byte("D"), 200<<10)
	idle200Hash := HashBytesSHA256(idle200)
	if err := rc.StoreLegacyRaw(idle200Hash, idle200); err != nil {
		t.Fatal(err)
	}
	idle200Base, _ := rc.origFileName(idle200Hash)

	pruneEntered := make(chan struct{})
	pruneRelease := make(chan struct{})
	var pruneHookOnce sync.Once
	pruneBeforeRemoveHook = func(name string) {
		if name == idle200Base {
			pruneHookOnce.Do(func() {
				close(pruneEntered)
				<-pruneRelease
			})
		}
	}
	t.Cleanup(func() { pruneBeforeRemoveHook = nil })

	removeDone := make(chan struct{})
	go func() {
		defer close(removeDone)
		rc.removeCacheEntry(recheckDir, idle200Base)
	}()
	<-pruneEntered

	recheckAvailCalls.Store(0)
	type reserveOut struct {
		reserved int64
		ok       bool
	}
	reserveCh := make(chan reserveOut, 1)
	go func() {
		// Needs 256 + 150 = 406 KiB; current avail = 500 - 200 = 300 KiB -> fails initial check,
		// waits on pruneMu while removeCacheEntry deletes idle200Base, then must recheck and succeed.
		res, ok := rc.reserveCacheFreeMargin(recheckDir, 150<<10)
		reserveCh <- reserveOut{reserved: res, ok: ok}
	}()
	callDeadline := time.Now().Add(5 * time.Second)
	for recheckAvailCalls.Load() < 1 {
		if time.Now().After(callDeadline) {
			close(pruneRelease)
			t.Fatal("timed out waiting for initial free-space check")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(pruneRelease)
	<-removeDone
	pruneBeforeRemoveHook = nil
	resOut := <-reserveCh
	if !resOut.ok || resOut.reserved != 150<<10 {
		t.Fatalf("reserveCacheFreeMargin after concurrent prune = (%d, %v), want (150KiB, true)", resOut.reserved, resOut.ok)
	}
	if got := recheckAvailCalls.Load(); got != 2 {
		t.Fatalf("expected 2 availableSpaceFn calls (initial + pruneMu recheck), got %d", got)
	}
	rc.releaseCacheFreeMargin(resOut.reserved)

	// 4. P2#4: Eviction loop counts max(file length, allocated blocks).
	dirBlockBytes := func(dir string) uint64 {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0
		}
		var total uint64
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
				sz := uint64(info.Size())
				blk := ((sz + 4095) / 4096) * 4096
				if blk > sz {
					sz = blk
				}
				total += sz
			}
		}
		return total
	}
	blockDir := filepath.Join(t.TempDir(), "block-evict")
	bc := NewVideoCompatCache(blockDir)
	const blockTotal = 256<<10 + 64<<10
	bc.SetFreeSpaceCheckForTest(256<<10, func(dir string) (uint64, error) {
		used := dirBlockBytes(dir)
		if used >= blockTotal {
			return 0, nil
		}
		return blockTotal - used, nil
	})
	oddPayload := bytes.Repeat([]byte("B"), (64<<10)-1)
	oddHash := HashBytesSHA256(oddPayload)
	if err := bc.StoreLegacyRaw(oddHash, oddPayload); err != nil {
		t.Fatal(err)
	}
	oddBase, _ := bc.origFileName(oddHash)
	oddInfo, err := os.Stat(filepath.Join(blockDir, oddBase))
	if err != nil {
		t.Fatal(err)
	}
	if fileAllocatedBytes(oddInfo) < 64<<10 {
		origAllocFn := fileAllocatedBytesFn
		fileAllocatedBytesFn = func(info os.FileInfo) int64 {
			if info == nil || info.Size() < 0 {
				return 0
			}
			sz := info.Size()
			blk := ((sz + 4095) / 4096) * 4096
			if blk > sz {
				return blk
			}
			return sz
		}
		t.Cleanup(func() { fileAllocatedBytesFn = origAllocFn })
	}
	need64 := bytes.Repeat([]byte("N"), 64<<10)
	pin64, err := bc.StoreLegacyRawPinned(HashBytesSHA256(need64), need64)
	if err != nil || pin64 == nil {
		t.Fatalf("StoreLegacyRawPinned(64KiB) with 65535B block-rounded idle entry = (%v, %v), want success", pin64, err)
	}
	_ = pin64.Close()
	if _, err := os.Stat(filepath.Join(blockDir, oddBase)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected 65535B idle entry %s to be evicted, stat err=%v", oddBase, err)
	}
}

func TestRound15ReviewFixes(t *testing.T) {
	// 1. P2: Publishing releases the output staging reservation atomically under pruneMu
	// while keeping input staging reserved until input deletion.
	binDir := t.TempDir()
	ffmpegBin := filepath.Join(binDir, "ffmpeg")
	ffprobeBin := filepath.Join(binDir, "ffprobe")
	fsLogPath := filepath.Join(binDir, "ffmpeg-fs.log")
	if err := os.WriteFile(ffmpegBin, []byte(`#!/bin/sh
if [ "$1" = "-v" ] && [ "$2" = "error" ] && [ "$3" = "-encoders" ]; then
  echo " V..... libx264"
  exit 0
fi
fs=""
prev=""
out=""
for arg in "$@"; do
  if [ "$prev" = "-fs" ]; then
    fs="$arg"
  fi
  prev="$arg"
  out="$arg"
done
echo "$fs" >> "`+fsLogPath+`"
printf '\000\000\000\030ftypisom\000\000\002\000isom\000\000\000\000' > "$out"
dd if=/dev/zero bs=1024 count=100 2>/dev/null >> "$out"
exit 0
`), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ffprobeBin, []byte(`#!/bin/sh
last=""
for arg in "$@"; do last="$arg"; done
case "$last" in
  *.compat-out-*)
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","level":41,"pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
  *)
    echo '{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"24/1","r_frame_rate":"24/1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"isom"}}}'
    ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", ffmpegBin)
	t.Setenv("OPENMESSAGE_FFPROBE_PATH", ffprobeBin)

	cacheDir := filepath.Join(t.TempDir(), "no-double-count")
	c := NewVideoCompatCache(cacheDir)
	// Budget = 424 KiB:
	// - streamed pinned file = 60 KiB
	// - job 1 input = 64 KiB, job 1 output = ~100 KiB (cap = 128 KiB)
	// - job 2 input = 32 KiB
	// After job 1 publishes (~100 KiB pinned) and pauses before releasing its 64 KiB input,
	// non-reclaimable = 60 + 100 + 64 + 32 = 256 KiB -> 168 KiB left >= 128 KiB full cap.
	// If job 1's 128 KiB output reservation were still held, only 40 KiB would remain.
	c.SetMaxCacheBytesForTest(424 << 10)
	c.SetMaxInputBytesForTest(128 << 10)
	c.SetMaxOutputBytesForTest(128 << 10)

	streamed60 := bytes.Repeat([]byte("S"), 60<<10)
	streamedPin, err := c.StoreLegacyRawPinned(HashBytesSHA256(streamed60), streamed60)
	if err != nil || streamedPin == nil {
		t.Fatalf("StoreLegacyRawPinned = (%v, %v)", streamedPin, err)
	}
	defer streamedPin.Close()
	c.mu.RLock()
	if c.reservedStagingBytes != 0 {
		c.mu.RUnlock()
		t.Fatalf("reservedStagingBytes after StoreLegacyRawPinned = %d, want 0", c.reservedStagingBytes)
	}
	c.mu.RUnlock()

	streamed32 := bytes.Repeat([]byte("R"), 32<<10)
	_, _, streamPin, err := c.StoreLegacyRawStreamPinned(context.Background(), streamed32[:1024], bytes.NewReader(streamed32[1024:]))
	if err != nil || streamPin == nil {
		t.Fatalf("StoreLegacyRawStreamPinned = (%v, %v)", streamPin, err)
	}
	c.mu.RLock()
	if c.reservedStagingBytes != 0 {
		c.mu.RUnlock()
		t.Fatalf("reservedStagingBytes after StoreLegacyRawStreamPinned = %d, want 0", c.reservedStagingBytes)
	}
	c.mu.RUnlock()
	_ = streamPin.Close()

	job1Paused := make(chan struct{})
	job1Resume := make(chan struct{})
	var hookFired atomic.Bool
	afterTranscodePublishHook = func() {
		if hookFired.CompareAndSwap(false, true) {
			close(job1Paused)
			<-job1Resume
		}
	}
	t.Cleanup(func() { afterTranscodePublishHook = nil })

	in1 := make([]byte, 64<<10)
	copy(in1, []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x02\x00qt  \x00\x00\x00\x00"))
	in1Hash := HashBytesSHA256(in1)

	type resPair struct {
		res VideoCompatResult
		err error
	}
	job1Ch := make(chan resPair, 1)
	go func() {
		r, rErr := c.ResolveBytes(context.Background(), in1, in1Hash, "video/quicktime", VideoCompatH264)
		job1Ch <- resPair{res: r, err: rErr}
	}()

	select {
	case <-job1Paused:
	case out := <-job1Ch:
		t.Fatalf("job 1 returned before afterTranscodePublishHook: (%+v, %v)", out.res, out.err)
	case <-time.After(5 * time.Second):
		close(job1Resume)
		t.Fatal("timed out waiting for job 1 to pause after publish")
	}

	// While job 1 is paused after publish, its input reservation (64 KiB) is still held
	// and its output reservation (128 KiB) has already been released.
	c.mu.RLock()
	stagedWhilePaused := c.reservedStagingBytes
	c.mu.RUnlock()
	if stagedWhilePaused != int64(len(in1)) {
		close(job1Resume)
		t.Fatalf("reservedStagingBytes while job 1 paused after publish = %d, want %d (input only)", stagedWhilePaused, len(in1))
	}

	in2 := make([]byte, 32<<10)
	copy(in2, []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x02\x00qt  \x00\x00\x00\x01"))
	in2Hash := HashBytesSHA256(in2)
	res2, err := c.ResolveBytes(context.Background(), in2, in2Hash, "video/quicktime", VideoCompatH264)
	if err != nil || res2.Passthrough || res2.File == nil {
		close(job1Resume)
		t.Fatalf("job 2 ResolveBytes while job 1 paused after publish = (%+v, %v), want converted pinned file", res2, err)
	}
	_ = res2.File.Close()

	close(job1Resume)
	out1 := <-job1Ch
	if out1.err != nil || out1.res.Passthrough || out1.res.File == nil {
		t.Fatalf("job 1 ResolveBytes = (%+v, %v)", out1.res, out1.err)
	}
	_ = out1.res.File.Close()

	fsRaw, err := os.ReadFile(fsLogPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(fsRaw))
	if len(lines) != 2 {
		t.Fatalf("expected 2 ffmpeg runs in fs log, got %v", lines)
	}
	wantFullCap := fmt.Sprintf("%d", 128<<10)
	if lines[0] != wantFullCap || lines[1] != wantFullCap {
		t.Fatalf("expected both jobs to get full output cap %s, got %v", wantFullCap, lines)
	}

	// 2. P3: When server lowered outBudgetCap below maxOutputBytes and output exceeds
	// outBudgetCap (while <= maxOutputBytes), strict mode returns ErrVideoTranscodeBusy (503).
	busyDir := filepath.Join(t.TempDir(), "lowered-cap-busy")
	bc := NewVideoCompatCache(busyDir)
	bc.SetMaxCacheBytesForTest(256 << 10)
	bc.SetMaxInputBytesForTest(64 << 10)
	bc.SetMaxOutputBytesForTest(128 << 10)

	pinned160 := bytes.Repeat([]byte("P"), 160<<10)
	pin160, err := bc.StoreLegacyRawPinned(HashBytesSHA256(pinned160), pinned160)
	if err != nil || pin160 == nil {
		t.Fatalf("StoreLegacyRawPinned(160KiB) = (%v, %v)", pin160, err)
	}
	defer pin160.Close()

	in16 := make([]byte, 16<<10)
	copy(in16, []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x02\x00qt  \x00\x00\x00\x02"))
	// Remaining output cap = 256 - 160 - 16 = 80 KiB < 128 KiB; fake ffmpeg outputs ~100 KiB.
	if resBusy, busyErr := bc.ResolveBytes(context.Background(), in16, HashBytesSHA256(in16), "video/quicktime", VideoCompatH264); !errors.Is(busyErr, ErrVideoTranscodeBusy) {
		if resBusy.File != nil {
			_ = resBusy.File.Close()
		}
		t.Fatalf("ResolveBytes when output exceeds lowered cap = (%+v, %v), want ErrVideoTranscodeBusy", resBusy, busyErr)
	}
}

func TestPinnedMediaFileNoSendfileInterfaceAndSeekedTCPReads(t *testing.T) {
	assertPinnedContracts := func(label string, v any) {
		t.Helper()
		if _, ok := v.(io.ReadSeekCloser); !ok {
			t.Fatalf("%s: expected *PinnedMediaFile to implement io.ReadSeekCloser", label)
		}
		if _, ok := v.(syscall.Conn); ok {
			t.Fatalf("%s: *PinnedMediaFile must NOT implement syscall.Conn (would trigger sendfile from kernel FD offset)", label)
		}
		if _, ok := v.(io.WriterTo); ok {
			t.Fatalf("%s: *PinnedMediaFile must NOT implement io.WriterTo (would bypass SectionReader)", label)
		}
		if _, ok := v.(io.ReaderFrom); ok {
			t.Fatalf("%s: *PinnedMediaFile must NOT implement io.ReaderFrom", label)
		}
	}
	assertPinnedContracts("zero-value", &PinnedMediaFile{})

	const payloadSize = 128 << 10
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte((i*31 + i>>8 + i>>16) & 0xff)
	}
	payloadHash := HashBytesSHA256(payload)

	cache := NewVideoCompatCache(filepath.Join(t.TempDir(), "pinned-no-sendfile"))
	pinned, err := cache.StoreLegacyRawPinned(payloadHash, payload)
	if err != nil {
		t.Fatalf("StoreLegacyRawPinned: %v", err)
	}
	defer pinned.Close()
	assertPinnedContracts("cached-pinned", pinned)

	// Re-open via OpenCachedOrig so the underlying *os.File starts at kernel FD offset 0.
	origRes, ok := cache.OpenCachedOrig(payloadHash, "video/mp4")
	if !ok || origRes.File == nil {
		t.Fatalf("OpenCachedOrig failed: ok=%v", ok)
	}
	defer origRes.File.Close()
	assertPinnedContracts("open-cached-orig", origRes.File)

	// Reproduce net/http's sniffLen (512B) read followed by (*net.TCPConn).ReadFrom
	// after seeking to a non-zero offset (>512).
	const seekOff = int64(1024)
	const sniffLen = 512
	const tailLen = 8192

	if gotOff, err := origRes.File.Seek(seekOff, io.SeekStart); err != nil || gotOff != seekOff {
		t.Fatalf("Seek(%d) = (%d, %v)", seekOff, gotOff, err)
	}
	sniff := make([]byte, sniffLen)
	if _, err := io.ReadFull(origRes.File, sniff); err != nil {
		t.Fatalf("ReadFull sniff: %v", err)
	}
	if !bytes.Equal(sniff, payload[seekOff:seekOff+sniffLen]) {
		t.Fatalf("sniff mismatch at offset %d", seekOff)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	type readRes struct {
		data []byte
		err  error
	}
	accepted := make(chan readRes, 1)
	go func() {
		srvConn, accErr := ln.Accept()
		if accErr != nil {
			accepted <- readRes{err: accErr}
			return
		}
		defer srvConn.Close()
		data, rErr := io.ReadAll(srvConn)
		accepted <- readRes{data: data, err: rErr}
	}()

	rawConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	tcpConn, ok := rawConn.(*net.TCPConn)
	if !ok {
		_ = rawConn.Close()
		t.Fatalf("expected *net.TCPConn, got %T", rawConn)
	}
	n, err := tcpConn.ReadFrom(io.LimitReader(origRes.File, tailLen))
	_ = tcpConn.Close()
	if err != nil || n != tailLen {
		t.Fatalf("tcpConn.ReadFrom = (%d, %v), want (%d, nil)", n, err, tailLen)
	}
	gotTCP := <-accepted
	if gotTCP.err != nil {
		t.Fatalf("server TCP ReadAll: %v", gotTCP.err)
	}
	wantTail := payload[seekOff+sniffLen : seekOff+sniffLen+tailLen]
	if !bytes.Equal(gotTCP.data, wantTail) {
		t.Fatalf("TCPConn.ReadFrom after sniff mismatch (len=%d vs %d; prefix matches disk[0:]=%v)",
			len(gotTCP.data), len(wantTail), bytes.HasPrefix(gotTCP.data, payload[:16]))
	}

	// Verify concurrent Clone() handles seeked to independent offsets via io.CopyBuffer.
	offsets := []int64{0, 512, 1024, 4096, 32768, 65536, 98304, payloadSize - 256}
	var wg sync.WaitGroup
	errs := make(chan error, len(offsets))
	for _, off := range offsets {
		wg.Add(1)
		go func(start int64) {
			defer wg.Done()
			clone, cloned := origRes.File.Clone()
			if !cloned || clone == nil {
				errs <- fmt.Errorf("Clone() at offset %d failed", start)
				return
			}
			defer clone.Close()
			if got, err := clone.Seek(start, io.SeekStart); err != nil || got != start {
				errs <- fmt.Errorf("clone.Seek(%d) = (%d, %v)", start, got, err)
				return
			}
			var out bytes.Buffer
			buf := make([]byte, 512)
			copied, err := io.CopyBuffer(&out, clone, buf)
			if err != nil {
				errs <- fmt.Errorf("io.CopyBuffer at offset %d: %v", start, err)
				return
			}
			want := payload[start:]
			if copied != int64(len(want)) || !bytes.Equal(out.Bytes(), want) {
				errs <- fmt.Errorf("clone copy mismatch at offset %d: got %d bytes, want %d", start, copied, len(want))
				return
			}
		}(off)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
