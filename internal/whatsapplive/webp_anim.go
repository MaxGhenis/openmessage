package whatsapplive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	maxWebPCanvasPixels       = 4096 * 4096
	maxWebPFrameCount         = 2000
	maxWebPTotalDecodedPixels = 128 * 1024 * 1024
)

var srgbToLinearLUT [256]float64

func init() {
	for i := range srgbToLinearLUT {
		u := float64(i) / 255.0
		if u <= 0.04045 {
			srgbToLinearLUT[i] = u / 12.92
		} else {
			srgbToLinearLUT[i] = math.Pow((u+0.055)/1.055, 2.4)
		}
	}
}

func linearToSRGBByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 1 {
		return 255
	}
	var s float64
	if v <= 0.0031308 {
		s = v * 12.92
	} else {
		s = 1.055*math.Pow(v, 1.0/2.4) - 0.055
	}
	n := int(math.Round(s * 255.0))
	if n < 0 {
		return 0
	}
	if n > 255 {
		return 255
	}
	return uint8(n)
}

type webpAnimFrame struct {
	x          int
	y          int
	w          int
	h          int
	durationMS int
	disposeBG  bool
	doNotBlend bool
	hasALPH    bool
	hasVP8L    bool
	singleWebP []byte
}

type parsedAnimatedWebP struct {
	canvasW int
	canvasH int
	bgColor color.NRGBA
	frames  []webpAnimFrame
}

type webpDecodeRunKey struct {
	w       int
	h       int
	hasALPH bool
	hasVP8L bool
}

func readUint24LE(b []byte) int {
	return int(b[0]) | int(b[1])<<8 | int(b[2])<<16
}

func putUint24LE(b []byte, v int) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
}

// walkWebPChunksStrict visits padded 4CC+uint32LE chunks within buf, rejecting
// incomplete headers, truncated payloads, missing padding bytes, and trailing garbage.
func walkWebPChunksStrict(buf []byte, fn func(id string, payload []byte) error) error {
	offset := 0
	for offset < len(buf) {
		if offset+8 > len(buf) {
			return fmt.Errorf("%w: truncated WebP chunk header", ErrMediaUnsupported)
		}
		chunkID := string(buf[offset : offset+4])
		chunkSize := uint64(binary.LittleEndian.Uint32(buf[offset+4 : offset+8]))
		payloadStart := uint64(offset) + 8
		paddedSize := chunkSize + (chunkSize & 1)
		if payloadStart+paddedSize > uint64(len(buf)) {
			return fmt.Errorf("%w: truncated WebP %s chunk", ErrMediaUnsupported, chunkID)
		}
		payload := buf[payloadStart : payloadStart+chunkSize]
		if err := fn(chunkID, payload); err != nil {
			return err
		}
		offset = int(payloadStart + paddedSize)
	}
	return nil
}

func parseVP8Dimensions(payload []byte) (int, int, error) {
	// RFC 6386 keyframe uncompressed data chunk header is 10 bytes.
	if len(payload) < 10 {
		return 0, 0, fmt.Errorf("%w: truncated WebP VP8 bitstream header", ErrMediaUnsupported)
	}
	if payload[0]&0x01 != 0 {
		return 0, 0, fmt.Errorf("%w: WebP VP8 frame is not a keyframe", ErrMediaUnsupported)
	}
	if payload[3] != 0x9d || payload[4] != 0x01 || payload[5] != 0x2a {
		return 0, 0, fmt.Errorf("%w: invalid WebP VP8 start code", ErrMediaUnsupported)
	}
	w := int(binary.LittleEndian.Uint16(payload[6:8]) & 0x3fff)
	h := int(binary.LittleEndian.Uint16(payload[8:10]) & 0x3fff)
	if w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("%w: invalid WebP VP8 dimensions %dx%d", ErrMediaUnsupported, w, h)
	}
	return w, h, nil
}

func parseVP8LDimensions(payload []byte) (int, int, error) {
	// RFC 9649 §4.1 lossless header is 5 bytes starting with 0x2f.
	if len(payload) < 5 {
		return 0, 0, fmt.Errorf("%w: truncated WebP VP8L bitstream header", ErrMediaUnsupported)
	}
	if payload[0] != 0x2f {
		return 0, 0, fmt.Errorf("%w: invalid WebP VP8L signature", ErrMediaUnsupported)
	}
	bits := binary.LittleEndian.Uint32(payload[1:5])
	if (bits>>29)&0x07 != 0 {
		return 0, 0, fmt.Errorf("%w: unsupported WebP VP8L version", ErrMediaUnsupported)
	}
	w := 1 + int(bits&0x3fff)
	h := 1 + int((bits>>14)&0x3fff)
	return w, h, nil
}

func parseWebPFrameSubchunks(subchunks []byte) (alphPayload []byte, bitstreamID string, bitstreamPayload []byte, bitW, bitH int, err error) {
	err = walkWebPChunksStrict(subchunks, func(cid string, payload []byte) error {
		switch cid {
		case "ALPH":
			if bitstreamID != "" {
				return fmt.Errorf("%w: WebP ANMF ALPH chunk must precede image bitstream", ErrMediaUnsupported)
			}
			if alphPayload != nil {
				return fmt.Errorf("%w: WebP ANMF frame has duplicate ALPH chunks", ErrMediaUnsupported)
			}
			if len(payload) < 1 {
				return fmt.Errorf("%w: malformed WebP ANMF ALPH chunk", ErrMediaUnsupported)
			}
			alphPayload = payload
		case "VP8 ":
			if bitstreamID != "" {
				return fmt.Errorf("%w: WebP ANMF frame has multiple bitstreams", ErrMediaUnsupported)
			}
			w, h, dimErr := parseVP8Dimensions(payload)
			if dimErr != nil {
				return dimErr
			}
			bitstreamID = cid
			bitstreamPayload = payload
			bitW, bitH = w, h
		case "VP8L":
			if alphPayload != nil {
				return fmt.Errorf("%w: WebP ANMF frame combines ALPH with VP8L", ErrMediaUnsupported)
			}
			if bitstreamID != "" {
				return fmt.Errorf("%w: WebP ANMF frame has multiple bitstreams", ErrMediaUnsupported)
			}
			w, h, dimErr := parseVP8LDimensions(payload)
			if dimErr != nil {
				return dimErr
			}
			bitstreamID = cid
			bitstreamPayload = payload
			bitW, bitH = w, h
		default:
			if bitstreamID == "" {
				return fmt.Errorf("%w: unexpected WebP ANMF subchunk %q before bitstream", ErrMediaUnsupported, cid)
			}
			// RFC 9649 §2.7.1.6 permits unknown trailing subchunks after the frame bitstream;
			// chunk boundaries are still validated above and buildStandaloneWebP omits them.
		}
		return nil
	})
	if err != nil {
		return nil, "", nil, 0, 0, err
	}
	if bitstreamID == "" {
		return nil, "", nil, 0, 0, fmt.Errorf("%w: WebP ANMF frame lacks VP8/VP8L bitstream", ErrMediaUnsupported)
	}
	return alphPayload, bitstreamID, bitstreamPayload, bitW, bitH, nil
}

func parseAnimatedWebP(data []byte) (parsedAnimatedWebP, error) {
	if !isWebPBytes(data) {
		return parsedAnimatedWebP{}, fmt.Errorf("%w: invalid WebP header", ErrMediaUnsupported)
	}
	riffSize := binary.LittleEndian.Uint32(data[4:8])
	if riffSize < 4 || uint64(8)+uint64(riffSize) > uint64(len(data)) {
		return parsedAnimatedWebP{}, fmt.Errorf("%w: truncated WebP RIFF container", ErrMediaUnsupported)
	}
	if uint64(8)+uint64(riffSize) != uint64(len(data)) {
		return parsedAnimatedWebP{}, fmt.Errorf("%w: WebP container length mismatches declared RIFF size", ErrMediaUnsupported)
	}

	var parsed parsedAnimatedWebP
	var totalDecodedPixels uint64
	var chunkIndex int
	var sawVP8X, sawANIM bool

	err := walkWebPChunksStrict(data[12:8+int(riffSize)], func(chunkID string, payload []byte) error {
		defer func() { chunkIndex++ }()

		switch chunkID {
		case "VP8X":
			if chunkIndex != 0 || sawVP8X {
				return fmt.Errorf("%w: WebP VP8X chunk must appear once as the first chunk", ErrMediaUnsupported)
			}
			if len(payload) != 10 {
				return fmt.Errorf("%w: malformed WebP VP8X chunk", ErrMediaUnsupported)
			}
			if payload[0]&0x02 == 0 {
				return fmt.Errorf("%w: WebP VP8X missing animation flag", ErrMediaUnsupported)
			}
			parsed.canvasW = 1 + readUint24LE(payload[4:7])
			parsed.canvasH = 1 + readUint24LE(payload[7:10])
			canvasPixels := uint64(parsed.canvasW) * uint64(parsed.canvasH)
			if parsed.canvasW <= 0 || parsed.canvasH <= 0 || canvasPixels > maxWebPCanvasPixels {
				return fmt.Errorf("%w: animated WebP canvas %dx%d exceeds bounds", ErrMediaUnsupported, parsed.canvasW, parsed.canvasH)
			}
			sawVP8X = true
		case "ANIM":
			if !sawVP8X || sawANIM || len(parsed.frames) > 0 {
				return fmt.Errorf("%w: WebP ANIM chunk out of order or duplicated", ErrMediaUnsupported)
			}
			if len(payload) != 6 {
				return fmt.Errorf("%w: malformed WebP ANIM chunk", ErrMediaUnsupported)
			}
			// ANIM stores [Blue, Green, Red, Alpha] per RFC 9649.
			parsed.bgColor = color.NRGBA{R: payload[2], G: payload[1], B: payload[0], A: payload[3]}
			sawANIM = true
		case "ANMF":
			if !sawVP8X || !sawANIM {
				return fmt.Errorf("%w: WebP ANMF chunk precedes VP8X/ANIM", ErrMediaUnsupported)
			}
			if len(payload) < 16 {
				return fmt.Errorf("%w: malformed WebP ANMF chunk", ErrMediaUnsupported)
			}
			if len(parsed.frames) >= maxWebPFrameCount {
				return fmt.Errorf("%w: animated WebP exceeds %d frames", ErrMediaUnsupported, maxWebPFrameCount)
			}
			fx := 2 * readUint24LE(payload[0:3])
			fy := 2 * readUint24LE(payload[3:6])
			fw := 1 + readUint24LE(payload[6:9])
			fh := 1 + readUint24LE(payload[9:12])
			framePixels := uint64(fw) * uint64(fh)
			if fw <= 0 || fh <= 0 || framePixels > maxWebPCanvasPixels {
				return fmt.Errorf("%w: animated WebP frame %dx%d exceeds bounds", ErrMediaUnsupported, fw, fh)
			}
			if fx < 0 || fy < 0 || fx+fw > parsed.canvasW || fy+fh > parsed.canvasH {
				return fmt.Errorf("%w: animated WebP frame %dx%d+%d+%d exceeds canvas %dx%d", ErrMediaUnsupported, fw, fh, fx, fy, parsed.canvasW, parsed.canvasH)
			}

			alphPayload, bitstreamID, bitstreamPayload, bitW, bitH, subErr := parseWebPFrameSubchunks(payload[16:])
			if subErr != nil {
				return subErr
			}
			if bitW != fw || bitH != fh {
				return fmt.Errorf("%w: WebP ANMF frame %dx%d mismatches %s bitstream %dx%d", ErrMediaUnsupported, fw, fh, bitstreamID, bitW, bitH)
			}

			totalDecodedPixels += uint64(bitW) * uint64(bitH)
			if totalDecodedPixels > maxWebPTotalDecodedPixels {
				return fmt.Errorf("%w: animated WebP total decoded pixel count exceeds %d", ErrMediaUnsupported, maxWebPTotalDecodedPixels)
			}

			dur := readUint24LE(payload[12:15])
			if dur <= 0 {
				dur = 100
			}
			flags := payload[15]
			parsed.frames = append(parsed.frames, webpAnimFrame{
				x:          fx,
				y:          fy,
				w:          fw,
				h:          fh,
				durationMS: dur,
				disposeBG:  flags&0x01 != 0,
				doNotBlend: flags&0x02 != 0,
				hasALPH:    alphPayload != nil,
				hasVP8L:    bitstreamID == "VP8L",
				singleWebP: buildStandaloneWebP(fw, fh, alphPayload, bitstreamID, bitstreamPayload),
			})
		case "VP8 ", "VP8L", "ALPH":
			return fmt.Errorf("%w: unexpected top-level %s chunk in animated WebP", ErrMediaUnsupported, chunkID)
		default:
			if !sawVP8X {
				return fmt.Errorf("%w: WebP VP8X chunk must be first", ErrMediaUnsupported)
			}
		}
		return nil
	})
	if err != nil {
		return parsedAnimatedWebP{}, err
	}
	if !sawVP8X || !sawANIM {
		return parsedAnimatedWebP{}, fmt.Errorf("%w: animated WebP missing VP8X or ANIM chunk", ErrMediaUnsupported)
	}
	if len(parsed.frames) == 0 {
		return parsedAnimatedWebP{}, fmt.Errorf("%w: animated WebP contains no ANMF frames", ErrMediaUnsupported)
	}
	canvasPixels := uint64(parsed.canvasW) * uint64(parsed.canvasH)
	if uint64(len(parsed.frames)) > maxWebPTotalDecodedPixels/canvasPixels {
		return parsedAnimatedWebP{}, fmt.Errorf("%w: animated WebP total composited pixel count exceeds %d", ErrMediaUnsupported, maxWebPTotalDecodedPixels)
	}
	return parsed, nil
}

func appendRIFFChunk(dst *bytes.Buffer, id string, payload []byte) {
	dst.WriteString(id)
	var sizeBuf [4]byte
	binary.LittleEndian.PutUint32(sizeBuf[:], uint32(len(payload)))
	dst.Write(sizeBuf[:])
	dst.Write(payload)
	if len(payload)%2 == 1 {
		dst.WriteByte(0)
	}
}

func buildStandaloneWebP(w, h int, alphPayload []byte, bitstreamID string, bitstreamPayload []byte) []byte {
	var body bytes.Buffer
	body.WriteString("WEBP")
	if alphPayload != nil {
		var vp8x [10]byte
		vp8x[0] = 0x10 // Alpha bit
		putUint24LE(vp8x[4:7], w-1)
		putUint24LE(vp8x[7:10], h-1)
		appendRIFFChunk(&body, "VP8X", vp8x[:])
		appendRIFFChunk(&body, "ALPH", alphPayload)
	}
	appendRIFFChunk(&body, bitstreamID, bitstreamPayload)

	var out bytes.Buffer
	out.Grow(8 + body.Len())
	out.WriteString("RIFF")
	var riffSize [4]byte
	binary.LittleEndian.PutUint32(riffSize[:], uint32(body.Len()))
	out.Write(riffSize[:])
	out.Write(body.Bytes())
	return out.Bytes()
}

func maxDecoderPixelsForFrame(w, h int) uint64 {
	// FFmpeg's decoder aligns coded buffer dimensions up to 64-pixel SIMD tiles.
	alignedW := uint64(((w + 63) / 64) * 64)
	alignedH := uint64(((h + 63) / 64) * 64)
	return alignedW * alignedH
}

// streamDecodeWebPRun decodes a run of standalone WebPs sharing (w, h, alpha,
// codec) via ffmpeg's webp_pipe because ffmpeg cannot demux ANIM containers and
// rescales dimension changes inside one pipe.
func streamDecodeWebPRun(
	ctx context.Context,
	ffmpegPath string,
	runFrames []webpAnimFrame,
	reuseBuf []byte,
	onFrame func(localIdx int, rgba []byte) error,
) ([]byte, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return reuseBuf, ctxErr
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	maxRunPixels := maxDecoderPixelsForFrame(runFrames[0].w, runFrames[0].h)
	cmd := exec.CommandContext(runCtx, ffmpegPath,
		"-y", "-v", "error",
		"-max_pixels", strconv.FormatUint(maxRunPixels, 10),
		"-f", "webp_pipe", "-i", "pipe:0",
		"-pix_fmt", "rgba", "-c:v", "pam", "-f", "rawvideo", "pipe:1",
	)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reuseBuf, ctxErr
		}
		return reuseBuf, fmt.Errorf("create WebP decoder stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reuseBuf, ctxErr
		}
		return reuseBuf, fmt.Errorf("create WebP decoder stdout pipe: %w", err)
	}
	var stderr boundedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reuseBuf, ctxErr
		}
		return reuseBuf, fmt.Errorf("%w: start WebP decoder: %v", ErrMediaUnsupported, err)
	}

	writeDone := make(chan error, 1)
	go func() {
		var writeErr error
		for _, frame := range runFrames {
			if _, err := stdinPipe.Write(frame.singleWebP); err != nil {
				writeErr = err
				break
			}
		}
		if closeErr := stdinPipe.Close(); writeErr == nil {
			writeErr = closeErr
		}
		writeDone <- writeErr
	}()

	br := bufio.NewReaderSize(stdoutPipe, 64*1024)
	var readErr error
	var onFrameFailed bool
	for i, frame := range runFrames {
		var rgba []byte
		rgba, reuseBuf, readErr = readNextPAMRGBAFrame(br, frame.w, frame.h, reuseBuf)
		if readErr != nil {
			break
		}
		if err := onFrame(i, rgba); err != nil {
			readErr = err
			onFrameFailed = true
			break
		}
	}
	if readErr != nil {
		if onFrameFailed {
			cancelRun()
			_ = stdoutPipe.Close()
			<-writeDone
			_ = cmd.Wait()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return reuseBuf, ctxErr
			}
			return reuseBuf, readErr
		}
		// Give an already-failing decoder a brief window to exit cleanly so we preserve
		// its real exit code and stderr before forcing cancellation on a hung child.
		killTimer := time.AfterFunc(250*time.Millisecond, cancelRun)
		<-writeDone
		waitErr := cmd.Wait()
		killTimer.Stop()
		_ = stdoutPipe.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reuseBuf, ctxErr
		}
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			detail = ": " + detail
		}
		if waitErr != nil {
			return reuseBuf, fmt.Errorf("%w: decode animated WebP frames: %v%s (%v)", ErrMediaUnsupported, waitErr, detail, readErr)
		}
		if detail != "" {
			return reuseBuf, fmt.Errorf("%w: %v%s", ErrMediaUnsupported, readErr, detail)
		}
		return reuseBuf, readErr
	}

	var extraByte [1]byte
	extraN, extraErr := br.Read(extraByte[:])
	_ = stdoutPipe.Close()
	writeErr := <-writeDone
	waitErr := cmd.Wait()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return reuseBuf, ctxErr
	}
	if waitErr != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			detail = ": " + detail
		}
		return reuseBuf, fmt.Errorf("%w: decode animated WebP frames: %v%s", ErrMediaUnsupported, waitErr, detail)
	}
	if writeErr != nil {
		return reuseBuf, fmt.Errorf("%w: feed animated WebP frames: %v", ErrMediaUnsupported, writeErr)
	}
	if extraN > 0 || (extraErr != nil && !errors.Is(extraErr, io.EOF)) {
		return reuseBuf, fmt.Errorf("%w: unexpected trailing data from WebP decoder", ErrMediaUnsupported)
	}
	return reuseBuf, nil
}

func readNextPAMRGBAFrame(br *bufio.Reader, wantW, wantH int, reuseBuf []byte) ([]byte, []byte, error) {
	var hdrLines []string
	var sawP7 bool
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, reuseBuf, fmt.Errorf("%w: WebP decoder returned fewer frames than expected", ErrMediaUnsupported)
			}
			return nil, reuseBuf, fmt.Errorf("%w: read WebP PAM header: %v", ErrMediaUnsupported, err)
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "ENDHDR" {
			break
		}
		if !sawP7 {
			if trimmed != "P7" {
				return nil, reuseBuf, fmt.Errorf("%w: unexpected WebP PAM magic %q", ErrMediaUnsupported, trimmed)
			}
			sawP7 = true
			continue
		}
		hdrLines = append(hdrLines, trimmed)
		if len(hdrLines) > 16 {
			return nil, reuseBuf, fmt.Errorf("%w: oversized WebP PAM header", ErrMediaUnsupported)
		}
	}
	var w, h, depth int
	for _, line := range hdrLines {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "WIDTH":
			w, _ = strconv.Atoi(fields[1])
		case "HEIGHT":
			h, _ = strconv.Atoi(fields[1])
		case "DEPTH":
			depth, _ = strconv.Atoi(fields[1])
		}
	}
	if w != wantW || h != wantH || (depth != 4 && depth != 3) {
		return nil, reuseBuf, fmt.Errorf("%w: unexpected decoded WebP frame %dx%d depth %d (want %dx%d)", ErrMediaUnsupported, w, h, depth, wantW, wantH)
	}

	pixLen := w * h * depth
	rgbaLen := w * h * 4
	if cap(reuseBuf) < rgbaLen {
		reuseBuf = make([]byte, rgbaLen)
	}
	buf := reuseBuf[:rgbaLen]
	if _, err := io.ReadFull(br, buf[:pixLen]); err != nil {
		return nil, reuseBuf, fmt.Errorf("%w: truncated decoded WebP frame payload: %v", ErrMediaUnsupported, err)
	}
	if depth == 3 {
		for p, q := pixLen-3, rgbaLen-4; p >= 0; p, q = p-3, q-4 {
			buf[q], buf[q+1], buf[q+2], buf[q+3] = buf[p], buf[p+1], buf[p+2], 255
		}
	}
	return buf, reuseBuf, nil
}

func compositeNRGBAOver(dst *image.NRGBA, dstRect image.Rectangle, src []byte, srcW, srcH int) {
	clipped := dstRect.Intersect(dst.Bounds())
	if clipped.Empty() {
		return
	}
	for y := clipped.Min.Y; y < clipped.Max.Y; y++ {
		sy := y - dstRect.Min.Y
		if sy < 0 || sy >= srcH {
			continue
		}
		dstOff := (y-dst.Rect.Min.Y)*dst.Stride + (clipped.Min.X-dst.Rect.Min.X)*4
		srcOff := (sy*srcW + (clipped.Min.X - dstRect.Min.X)) * 4
		for x := clipped.Min.X; x < clipped.Max.X; x++ {
			sa := src[srcOff+3]
			switch sa {
			case 0:
			case 255:
				copy(dst.Pix[dstOff:dstOff+4], src[srcOff:srcOff+4])
			default:
				da := dst.Pix[dstOff+3]
				if da == 0 {
					copy(dst.Pix[dstOff:dstOff+4], src[srcOff:srcOff+4])
				} else {
					saF := float64(sa) / 255.0
					daF := float64(da) / 255.0
					invSA := 1.0 - saF
					outA := saF + daF*invSA
					invOutA := 1.0 / outA
					dst.Pix[dstOff] = linearToSRGBByte((srgbToLinearLUT[src[srcOff]]*saF + srgbToLinearLUT[dst.Pix[dstOff]]*daF*invSA) * invOutA)
					dst.Pix[dstOff+1] = linearToSRGBByte((srgbToLinearLUT[src[srcOff+1]]*saF + srgbToLinearLUT[dst.Pix[dstOff+1]]*daF*invSA) * invOutA)
					dst.Pix[dstOff+2] = linearToSRGBByte((srgbToLinearLUT[src[srcOff+2]]*saF + srgbToLinearLUT[dst.Pix[dstOff+2]]*daF*invSA) * invOutA)
					outAByte := int(math.Round(outA * 255.0))
					if outAByte > 255 {
						outAByte = 255
					}
					dst.Pix[dstOff+3] = uint8(outAByte)
				}
			}
			dstOff += 4
			srcOff += 4
		}
	}
}

func ebmlVINTLen(v uint64) int {
	for width := 1; width <= 8; width++ {
		limit := (uint64(1) << (7 * width)) - 1
		if width == 8 {
			limit = (uint64(1) << 56) - 1
		}
		if v < limit {
			return width
		}
	}
	return 8
}

func appendEBMLVINT(dst []byte, v uint64) []byte {
	width := ebmlVINTLen(v)
	start := len(dst)
	dst = append(dst, make([]byte, width)...)
	for i := width - 1; i >= 0; i-- {
		dst[start+i] = byte(v)
		v >>= 8
	}
	dst[start] |= byte(1 << (8 - width))
	return dst
}

func appendEBMLUintBytes(dst []byte, v uint64) []byte {
	if v == 0 {
		return append(dst, 0)
	}
	var tmp [8]byte
	i := len(tmp)
	for v > 0 {
		i--
		tmp[i] = byte(v)
		v >>= 8
	}
	return append(dst, tmp[i:]...)
}

func appendEBMLElem(dst []byte, id []byte, body []byte) []byte {
	dst = append(dst, id...)
	dst = appendEBMLVINT(dst, uint64(len(body)))
	return append(dst, body...)
}

func appendEBMLUintElem(dst []byte, id []byte, v uint64) []byte {
	var val [8]byte
	valBytes := appendEBMLUintBytes(val[:0], v)
	return appendEBMLElem(dst, id, valBytes)
}

func buildMatroskaRGBAHeader(w, h int) []byte {
	var ebmlBody []byte
	ebmlBody = appendEBMLUintElem(ebmlBody, []byte{0x42, 0x86}, 1)
	ebmlBody = appendEBMLUintElem(ebmlBody, []byte{0x42, 0xf7}, 1)
	ebmlBody = appendEBMLUintElem(ebmlBody, []byte{0x42, 0xf2}, 4)
	ebmlBody = appendEBMLUintElem(ebmlBody, []byte{0x42, 0xf3}, 8)
	ebmlBody = appendEBMLElem(ebmlBody, []byte{0x42, 0x82}, []byte("matroska"))
	ebmlBody = appendEBMLUintElem(ebmlBody, []byte{0x42, 0x87}, 4)
	ebmlBody = appendEBMLUintElem(ebmlBody, []byte{0x42, 0x85}, 2)

	// TimecodeScale = 1,000,000 ns -> 1ms ticks.
	infoBody := appendEBMLUintElem(nil, []byte{0x2a, 0xd7, 0xb1}, 1_000_000)

	var videoBody []byte
	videoBody = appendEBMLUintElem(videoBody, []byte{0xb0}, uint64(w))
	videoBody = appendEBMLUintElem(videoBody, []byte{0xba}, uint64(h))
	videoBody = appendEBMLElem(videoBody, []byte{0x2e, 0xb5, 0x24}, []byte("RGBA"))

	var trackEntry []byte
	trackEntry = appendEBMLUintElem(trackEntry, []byte{0xd7}, 1)
	trackEntry = appendEBMLUintElem(trackEntry, []byte{0x73, 0xc5}, 1)
	trackEntry = appendEBMLUintElem(trackEntry, []byte{0x83}, 1)
	trackEntry = appendEBMLElem(trackEntry, []byte{0x86}, []byte("V_UNCOMPRESSED"))
	trackEntry = appendEBMLElem(trackEntry, []byte{0xe0}, videoBody)
	tracksBody := appendEBMLElem(nil, []byte{0xae}, trackEntry)

	var out []byte
	out = appendEBMLElem(out, []byte{0x1a, 0x45, 0xdf, 0xa3}, ebmlBody)
	// Segment with unknown size (0x01ffffffffffffff).
	out = append(out, 0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	out = appendEBMLElem(out, []byte{0x15, 0x49, 0xa9, 0x66}, infoBody)
	out = appendEBMLElem(out, []byte{0x16, 0x54, 0xae, 0x6b}, tracksBody)
	return out
}

func writeMatroskaRGBAFrame(w io.Writer, hdrBuf *[]byte, ptsMS, durMS uint64, rgba []byte) error {
	var tcScratch [8]byte
	tcBytes := appendEBMLUintBytes(tcScratch[:0], ptsMS)
	var durScratch [8]byte
	durBytes := appendEBMLUintBytes(durScratch[:0], durMS)

	durElemLen := 1 + ebmlVINTLen(uint64(len(durBytes))) + len(durBytes)
	blockPayloadLen := 4 + len(rgba)
	blockElemHdrLen := 1 + ebmlVINTLen(uint64(blockPayloadLen))
	blockGroupPayloadLen := blockElemHdrLen + blockPayloadLen + durElemLen
	blockGroupHdrLen := 1 + ebmlVINTLen(uint64(blockGroupPayloadLen))
	tcElemLen := 1 + ebmlVINTLen(uint64(len(tcBytes))) + len(tcBytes)
	clusterPayloadLen := tcElemLen + blockGroupHdrLen + blockGroupPayloadLen

	hdr := (*hdrBuf)[:0]
	hdr = append(hdr, 0x1f, 0x43, 0xb6, 0x75)
	hdr = appendEBMLVINT(hdr, uint64(clusterPayloadLen))
	hdr = appendEBMLElem(hdr, []byte{0xe7}, tcBytes)
	hdr = append(hdr, 0xa0)
	hdr = appendEBMLVINT(hdr, uint64(blockGroupPayloadLen))
	hdr = append(hdr, 0xa1)
	hdr = appendEBMLVINT(hdr, uint64(blockPayloadLen))
	hdr = append(hdr, 0x81, 0x00, 0x00, 0x00) // track 1, relTime 0, flags 0
	*hdrBuf = hdr

	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if _, err := w.Write(rgba); err != nil {
		return err
	}
	tail := (*hdrBuf)[:0]
	tail = appendEBMLElem(tail, []byte{0x9b}, durBytes)
	*hdrBuf = tail
	_, err := w.Write(tail)
	return err
}

func transcodeAnimatedWebPToMP4(ctx context.Context, ffmpegPath string, data []byte, _, outputPath, thumbPath string) (fallbackW, fallbackH, fallbackSec uint32, err error) {
	parsed, err := parseAnimatedWebP(data)
	if err != nil {
		return 0, 0, 0, err
	}
	fallbackW = uint32(((parsed.canvasW + 1) / 2) * 2)
	fallbackH = uint32(((parsed.canvasH + 1) / 2) * 2)
	var totalMS uint64
	for _, f := range parsed.frames {
		totalMS += uint64(f.durationMS)
	}
	fallbackSec = roundedVideoSeconds(float64(totalMS) / 1000.0)

	encCtx, encCancel := context.WithCancel(ctx)
	defer encCancel()

	encArgs := whatsAppMP4EncodeArgs(
		[]string{"-f", "matroska", "-i", "pipe:0"},
		"settb=1/1000,",
		[]string{"-fps_mode", "vfr", "-enc_time_base", "1/1000", "-video_track_timescale", "1000", "-bf", "0"},
		outputPath,
		thumbPath,
	)
	encCmd := exec.CommandContext(encCtx, ffmpegPath, encArgs...)
	encStdin, err := encCmd.StdinPipe()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, 0, ctxErr
		}
		return 0, 0, 0, fmt.Errorf("create WebP encoder stdin pipe: %w", err)
	}
	var encStderr boundedBuffer
	encCmd.Stderr = &encStderr
	if err := encCmd.Start(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, 0, ctxErr
		}
		return 0, 0, 0, fmt.Errorf("%w: start WebP MP4 encoder: %v", ErrMediaUnsupported, err)
	}
	encDone := make(chan error, 1)
	go func() {
		encDone <- encCmd.Wait()
	}()

	bw := bufio.NewWriterSize(encStdin, 64*1024)
	var encWriteErr error
	if _, err := bw.Write(buildMatroskaRGBAHeader(parsed.canvasW, parsed.canvasH)); err != nil {
		encWriteErr = err
	}

	canvasRect := image.Rect(0, 0, parsed.canvasW, parsed.canvasH)
	canvas := image.NewNRGBA(canvasRect)
	bgUniform := image.NewUniform(parsed.bgColor)
	draw.Draw(canvas, canvasRect, bgUniform, image.Point{}, draw.Src)

	var reuseBuf []byte
	var mkvScratch []byte
	var ptsMS uint64

	if encWriteErr == nil {
		for start := 0; start < len(parsed.frames); {
			first := parsed.frames[start]
			runKey := webpDecodeRunKey{w: first.w, h: first.h, hasALPH: first.hasALPH, hasVP8L: first.hasVP8L}
			end := start + 1
			for end < len(parsed.frames) {
				f := parsed.frames[end]
				if (webpDecodeRunKey{w: f.w, h: f.h, hasALPH: f.hasALPH, hasVP8L: f.hasVP8L}) != runKey {
					break
				}
				end++
			}
			reuseBuf, err = streamDecodeWebPRun(ctx, ffmpegPath, parsed.frames[start:end], reuseBuf, func(localIdx int, rgba []byte) error {
				frame := parsed.frames[start+localIdx]
				frameBounds := image.Rect(frame.x, frame.y, frame.x+frame.w, frame.y+frame.h)
				if frame.doNotBlend {
					src := &image.NRGBA{Pix: rgba, Stride: frame.w * 4, Rect: image.Rect(0, 0, frame.w, frame.h)}
					draw.Draw(canvas, frameBounds, src, image.Point{}, draw.Src)
				} else {
					compositeNRGBAOver(canvas, frameBounds, rgba, frame.w, frame.h)
				}
				if wErr := writeMatroskaRGBAFrame(bw, &mkvScratch, ptsMS, uint64(frame.durationMS), canvas.Pix); wErr != nil {
					encWriteErr = wErr
					return wErr
				}
				ptsMS += uint64(frame.durationMS)
				if frame.disposeBG {
					draw.Draw(canvas, frameBounds, bgUniform, image.Point{}, draw.Src)
				}
				return nil
			})
			if err != nil {
				break
			}
			start = end
		}
	}

	if err != nil || encWriteErr != nil {
		_ = encStdin.Close()
		if encWriteErr != nil {
			encWaitErr := <-encDone
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, 0, 0, ctxErr
			}
			if encWaitErr != nil {
				detail := strings.TrimSpace(encStderr.String())
				if detail != "" {
					detail = ": " + detail
				}
				return 0, 0, 0, fmt.Errorf("%w: encode animated WebP to WhatsApp MP4: %v%s", ErrMediaUnsupported, encWaitErr, detail)
			}
			return 0, 0, 0, fmt.Errorf("%w: write animated WebP frames to encoder: %v", ErrMediaUnsupported, encWriteErr)
		}
		encCancel()
		<-encDone
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, 0, ctxErr
		}
		return 0, 0, 0, err
	}

	if flushErr := bw.Flush(); flushErr != nil {
		encWriteErr = flushErr
	}
	if closeErr := encStdin.Close(); encWriteErr == nil && closeErr != nil {
		encWriteErr = closeErr
	}
	encWaitErr := <-encDone
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, 0, 0, ctxErr
	}
	if encWaitErr != nil {
		detail := strings.TrimSpace(encStderr.String())
		if detail != "" {
			detail = ": " + detail
		}
		return 0, 0, 0, fmt.Errorf("%w: encode animated WebP to WhatsApp MP4: %v%s", ErrMediaUnsupported, encWaitErr, detail)
	}
	if encWriteErr != nil {
		return 0, 0, 0, fmt.Errorf("%w: finish animated WebP stream: %v", ErrMediaUnsupported, encWriteErr)
	}
	return fallbackW, fallbackH, fallbackSec, nil
}
