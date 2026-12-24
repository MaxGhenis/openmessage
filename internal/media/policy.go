package media

import (
	"mime"
	"net/http"
	"strings"
)

// Disposition controls whether media may render inline or must be downloaded.
type Disposition string

const (
	DispositionInline         Disposition = "inline"
	DispositionForcedDownload Disposition = "attachment"
)

// ResolveServing validates declaredMIME and inspects sniffed bytes, returning
// a safe Content-Type and Content-Disposition. Malformed, control-bearing,
// unknown, or active types fall back to application/octet-stream with
// DispositionForcedDownload.
func ResolveServing(declaredMIME string, sniff []byte) (string, Disposition) {
	resolved := NormalizeMIME(declaredMIME)
	if resolved == "" {
		return "application/octet-stream", DispositionForcedDownload
	}
	disposition := ServingDisposition(resolved, sniff)
	if disposition != DispositionInline {
		return "application/octet-stream", disposition
	}
	return resolved, disposition
}

// ServingDisposition returns inline only for a passive declared media type
// whose sniffed bytes are not active markup.
func ServingDisposition(declaredMIME string, sniff []byte) Disposition {
	if IsPassiveInlineMIME(declaredMIME) && !isActiveMIME(http.DetectContentType(sniff)) {
		return DispositionInline
	}
	return DispositionForcedDownload
}

// NormalizeMIME validates mimeType via mime.ParseMediaType while rejecting any
// ASCII control characters (except horizontal tab outside the core media type),
// returning lowercased "type/subtype" or "" if invalid.
func NormalizeMIME(mimeType string) string {
	trimmed := strings.TrimSpace(mimeType)
	if trimmed == "" || containsControlBytes(trimmed, true) {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return ""
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || containsControlBytes(mediaType, false) || !strings.ContainsRune(mediaType, '/') {
		return ""
	}
	return mediaType
}

func containsControlBytes(s string, allowTab bool) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == 0x7f || (b < 0x20 && !(allowTab && b == '\t')) {
			return true
		}
	}
	return false
}

// IsPassiveInlineMIME reports whether a media type can be rendered inline in a
// browser with no risk of executing script. SVG and the HTML/XML family are
// excluded because they can carry <script>; anything not positively recognized
// is treated as unsafe and downloaded instead.
func IsPassiveInlineMIME(mimeType string) bool {
	m := NormalizeMIME(mimeType)
	switch {
	case m == "image/svg+xml":
		return false
	case strings.HasPrefix(m, "image/"),
		strings.HasPrefix(m, "audio/"),
		strings.HasPrefix(m, "video/"):
		return true
	case m == "application/pdf", m == "text/plain":
		return true
	default:
		return false
	}
}

// isActiveMIME reports whether a sniffed type could be interpreted as
// script-bearing markup. It rejects a payload declared as a passive type whose
// bytes actually sniff as active content (a spoofed image/png that is really
// HTML).
func isActiveMIME(mimeType string) bool {
	switch NormalizeMIME(mimeType) {
	case "text/html", "application/xhtml+xml", "image/svg+xml", "text/xml", "application/xml":
		return true
	}
	return false
}

// documentExtensions covers the documents people send. Programs, scripts and web
// pages are left out on purpose. A document can still hold macros or formulas,
// which the app that opens it has to guard against.
var documentExtensions = map[string]string{
	"application/epub+zip":                            ".epub",
	"application/msword":                              ".doc",
	"application/rtf":                                 ".rtf",
	"application/vnd.ms-excel":                        ".xls",
	"application/vnd.ms-powerpoint":                   ".ppt",
	"application/vnd.oasis.opendocument.presentation": ".odp",
	"application/vnd.oasis.opendocument.spreadsheet":  ".ods",
	"application/vnd.oasis.opendocument.text":         ".odt",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   ".docx",
	"application/x-zip-compressed":                                              ".zip",
	"application/zip":                                                           ".zip",
	"text/calendar":                                                             ".ics",
	"text/csv":                                                                  ".csv",
	"text/rtf":                                                                  ".rtf",
	"text/vcard":                                                                ".vcf",
	"text/x-vcard":                                                              ".vcf",
}

// AttachmentFilename is SanitizeFilename, except that a document without a name,
// or named just "attachment", gets the ending of its declared type, so a saved copy opens in the right app.
func AttachmentFilename(name, declaredMIME string) string {
	name = SanitizeFilename(name)
	if name == "attachment" {
		name += documentExtensions[NormalizeMIME(declaredMIME)]
	}
	return name
}

// SanitizeFilename strips path components, control characters, and
// header-breaking characters so a filename can be placed in a quoted
// Content-Disposition value. Non-ASCII bytes are replaced to keep the header
// well-formed; the result is never empty.
func SanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndexAny(name, "/\\"); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f, r == '"' || r == '\\':
			// drop
		case r > 0x7f:
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "attachment"
	}
	return out
}
