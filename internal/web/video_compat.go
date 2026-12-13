package web

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/storage/blob"
)

const (
	mediaWriteChunkSize       = 1 << 20
	spoolCopyChunkSize        = 256 << 10
	defaultMinSpoolFreeBytes  = 256 << 20
)

var (
	mediaWriteIdleTimeout    = 30 * time.Second
	spoolAvailableBytesFn    = spoolAvailableBytes
	minSpoolFreeBytes        int64 = defaultMinSpoolFreeBytes
	beforeLegacyRefServeHook func()
)

type writeDeadlineResponseWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

func wrapWriteDeadlineResponseWriter(w http.ResponseWriter, timeout time.Duration) (http.ResponseWriter, func()) {
	if w == nil || timeout <= 0 {
		return w, func() {}
	}
	rc := http.NewResponseController(w)
	dw := &writeDeadlineResponseWriter{
		ResponseWriter: w,
		rc:             rc,
		timeout:        timeout,
	}
	return dw, func() {
		_ = rc.SetWriteDeadline(time.Time{})
	}
}

func (w *writeDeadlineResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *writeDeadlineResponseWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > mediaWriteChunkSize {
			chunk = chunk[:mediaWriteChunkSize]
		}
		_ = w.rc.SetWriteDeadline(time.Now().Add(w.timeout))
		n, err := w.ResponseWriter.Write(chunk)
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

func compatPassthroughCacheControl(transientFallback bool) string {
	if transientFallback {
		return "no-store"
	}
	return "private, max-age=86400"
}

func writeCompatBufferedMediaResponse(
	w http.ResponseWriter,
	r *http.Request,
	compatCache *media.VideoCompatCache,
	data []byte,
	filename, declaredMIME string,
) {
	writeCompatBufferedMediaResponseWithCacheControl(w, r, compatCache, "private, max-age=86400", data, filename, declaredMIME)
}

func writeCompatBufferedMediaResponseWithCacheControl(
	w http.ResponseWriter,
	r *http.Request,
	compatCache *media.VideoCompatCache,
	cacheControl string,
	data []byte,
	filename, declaredMIME string,
) {
	if compatCache != nil && len(data) > 0 {
		ctx := context.Background()
		if r != nil {
			ctx = r.Context()
		}
		releaseResp, err := compatCache.AcquireBufferedResponse(ctx)
		if err != nil {
			writeVideoCompatError(w, err)
			return
		}
		defer releaseResp()
	}
	dw, clearDeadline := wrapWriteDeadlineResponseWriter(w, mediaWriteIdleTimeout)
	defer clearDeadline()
	writeMediaResponseWithCacheControl(dw, r, cacheControl, data, filename, declaredMIME)
}

type legacyMediaHTTPStatusError struct {
	status int
	msg    string
}

func (e *legacyMediaHTTPStatusError) Error() string {
	return e.msg
}

var errLegacyAutoOversizePassthrough = errors.New("legacy media exceeds compat transcode cap")

type legacyMediaFetchResult struct {
	data           []byte
	oversizeStream io.ReadCloser
	mimeType       string
}

func videoCompatModeFromRequest(r *http.Request) media.VideoCompatMode {
	if r == nil || r.URL == nil {
		return media.VideoCompatNone
	}
	return media.ParseVideoCompatMode(r.URL.Query().Get("compat"))
}

func replaceFilenameExtensionWithMP4(filename string) string {
	trimmed := strings.TrimSpace(filename)
	if trimmed == "" || trimmed == "attachment" {
		return trimmed
	}
	ext := filepath.Ext(trimmed)
	if strings.EqualFold(ext, ".mp4") {
		return trimmed
	}
	if ext != "" {
		if stem := strings.TrimSuffix(trimmed, ext); stem != "" {
			return stem + ".mp4"
		}
	}
	return trimmed + ".mp4"
}

func writeCompatPinnedFile(
	w http.ResponseWriter,
	r *http.Request,
	cacheControl string,
	filename string,
	res media.VideoCompatResult,
) {
	defer res.File.Close()
	mimeType := res.MIME
	if mimeType == "" {
		mimeType = "video/mp4"
	}
	if !res.Passthrough && media.NormalizeMIME(mimeType) == "video/mp4" {
		filename = replaceFilenameExtensionWithMP4(filename)
	}
	disposition, filename := resolveDownloadDisposition(r, mimeType, media.DispositionInline, filename)
	setMediaSecurityHeaders(w, cacheControl, mimeType, disposition, filename)
	setBlobValidators(w, res.ETag)
	serveMediaReadSeeker(w, r, res.File, res.Size)
}

func cacheLegacyOrigPassthrough(
	compatCache *media.VideoCompatCache,
	refKey string,
	compatMode media.VideoCompatMode,
	declaredMIME string,
	data []byte,
) (sourceHash, resolvedMIME string, pinned *media.PinnedMediaFile, ok bool) {
	if compatCache == nil || compatMode != media.VideoCompatAuto ||
		int64(len(data)) <= 0 || int64(len(data)) > compatCache.MaxCacheBytes() {
		return "", "", nil, false
	}
	sniffN := min(len(data), 512)
	resolvedMIME, disposition := media.ResolveServing(declaredMIME, data[:sniffN])
	if disposition != media.DispositionInline || !strings.HasPrefix(resolvedMIME, "video/") {
		return "", "", nil, false
	}
	sourceHash = media.HashBytesSHA256(data)
	pinned, storeErr := compatCache.StoreLegacyRawPinned(sourceHash, data)
	if storeErr != nil {
		return "", "", nil, false
	}
	compatCache.StoreLegacyRef(refKey, compatMode, sourceHash, resolvedMIME, true)
	return sourceHash, resolvedMIME, pinned, true
}

func writeVideoCompatError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, media.ErrVideoTranscoderUnavailable):
		httpError(w, err.Error(), http.StatusNotImplemented)
	case errors.Is(err, media.ErrNoVideoStream):
		w.Header().Set("X-OpenMessage-Video-Error", "no-video-stream")
		httpError(w, err.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, media.ErrVideoTranscodeFailed):
		w.Header().Set("X-OpenMessage-Video-Error", "transcode-failed")
		httpError(w, err.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, media.ErrTooLarge):
		w.Header().Set("X-OpenMessage-Video-Error", "too-large")
		httpError(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, media.ErrVideoTranscodeBusy), errors.Is(err, os.ErrNotExist):
		w.Header().Set("Retry-After", "2")
		httpError(w, media.ErrVideoTranscodeBusy.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, media.ErrInsufficientCacheSpace):
		w.Header().Set("Retry-After", "2")
		httpError(w, err.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		httpError(w, err.Error(), http.StatusGatewayTimeout)
	default:
		var statusErr *legacyMediaHTTPStatusError
		if errors.As(err, &statusErr) {
			httpError(w, statusErr.msg, statusErr.status)
			return
		}
		httpError(w, err.Error(), http.StatusInternalServerError)
	}
}

func resolveCompatPinnedWithRetry(
	ctx context.Context,
	compatCache *media.VideoCompatCache,
	openFn func() (io.ReadCloser, error),
	sourceHash, resolvedMIME string,
	sizeHint int64,
	compatMode media.VideoCompatMode,
) (media.VideoCompatResult, error) {
	res, err := compatCache.ResolveReader(ctx, openFn, sourceHash, resolvedMIME, sizeHint, compatMode)
	if errors.Is(err, os.ErrNotExist) {
		// Retry once if the cached file was evicted between resolveFlight publish and per-caller open.
		res, err = compatCache.ResolveReader(ctx, openFn, sourceHash, resolvedMIME, sizeHint, compatMode)
	}
	if err != nil {
		return media.VideoCompatResult{}, err
	}
	if !res.Passthrough && res.File == nil {
		return media.VideoCompatResult{}, os.ErrNotExist
	}
	return res, nil
}

func serveV2DescriptorWithCompat(
	w http.ResponseWriter,
	r *http.Request,
	compatCache *media.VideoCompatCache,
	openFn func() (io.ReadCloser, error),
	descriptor media.Descriptor,
) error {
	compatMode := videoCompatModeFromRequest(r)
	cacheControl := "private, no-cache"
	if compatMode != media.VideoCompatNone &&
		compatCache != nil &&
		descriptor.Disposition == media.DispositionInline &&
		strings.HasPrefix(media.NormalizeMIME(descriptor.MIME), "video/") {
		res, err := resolveCompatPinnedWithRetry(
			r.Context(),
			compatCache,
			openFn,
			descriptor.Ref.Hash,
			descriptor.MIME,
			descriptor.Size,
			compatMode,
		)
		if err != nil {
			writeVideoCompatError(w, err)
			return nil
		}
		if !res.Passthrough {
			writeCompatPinnedFile(w, r, "private, no-cache", descriptor.Filename, res)
			return nil
		}
		if res.TransientFallback {
			cacheControl = "no-store"
		}
	}

	reader, err := openFn()
	if err != nil {
		return err
	}
	defer reader.Close()
	writeDescriptorMediaResponseWithCacheControl(w, r, cacheControl, reader, descriptor)
	return nil
}

func serveBlobWithCompat(
	w http.ResponseWriter,
	r *http.Request,
	compatCache *media.VideoCompatCache,
	blobs *blob.BlobStore,
	blobHash string,
	filename string,
	declaredMIME string,
) error {
	openFn := func() (io.ReadCloser, error) {
		return blobs.Open(blob.BlobRef{Hash: blobHash})
	}
	compatMode := videoCompatModeFromRequest(r)
	cacheControl := "private, max-age=86400"
	if compatMode != media.VideoCompatNone &&
		compatCache != nil &&
		strings.HasPrefix(media.NormalizeMIME(declaredMIME), "video/") {
		reader, err := openFn()
		if err != nil {
			return err
		}
		sniff := make([]byte, 512)
		n, readErr := io.ReadFull(reader, sniff)
		var sizeHint int64 = -1
		if rs, ok := reader.(io.Seeker); ok {
			if end, seekErr := rs.Seek(0, io.SeekEnd); seekErr == nil {
				sizeHint = end
			}
		}
		_ = reader.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return readErr
		}
		resolvedMIME, disposition := media.ResolveServing(declaredMIME, sniff[:n])
		if disposition == media.DispositionInline && strings.HasPrefix(resolvedMIME, "video/") {
			res, err := resolveCompatPinnedWithRetry(
				r.Context(),
				compatCache,
				openFn,
				blobHash,
				resolvedMIME,
				sizeHint,
				compatMode,
			)
			if err != nil {
				writeVideoCompatError(w, err)
				return nil
			}
			if !res.Passthrough {
				writeCompatPinnedFile(w, r, "private, max-age=86400", filename, res)
				return nil
			}
			if res.TransientFallback {
				cacheControl = "no-store"
			}
		}
	}
	reader, err := openFn()
	if err != nil {
		return err
	}
	defer reader.Close()
	return writeBlobMediaReaderResponseWithCacheControl(w, r, cacheControl, reader, filename, declaredMIME, blobHash)
}

func serveV2BlobWithCompat(
	w http.ResponseWriter,
	r *http.Request,
	compatCache *media.VideoCompatCache,
	blobs *blob.BlobStore,
	message *db.Message,
) error {
	hash := strings.TrimPrefix(message.MediaID, "v2blob:")
	return serveBlobWithCompat(w, r, compatCache, blobs, hash, "", message.MimeType)
}

func legacyCompatRefKey(msg *db.Message) string {
	if msg == nil {
		return ""
	}
	return media.HashBytesSHA256([]byte(
		msg.SourcePlatform + "\x00" +
			msg.MessageID + "\x00" +
			msg.MediaID + "\x00" +
			msg.DecryptionKey + "\x00" +
			msg.MimeType,
	))
}

func serveLegacyMediaWithCompat(
	w http.ResponseWriter,
	r *http.Request,
	compatCache *media.VideoCompatCache,
	msg *db.Message,
	fetchFn func(context.Context, int64, bool) (legacyMediaFetchResult, error),
	streamOversizeFn func(http.ResponseWriter, *http.Request, func()),
) {
	compatMode := videoCompatModeFromRequest(r)
	if compatMode == media.VideoCompatNone || compatCache == nil {
		fetched, err := fetchFn(r.Context(), -1, false)
		if err != nil {
			writeVideoCompatError(w, err)
			return
		}
		if fetched.oversizeStream != nil {
			_ = fetched.oversizeStream.Close()
		}
		mimeType := fetched.mimeType
		if mimeType == "" && msg != nil {
			mimeType = msg.MimeType
		}
		writeMediaResponse(w, r, fetched.data, "", mimeType)
		return
	}

	refKey := legacyCompatRefKey(msg)
	if cached, ok := compatCache.LookupLegacyRef(refKey, compatMode); ok && cached.File != nil {
		writeCompatPinnedFile(w, r, "private, max-age=86400", "", cached)
		return
	}

	maxInput := compatCache.MaxInputBytes()
	resolved, releaseResolved, err := compatCache.DoLegacyRef(r.Context(), refKey+":"+string(compatMode), func(workCtx context.Context) (media.VideoCompatLegacyResolved, error) {
		if cached, ok := compatCache.LookupLegacyRef(refKey, compatMode); ok && cached.File != nil {
			sourceHash := cached.SourceHash
			if sourceHash == "" && !cached.Passthrough {
				sourceHash = cached.ETag
			}
			return media.VideoCompatLegacyResolved{
				Passthrough: cached.Passthrough,
				SourceHash:  sourceHash,
				SourceMIME:  cached.SourceMIME,
				ETag:        cached.ETag,
				Size:        cached.Size,
				MIME:        cached.MIME,
				HoldPin:     cached.File,
			}, nil
		}

		// Hold the legacy fetch permit across staging/resolution so buffered
		// payloads cannot accumulate unchecked in memory behind the transcoder.
		releaseFetch, err := compatCache.AcquireLegacyFetch(workCtx)
		if err != nil {
			return media.VideoCompatLegacyResolved{}, err
		}
		defer releaseFetch()

		fetched, err := fetchFn(workCtx, maxInput, compatMode == media.VideoCompatAuto)
		if err != nil {
			if errors.Is(err, media.ErrTooLarge) && compatMode == media.VideoCompatAuto {
				return media.VideoCompatLegacyResolved{}, errLegacyAutoOversizePassthrough
			}
			return media.VideoCompatLegacyResolved{}, err
		}
		if err := workCtx.Err(); err != nil {
			if fetched.oversizeStream != nil {
				_ = fetched.oversizeStream.Close()
			}
			return media.VideoCompatLegacyResolved{}, err
		}
		mimeType := fetched.mimeType
		if mimeType == "" && msg != nil {
			mimeType = msg.MimeType
		}

		// Oversized stream in compat=auto (already carries prefix + remainder without
		// discarding bytes or reopening upstream): spool into .orig cache up to MaxCacheBytes.
		if fetched.oversizeStream != nil {
			defer fetched.oversizeStream.Close()
			if compatMode != media.VideoCompatAuto {
				return media.VideoCompatLegacyResolved{}, media.ErrTooLarge
			}
			sniffN := min(len(fetched.data), 512)
			resolvedMIME, disposition := media.ResolveServing(mimeType, fetched.data[:sniffN])
			sourceHash, totalSize, holdPin, storeErr := compatCache.StoreLegacyRawStreamPinned(workCtx, fetched.data, fetched.oversizeStream)
			if storeErr != nil {
				if holdPin != nil {
					_ = holdPin.Close()
				}
				if errors.Is(storeErr, media.ErrTooLarge) {
					return media.VideoCompatLegacyResolved{}, errLegacyAutoOversizePassthrough
				}
				return media.VideoCompatLegacyResolved{}, storeErr
			}
			if disposition == media.DispositionInline && strings.HasPrefix(resolvedMIME, "video/") {
				compatCache.StoreLegacyRef(refKey, compatMode, sourceHash, resolvedMIME, true)
			}
			return media.VideoCompatLegacyResolved{
				Passthrough: true,
				SourceHash:  sourceHash,
				ETag:        sourceHash,
				Size:        totalSize,
				MIME:        resolvedMIME,
				HoldPin:     holdPin,
			}, nil
		}

		data := fetched.data
		if int64(len(data)) > maxInput {
			if compatMode == media.VideoCompatAuto {
				if sourceHash, resolvedMIME, holdPin, ok := cacheLegacyOrigPassthrough(compatCache, refKey, compatMode, mimeType, data); ok {
					return media.VideoCompatLegacyResolved{
						Passthrough: true,
						SourceHash:  sourceHash,
						ETag:        sourceHash,
						Size:        int64(len(data)),
						MIME:        resolvedMIME,
						HoldPin:     holdPin,
					}, nil
				}
				return media.VideoCompatLegacyResolved{
					Passthrough: true,
					RawData:     data,
					MIME:        mimeType,
				}, nil
			}
			return media.VideoCompatLegacyResolved{}, media.ErrTooLarge
		}

		resolvedMIME, disposition := media.ResolveServing(mimeType, data)
		if disposition != media.DispositionInline || !strings.HasPrefix(resolvedMIME, "video/") {
			return media.VideoCompatLegacyResolved{
				Passthrough: true,
				RawData:     data,
				MIME:        mimeType,
			}, nil
		}
		sourceHash := media.HashBytesSHA256(data)
		res, err := compatCache.ResolveBytes(workCtx, data, sourceHash, resolvedMIME, compatMode)
		if err != nil {
			return media.VideoCompatLegacyResolved{}, err
		}
		if !res.Passthrough {
			compatCache.StoreLegacyRef(refKey, compatMode, sourceHash, resolvedMIME, false)
			servedMIME := res.MIME
			if servedMIME == "" {
				servedMIME = "video/mp4"
			}
			return media.VideoCompatLegacyResolved{
				Passthrough: false,
				SourceHash:  sourceHash,
				SourceMIME:  resolvedMIME,
				ETag:        res.ETag,
				Size:        res.Size,
				MIME:        servedMIME,
				HoldPin:     res.File,
			}, nil
		}
		if res.File != nil {
			_ = res.File.Close()
		}
		if !res.TransientFallback {
			if holdPin, storeErr := compatCache.StoreLegacyRawPinned(sourceHash, data); storeErr == nil && holdPin != nil {
				compatCache.StoreLegacyRef(refKey, compatMode, sourceHash, resolvedMIME, true)
				return media.VideoCompatLegacyResolved{
					Passthrough: true,
					SourceHash:  sourceHash,
					ETag:        sourceHash,
					Size:        int64(len(data)),
					MIME:        resolvedMIME,
					HoldPin:     holdPin,
				}, nil
			}
		}
		return media.VideoCompatLegacyResolved{
			Passthrough:       true,
			TransientFallback: res.TransientFallback,
			SourceHash:        sourceHash,
			ETag:              sourceHash,
			Size:              int64(len(data)),
			RawData:           data,
			MIME:              mimeType,
		}, nil
	})
	if err != nil {
		if errors.Is(err, errLegacyAutoOversizePassthrough) {
			if streamOversizeFn != nil {
				releaseFetch, acqErr := compatCache.AcquireLegacyFetch(r.Context())
				if acqErr != nil {
					writeVideoCompatError(w, acqErr)
					return
				}
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(releaseFetch) }
				defer release()
				streamOversizeFn(w, r, release)
				return
			}
			serveLegacyOriginalUncapped(w, r, compatCache, msg, fetchFn, refKey, compatMode, nil)
			return
		}
		writeVideoCompatError(w, err)
		return
	}
	defer releaseResolved()
	if beforeLegacyRefServeHook != nil {
		beforeLegacyRefServeHook()
	}

	if !resolved.Passthrough {
		if pinned, ok := resolved.CloneHoldPin(); ok && pinned != nil {
			releaseResolved()
			writeCompatPinnedFile(w, r, "private, max-age=86400", "", media.VideoCompatResult{
				Passthrough: false,
				SourceHash:  resolved.SourceHash,
				File:        pinned,
				ETag:        resolved.ETag,
				Size:        resolved.Size,
				MIME:        resolved.MIME,
			})
			return
		}
		if pinned, ok := compatCache.LookupLegacyRef(refKey, compatMode); ok && pinned.File != nil {
			releaseResolved()
			writeCompatPinnedFile(w, r, "private, max-age=86400", "", pinned)
			return
		}
		if resolved.SourceHash != "" {
			lookupMIME := resolved.SourceMIME
			if lookupMIME == "" {
				lookupMIME = resolved.MIME
			}
			if pinned, ok := compatCache.OpenCached(resolved.SourceHash, compatMode, lookupMIME); ok && pinned.File != nil {
				releaseResolved()
				writeCompatPinnedFile(w, r, "private, max-age=86400", "", pinned)
				return
			}
		}
		// Never silently serve raw HEVC/untranscoded bytes in strict compat=h264
		// if the transcoded file was evicted before open.
		writeVideoCompatError(w, media.ErrVideoTranscodeBusy)
		return
	}
	if pinned, ok := resolved.CloneHoldPin(); ok && pinned != nil {
		releaseResolved()
		writeCompatPinnedFile(w, r, "private, max-age=86400", "", media.VideoCompatResult{
			Passthrough: true,
			SourceHash:  resolved.SourceHash,
			File:        pinned,
			ETag:        resolved.ETag,
			Size:        resolved.Size,
			MIME:        resolved.MIME,
		})
		return
	}
	if resolved.RawData != nil {
		rawData := resolved.RawData
		resolved.RawData = nil
		cacheControl := compatPassthroughCacheControl(resolved.TransientFallback)
		releaseResolved()
		writeCompatBufferedMediaResponseWithCacheControl(w, r, compatCache, cacheControl, rawData, "", resolved.MIME)
		return
	}
	if !resolved.TransientFallback {
		if pinned, ok := compatCache.LookupLegacyRef(refKey, compatMode); ok && pinned.File != nil {
			releaseResolved()
			writeCompatPinnedFile(w, r, "private, max-age=86400", "", pinned)
			return
		}
		if resolved.SourceHash != "" {
			if pinned, ok := compatCache.OpenCachedOrig(resolved.SourceHash, resolved.MIME); ok && pinned.File != nil {
				compatCache.StoreLegacyRef(refKey, compatMode, resolved.SourceHash, resolved.MIME, true)
				releaseResolved()
				writeCompatPinnedFile(w, r, "private, max-age=86400", "", pinned)
				return
			}
		}
	}
	releaseResolved()
	if compatMode == media.VideoCompatH264 {
		writeVideoCompatError(w, media.ErrVideoTranscodeBusy)
		return
	}

	// Evicted between DoLegacyRef publish and per-caller open in compat=auto:
	// re-acquire the bounded permit and cap rather than issuing an unguarded fetch.
	releaseFetch, acqErr := compatCache.AcquireLegacyFetch(r.Context())
	if acqErr != nil {
		writeVideoCompatError(w, acqErr)
		return
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(releaseFetch) }
	defer release()
	fetched, err := fetchFn(r.Context(), maxInput, true)
	if err != nil {
		if errors.Is(err, media.ErrTooLarge) {
			if streamOversizeFn != nil {
				streamOversizeFn(w, r, release)
				return
			}
			serveLegacyOriginalUncapped(w, r, compatCache, msg, fetchFn, refKey, compatMode, release)
			return
		}
		writeVideoCompatError(w, err)
		return
	}
	if fetched.oversizeStream != nil {
		defer fetched.oversizeStream.Close()
		mimeType := fetched.mimeType
		if mimeType == "" && msg != nil {
			mimeType = msg.MimeType
		}
		serveSeekableOversizeStreamWithCacheControl(w, r, compatPassthroughCacheControl(resolved.TransientFallback), fetched.data, fetched.oversizeStream, mimeType, release)
		return
	}
	release()
	mimeType := fetched.mimeType
	if mimeType == "" && msg != nil {
		mimeType = msg.MimeType
	}
	rawData := fetched.data
	fetched.data = nil
	writeCompatBufferedMediaResponseWithCacheControl(w, r, compatCache, compatPassthroughCacheControl(resolved.TransientFallback), rawData, "", mimeType)
}

func serveLegacyOriginalUncapped(
	w http.ResponseWriter,
	r *http.Request,
	compatCache *media.VideoCompatCache,
	msg *db.Message,
	fetchFn func(context.Context, int64, bool) (legacyMediaFetchResult, error),
	refKey string,
	compatMode media.VideoCompatMode,
	heldRelease func(),
) {
	rawRelease := heldRelease
	if rawRelease == nil && compatCache != nil {
		var acqErr error
		rawRelease, acqErr = compatCache.AcquireLegacyFetch(r.Context())
		if acqErr != nil {
			writeVideoCompatError(w, acqErr)
			return
		}
	}
	var releaseOnce sync.Once
	release := func() {
		if rawRelease != nil {
			releaseOnce.Do(rawRelease)
		}
	}
	// Hold the fetch permit across download, spooling, and .orig cache persistence,
	// and release it before writing the HTTP response so slow players cannot starve new fetches.
	defer release()

	fetched, err := fetchFn(r.Context(), -1, false)
	if err != nil {
		if fetched.oversizeStream != nil {
			_ = fetched.oversizeStream.Close()
		}
		writeVideoCompatError(w, err)
		return
	}
	mimeType := fetched.mimeType
	if mimeType == "" && msg != nil {
		mimeType = msg.MimeType
	}
	if fetched.oversizeStream != nil {
		defer fetched.oversizeStream.Close()
		serveSeekableOversizeStream(w, r, fetched.data, fetched.oversizeStream, mimeType, release)
		return
	}
	if sourceHash, resolvedMIME, pinned, ok := cacheLegacyOrigPassthrough(compatCache, refKey, compatMode, mimeType, fetched.data); ok {
		if pinned != nil {
			dataSize := int64(len(fetched.data))
			fetched.data = nil
			release()
			writeCompatPinnedFile(w, r, "private, max-age=86400", "", media.VideoCompatResult{
				Passthrough: true,
				SourceHash:  sourceHash,
				File:        pinned,
				ETag:        sourceHash,
				Size:        dataSize,
				MIME:        resolvedMIME,
			})
			return
		}
		if openPinned, openOK := compatCache.OpenCachedOrig(sourceHash, resolvedMIME); openOK && openPinned.File != nil {
			fetched.data = nil
			release()
			writeCompatPinnedFile(w, r, "private, max-age=86400", "", openPinned)
			return
		}
	}
	release()
	rawData := fetched.data
	fetched.data = nil
	writeCompatBufferedMediaResponse(w, r, compatCache, rawData, "", mimeType)
}

func hasSpoolFreeMargin(dir string, pendingWrite int64) bool {
	if minSpoolFreeBytes <= 0 || spoolAvailableBytesFn == nil {
		return true
	}
	avail, err := spoolAvailableBytesFn(dir)
	if err != nil {
		return true
	}
	margin := uint64(minSpoolFreeBytes)
	if pendingWrite > 0 {
		need := uint64(pendingWrite)
		if margin > math.MaxUint64-need {
			return false
		}
		margin += need
	}
	return avail >= margin
}

func writeSpoolUnavailable(w http.ResponseWriter, finishSpool func(), msg string) {
	finishSpool()
	w.Header().Set("Retry-After", "2")
	httpError(w, msg, http.StatusServiceUnavailable)
}

func serveSeekableOversizeStream(
	w http.ResponseWriter,
	r *http.Request,
	prefix []byte,
	rest io.Reader,
	declaredMIME string,
	onSpoolDone func(),
) {
	serveSeekableOversizeStreamWithCacheControl(w, r, "private, max-age=86400", prefix, rest, declaredMIME, onSpoolDone)
}

func serveSeekableOversizeStreamWithCacheControl(
	w http.ResponseWriter,
	r *http.Request,
	cacheControl string,
	prefix []byte,
	rest io.Reader,
	declaredMIME string,
	onSpoolDone func(),
) {
	var spoolOnce sync.Once
	finishSpool := func() {
		if c, ok := rest.(io.Closer); ok {
			_ = c.Close()
		}
		if onSpoolDone != nil {
			spoolOnce.Do(onSpoolDone)
		}
	}

	if !hasSpoolFreeMargin(os.TempDir(), int64(len(prefix))) {
		writeSpoolUnavailable(w, finishSpool, "insufficient temporary storage space to buffer media stream")
		return
	}

	tmp, err := os.CreateTemp("", "openmessage-media-stream-*")
	if err != nil {
		// Cannot spool seekably without holding the fetch permit behind slow clients.
		writeSpoolUnavailable(w, finishSpool, "buffer media stream: "+err.Error())
		return
	}
	tmpPath := tmp.Name()
	tmpDir := filepath.Dir(tmpPath)
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	var totalSize int64
	if len(prefix) > 0 {
		if !hasSpoolFreeMargin(tmpDir, int64(len(prefix))) {
			writeSpoolUnavailable(w, finishSpool, "insufficient temporary storage space to buffer media stream")
			return
		}
		n, wErr := tmp.Write(prefix)
		totalSize += int64(n)
		if wErr != nil {
			finishSpool()
			httpError(w, "buffer media stream: "+wErr.Error(), http.StatusInternalServerError)
			return
		}
	}
	if rest != nil {
		buf := make([]byte, spoolCopyChunkSize)
		for {
			nr, rErr := rest.Read(buf)
			if nr > 0 {
				if !hasSpoolFreeMargin(tmpDir, int64(nr)) {
					writeSpoolUnavailable(w, finishSpool, "insufficient temporary storage space to buffer media stream")
					return
				}
				nw, wErr := tmp.Write(buf[:nr])
				totalSize += int64(nw)
				if wErr != nil {
					finishSpool()
					httpError(w, "buffer media stream: "+wErr.Error(), http.StatusInternalServerError)
					return
				}
			}
			if rErr != nil {
				if errors.Is(rErr, io.EOF) {
					break
				}
				finishSpool()
				httpError(w, "read media stream: "+rErr.Error(), http.StatusBadGateway)
				return
			}
		}
	}
	// Upstream spool is complete: close the remote stream and release the fetch
	// permit before serving the spooled temp file so paused players never block fetches.
	finishSpool()
	var sniff [512]byte
	sniffN, readErr := tmp.ReadAt(sniff[:], 0)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		httpError(w, "inspect media stream: "+readErr.Error(), http.StatusInternalServerError)
		return
	}
	if _, seekErr := tmp.Seek(0, io.SeekStart); seekErr != nil {
		httpError(w, "seek media stream: "+seekErr.Error(), http.StatusInternalServerError)
		return
	}
	contentType, disposition := media.ResolveServing(declaredMIME, sniff[:sniffN])
	disposition, filename := resolveDownloadDisposition(r, contentType, disposition, "")
	setMediaSecurityHeaders(w, cacheControl, contentType, disposition, filename)
	dw, clearDeadline := wrapWriteDeadlineResponseWriter(w, mediaWriteIdleTimeout)
	defer clearDeadline()
	serveMediaReadSeeker(dw, r, tmp, totalSize)
}
