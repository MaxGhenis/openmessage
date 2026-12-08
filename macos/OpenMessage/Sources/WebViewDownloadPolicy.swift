import Foundation

enum WebViewNavigationActionDecision: Equatable, Sendable {
    case allow
    case download
    case openExternally(URL)
    case cancel
}

enum WebViewDownloadPolicy {
    static func navigationActionDecision(
        shouldPerformDownload: Bool,
        isLinkActivated: Bool,
        hasTargetFrame: Bool,
        url: URL?
    ) -> WebViewNavigationActionDecision {
        if shouldPerformDownload {
            return .download
        }
        if isLinkActivated || !hasTargetFrame, let url {
            if let scheme = url.scheme?.lowercased(), scheme == "blob" || scheme == "data" {
                // Blob/data URLs belong to the webview process and cannot be opened externally.
                return .cancel
            }
            return .openExternally(url)
        }
        return .allow
    }

    static func shouldDownloadResponse(
        isForMainFrame: Bool,
        canShowMIMEType: Bool,
        response: URLResponse?
    ) -> Bool {
        guard isForMainFrame else { return false }
        if let httpResponse = response as? HTTPURLResponse,
           let disposition = httpResponse.value(forHTTPHeaderField: "Content-Disposition") {
            let trimmed = disposition.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            if trimmed == "attachment" || trimmed.hasPrefix("attachment;") {
                return true
            }
        }
        return !canShowMIMEType
    }

    static func sanitizedFilename(suggestedFilename: String?, mimeType: String?) -> String {
        let raw = (suggestedFilename ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let lastComponent = raw
            .split(whereSeparator: { $0 == "/" || $0 == "\\" })
            .last
            .map(String.init) ?? ""
        let cleanedScalars = lastComponent.unicodeScalars.filter { scalar in
            scalar.value >= 0x20 && scalar.value != 0x7f && scalar != "\"" && scalar != "\\"
        }
        var candidate = String(String.UnicodeScalarView(cleanedScalars))
            .trimmingCharacters(in: .whitespacesAndNewlines)

        let ext = extensionForMIME(mimeType)
        let lower = candidate.lowercased()
        if candidate.isEmpty || candidate == "." || candidate == ".." || (lower == "unknown" && ext != nil) {
            return defaultFilename(for: mimeType)
        }
        if lower == "attachment", let ext {
            return defaultBasename(for: mimeType) + ext
        }
        let pathExtension = (candidate as NSString).pathExtension
        if pathExtension.isEmpty, let ext {
            candidate += ext
        }
        return candidate
    }

    static func extensionForMIME(_ mimeType: String?) -> String? {
        let normalized = (mimeType ?? "")
            .split(separator: ";", maxSplits: 1)
            .first?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased() ?? ""
        switch normalized {
        case "image/jpeg": return ".jpg"
        case "image/png": return ".png"
        case "image/gif": return ".gif"
        case "image/webp": return ".webp"
        case "image/heic": return ".heic"
        case "image/heif": return ".heif"
        case "image/avif": return ".avif"
        case "image/bmp": return ".bmp"
        case "image/tiff": return ".tiff"
        case "video/mp4": return ".mp4"
        case "video/quicktime": return ".mov"
        case "video/webm": return ".webm"
        case "video/3gpp": return ".3gp"
        case "video/x-matroska": return ".mkv"
        case "audio/ogg": return ".ogg"
        case "audio/aac": return ".aac"
        case "audio/mp4", "audio/m4a": return ".m4a"
        case "audio/mpeg": return ".mp3"
        case "audio/amr": return ".amr"
        case "audio/wav", "audio/x-wav": return ".wav"
        case "application/pdf": return ".pdf"
        case "text/plain": return ".txt"
        default: return nil
        }
    }

    private static func defaultBasename(for mimeType: String?) -> String {
        let normalized = (mimeType ?? "").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        if normalized.hasPrefix("image/") { return "image" }
        if normalized.hasPrefix("video/") { return "video" }
        if normalized.hasPrefix("audio/") { return "audio" }
        if normalized.hasPrefix("application/pdf") { return "document" }
        return "download"
    }

    private static func defaultFilename(for mimeType: String?) -> String {
        let base = defaultBasename(for: mimeType)
        if let ext = extensionForMIME(mimeType) {
            return base + ext
        }
        return base
    }
}
