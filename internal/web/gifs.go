package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	defaultGIFSearchQuery         = "popular"
	maxGIFSearchResults           = 48
	defaultGIFSearchLimit         = 24
	klipyPreferredSizeLimit       = 3_000_000
	maxGIFPreviewBytes      int64 = 8 << 20
	maxGIFSendBytes         int64 = 24 << 20
)

var (
	errGIFProviderNotConfigured = errors.New("GIF search is not configured; set OPENMESSAGES_KLIPY_API_KEY")
	errBlockedGIFURL            = errors.New("GIF URL resolves to disallowed network address")
	klipySearchEndpoint         = "https://api.klipy.com/v2/search"
	gifHTTPClient               = newDefaultGIFHTTPClient()
)

func newDefaultGIFHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("GIF URL redirected too many times")
			}
			if _, err := validateKlipyMediaURL(req.URL.String()); err != nil {
				return err
			}
			return nil
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialGuardedAddress(ctx, network, addr, false, errBlockedGIFURL)
			},
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          10,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
	}
}

type gifDownloadError struct {
	statusCode int
	transient  bool
	message    string
	cause      error
}

func (e *gifDownloadError) Error() string {
	return e.message
}

func (e *gifDownloadError) Unwrap() error {
	return e.cause
}

func gifDownloadHTTPStatus(err error) int {
	var dlErr *gifDownloadError
	if errors.As(err, &dlErr) && dlErr.statusCode > 0 {
		return dlErr.statusCode
	}
	return http.StatusBadRequest
}

func isTransientGIFDownloadError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var dlErr *gifDownloadError
	return errors.As(err, &dlErr) && dlErr.transient
}

type gifSearchResult struct {
	ID         string `json:"id,omitempty"`
	Title      string `json:"title,omitempty"`
	PreviewURL string `json:"preview_url"`
	URL        string `json:"url"`
	GIFURL     string `json:"gif_url,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	MimeType   string `json:"mime_type"`
}

type klipySearchResponse struct {
	Results []klipyResult `json:"results"`
}

type klipyResult struct {
	ID           string                      `json:"id"`
	Title        string                      `json:"title"`
	Content      string                      `json:"content_description"`
	MediaFormats map[string]klipyMediaFormat `json:"media_formats"`
}

type klipyMediaFormat struct {
	URL  string `json:"url"`
	Size int64  `json:"size"`
	Dims []int  `json:"dims"`
}

func searchKlipyGIFs(ctx context.Context, query string, limit, page int) ([]gifSearchResult, bool, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		query = defaultGIFSearchQuery
	}
	if limit <= 0 {
		limit = defaultGIFSearchLimit
	}
	if limit > maxGIFSearchResults {
		limit = maxGIFSearchResults
	}
	if page <= 0 {
		page = 1
	}
	apiKey := klipyAPIKey()
	if apiKey == "" {
		return nil, false, errGIFProviderNotConfigured
	}

	endpoint, err := url.Parse(klipySearchEndpoint)
	if err != nil {
		return nil, false, fmt.Errorf("parse GIF endpoint: %w", err)
	}
	params := endpoint.Query()
	params.Set("q", query)
	params.Set("key", apiKey)
	params.Set("page", strconv.Itoa(page))
	params.Set("per_page", strconv.Itoa(limit))
	endpoint.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := gifHTTPClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("search GIFs: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, fmt.Errorf("search GIFs: provider returned %d", resp.StatusCode)
	}

	var payload klipySearchResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, false, fmt.Errorf("decode GIF search: %w", err)
	}

	results := make([]gifSearchResult, 0, min(limit, len(payload.Results)))
	for _, item := range payload.Results {
		result, ok := parseKlipyGIFResult(item)
		if !ok {
			continue
		}
		results = append(results, result)
		if len(results) >= limit {
			break
		}
	}
	return results, len(payload.Results) >= limit, nil
}

func parseKlipyGIFResult(item klipyResult) (gifSearchResult, bool) {
	formats := item.MediaFormats
	if len(formats) == 0 {
		return gifSearchResult{}, false
	}

	preview, ok := firstKlipyFormatMatching(formats, func(f klipyMediaFormat) bool {
		return withinGIFSizeLimit(f, maxGIFPreviewBytes)
	}, "tinygif", "nanogif", "mediumgif", "gif", "webp")
	if !ok {
		preview, ok = firstKlipyFormatMatching(formats, func(f klipyMediaFormat) bool {
			return strings.TrimSpace(f.URL) != ""
		}, "tinygif", "nanogif", "mediumgif", "gif", "webp")
	}
	if !ok || strings.TrimSpace(preview.URL) == "" {
		return gifSearchResult{}, false
	}

	gifFormat, hasGIF := selectKlipyGIFFormat(formats)
	webpFormat, hasWebP := selectKlipyWebPFormat(formats, hasGIF)

	var full klipyMediaFormat
	mimeType := "image/gif"
	switch {
	case hasGIF && !hasWebP:
		full = gifFormat
	case !hasGIF && hasWebP:
		full = webpFormat
		mimeType = "image/webp"
	case hasGIF && hasWebP:
		hasHighResGIF := isSendableKlipyGIFFormat(formats["gif"]) || isSendableKlipyGIFFormat(formats["mediumgif"])
		if webpFormat.Size == 0 || gifFormat.Size == 0 || webpFormat.Size < gifFormat.Size || !hasHighResGIF {
			full = webpFormat
			mimeType = "image/webp"
		} else {
			full = gifFormat
		}
	default:
		return gifSearchResult{}, false
	}

	if isKlipyWebPURL(full.URL) {
		mimeType = "image/webp"
	}

	gifFallbackURL := ""
	if hasGIF && mimeType != "image/gif" {
		candidateURL := strings.TrimSpace(gifFormat.URL)
		if candidateURL != strings.TrimSpace(full.URL) {
			gifFallbackURL = candidateURL
		}
	}

	width, height := klipyDimensions(full)
	if width == 0 || height == 0 {
		width, height = klipyDimensions(preview)
	}

	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = strings.TrimSpace(item.Content)
	}

	return gifSearchResult{
		ID:         strings.TrimSpace(item.ID),
		Title:      title,
		PreviewURL: strings.TrimSpace(preview.URL),
		URL:        strings.TrimSpace(full.URL),
		GIFURL:     gifFallbackURL,
		Width:      width,
		Height:     height,
		MimeType:   mimeType,
	}, true
}

func selectKlipyGIFFormat(formats map[string]klipyMediaFormat) (klipyMediaFormat, bool) {
	if full, ok := formats["gif"]; ok && isSendableKlipyGIFFormat(full) {
		if full.Size <= klipyPreferredSizeLimit {
			return full, true
		}
		if medium, ok := formats["mediumgif"]; ok && isSendableKlipyGIFFormat(medium) {
			return medium, true
		}
		return full, true
	}
	return firstKlipyFormatMatching(formats, isSendableKlipyGIFFormat, "mediumgif", "tinygif", "nanogif")
}

func selectKlipyWebPFormat(formats map[string]klipyMediaFormat, hasGIF bool) (klipyMediaFormat, bool) {
	if webp, ok := formats["webp"]; ok && withinGIFSendLimit(webp) {
		return webp, true
	}
	keys := []string{"gif", "mediumgif"}
	if !hasGIF {
		keys = append(keys, "tinygif", "nanogif")
	}
	return firstKlipyFormatMatching(formats, func(candidate klipyMediaFormat) bool {
		return withinGIFSendLimit(candidate) && isKlipyWebPURL(candidate.URL)
	}, keys...)
}

func isKlipyWebPURL(rawURL string) bool {
	return strings.Contains(strings.ToLower(rawURL), ".webp")
}

func isSendableKlipyGIFFormat(format klipyMediaFormat) bool {
	return withinGIFSendLimit(format) && !isKlipyWebPURL(format.URL)
}

func withinGIFSendLimit(format klipyMediaFormat) bool {
	return withinGIFSizeLimit(format, maxGIFSendBytes)
}

func withinGIFSizeLimit(format klipyMediaFormat, maxBytes int64) bool {
	return strings.TrimSpace(format.URL) != "" && (format.Size == 0 || format.Size <= maxBytes)
}

func firstKlipyFormatMatching(formats map[string]klipyMediaFormat, match func(klipyMediaFormat) bool, names ...string) (klipyMediaFormat, bool) {
	for _, name := range names {
		format, ok := formats[name]
		if ok && match(format) {
			return format, true
		}
	}
	return klipyMediaFormat{}, false
}

func klipyDimensions(format klipyMediaFormat) (int, int) {
	if len(format.Dims) < 2 || format.Dims[0] <= 0 || format.Dims[1] <= 0 {
		return 0, 0
	}
	return format.Dims[0], format.Dims[1]
}

func klipyAPIKey() string {
	if key := strings.TrimSpace(os.Getenv("OPENMESSAGES_KLIPY_API_KEY")); key != "" {
		return key
	}
	if key := strings.TrimSpace(os.Getenv("KLIPY_API_KEY")); key != "" {
		return key
	}
	return ""
}

func proxyGIFPreviewURL(rawURL string) string {
	return "/api/gifs/preview?url=" + url.QueryEscape(rawURL)
}

func downloadGIFMedia(ctx context.Context, rawURL string, limit int64) ([]byte, string, string, error) {
	parsed, err := validateKlipyMediaURL(rawURL)
	if err != nil {
		return nil, "", "", &gifDownloadError{statusCode: http.StatusBadRequest, message: err.Error(), cause: err}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, "", "", &gifDownloadError{statusCode: http.StatusBadRequest, message: err.Error(), cause: err}
	}
	resp, err := gifHTTPClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, "", "", &gifDownloadError{statusCode: http.StatusRequestTimeout, message: "request canceled", cause: err}
		}
		if errors.Is(err, errBlockedGIFURL) || strings.Contains(strings.ToLower(err.Error()), "gif url") {
			return nil, "", "", &gifDownloadError{statusCode: http.StatusBadRequest, message: err.Error(), cause: err}
		}
		return nil, "", "", &gifDownloadError{statusCode: http.StatusServiceUnavailable, transient: true, message: fmt.Sprintf("download GIF: %v", err), cause: err}
	}
	defer resp.Body.Close()

	if resp.Request != nil && resp.Request.URL != nil {
		if redirected, valErr := validateKlipyMediaURL(resp.Request.URL.String()); valErr != nil {
			return nil, "", "", &gifDownloadError{statusCode: http.StatusBadRequest, message: valErr.Error(), cause: valErr}
		} else {
			parsed = redirected
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500 {
			return nil, "", "", &gifDownloadError{statusCode: http.StatusServiceUnavailable, transient: true, message: fmt.Sprintf("download GIF: provider returned %d", resp.StatusCode)}
		}
		return nil, "", "", &gifDownloadError{statusCode: http.StatusBadGateway, message: fmt.Sprintf("download GIF: provider returned %d", resp.StatusCode)}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, "", "", &gifDownloadError{statusCode: http.StatusRequestTimeout, message: "request canceled", cause: err}
		}
		return nil, "", "", &gifDownloadError{statusCode: http.StatusServiceUnavailable, transient: true, message: fmt.Sprintf("read GIF: %v", err), cause: err}
	}
	if int64(len(data)) > limit {
		return nil, "", "", &gifDownloadError{statusCode: http.StatusRequestEntityTooLarge, message: fmt.Sprintf("GIF too large (limit %d MB)", limit>>20)}
	}
	if len(data) == 0 {
		return nil, "", "", &gifDownloadError{statusCode: http.StatusBadGateway, message: "GIF provider returned empty content"}
	}

	sniffedType := sniffGIFResponseMIME(data)
	if !isAllowedGIFDownloadMIME(sniffedType) {
		return nil, "", "", &gifDownloadError{statusCode: http.StatusUnprocessableEntity, message: "GIF provider returned non-image content"}
	}

	filename := gifFilename(parsed, sniffedType)
	return data, filename, sniffedType, nil
}

func normalizeGIFMIME(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if idx := strings.Index(trimmed, ";"); idx >= 0 {
		trimmed = strings.TrimSpace(trimmed[:idx])
	}
	return strings.ToLower(trimmed)
}

func isAllowedGIFDownloadMIME(mimeType string) bool {
	switch normalizeGIFMIME(mimeType) {
	case "image/gif", "image/webp", "image/png", "image/jpeg":
		return true
	default:
		return false
	}
}

func sniffGIFResponseMIME(data []byte) string {
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	if len(data) > 0 {
		if detected := normalizeGIFMIME(http.DetectContentType(data[:min(512, len(data))])); detected != "" {
			return detected
		}
	}
	return "application/octet-stream"
}

func validateKlipyMediaURL(rawURL string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid GIF URL: %w", err)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return nil, errors.New("GIF URL must use HTTPS")
	}
	if parsed.User != nil {
		return nil, errors.New("GIF URL must not contain credentials")
	}
	port := parsed.Port()
	if port != "" && port != "443" {
		return nil, errors.New("GIF URL port is not allowed")
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "klipy.com" && !strings.HasSuffix(host, ".klipy.com") {
		return nil, errors.New("GIF URL host is not allowed")
	}
	return parsed, nil
}

func gifFilename(parsed *url.URL, mimeType string) string {
	name := strings.TrimSpace(path.Base(parsed.Path))
	if name == "." || name == "/" || name == "" {
		name = "openmessage-gif"
	}
	if ext := path.Ext(name); ext == "" {
		switch strings.ToLower(mimeType) {
		case "image/webp":
			name += ".webp"
		case "image/png":
			name += ".png"
		case "image/jpeg":
			name += ".jpg"
		default:
			name += ".gif"
		}
	}
	if decoded, err := url.PathUnescape(name); err == nil && strings.TrimSpace(decoded) != "" {
		name = decoded
	}
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', 0:
			return -1
		default:
			return r
		}
	}, name)
	if name == "" {
		return "openmessage-gif.gif"
	}
	return name
}
