package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/storage/blob"
)

type legacyMediaHTTPStatusError struct {
	status int
	msg    string
}

func (e *legacyMediaHTTPStatusError) Error() string {
	return e.msg
}

func videoCompatModeFromRequest(r *http.Request) media.VideoCompatMode {
	if r == nil || r.URL == nil {
		return media.VideoCompatNone
	}
	return media.ParseVideoCompatMode(r.URL.Query().Get("compat"))
}

func writeCompatVideoFile(
	w http.ResponseWriter,
	r *http.Request,
	cacheControl string,
	filename string,
	res media.VideoCompatResult,
) bool {
	if res.FilePath == "" {
		return false
	}
	f, err := os.Open(res.FilePath)
	if err != nil {
		return false
	}
	defer f.Close()
	setMediaSecurityHeaders(w, cacheControl, "video/mp4", media.DispositionInline, filename)
	setBlobValidators(w, res.ETag)
	serveMediaReadSeeker(w, r, f, res.Size)
	return true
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
		httpError(w, err.Error(), http.StatusRequestEntityTooLarge)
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

func serveV2DescriptorWithCompat(
	w http.ResponseWriter,
	r *http.Request,
	compatCache *media.VideoCompatCache,
	openFn func() (io.ReadCloser, error),
	descriptor media.Descriptor,
) error {
	compatMode := videoCompatModeFromRequest(r)
	if compatMode != media.VideoCompatNone &&
		compatCache != nil &&
		descriptor.Disposition == media.DispositionInline &&
		strings.HasPrefix(media.NormalizeMIME(descriptor.MIME), "video/") {
		res, err := compatCache.ResolveReader(r.Context(), openFn, descriptor.Ref.Hash, descriptor.MIME, compatMode)
		if err != nil {
			writeVideoCompatError(w, err)
			return nil
		}
		if !res.Passthrough && writeCompatVideoFile(w, r, "private, no-cache", descriptor.Filename, res) {
			return nil
		}
	}

	reader, err := openFn()
	if err != nil {
		return err
	}
	defer reader.Close()
	writeDescriptorMediaResponse(w, r, reader, descriptor)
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
	if compatMode != media.VideoCompatNone &&
		compatCache != nil &&
		strings.HasPrefix(media.NormalizeMIME(declaredMIME), "video/") {
		reader, err := openFn()
		if err != nil {
			return err
		}
		sniff := make([]byte, 512)
		n, readErr := io.ReadFull(reader, sniff)
		_ = reader.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return readErr
		}
		resolvedMIME, disposition := media.ResolveServing(declaredMIME, sniff[:n])
		if disposition == media.DispositionInline && strings.HasPrefix(resolvedMIME, "video/") {
			res, err := compatCache.ResolveReader(r.Context(), openFn, blobHash, resolvedMIME, compatMode)
			if err != nil {
				writeVideoCompatError(w, err)
				return nil
			}
			if !res.Passthrough && writeCompatVideoFile(w, r, "private, max-age=86400", filename, res) {
				return nil
			}
		}
	}
	reader, err := openFn()
	if err != nil {
		return err
	}
	defer reader.Close()
	return writeBlobMediaReaderResponse(w, r, reader, filename, declaredMIME, blobHash)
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
	fetchFn func(context.Context) ([]byte, string, error),
) {
	compatMode := videoCompatModeFromRequest(r)
	if compatMode == media.VideoCompatNone || compatCache == nil {
		data, mimeType, err := fetchFn(r.Context())
		if err != nil {
			writeVideoCompatError(w, err)
			return
		}
		if mimeType == "" && msg != nil {
			mimeType = msg.MimeType
		}
		writeMediaResponse(w, r, data, "", mimeType)
		return
	}

	refKey := legacyCompatRefKey(msg)
	if cached, ok := compatCache.LookupLegacyRef(refKey, compatMode); ok && !cached.Passthrough {
		if writeCompatVideoFile(w, r, "private, max-age=86400", "", cached) {
			return
		}
	}

	resolved, err := compatCache.DoLegacyRef(r.Context(), refKey+":"+string(compatMode), func(workCtx context.Context) (media.VideoCompatLegacyResolved, error) {
		if cached, ok := compatCache.LookupLegacyRef(refKey, compatMode); ok && !cached.Passthrough {
			return media.VideoCompatLegacyResolved{
				FilePath: cached.FilePath,
				ETag:     cached.ETag,
				Size:     cached.Size,
			}, nil
		}
		data, mimeType, err := fetchFn(workCtx)
		if err != nil {
			return media.VideoCompatLegacyResolved{}, err
		}
		if mimeType == "" && msg != nil {
			mimeType = msg.MimeType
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
		compatCache.StoreLegacyRef(refKey, compatMode, sourceHash, res.Passthrough)
		if !res.Passthrough {
			return media.VideoCompatLegacyResolved{
				FilePath: res.FilePath,
				ETag:     res.ETag,
				Size:     res.Size,
			}, nil
		}
		return media.VideoCompatLegacyResolved{
			Passthrough: true,
			RawData:     data,
			MIME:        mimeType,
		}, nil
	})
	if err != nil {
		writeVideoCompatError(w, err)
		return
	}
	if !resolved.Passthrough {
		if writeCompatVideoFile(w, r, "private, max-age=86400", "", media.VideoCompatResult{
			FilePath: resolved.FilePath,
			ETag:     resolved.ETag,
			Size:     resolved.Size,
		}) {
			return
		}
	}
	if resolved.RawData != nil {
		writeMediaResponse(w, r, resolved.RawData, "", resolved.MIME)
		return
	}
	data, mimeType, err := fetchFn(r.Context())
	if err != nil {
		writeVideoCompatError(w, err)
		return
	}
	if mimeType == "" && msg != nil {
		mimeType = msg.MimeType
	}
	writeMediaResponse(w, r, data, "", mimeType)
}
