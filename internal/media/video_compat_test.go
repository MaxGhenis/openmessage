package media

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoPixFmt: "yuv420p", HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:     "video/mp4",
			wantNeed: false,
		},
		{
			name:     "h264 aac mp4 passes through in h264",
			mode:     VideoCompatH264,
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoPixFmt: "yuvj420p", HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:     "video/mp4",
			wantNeed: false,
		},
		{
			name:      "hevc aac mp4 transcodes video copies audio",
			mode:      VideoCompatAuto,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "hevc", VideoPixFmt: "yuvj420p", HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: true,
		},
		{
			name:      "hevc without audio transcodes video",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "hevc", VideoPixFmt: "yuv420p", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: false,
		},
		{
			name:      "quicktime h264 aac remuxes without reencode",
			mode:      VideoCompatAuto,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoPixFmt: "yuv420p", HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:      "video/quicktime",
			wantNeed:  true,
			wantCopyV: true,
			wantCopyA: true,
		},
		{
			name:     "webm vp9 opus passes through in auto",
			mode:     VideoCompatAuto,
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "vp9", VideoPixFmt: "yuv420p", HasAudio: true, AudioCodec: "opus", Container: "matroska,webm"},
			mime:     "video/webm",
			wantNeed: false,
		},
		{
			name:      "webm vp9 opus transcodes in h264 mode",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "vp9", VideoPixFmt: "yuv420p", HasAudio: true, AudioCodec: "opus", Container: "matroska,webm"},
			mime:      "video/webm",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: false,
		},
		{
			name:      "h264 10bit transcodes to 8bit",
			mode:      VideoCompatAuto,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoPixFmt: "yuv420p10le", HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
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
  Stream #0:0[0x1](eng): Video: hevc (Main) (hvc1 / 0x31637668), yuvj420p(pc, bt709), 1920x1080, 19875 kb/s, 30 fps (default)
  Stream #0:1[0x2](eng): Audio: aac (LC) (mp4a / 0x6134706D), 48000 Hz, stereo, fltp, 192 kb/s (default)
`
	info, err := parseFFmpegInspectOutput(sample)
	if err != nil {
		t.Fatalf("parseFFmpegInspectOutput: %v", err)
	}
	if !info.HasVideo || info.VideoCodec != "hevc" || info.VideoPixFmt != "yuvj420p" {
		t.Fatalf("unexpected video info: %+v", info)
	}
	if !info.HasAudio || info.AudioCodec != "aac" {
		t.Fatalf("unexpected audio info: %+v", info)
	}
	if !containerHasToken(info.Container, "mp4") {
		t.Fatalf("container = %q, want mp4 token", info.Container)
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

	res, err := cache.ResolveReader(context.Background(), openHEVC, hevcHash, "video/mp4", VideoCompatAuto)
	if err != nil {
		t.Fatalf("ResolveReader(hevc, auto): %v", err)
	}
	if res.Passthrough || res.FilePath == "" || res.Size <= 0 || res.ETag == "" {
		t.Fatalf("unexpected compat result: %+v", res)
	}
	if opens.Load() != 1 {
		t.Fatalf("openSource calls = %d, want 1", opens.Load())
	}

	info, err := probeVideoFile(context.Background(), ffprobePath, ffmpegPath, res.FilePath)
	if err != nil {
		t.Fatalf("probeVideoFile(transcoded): %v", err)
	}
	if !info.HasVideo || info.VideoCodec != "h264" || !is8Bit420PixFmt(info.VideoPixFmt) {
		t.Fatalf("unexpected transcoded video stream: %+v", info)
	}
	if !info.HasAudio || info.AudioCodec != "aac" {
		t.Fatalf("unexpected transcoded audio stream: %+v", info)
	}

	// Second resolution must hit disk cache directly without reopening the source.
	res2, err := cache.ResolveReader(context.Background(), openHEVC, hevcHash, "video/mp4", VideoCompatH264)
	if err != nil {
		t.Fatalf("ResolveReader(cached): %v", err)
	}
	if opens.Load() != 1 {
		t.Fatalf("expected cached hit without reopening source; opens=%d", opens.Load())
	}
	if res2.FilePath != res.FilePath || res2.ETag != res.ETag {
		t.Fatalf("cached result mismatch: got %+v, want %+v", res2, res)
	}

	// Already-H.264 MP4 should pass through without transcoding in auto mode.
	h264MP4 := generateTestVideo(t, ffmpegPath,
		"-f", "lavfi", "-i", "testsrc=size=64x64:rate=15:duration=0.3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.3",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k",
		"-movflags", "+faststart",
		"-f", "mp4",
	)
	passRes, err := cache.ResolveBytes(context.Background(), h264MP4, HashBytesSHA256(h264MP4), "video/mp4", VideoCompatAuto)
	if err != nil {
		t.Fatalf("ResolveBytes(h264, auto): %v", err)
	}
	if !passRes.Passthrough {
		t.Fatalf("expected h264 mp4 passthrough, got %+v", passRes)
	}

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
