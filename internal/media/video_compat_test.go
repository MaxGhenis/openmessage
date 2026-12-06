package media

import (
	"bytes"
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
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 31, VideoPixFmt: "yuv420p", Width: 1280, Height: 720, HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:     "video/mp4",
			wantNeed: false,
		},
		{
			name:     "h264 aac mp4 passes through in h264",
			mode:     VideoCompatH264,
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 40, VideoPixFmt: "yuvj420p", Width: 1080, Height: 1920, HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:     "video/mp4",
			wantNeed: false,
		},
		{
			name:      "h264 4k high level transcodes in strict h264 but passes auto",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 51, VideoPixFmt: "yuv420p", Width: 3840, Height: 2160, HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: true,
		},
		{
			name:     "h264 4k high level passes auto",
			mode:     VideoCompatAuto,
			info:     VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 51, VideoPixFmt: "yuv420p", Width: 3840, Height: 2160, HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:     "video/mp4",
			wantNeed: false,
		},
		{
			name:      "h264 odd dimensions transcodes in strict h264",
			mode:      VideoCompatH264,
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "main", VideoLevel: 30, VideoPixFmt: "yuv420p", Width: 127, Height: 96, HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
			mime:      "video/mp4",
			wantNeed:  true,
			wantCopyV: false,
			wantCopyA: true,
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
			info:      VideoStreamInfo{HasVideo: true, VideoCodec: "h264", VideoProfile: "high", VideoLevel: 31, VideoPixFmt: "yuv420p", Width: 1280, Height: 720, HasAudio: true, AudioCodec: "aac", Container: "mov,mp4,m4a,3gp,3g2,mj2"},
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
  Stream #0:0[0x1](eng): Video: mjpeg (Baseline), yuvj420p(pc), 32x32 (attached pic)
  Stream #0:1[0x2](eng): Video: hevc (Main) (hvc1 / 0x31637668), yuvj420p(pc, bt709), 1920x1080, 19875 kb/s, 30 fps (default)
  Stream #0:2[0x3](eng): Audio: aac (LC) (mp4a / 0x6134706D), 48000 Hz, stereo, fltp, 192 kb/s (default)
`
	info, err := parseFFmpegInspectOutput(sample)
	if err != nil {
		t.Fatalf("parseFFmpegInspectOutput: %v", err)
	}
	if !info.HasVideo || info.VideoStreamIndex != 1 || info.VideoCodec != "hevc" || info.VideoPixFmt != "yuvj420p" || info.Width != 1920 || info.Height != 1080 {
		t.Fatalf("unexpected video info: %+v", info)
	}
	if !info.HasAudio || info.AudioStreamIndex != 2 || info.AudioCodec != "aac" {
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

	// Second resolution must hit disk cache directly without reopening the source.
	res2, err := cache.ResolveReader(context.Background(), openHEVC, hevcHash, "video/mp4", int64(len(hevcMP4)), VideoCompatH264)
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

	// 4. Symlink cache entry is refused, and eviction removes hashETags + stale temp files.
	symDir := filepath.Join(t.TempDir(), "sym")
	if err := os.MkdirAll(symDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	symHash := HashBytesSHA256([]byte("sym"))
	if err := os.Symlink(target, filepath.Join(symDir, symHash+".mp4")); err != nil {
		t.Fatal(err)
	}
	symCache := NewVideoCompatCache(symDir)
	if _, ok := symCache.OpenCachedByHash(symHash); ok {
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
	keepFile := filepath.Join(symDir, keepHash+".mp4")
	if err := os.WriteFile(keepFile, bytes.Repeat([]byte("b"), 64), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(evictFile, oldTime, oldTime)
	symCache.maxBytes = 64
	symCache.maxEntries = 1
	symCache.hashETags[symHash+".orig"] = symHash
	symCache.pruneCacheDir(symDir, filepath.Base(keepFile))
	if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected stale temp file to be swept")
	}
	symCache.mu.RLock()
	_, stillHasETag := symCache.hashETags[symHash+".orig"]
	symCache.mu.RUnlock()
	if stillHasETag {
		t.Fatal("expected evicted entry ETag to be removed from hashETags")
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
