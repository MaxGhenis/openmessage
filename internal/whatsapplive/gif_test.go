package whatsapplive

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	watypes "go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func buildTestAnimatedGIF(t *testing.T, width, height, frames int, delayHundredths int) []byte {
	t.Helper()
	palette := color.Palette{
		color.RGBA{R: 0, G: 0, B: 0, A: 255},
		color.RGBA{R: 255, G: 0, B: 0, A: 255},
		color.RGBA{R: 0, G: 255, B: 0, A: 255},
		color.RGBA{R: 0, G: 0, B: 255, A: 255},
	}
	anim := &gif.GIF{
		Image: make([]*image.Paletted, 0, frames),
		Delay: make([]int, 0, frames),
	}
	for i := 0; i < frames; i++ {
		frame := image.NewPaletted(image.Rect(0, 0, width, height), palette)
		bgIdx := uint8((i % (len(palette) - 1)) + 1)
		fgIdx := uint8(((i + 1) % (len(palette) - 1)) + 1)
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				if x == i%width {
					frame.SetColorIndex(x, y, fgIdx)
				} else {
					frame.SetColorIndex(x, y, bgIdx)
				}
			}
		}
		anim.Image = append(anim.Image, frame)
		anim.Delay = append(anim.Delay, delayHundredths)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("gif.EncodeAll(): %v", err)
	}
	return buf.Bytes()
}

func buildTestWebP(chunks ...struct {
	id      string
	payload []byte
}) []byte {
	var body bytes.Buffer
	body.WriteString("WEBP")
	for _, chunk := range chunks {
		body.WriteString(chunk.id)
		var size [4]byte
		binary.LittleEndian.PutUint32(size[:], uint32(len(chunk.payload)))
		body.Write(size[:])
		body.Write(chunk.payload)
		if len(chunk.payload)%2 == 1 {
			body.WriteByte(0)
		}
	}
	var out bytes.Buffer
	out.WriteString("RIFF")
	var total [4]byte
	binary.LittleEndian.PutUint32(total[:], uint32(body.Len()))
	out.Write(total[:])
	out.Write(body.Bytes())
	return out.Bytes()
}

func TestIsAnimatedWebP(t *testing.T) {
	staticVP8 := buildTestWebP(struct {
		id      string
		payload []byte
	}{id: "VP8 ", payload: []byte{0x01, 0x02, 0x03}})
	if isAnimatedWebP(staticVP8) {
		t.Fatal("static VP8 WebP classified as animated")
	}

	staticVP8X := buildTestWebP(struct {
		id      string
		payload []byte
	}{id: "VP8X", payload: []byte{0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0}})
	if isAnimatedWebP(staticVP8X) {
		t.Fatal("static VP8X WebP classified as animated")
	}

	animChunk := buildTestWebP(struct {
		id      string
		payload []byte
	}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}})
	if !isAnimatedWebP(animChunk) {
		t.Fatal("WebP with ANIM chunk not classified as animated")
	}

	animFlagVP8X := buildTestWebP(struct {
		id      string
		payload []byte
	}{id: "VP8X", payload: []byte{0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0}})
	if !isAnimatedWebP(animFlagVP8X) {
		t.Fatal("WebP with VP8X animation flag not classified as animated")
	}

	if isAnimatedWebP([]byte("GIF89a")) {
		t.Fatal("GIF bytes classified as animated WebP")
	}
}

func TestIsWhatsAppGIFInput(t *testing.T) {
	gifBytes := []byte("GIF89a\x01\x00\x01\x00")
	animWebP := buildTestWebP(struct {
		id      string
		payload []byte
	}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}})
	staticWebP := buildTestWebP(struct {
		id      string
		payload []byte
	}{id: "VP8 ", payload: []byte{1, 2, 3, 4}})

	tests := []struct {
		name string
		mime string
		data []byte
		want bool
	}{
		{name: "image/gif mime", mime: "image/gif", data: []byte("anything"), want: true},
		{name: "image/gif with params", mime: "IMAGE/GIF; charset=binary", data: []byte("x"), want: true},
		{name: "gif magic with octet-stream", mime: "application/octet-stream", data: gifBytes, want: true},
		{name: "gif magic with empty mime", mime: "", data: gifBytes, want: true},
		{name: "animated webp", mime: "image/webp", data: animWebP, want: true},
		{name: "static webp", mime: "image/webp", data: staticWebP, want: false},
		{name: "png", mime: "image/png", data: []byte("\x89PNG"), want: false},
		{name: "mp4", mime: "video/mp4", data: []byte{0, 0, 0, 24, 'f', 't', 'y', 'p'}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isWhatsAppGIFInput(tt.mime, tt.data); got != tt.want {
				t.Fatalf("isWhatsAppGIFInput(%q) = %v, want %v", tt.mime, got, tt.want)
			}
		})
	}
}

func TestTranscodeGIFToMP4ProducesWhatsAppCompatibleVideo(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed on test host")
	}

	t.Run("odd dimensions animated gif", func(t *testing.T) {
		gifBytes := buildTestAnimatedGIF(t, 17, 13, 6, 15)
		prepared, err := transcodeGIFToMP4(context.Background(), gifBytes, "image/gif")
		if err != nil {
			t.Fatalf("transcodeGIFToMP4(): %v", err)
		}
		if len(prepared.mp4Data) == 0 {
			t.Fatal("expected non-empty MP4 bytes")
		}
		if !bytes.Contains(prepared.mp4Data[:min(64, len(prepared.mp4Data))], []byte("ftyp")) {
			t.Fatalf("transcoded output does not start with MP4 ftyp header")
		}
		if prepared.width != 18 || prepared.height != 14 {
			t.Fatalf("dimensions = %dx%d, want even-aligned 18x14", prepared.width, prepared.height)
		}
		if prepared.seconds < 1 {
			t.Fatalf("seconds = %d, want >= 1", prepared.seconds)
		}
		if len(prepared.jpegThumbnail) < 2 || prepared.jpegThumbnail[0] != 0xFF || prepared.jpegThumbnail[1] != 0xD8 {
			t.Fatalf("expected JPEG thumbnail starting with SOI 0xFFD8, got len=%d", len(prepared.jpegThumbnail))
		}

		if ffprobePath, err := exec.LookPath("ffprobe"); err == nil {
			tmpPath := filepath.Join(t.TempDir(), "out.mp4")
			if err := os.WriteFile(tmpPath, prepared.mp4Data, 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(ffprobePath,
				"-v", "error",
				"-print_format", "json",
				"-show_streams",
				tmpPath,
			).Output()
			if err != nil {
				t.Fatalf("ffprobe(): %v", err)
			}
			var probed struct {
				Streams []struct {
					CodecType string `json:"codec_type"`
					CodecName string `json:"codec_name"`
					PixFmt    string `json:"pix_fmt"`
				} `json:"streams"`
			}
			if err := json.Unmarshal(out, &probed); err != nil {
				t.Fatalf("unmarshal ffprobe: %v", err)
			}
			if len(probed.Streams) != 1 {
				t.Fatalf("stream count = %d, want 1 silent video stream", len(probed.Streams))
			}
			s := probed.Streams[0]
			if s.CodecType != "video" || s.CodecName != "h264" || s.PixFmt != "yuv420p" {
				t.Fatalf("stream = %+v, want h264 yuv420p video", s)
			}

			// Verify multiple distinct decoded frames rather than a single frozen frame.
			if ffmpegPath, err := exec.LookPath("ffmpeg"); err == nil {
				rawFrames, err := exec.Command(ffmpegPath,
					"-v", "error", "-i", tmpPath, "-f", "rawvideo", "-pix_fmt", "rgb24", "pipe:1",
				).Output()
				if err != nil {
					t.Fatalf("decode MP4 frames: %v", err)
				}
				frameBytes := 18 * 14 * 3
				if len(rawFrames) < 2*frameBytes {
					t.Fatalf("decoded raw frame bytes = %d, want >= %d (multiple frames)", len(rawFrames), 2*frameBytes)
				}
				if bytes.Equal(rawFrames[:frameBytes], rawFrames[frameBytes:2*frameBytes]) {
					t.Fatal("first two decoded MP4 frames are identical, expected distinct animated frames")
				}
			}
		}
	})

	t.Run("extreme aspect ratios encode valid MP4 and thumbnail", func(t *testing.T) {
		for _, dims := range [][2]int{{1800, 2}, {2, 1800}, {1, 1}} {
			gifBytes := buildTestAnimatedGIF(t, dims[0], dims[1], 2, 10)
			prepared, err := transcodeGIFToMP4(context.Background(), gifBytes, "image/gif")
			if err != nil {
				t.Fatalf("transcodeGIFToMP4(%dx%d): %v", dims[0], dims[1], err)
			}
			if len(prepared.mp4Data) == 0 || len(prepared.jpegThumbnail) < 2 ||
				prepared.jpegThumbnail[0] != 0xFF || prepared.jpegThumbnail[1] != 0xD8 {
				t.Fatalf("invalid MP4/thumbnail output for %dx%d", dims[0], dims[1])
			}
		}
	})

	t.Run("zero-delay animated gif preserves non-zero duration", func(t *testing.T) {
		t.Setenv("OPENMESSAGE_FFPROBE_PATH", filepath.Join(t.TempDir(), "missing-ffprobe"))
		gifBytes := buildTestAnimatedGIF(t, 8, 8, 12, 0)
		prepared, err := transcodeGIFToMP4(context.Background(), gifBytes, "image/gif")
		if err != nil {
			t.Fatalf("transcodeGIFToMP4(zero-delay): %v", err)
		}
		if prepared.seconds < 1 {
			t.Fatalf("zero-delay seconds = %d, want >= 1", prepared.seconds)
		}
	})

	t.Run("single-frame gif", func(t *testing.T) {
		gifBytes := buildTestAnimatedGIF(t, 8, 8, 1, 10)
		prepared, err := transcodeGIFToMP4(context.Background(), gifBytes, "image/gif")
		if err != nil {
			t.Fatalf("transcodeGIFToMP4(single frame): %v", err)
		}
		if len(prepared.mp4Data) == 0 {
			t.Fatal("expected non-empty MP4 for single-frame GIF")
		}
		if prepared.seconds < 1 {
			t.Fatalf("seconds = %d, want >= 1", prepared.seconds)
		}
	})

	t.Run("corrupt gif returns ErrMediaUnsupported", func(t *testing.T) {
		_, err := transcodeGIFToMP4(context.Background(), []byte("not-a-gif"), "image/gif")
		if !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("error = %v, want ErrMediaUnsupported", err)
		}
	})

	t.Run("transparent gif does not bleed hidden palette RGB", func(t *testing.T) {
		palette := color.Palette{
			color.RGBA{R: 0, G: 255, B: 0, A: 0},   // transparent with bright green RGB!
			color.RGBA{R: 255, G: 0, B: 0, A: 255}, // opaque red
		}
		frame := image.NewPaletted(image.Rect(0, 0, 20, 20), palette)
		for y := 0; y < 20; y++ {
			for x := 0; x < 20; x++ {
				if x >= 6 && x < 14 && y >= 6 && y < 14 {
					frame.SetColorIndex(x, y, 1)
				} else {
					frame.SetColorIndex(x, y, 0)
				}
			}
		}
		var gifBuf bytes.Buffer
		if err := gif.EncodeAll(&gifBuf, &gif.GIF{
			Image: []*image.Paletted{frame},
			Delay: []int{10},
		}); err != nil {
			t.Fatalf("gif.EncodeAll(): %v", err)
		}
		prepared, err := transcodeGIFToMP4(context.Background(), gifBuf.Bytes(), "image/gif")
		if err != nil {
			t.Fatalf("transcodeGIFToMP4(transparent): %v", err)
		}
		mp4Path := filepath.Join(t.TempDir(), "trans.mp4")
		if err := os.WriteFile(mp4Path, prepared.mp4Data, 0o600); err != nil {
			t.Fatal(err)
		}
		ffmpegPath, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Fatal(err)
		}
		rgb, err := exec.Command(ffmpegPath,
			"-v", "error", "-i", mp4Path, "-frames:v", "1", "-f", "rawvideo", "-pix_fmt", "rgb24", "pipe:1",
		).Output()
		if err != nil {
			t.Fatalf("decode transcoded MP4 frame: %v", err)
		}
		if len(rgb) < 20*20*3 {
			t.Fatalf("decoded RGB len = %d, want >= %d", len(rgb), 20*20*3)
		}
		// Corner pixel (0,0) was transparent green and must composite to dark/black, never green.
		if rgb[0] > 30 || rgb[1] > 30 || rgb[2] > 30 {
			t.Fatalf("transparent corner RGB = (%d,%d,%d), want composited dark background (no green bleed)", rgb[0], rgb[1], rgb[2])
		}
		// Center pixel (10,10) must remain red.
		cOff := (10*20 + 10) * 3
		if rgb[cOff] < 200 || rgb[cOff+1] > 40 || rgb[cOff+2] > 40 {
			t.Fatalf("opaque center RGB = (%d,%d,%d), want red", rgb[cOff], rgb[cOff+1], rgb[cOff+2])
		}
	})

	t.Run("real animated webp transcodes to WhatsApp MP4", func(t *testing.T) {
		ffmpegPath, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Skip("ffmpeg not installed")
		}
		tmpDir := t.TempDir()
		// Assemble a 3-frame animated WebP exercising mixed codecs/dimensions,
		// semi-transparent alpha blending, background disposal, and doNotBlend.
		f0Sub := extractTestWebPSubchunks(t, encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(tmpDir, "f0.webp"), "color=c=red:s=32x24:d=0.1", true))
		f1Sub := extractTestWebPSubchunks(t, encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(tmpDir, "f1.webp"), "color=c=blue@0.5:s=16x12:d=0.1,format=rgba", false))
		if !bytes.Contains(f1Sub, []byte("ALPH")) {
			t.Fatalf("expected ALPH subchunk in semi-transparent lossy WebP frame")
		}
		f2Sub := extractTestWebPSubchunks(t, encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(tmpDir, "f2.webp"), "color=c=white:s=8x8:d=0.1", true))

		var vp8x [10]byte
		vp8x[0] = 0x12 // animation + alpha
		putUint24LE(vp8x[4:7], 32-1)
		putUint24LE(vp8x[7:10], 24-1)
		// ANIM background: opaque green (BGRA = [0, 255, 0, 255]) so disposeBG is distinguishable from red and black.
		animBGRA := []byte{0, 255, 0, 255, 0, 0}
		animWebP := buildTestWebP(
			struct {
				id      string
				payload []byte
			}{id: "VP8X", payload: vp8x[:]},
			struct {
				id      string
				payload []byte
			}{id: "ANIM", payload: animBGRA},
			struct {
				id      string
				payload []byte
			}{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 40, 0x00, f0Sub)},
			struct {
				id      string
				payload []byte
			}{id: "ANMF", payload: makeTestANMFPayload(8, 6, 16, 12, 60, 0x01, f1Sub)},
			struct {
				id      string
				payload []byte
			}{id: "ANMF", payload: makeTestANMFPayload(0, 0, 8, 8, 100, 0x02, f2Sub)},
		)

		prepared, err := transcodeGIFToMP4(context.Background(), animWebP, "image/webp")
		if err != nil {
			t.Fatalf("transcodeGIFToMP4(animated webp): %v", err)
		}
		if prepared.width != 32 || prepared.height != 24 {
			t.Fatalf("animated WebP MP4 dimensions = %dx%d, want 32x24", prepared.width, prepared.height)
		}
		if prepared.seconds != 1 {
			t.Fatalf("animated WebP MP4 duration = %ds, want 1s (200ms rounded)", prepared.seconds)
		}
		if len(prepared.jpegThumbnail) < 2 || prepared.jpegThumbnail[0] != 0xFF || prepared.jpegThumbnail[1] != 0xD8 {
			t.Fatalf("expected JPEG thumbnail for animated WebP")
		}

		mp4Path := filepath.Join(tmpDir, "anim_out.mp4")
		if err := os.WriteFile(mp4Path, prepared.mp4Data, 0o600); err != nil {
			t.Fatal(err)
		}
		rgb, err := exec.Command(ffmpegPath, "-v", "error", "-i", mp4Path, "-f", "rawvideo", "-pix_fmt", "rgb24", "pipe:1").Output()
		if err != nil {
			t.Fatalf("decode animated WebP MP4 frames: %v", err)
		}
		frameStride := 32 * 24 * 3
		if len(rgb) != 3*frameStride {
			t.Fatalf("decoded MP4 bytes = %d, want %d (3 frames)", len(rgb), 3*frameStride)
		}
		pixelAt := func(frameIdx, x, y int) (r, g, b byte) {
			off := frameIdx*frameStride + (y*32+x)*3
			return rgb[off], rgb[off+1], rgb[off+2]
		}
		// Frame 0 at (12,10): solid red.
		r0, g0, b0 := pixelAt(0, 12, 10)
		if r0 < 200 || g0 > 40 || b0 > 40 {
			t.Fatalf("frame 0 pixel (12,10) = (%d,%d,%d), want red", r0, g0, b0)
		}
		// Frame 1 at (12,10): 50% blue linear-blended over red -> bright purple (R>140, B>140).
		r1, g1, b1 := pixelAt(1, 12, 10)
		if r1 < 140 || b1 < 140 || g1 > 60 {
			t.Fatalf("frame 1 linear-blended pixel (12,10) = (%d,%d,%d), want bright red+blue blend", r1, g1, b1)
		}
		// Frame 2 at (12,10): frame 1 disposed back to green ANIM background.
		r2, g2, b2 := pixelAt(2, 12, 10)
		if g2 < 180 || r2 > 40 || b2 > 40 {
			t.Fatalf("frame 2 disposed pixel (12,10) = (%d,%d,%d), want green ANIM bg", r2, g2, b2)
		}
		// Frame 2 at (2,2): white 8x8 patch with doNotBlend.
		rw, gw, bw := pixelAt(2, 2, 2)
		if rw < 200 || gw < 200 || bw < 200 {
			t.Fatalf("frame 2 pixel (2,2) = (%d,%d,%d), want white", rw, gw, bw)
		}
	})

	t.Run("malformed animated webp without frames returns ErrMediaUnsupported", func(t *testing.T) {
		animWebP := buildTestWebP(
			struct {
				id      string
				payload []byte
			}{id: "VP8X", payload: []byte{0x02, 0, 0, 0, 9, 0, 0, 9, 0, 0}},
			struct {
				id      string
				payload []byte
			}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
		)
		_, err := transcodeGIFToMP4(context.Background(), animWebP, "image/webp")
		if !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("error = %v, want ErrMediaUnsupported", err)
		}
	})
}

func TestTranscodeGIFMissingFFmpegReturnsTranscoderUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := transcodeGIFToMP4(context.Background(), buildTestAnimatedGIF(t, 4, 4, 1, 10), "image/gif")
	if !errors.Is(err, ErrMediaTranscoderUnavailable) {
		t.Fatalf("error = %v, want ErrMediaTranscoderUnavailable", err)
	}
}

func TestParsePositiveFloatIgnoresNA(t *testing.T) {
	if _, ok := parsePositiveFloat("N/A"); ok {
		t.Fatal("N/A should not parse as positive float")
	}
	if _, ok := parsePositiveFloat(""); ok {
		t.Fatal("empty string should not parse as positive float")
	}
	if v, ok := parsePositiveFloat("1.25"); !ok || v != 1.25 {
		t.Fatalf("parsePositiveFloat(1.25) = (%v, %v), want (1.25, true)", v, ok)
	}
}

func TestBridgeSendMediaGIFPackagesVideoMessageWithGifPlayback(t *testing.T) {
	bridge := connectedMediaTestBridge()

	originalSend := sendTextMessage
	originalUpload := uploadMedia
	originalIsConnected := clientIsConnected
	originalTranscode := transcodeGIFToWhatsAppMP4
	defer func() {
		sendTextMessage = originalSend
		uploadMedia = originalUpload
		clientIsConnected = originalIsConnected
		transcodeGIFToWhatsAppMP4 = originalTranscode
	}()
	clientIsConnected = func(*whatsmeow.Client) bool { return true }

	rawGIF := buildTestAnimatedGIF(t, 20, 12, 3, 20)
	fakeMP4 := []byte("\x00\x00\x00\x18ftypmp42transcoded-mp4")
	fakeThumb := []byte{0xFF, 0xD8, 0xFF, 0xD9}

	var transcodedMIME string
	var transcodedInput []byte
	transcodeGIFToWhatsAppMP4 = func(_ context.Context, data []byte, mime string) (preparedWhatsAppGIF, error) {
		transcodedMIME = mime
		transcodedInput = append([]byte(nil), data...)
		return preparedWhatsAppGIF{
			mp4Data:       fakeMP4,
			jpegThumbnail: fakeThumb,
			width:         20,
			height:        12,
			seconds:       2,
		}, nil
	}

	var uploadedType whatsmeow.MediaType
	var uploadedBytes []byte
	uploadMedia = func(_ *whatsmeow.Client, _ context.Context, plaintext []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		uploadedType = mediaType
		uploadedBytes = append([]byte(nil), plaintext...)
		return whatsmeow.UploadResponse{
			URL:           "https://cdn.example.test/gif",
			DirectPath:    "/mms/video/gif",
			MediaKey:      []byte{0x11, 0x22},
			FileEncSHA256: []byte{0x33, 0x44},
			FileSHA256:    []byte{0x55, 0x66},
			FileLength:    uint64(len(plaintext)),
		}, nil
	}

	var sentMsg *waE2E.Message
	sendTextMessage = func(_ *whatsmeow.Client, _ context.Context, _ watypes.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		sentMsg = message
		return whatsmeow.SendResponse{
			ID:        watypes.MessageID("gif-msg-1"),
			Timestamp: time.UnixMilli(1700000005000),
		}, nil
	}

	msg, err := bridge.SendMedia(
		"whatsapp:120363421977423583@g.us",
		rawGIF,
		"reaction.gif",
		"image/gif",
		"  hello gif  ",
		"whatsapp:reply-9",
	)
	if err != nil {
		t.Fatalf("SendMedia(GIF): %v", err)
	}
	if transcodedMIME != "image/gif" || !bytes.Equal(transcodedInput, rawGIF) {
		t.Fatal("transcodeGIFToWhatsAppMP4 did not receive original GIF input")
	}
	if uploadedType != whatsmeow.MediaVideo {
		t.Fatalf("upload media type = %v, want MediaVideo", uploadedType)
	}
	if !bytes.Equal(uploadedBytes, fakeMP4) {
		t.Fatalf("uploaded bytes = %x, want transcoded MP4 bytes", uploadedBytes)
	}
	if sentMsg.GetImageMessage() != nil {
		t.Fatal("GIF must not be sent as ImageMessage")
	}
	video := sentMsg.GetVideoMessage()
	if video == nil {
		t.Fatal("expected VideoMessage for WhatsApp GIF")
	}
	if video.GetMimetype() != "video/mp4" {
		t.Fatalf("VideoMessage.Mimetype = %q, want video/mp4", video.GetMimetype())
	}
	if !video.GetGifPlayback() {
		t.Fatal("VideoMessage.GifPlayback = false, want true")
	}
	if video.GetCaption() != "hello gif" {
		t.Fatalf("VideoMessage.Caption = %q, want hello gif", video.GetCaption())
	}
	if video.GetWidth() != 20 || video.GetHeight() != 12 || video.GetSeconds() != 2 {
		t.Fatalf("VideoMessage dimensions/duration = %dx%d %ds, want 20x12 2s", video.GetWidth(), video.GetHeight(), video.GetSeconds())
	}
	if !bytes.Equal(video.GetJPEGThumbnail(), fakeThumb) {
		t.Fatalf("VideoMessage.JPEGThumbnail mismatch")
	}
	if video.GetContextInfo().GetStanzaID() != "reply-9" {
		t.Fatalf("VideoMessage reply stanza = %q, want reply-9", video.GetContextInfo().GetStanzaID())
	}
	if msg.MimeType != "video/mp4; gif=1" {
		t.Fatalf("stored db.Message.MimeType = %q, want video/mp4; gif=1", msg.MimeType)
	}
	mediaType, err := mediaTypeForMIME(msg.MimeType)
	if err != nil || mediaType != whatsmeow.MediaVideo {
		t.Fatalf("mediaTypeForMIME(%q) = (%v, %v), want MediaVideo", msg.MimeType, mediaType, err)
	}
	if _, _, extractedMIME, ok := extractStoredMediaRef(sentMsg); !ok || extractedMIME != "video/mp4; gif=1" {
		t.Fatalf("extractStoredMediaRef MIME = (%q, %v), want (video/mp4; gif=1, true)", extractedMIME, ok)
	}
	noCaptionMsg := proto.Clone(sentMsg).(*waE2E.Message)
	noCaptionMsg.GetVideoMessage().Caption = nil
	if body := extractMessageBody(noCaptionMsg); body != "[GIF]" {
		t.Fatalf("extractMessageBody(GifPlayback without caption) = %q, want [GIF]", body)
	}

	// Verify the v2 SendMediaRequest path also routes GIFs through the same
	// transcode -> MediaVideo -> VideoMessage(GifPlayback: true) pipeline.
	sentMsg = nil
	uploadedBytes = nil
	remoteID, _, err := bridge.SendMediaRequest(
		"whatsapp:120363421977423583@g.us",
		rawGIF,
		"reaction.gif",
		"application/octet-stream",
		"v2 gif",
		"",
		"req-gif-1",
	)
	if err != nil {
		t.Fatalf("SendMediaRequest(GIF): %v", err)
	}
	if remoteID != "gif-msg-1" {
		t.Fatalf("remoteID = %q, want gif-msg-1", remoteID)
	}
	if sentMsg.GetVideoMessage() == nil || !sentMsg.GetVideoMessage().GetGifPlayback() {
		t.Fatal("SendMediaRequest did not send VideoMessage with GifPlayback=true")
	}
}

func TestBridgeSendMediaGIFTranscodeFailureMarksNotDispatched(t *testing.T) {
	bridge := connectedMediaTestBridge()

	originalSend := sendTextMessage
	originalUpload := uploadMedia
	originalIsConnected := clientIsConnected
	originalTranscode := transcodeGIFToWhatsAppMP4
	defer func() {
		sendTextMessage = originalSend
		uploadMedia = originalUpload
		clientIsConnected = originalIsConnected
		transcodeGIFToWhatsAppMP4 = originalTranscode
	}()
	clientIsConnected = func(*whatsmeow.Client) bool { return true }
	transcodeGIFToWhatsAppMP4 = func(context.Context, []byte, string) (preparedWhatsAppGIF, error) {
		return preparedWhatsAppGIF{}, errors.Join(ErrMediaUnsupported, errors.New("bad gif"))
	}
	uploadMedia = func(*whatsmeow.Client, context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		t.Fatal("uploadMedia must not be called when transcode fails")
		return whatsmeow.UploadResponse{}, nil
	}
	sendTextMessage = func(*whatsmeow.Client, context.Context, watypes.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		t.Fatal("sendTextMessage must not be called when transcode fails")
		return whatsmeow.SendResponse{}, nil
	}

	_, _, err := bridge.SendMediaRequest(
		"whatsapp:15551234567@s.whatsapp.net",
		[]byte("GIF89a-corrupt"),
		"bad.gif",
		"image/gif",
		"",
		"",
		"req-bad-gif",
	)
	if !errors.Is(err, ErrSendNotDispatched) || !errors.Is(err, ErrMediaUnsupported) {
		t.Fatalf("SendMediaRequest() error = %v, want ErrSendNotDispatched + ErrMediaUnsupported", err)
	}
}

func TestSendMediaRequestContextHonorsCancellation(t *testing.T) {
	bridge := connectedMediaTestBridge()

	originalSend := sendTextMessage
	originalUpload := uploadMedia
	originalIsConnected := clientIsConnected
	originalTranscode := transcodeGIFToWhatsAppMP4
	defer func() {
		sendTextMessage = originalSend
		uploadMedia = originalUpload
		clientIsConnected = originalIsConnected
		transcodeGIFToWhatsAppMP4 = originalTranscode
	}()
	clientIsConnected = func(*whatsmeow.Client) bool { return true }

	t.Run("pre-cancelled caller context aborts before transcode or upload", func(t *testing.T) {
		transcodeGIFToWhatsAppMP4 = func(context.Context, []byte, string) (preparedWhatsAppGIF, error) {
			t.Fatal("transcodeGIFToWhatsAppMP4 must not be called when caller context is already cancelled")
			return preparedWhatsAppGIF{}, nil
		}
		uploadMedia = func(*whatsmeow.Client, context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			t.Fatal("uploadMedia must not be called when caller context is already cancelled")
			return whatsmeow.UploadResponse{}, nil
		}
		sendTextMessage = func(*whatsmeow.Client, context.Context, watypes.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			t.Fatal("sendTextMessage must not be called")
			return whatsmeow.SendResponse{}, nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := bridge.SendMediaRequestContext(ctx, "whatsapp:15551234567@s.whatsapp.net", []byte("GIF89a"), "anim.gif", "image/gif", "", "", "req-pre-cancel")
		if !errors.Is(err, ErrSendNotDispatched) || !errors.Is(err, context.Canceled) {
			t.Fatalf("SendMediaRequestContext() error = %v, want ErrSendNotDispatched + context.Canceled", err)
		}
	})

	t.Run("cancellation during transcode propagates to transcodeCtx and skips upload", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		transcodeGIFToWhatsAppMP4 = func(transcodeCtx context.Context, _ []byte, _ string) (preparedWhatsAppGIF, error) {
			cancel()
			<-transcodeCtx.Done()
			return preparedWhatsAppGIF{}, transcodeCtx.Err()
		}
		uploadMedia = func(*whatsmeow.Client, context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			t.Fatal("uploadMedia must not be called after context cancellation")
			return whatsmeow.UploadResponse{}, nil
		}

		_, _, err := bridge.SendMediaRequestContext(ctx, "whatsapp:15551234567@s.whatsapp.net", []byte("GIF89a"), "anim.gif", "image/gif", "", "", "req-mid-cancel")
		if !errors.Is(err, ErrSendNotDispatched) || !errors.Is(err, context.Canceled) {
			t.Fatalf("SendMediaRequestContext() error = %v, want ErrSendNotDispatched + context.Canceled", err)
		}
	})

	t.Run("internal transcode deadline exceeded maps to ErrMediaUnsupported", func(t *testing.T) {
		transcodeGIFToWhatsAppMP4 = func(context.Context, []byte, string) (preparedWhatsAppGIF, error) {
			return preparedWhatsAppGIF{}, context.DeadlineExceeded
		}
		uploadMedia = func(*whatsmeow.Client, context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			t.Fatal("uploadMedia must not be called after transcode timeout")
			return whatsmeow.UploadResponse{}, nil
		}

		_, _, err := bridge.SendMediaRequestContext(context.Background(), "whatsapp:15551234567@s.whatsapp.net", []byte("GIF89a"), "slow.gif", "image/gif", "", "", "req-timeout")
		if !errors.Is(err, ErrSendNotDispatched) || !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("SendMediaRequestContext() error = %v, want ErrSendNotDispatched + ErrMediaUnsupported", err)
		}
	})

	t.Run("cancellation during upload aborts before sending message", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		transcodeGIFToWhatsAppMP4 = func(context.Context, []byte, string) (preparedWhatsAppGIF, error) {
			return preparedWhatsAppGIF{mp4Data: []byte("mp4"), width: 4, height: 4, seconds: 1}, nil
		}
		uploadMedia = func(*whatsmeow.Client, context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			cancel()
			return whatsmeow.UploadResponse{URL: "https://cdn.example.test/up"}, nil
		}
		sendTextMessage = func(*whatsmeow.Client, context.Context, watypes.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			t.Fatal("sendTextMessage must not be called when caller context canceled during upload")
			return whatsmeow.SendResponse{}, nil
		}

		_, _, err := bridge.SendMediaRequestContext(ctx, "whatsapp:15551234567@s.whatsapp.net", []byte("GIF89a"), "anim.gif", "image/gif", "", "", "req-post-upload-cancel")
		if !errors.Is(err, ErrSendNotDispatched) || !errors.Is(err, context.Canceled) {
			t.Fatalf("SendMediaRequestContext() error = %v, want ErrSendNotDispatched + context.Canceled", err)
		}
	})
}

func TestPreflightGIFAndFFmpegClassification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake ffmpeg binaries are shell scripts")
	}
	t.Run("preflight rejects non-GIF and malformed inputs before spawning ffmpeg", func(t *testing.T) {
		sentinel := filepath.Join(t.TempDir(), "should-not-run-ffmpeg")
		script := "#!/bin/sh\necho 'ffmpeg should not have been invoked' >&2\nexit 99\n"
		if err := os.WriteFile(sentinel, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENMESSAGE_FFMPEG_PATH", sentinel)

		// Malformed / spoofed / oversized / truncated GIFs.
		tooBigDim := []byte{'G', 'I', 'F', '8', '9', 'a', 0x01, 0x10, 0x10, 0x00, 0x00, 0x00, 0x00, ';'} // width 4097
		zeroDim := []byte{'G', 'I', 'F', '8', '9', 'a', 0x00, 0x00, 0x10, 0x00, 0x00, 0x00, 0x00, ';'}
		truncatedNoTrailer := []byte{'G', 'I', 'F', '8', '9', 'a', 2, 0, 2, 0, 0, 0, 0, 0x2C, 0, 0, 0, 0, 2, 0, 2, 0, 0, 2, 0}
		pngSpoofed := []byte("\x89PNG\r\n\x1a\n0000000000")

		// Excess frame count bomb (> maxGIFFrameCount).
		var frameBomb bytes.Buffer
		frameBomb.Write([]byte{'G', 'I', 'F', '8', '9', 'a', 2, 0, 2, 0, 0x80, 0, 0})
		frameBomb.Write(make([]byte, 6))
		frameDesc := []byte{0x2C, 0, 0, 0, 0, 2, 0, 2, 0, 0, 2, 1, 0x01, 0}
		for i := 0; i <= maxGIFFrameCount; i++ {
			frameBomb.Write(frameDesc)
		}
		frameBomb.WriteByte(';')

		// Excess decoded pixel area bomb (even within small frame count).
		var pixelBomb bytes.Buffer
		pixelBomb.Write([]byte{'G', 'I', 'F', '8', '9', 'a', 0x00, 0x10, 0x00, 0x10, 0x80, 0, 0}) // 4096x4096 = 16.7M/frame
		pixelBomb.Write(make([]byte, 6))
		for i := 0; i < 14; i++ { // 14 * 16.7M = 234M > 200M
			pixelBomb.Write(frameDesc)
		}
		pixelBomb.WriteByte(';')

		// Concatenated second GIF or arbitrary bytes after first trailer (0x3B).
		validPrefix := buildTestAnimatedGIF(t, 4, 4, 1, 10)
		trailingData := append(append([]byte(nil), validPrefix...), validPrefix...)

		for name, payload := range map[string][]byte{
			"dimension > 4096": tooBigDim,
			"zero dimension":   zeroDim,
			"missing trailer":  truncatedNoTrailer,
			"spoofed PNG":      pngSpoofed,
			"frame bomb":       frameBomb.Bytes(),
			"pixel bomb":       pixelBomb.Bytes(),
			"trailing after ;": trailingData,
		} {
			t.Run(name, func(t *testing.T) {
				_, err := transcodeGIFToMP4(context.Background(), payload, "image/gif")
				if !errors.Is(err, ErrMediaUnsupported) {
					t.Fatalf("transcodeGIFToMP4(%s) = %v, want ErrMediaUnsupported", name, err)
				}
			})
		}

		// Zero-byte padding after trailer writes strictly the preflight-validated prefix.
		meta, err := preflightGIF(append(append([]byte(nil), validPrefix...), 0x00, 0x00))
		if err != nil {
			t.Fatalf("preflightGIF(zero-padded): %v", err)
		}
		if meta.endOffset != len(validPrefix) {
			t.Fatalf("endOffset = %d, want %d (exact trailer boundary)", meta.endOffset, len(validPrefix))
		}
	})

	t.Run("HasGIFTranscoder requires libx264 encoder support", func(t *testing.T) {
		noX264 := filepath.Join(t.TempDir(), "ffmpeg-no-x264")
		if err := os.WriteFile(noX264, []byte("#!/bin/sh\necho ' V....D libx264rgb libx264rgb'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENMESSAGE_FFMPEG_PATH", noX264)
		if HasGIFTranscoder() {
			t.Fatal("HasGIFTranscoder() = true when ffmpeg -encoders omits libx264")
		}

		withX264 := filepath.Join(t.TempDir(), "ffmpeg-with-x264")
		if err := os.WriteFile(withX264, []byte("#!/bin/sh\necho ' V....D libx264 H.264'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENMESSAGE_FFMPEG_PATH", withX264)
		if !HasGIFTranscoder() {
			t.Fatal("HasGIFTranscoder() = false when ffmpeg -encoders includes libx264")
		}
	})

	t.Run("slot wait timeout is transient while post-slot cancel vs send cancel differ", func(t *testing.T) {
		oldSlotTimeout := whatsappGIFSlotWaitTimeout
		whatsappGIFSlotWaitTimeout = 25 * time.Millisecond
		defer func() { whatsappGIFSlotWaitTimeout = oldSlotTimeout }()

		for i := 0; i < cap(gifTranscodeSem); i++ {
			gifTranscodeSem <- struct{}{}
		}
		defer func() {
			for i := 0; i < cap(gifTranscodeSem); i++ {
				<-gifTranscodeSem
			}
		}()

		valid := buildTestAnimatedGIF(t, 4, 4, 1, 10)
		fakeFFmpeg := filepath.Join(t.TempDir(), "fake-ffmpeg")
		if err := os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENMESSAGE_FFMPEG_PATH", fakeFFmpeg)

		_, err := transcodeGIFToMP4(context.Background(), valid, "image/gif")
		if !errors.Is(err, ErrMediaTranscodeTransient) || errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("slot wait timeout err = %v, want ErrMediaTranscodeTransient (not ErrMediaUnsupported)", err)
		}
	})

	t.Run("pre-dispatch cancel vs post-dispatch send cancel", func(t *testing.T) {
		bridge := connectedMediaTestBridge()
		origSend := sendTextMessage
		origUpload := uploadMedia
		origIsConn := clientIsConnected
		origTranscode := transcodeGIFToWhatsAppMP4
		defer func() {
			sendTextMessage = origSend
			uploadMedia = origUpload
			clientIsConnected = origIsConn
			transcodeGIFToWhatsAppMP4 = origTranscode
		}()
		clientIsConnected = func(*whatsmeow.Client) bool { return true }
		transcodeGIFToWhatsAppMP4 = func(context.Context, []byte, string) (preparedWhatsAppGIF, error) {
			return preparedWhatsAppGIF{mp4Data: []byte("mp4"), width: 4, height: 4, seconds: 1}, nil
		}

		uploadMedia = func(*whatsmeow.Client, context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			return whatsmeow.UploadResponse{}, context.Canceled
		}
		_, err := bridge.SendMediaContext(context.Background(), "whatsapp:15551234567@s.whatsapp.net", []byte("GIF89a"), "a.gif", "image/gif", "", "")
		if !errors.Is(err, ErrMediaCanceledPreDispatch) || !errors.Is(err, ErrSendNotDispatched) {
			t.Fatalf("legacy upload cancel err = %v, want ErrMediaCanceledPreDispatch and ErrSendNotDispatched", err)
		}

		uploadMedia = func(*whatsmeow.Client, context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			return whatsmeow.UploadResponse{URL: "https://cdn.example.test/ok"}, nil
		}
		sendTextMessage = func(*whatsmeow.Client, context.Context, watypes.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			return whatsmeow.SendResponse{}, context.Canceled
		}
		_, err = bridge.SendMediaContext(context.Background(), "whatsapp:15551234567@s.whatsapp.net", []byte("GIF89a"), "a.gif", "image/gif", "", "")
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrMediaCanceledPreDispatch) || errors.Is(err, ErrSendNotDispatched) {
			t.Fatalf("post-dispatch cancel err = %v, want context.Canceled without ErrMediaCanceledPreDispatch or ErrSendNotDispatched", err)
		}
	})

	t.Run("classifies missing encoder vs transient runtime vs decode errors", func(t *testing.T) {
		validGIF := buildTestAnimatedGIF(t, 4, 4, 2, 10)
		cases := []struct {
			name   string
			script string
			want   error
		}{
			{
				name:   "unknown encoder",
				script: "#!/bin/sh\necho \"Unknown encoder 'libx264'\" >&2\nexit 1\n",
				want:   ErrMediaTranscoderUnavailable,
			},
			{
				name:   "disk full transient",
				script: "#!/bin/sh\necho \"No space left on device\" >&2\nexit 1\n",
				want:   ErrMediaTranscodeTransient,
			},
			{
				name:   "signaled kill transient",
				script: "#!/bin/sh\nkill -9 $$\n",
				want:   ErrMediaTranscodeTransient,
			},
			{
				name:   "invalid data unsupported",
				script: "#!/bin/sh\necho \"Invalid data found when processing input\" >&2\nexit 1\n",
				want:   ErrMediaUnsupported,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				bin := filepath.Join(t.TempDir(), "fake-ffmpeg")
				if err := os.WriteFile(bin, []byte(tc.script), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("OPENMESSAGE_FFMPEG_PATH", bin)
				_, err := transcodeGIFToMP4(context.Background(), validGIF, "image/gif")
				if !errors.Is(err, tc.want) {
					t.Fatalf("transcodeGIFToMP4(%s) = %v, want %v", tc.name, err, tc.want)
				}
			})
		}
	})

	t.Run("animated WebP readiness and FFmpeg error classification", func(t *testing.T) {
		animWebP := buildTestWebP(
			struct {
				id      string
				payload []byte
			}{id: "VP8X", payload: makeTestAnimWebPVP8X(32, 24)},
			struct {
				id      string
				payload []byte
			}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
			struct {
				id      string
				payload []byte
			}{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 100, 0, makeTestVP8KeyframeSubchunk(32, 24))},
		)
		staticWebP := buildTestWebP(struct {
			id      string
			payload []byte
		}{id: "VP8 ", payload: makeTestVP8KeyframeSubchunk(32, 24)[8:]})

		if !RequiresGIFTranscoder("image/webp", animWebP) {
			t.Fatal("RequiresGIFTranscoder(animated WebP) = false, want true")
		}
		if RequiresGIFTranscoder("image/webp", staticWebP) {
			t.Fatal("RequiresGIFTranscoder(static WebP) = true, want false")
		}

		noWebPDec := filepath.Join(t.TempDir(), "ffmpeg-no-webp")
		if err := os.WriteFile(noWebPDec, []byte("#!/bin/sh\nif [ \"$3\" = \"-encoders\" ]; then echo ' V....D libx264 H.264'; fi\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENMESSAGE_FFMPEG_PATH", noWebPDec)
		if !HasGIFTranscoder() || HasAnimatedWebPTranscoder() || HasMediaTranscoder("image/webp", animWebP) {
			t.Fatalf("expected HasGIFTranscoder=true, HasAnimatedWebPTranscoder=false when webp decoder/demuxer omitted")
		}

		fullMock := filepath.Join(t.TempDir(), "ffmpeg-full-webp")
		if err := os.WriteFile(fullMock, []byte("#!/bin/sh\ncase \"$3\" in\n-encoders) echo ' V....D libx264 H.264' ;;\n-decoders) echo ' VF...D webp WebP' ;;\n-demuxers) echo ' D   matroska,webm Matroska' ; echo ' D   webp_pipe WebP pipe' ;;\nesac\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENMESSAGE_FFMPEG_PATH", fullMock)
		if !HasAnimatedWebPTranscoder() || !HasMediaTranscoder("image/webp", animWebP) {
			t.Fatal("expected HasAnimatedWebPTranscoder and HasMediaTranscoder to succeed when libx264, webp, webp_pipe, matroska are present")
		}

		cases := []struct {
			name   string
			script string
			want   error
		}{
			{
				name:   "missing webp decoder",
				script: "#!/bin/sh\necho \"Unknown decoder 'webp'\" >&2\nexit 1\n",
				want:   ErrMediaTranscoderUnavailable,
			},
			{
				name:   "disk full transient",
				script: "#!/bin/sh\necho \"No space left on device\" >&2\nexit 1\n",
				want:   ErrMediaTranscodeTransient,
			},
			{
				name:   "signaled kill transient",
				script: "#!/bin/sh\nkill -9 $$\n",
				want:   ErrMediaTranscodeTransient,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				bin := filepath.Join(t.TempDir(), "fake-webp-ffmpeg")
				if err := os.WriteFile(bin, []byte(tc.script), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("OPENMESSAGE_FFMPEG_PATH", bin)
				_, err := transcodeGIFToMP4(context.Background(), animWebP, "image/webp")
				if !errors.Is(err, tc.want) {
					t.Fatalf("transcodeGIFToMP4(animWebP, %s) = %v, want %v", tc.name, err, tc.want)
				}
			})
		}
	})
}

func encodeTestSingleFrameWebP(t *testing.T, ffmpegPath, outPath, lavfiExpr string, lossless bool) []byte {
	t.Helper()
	losslessFlag := "0"
	args := []string{"-y", "-v", "error", "-f", "lavfi", "-i", lavfiExpr, "-frames:v", "1"}
	if lossless {
		losslessFlag = "1"
	} else {
		args = append(args, "-vf", "format=rgba")
	}
	args = append(args, "-c:v", "libwebp", "-lossless", losslessFlag, outPath)
	if out, err := exec.Command(ffmpegPath, args...).CombinedOutput(); err != nil {
		t.Skipf("libwebp encoder unavailable in test ffmpeg: %v (%s)", err, string(out))
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func extractTestWebPSubchunks(t *testing.T, webpBytes []byte) []byte {
	t.Helper()
	var sub bytes.Buffer
	for pos := 12; pos+8 <= len(webpBytes); {
		cid := string(webpBytes[pos : pos+4])
		csz := int(binary.LittleEndian.Uint32(webpBytes[pos+4 : pos+8]))
		end := pos + 8 + csz + (csz & 1)
		if end > len(webpBytes) {
			t.Fatalf("truncated test WebP chunk %q", cid)
		}
		if cid == "ALPH" || cid == "VP8 " || cid == "VP8L" {
			sub.Write(webpBytes[pos:end])
		}
		pos = end
	}
	if sub.Len() == 0 {
		t.Fatal("failed to extract WebP frame subchunk")
	}
	return sub.Bytes()
}

func makeTestVP8KeyframeSubchunk(w, h int) []byte {
	var p [10]byte
	// Keyframe tag (bit 0 = 0), RFC 6386 start code 0x9d 0x01 0x2a, LE 14-bit w/h.
	p[3], p[4], p[5] = 0x9d, 0x01, 0x2a
	binary.LittleEndian.PutUint16(p[6:8], uint16(w))
	binary.LittleEndian.PutUint16(p[8:10], uint16(h))
	var out bytes.Buffer
	appendRIFFChunk(&out, "VP8 ", p[:])
	return out.Bytes()
}

func makeTestVP8LSubchunk(w, h int) []byte {
	var p [5]byte
	p[0] = 0x2f
	bits := uint32(w-1) | (uint32(h-1) << 14)
	binary.LittleEndian.PutUint32(p[1:5], bits)
	var out bytes.Buffer
	appendRIFFChunk(&out, "VP8L", p[:])
	return out.Bytes()
}

func makeTestANMFPayload(x, y, w, h, durMS int, flags byte, sub []byte) []byte {
	var p bytes.Buffer
	var hdr [16]byte
	putUint24LE(hdr[0:3], x/2)
	putUint24LE(hdr[3:6], y/2)
	putUint24LE(hdr[6:9], w-1)
	putUint24LE(hdr[9:12], h-1)
	putUint24LE(hdr[12:15], durMS)
	hdr[15] = flags
	p.Write(hdr[:])
	p.Write(sub)
	return p.Bytes()
}

func makeTestAnimWebPVP8X(w, h int) []byte {
	var vp8x [10]byte
	vp8x[0] = 0x02 // animation
	putUint24LE(vp8x[4:7], w-1)
	putUint24LE(vp8x[7:10], h-1)
	return vp8x[:]
}

func TestParseAnimatedWebPRejectsCumulativeDecodedPixels(t *testing.T) {
	vp8x := makeTestAnimWebPVP8X(4096, 4096)
	anmfPayload := makeTestANMFPayload(0, 0, 4096, 4096, 100, 0, makeTestVP8KeyframeSubchunk(4096, 4096))

	chunks := []struct {
		id      string
		payload []byte
	}{
		{id: "VP8X", payload: vp8x},
		{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
	}
	// 9 * (4096 * 4096) = 150,994,944 > maxWebPTotalDecodedPixels (134,217,728).
	for range 9 {
		chunks = append(chunks, struct {
			id      string
			payload []byte
		}{id: "ANMF", payload: anmfPayload})
	}
	_, err := parseAnimatedWebP(buildTestWebP(chunks...))
	if !errors.Is(err, ErrMediaUnsupported) || !strings.Contains(err.Error(), "total decoded pixel count") {
		t.Fatalf("parseAnimatedWebP() error = %v, want ErrMediaUnsupported (total decoded pixel count)", err)
	}
}

func TestParseAnimatedWebPRejectsCumulativeCanvasPixels(t *testing.T) {
	vp8x := makeTestAnimWebPVP8X(4096, 4096)
	// Tiny 1x1 frames easily fit within maxWebPTotalDecodedPixels (total = 9),
	// but 9 composited 4096x4096 canvas frames exceed the compositing pixel budget.
	anmfPayload := makeTestANMFPayload(0, 0, 1, 1, 100, 0, makeTestVP8KeyframeSubchunk(1, 1))

	chunks := []struct {
		id      string
		payload []byte
	}{
		{id: "VP8X", payload: vp8x},
		{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
	}
	for range 9 {
		chunks = append(chunks, struct {
			id      string
			payload []byte
		}{id: "ANMF", payload: anmfPayload})
	}
	_, err := parseAnimatedWebP(buildTestWebP(chunks...))
	if !errors.Is(err, ErrMediaUnsupported) || !strings.Contains(err.Error(), "total composited pixel count") {
		t.Fatalf("parseAnimatedWebP() with large canvas + tiny frames = %v, want ErrMediaUnsupported (total composited pixel count)", err)
	}
}

func TestParseAnimatedWebPValidation(t *testing.T) {
	vp8x32x24 := makeTestAnimWebPVP8X(32, 24)
	validSub32x24 := makeTestVP8KeyframeSubchunk(32, 24)
	validANMF := makeTestANMFPayload(0, 0, 32, 24, 100, 0, validSub32x24)

	t.Run("rejects VP8 bitstream dimension mismatch against ANMF", func(t *testing.T) {
		anmf := makeTestANMFPayload(0, 0, 32, 24, 100, 0, makeTestVP8KeyframeSubchunk(4096, 4096))
		_, err := parseAnimatedWebP(buildTestWebP(
			struct {
				id      string
				payload []byte
			}{id: "VP8X", payload: vp8x32x24},
			struct {
				id      string
				payload []byte
			}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
			struct {
				id      string
				payload []byte
			}{id: "ANMF", payload: anmf},
		))
		if !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("error = %v, want ErrMediaUnsupported", err)
		}
	})

	t.Run("rejects VP8L bitstream dimension mismatch against ANMF", func(t *testing.T) {
		anmf := makeTestANMFPayload(0, 0, 32, 24, 100, 0, makeTestVP8LSubchunk(4096, 4096))
		_, err := parseAnimatedWebP(buildTestWebP(
			struct {
				id      string
				payload []byte
			}{id: "VP8X", payload: vp8x32x24},
			struct {
				id      string
				payload []byte
			}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
			struct {
				id      string
				payload []byte
			}{id: "ANMF", payload: anmf},
		))
		if !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("error = %v, want ErrMediaUnsupported", err)
		}
	})

	t.Run("rejects RIFF extent mismatch and trailing incomplete headers or missing padding", func(t *testing.T) {
		valid := buildTestWebP(
			struct {
				id      string
				payload []byte
			}{id: "VP8X", payload: vp8x32x24},
			struct {
				id      string
				payload []byte
			}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
			struct {
				id      string
				payload []byte
			}{id: "ANMF", payload: validANMF},
		)

		// Truncated declared RIFF extent.
		truncatedRIFF := append([]byte(nil), valid...)
		binary.LittleEndian.PutUint32(truncatedRIFF[4:8], uint32(len(truncatedRIFF)))
		if _, err := parseAnimatedWebP(truncatedRIFF); !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("truncated RIFF error = %v, want ErrMediaUnsupported", err)
		}

		// Extra trailing bytes outside declared RIFF size.
		trailing := append(append([]byte(nil), valid...), 0x00, 0x00)
		if _, err := parseAnimatedWebP(trailing); !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("trailing bytes error = %v, want ErrMediaUnsupported", err)
		}

		// Incomplete trailing chunk header inside RIFF.
		incompleteHdr := append(append([]byte(nil), valid...), 'J', 'U', 'N')
		binary.LittleEndian.PutUint32(incompleteHdr[4:8], uint32(len(incompleteHdr)-8))
		if _, err := parseAnimatedWebP(incompleteHdr); !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("incomplete chunk header error = %v, want ErrMediaUnsupported", err)
		}

		// Missing odd-chunk padding byte inside ANMF subchunks.
		var oddSub bytes.Buffer
		oddSub.WriteString("VP8 ")
		var sz [4]byte
		binary.LittleEndian.PutUint32(sz[:], 11) // odd length, 10-byte VP8 header + 1 byte, missing pad
		oddSub.Write(sz[:])
		oddSub.Write(makeTestVP8KeyframeSubchunk(32, 24)[8:18])
		oddSub.WriteByte(0)
		oddANMF := makeTestANMFPayload(0, 0, 32, 24, 100, 0, oddSub.Bytes())
		if _, err := parseAnimatedWebP(buildTestWebP(
			struct {
				id      string
				payload []byte
			}{id: "VP8X", payload: vp8x32x24},
			struct {
				id      string
				payload []byte
			}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
			struct {
				id      string
				payload []byte
			}{id: "ANMF", payload: oddANMF},
		)); !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("missing odd-chunk padding inside ANMF error = %v, want ErrMediaUnsupported", err)
		}
	})

	t.Run("rejects missing or out-of-order VP8X/ANIM and invalid frame subchunks", func(t *testing.T) {
		cases := []struct {
			name   string
			chunks []struct {
				id      string
				payload []byte
			}
		}{
			{
				name: "missing VP8X",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "ANMF", payload: validANMF},
				},
			},
			{
				name: "missing ANIM",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "VP8X", payload: vp8x32x24},
					{id: "ANMF", payload: validANMF},
				},
			},
			{
				name: "ANIM before VP8X",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "VP8X", payload: vp8x32x24},
					{id: "ANMF", payload: validANMF},
				},
			},
			{
				name: "duplicate ANIM",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "VP8X", payload: vp8x32x24},
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "ANMF", payload: validANMF},
				},
			},
			{
				name: "frame outside declared canvas",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "VP8X", payload: vp8x32x24},
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "ANMF", payload: makeTestANMFPayload(16, 0, 32, 24, 100, 0, validSub32x24)},
				},
			},
			{
				name: "duplicate bitstream inside ANMF",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "VP8X", payload: vp8x32x24},
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 100, 0, append(append([]byte(nil), validSub32x24...), validSub32x24...))},
				},
			},
			{
				name: "ALPH after VP8 inside ANMF",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "VP8X", payload: vp8x32x24},
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 100, 0, append(append([]byte(nil), validSub32x24...), []byte("ALPH\x02\x00\x00\x00\x00\x00")...))},
				},
			},
			{
				name: "ALPH paired with VP8L inside ANMF",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "VP8X", payload: vp8x32x24},
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 100, 0, append([]byte("ALPH\x02\x00\x00\x00\x00\x00"), makeTestVP8LSubchunk(32, 24)...))},
				},
			},
			{
				name: "unknown subchunk before bitstream inside ANMF",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "VP8X", payload: vp8x32x24},
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 100, 0, append([]byte("JUNK\x02\x00\x00\x00\xab\xcd"), validSub32x24...))},
				},
			},
			{
				name: "truncated trailing unknown subchunk inside ANMF",
				chunks: []struct {
					id      string
					payload []byte
				}{
					{id: "VP8X", payload: vp8x32x24},
					{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
					{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 100, 0, append(append([]byte(nil), validSub32x24...), []byte("JUNK\x04\x00\x00\x00\xab")...))},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := parseAnimatedWebP(buildTestWebP(tc.chunks...))
				if !errors.Is(err, ErrMediaUnsupported) {
					t.Fatalf("parseAnimatedWebP(%s) error = %v, want ErrMediaUnsupported", tc.name, err)
				}
			})
		}
	})

	t.Run("tolerates and strips unknown trailing ANMF subchunks per RFC 9649", func(t *testing.T) {
		trailingSub := append(append([]byte(nil), validSub32x24...), []byte("JUNK\x03\x00\x00\x00\x01\x02\x03\x00")...)
		parsed, err := parseAnimatedWebP(buildTestWebP(
			struct {
				id      string
				payload []byte
			}{id: "VP8X", payload: vp8x32x24},
			struct {
				id      string
				payload []byte
			}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
			struct {
				id      string
				payload []byte
			}{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 100, 0, trailingSub)},
		))
		if err != nil {
			t.Fatalf("parseAnimatedWebP() error = %v, want nil", err)
		}
		if len(parsed.frames) != 1 {
			t.Fatalf("frame count = %d, want 1", len(parsed.frames))
		}
		if bytes.Contains(parsed.frames[0].singleWebP, []byte("JUNK")) {
			t.Fatalf("expected unknown trailing ANMF subchunk to be stripped from standalone WebP")
		}
	})
}

func TestTranscodeAnimatedWebPPreservesMillisecondTiming(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}

	tmpDir := t.TempDir()
	frameSubs := [][]byte{
		extractTestWebPSubchunks(t, encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(tmpDir, "t0.webp"), "color=c=red:s=16x16:d=0.1", true)),
		extractTestWebPSubchunks(t, encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(tmpDir, "t1.webp"), "color=c=green:s=16x16:d=0.1", true)),
		extractTestWebPSubchunks(t, encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(tmpDir, "t2.webp"), "color=c=blue:s=16x16:d=0.1", true)),
		extractTestWebPSubchunks(t, encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(tmpDir, "t3.webp"), "color=c=yellow:s=16x16:d=0.1", true)),
		extractTestWebPSubchunks(t, encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(tmpDir, "t4.webp"), "color=c=magenta:s=16x16:d=0.1", true)),
	}

	for _, tc := range []struct {
		name         string
		durationsMS  []int
		wantDuration float64
	}{
		{name: "three 20ms frames", durationsMS: []int{20, 20, 20}, wantDuration: 0.060},
		{name: "variable ms frames", durationsMS: []int{20, 50, 30, 3000, 1}, wantDuration: 3.101},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunks := []struct {
				id      string
				payload []byte
			}{
				{id: "VP8X", payload: makeTestAnimWebPVP8X(16, 16)},
				{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
			}
			for i, durMS := range tc.durationsMS {
				chunks = append(chunks, struct {
					id      string
					payload []byte
				}{id: "ANMF", payload: makeTestANMFPayload(0, 0, 16, 16, durMS, 0, frameSubs[i])})
			}
			animWebP := buildTestWebP(chunks...)
			prepared, err := transcodeGIFToMP4(context.Background(), animWebP, "image/webp")
			if err != nil {
				t.Fatalf("transcodeGIFToMP4(%s): %v", tc.name, err)
			}
			outPath := filepath.Join(tmpDir, strings.ReplaceAll(tc.name, " ", "_")+".mp4")
			if err := os.WriteFile(outPath, prepared.mp4Data, 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(ffprobePath, "-v", "error", "-print_format", "json", "-show_format", "-show_packets", "-select_streams", "v:0", outPath).Output()
			if err != nil {
				t.Fatalf("ffprobe: %v", err)
			}
			var probed struct {
				Format struct {
					Duration string `json:"duration"`
				} `json:"format"`
				Packets []struct {
					DurationTime string `json:"duration_time"`
				} `json:"packets"`
			}
			if err := json.Unmarshal(out, &probed); err != nil {
				t.Fatalf("unmarshal ffprobe output: %v", err)
			}
			if len(probed.Packets) != len(tc.durationsMS) {
				t.Fatalf("packet count = %d, want %d (no extra repeated sample)", len(probed.Packets), len(tc.durationsMS))
			}
			totalDur, err := strconv.ParseFloat(probed.Format.Duration, 64)
			if err != nil {
				t.Fatalf("parse duration %q: %v", probed.Format.Duration, err)
			}
			if math.Abs(totalDur-tc.wantDuration) > 0.002 {
				t.Fatalf("format duration = %.6fs, want %.6fs", totalDur, tc.wantDuration)
			}
			for i, pkt := range probed.Packets {
				gotPktDur, err := strconv.ParseFloat(pkt.DurationTime, 64)
				if err != nil {
					t.Fatalf("parse packet[%d] duration %q: %v", i, pkt.DurationTime, err)
				}
				wantPktDur := float64(tc.durationsMS[i]) / 1000.0
				if math.Abs(gotPktDur-wantPktDur) > 0.002 {
					t.Fatalf("packet[%d] duration = %.6fs, want %.6fs", i, gotPktDur, wantPktDur)
				}
			}
		})
	}
}

func TestStreamDecodeWebPRunEnforcesMaxPixelsAndContextCancellation(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	t.Run("pre-cancelled context returns context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := streamDecodeWebPRun(ctx, ffmpegPath, []webpAnimFrame{{w: 16, h: 16, singleWebP: []byte("RIFF")}}, nil, func(int, []byte) error {
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})

	t.Run("decoder-side -max_pixels rejects oversized bitstream and preserves stderr", func(t *testing.T) {
		bigWebP := encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(t.TempDir(), "big.webp"), "color=c=red:s=128x128:d=0.1", false)
		// Bypass parseAnimatedWebP to exercise FFmpeg's -max_pixels guard directly:
		// claim 32x24 (max_pixels=4096) while feeding a real 128x128 (16384px) WebP.
		_, err := streamDecodeWebPRun(context.Background(), ffmpegPath, []webpAnimFrame{{
			w:          32,
			h:          24,
			singleWebP: bigWebP,
		}}, nil, func(int, []byte) error {
			t.Fatal("onFrame must not be called when -max_pixels rejects decode")
			return nil
		})
		if !errors.Is(err, ErrMediaUnsupported) {
			t.Fatalf("error = %v, want ErrMediaUnsupported", err)
		}
		if !strings.Contains(err.Error(), "max pixel") && !strings.Contains(err.Error(), "exit status") {
			t.Fatalf("expected decoder stderr/exit status in error, got: %v", err)
		}
	})
}

func TestTranscodeAnimatedWebPWithQuotedTMPDIRAndNoFFprobeFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH lookup on Windows does not find a symlink named ffmpeg without .exe")
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on test host")
	}

	tmpWork := t.TempDir()
	sub := extractTestWebPSubchunks(t, encodeTestSingleFrameWebP(t, ffmpegPath, filepath.Join(tmpWork, "frame.webp"), "color=c=green:s=32x24:d=0.1", true))

	animWebP := buildTestWebP(
		struct {
			id      string
			payload []byte
		}{id: "VP8X", payload: makeTestAnimWebPVP8X(32, 24)},
		struct {
			id      string
			payload []byte
		}{id: "ANIM", payload: []byte{0, 0, 0, 0, 0, 0}},
		struct {
			id      string
			payload []byte
		}{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 600, 0, sub)},
		struct {
			id      string
			payload []byte
		}{id: "ANMF", payload: makeTestANMFPayload(0, 0, 32, 24, 500, 0, sub)},
	)

	quotedTMPDIR := filepath.Join(t.TempDir(), "tmp'quote dir")
	if err := os.MkdirAll(quotedTMPDIR, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", quotedTMPDIR)

	// Expose only ffmpeg (without ffprobe) on PATH so probeMP4Metadata must use
	// the WebP fallback dimensions and duration.
	binOnlyFFmpeg := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binOnlyFFmpeg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ffmpegPath, filepath.Join(binOnlyFFmpeg, "ffmpeg")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binOnlyFFmpeg)

	prepared, err := transcodeGIFToMP4(context.Background(), animWebP, "image/webp")
	if err != nil {
		t.Fatalf("transcodeGIFToMP4(animated WebP with quoted TMPDIR, no ffprobe): %v", err)
	}
	if prepared.width != 32 || prepared.height != 24 {
		t.Fatalf("fallback dimensions = %dx%d, want 32x24", prepared.width, prepared.height)
	}
	if prepared.seconds != 1 {
		t.Fatalf("fallback seconds = %d, want 1 (1100ms rounded)", prepared.seconds)
	}
	if !bytes.Contains(prepared.mp4Data[:min(64, len(prepared.mp4Data))], []byte("ftyp")) {
		t.Fatalf("expected MP4 output bytes")
	}
}
