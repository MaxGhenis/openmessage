import Foundation
import XCTest
@testable import OpenMessage

final class WebViewDownloadPolicyTests: XCTestCase {
    private let page = URL(string: "http://127.0.0.1:7007/?conversation=a")!

    func testOnlyTheAppsOwnFilesAreSavedFromALink() {
        func clicked(_ link: String, on page: URL?) -> WebViewNavigationActionDecision {
            WebViewDownloadPolicy.navigationActionDecision(
                shouldPerformDownload: false, isLinkActivated: true, hasTargetFrame: false,
                url: URL(string: link)!, pageURL: page
            )
        }
        XCTAssertEqual(clicked("http://127.0.0.1:7007/api/media/msg-1?v=2", on: page), .download)
        for link in [
            "http://127.0.0.1:7008/api/media/msg-1", "https://127.0.0.1:7007/api/media/msg-1",
            "http://example.com:7007/api/media/msg-1", "http://127.0.0.1:7007/other",
        ] {
            XCTAssertEqual(clicked(link, on: page), .openExternally(URL(string: link)!), link)
        }
        let file = "http://127.0.0.1:7007/api/media/msg-1"
        XCTAssertEqual(clicked(file, on: nil), .openExternally(URL(string: file)!))
    }

    func testDownloadNavigationOverridesExternalLinkRouting() {
        let httpMedia = URL(string: "http://127.0.0.1:7007/api/media/msg-1?download=1")!
        XCTAssertEqual(
            WebViewDownloadPolicy.navigationActionDecision(
                shouldPerformDownload: true,
                isLinkActivated: true,
                hasTargetFrame: false,
                url: httpMedia,
                pageURL: page
            ),
            .download
        )

        let blobMedia = URL(string: "blob:http://127.0.0.1:7007/00000000-0000-0000-0000-000000000001")!
        XCTAssertEqual(
            WebViewDownloadPolicy.navigationActionDecision(
                shouldPerformDownload: true,
                isLinkActivated: true,
                hasTargetFrame: true,
                url: blobMedia,
                pageURL: page
            ),
            .download
        )
    }

    func testRegularLinksAndNonDownloadBlobLinksRouteSafely() {
        let external = URL(string: "https://example.com/docs")!
        XCTAssertEqual(
            WebViewDownloadPolicy.navigationActionDecision(
                shouldPerformDownload: false,
                isLinkActivated: true,
                hasTargetFrame: false,
                url: external,
                pageURL: page
            ),
            .openExternally(external)
        )

        let blobURL = URL(string: "blob:http://127.0.0.1:7007/1234")!
        XCTAssertEqual(
            WebViewDownloadPolicy.navigationActionDecision(
                shouldPerformDownload: false,
                isLinkActivated: true,
                hasTargetFrame: true,
                url: blobURL,
                pageURL: page
            ),
            .cancel
        )

        XCTAssertEqual(
            WebViewDownloadPolicy.navigationActionDecision(
                shouldPerformDownload: false,
                isLinkActivated: false,
                hasTargetFrame: true,
                url: URL(string: "http://127.0.0.1:7007/")!,
                pageURL: page
            ),
            .allow
        )
    }

    func testShouldDownloadResponseChecksAttachmentAndMimeCapabilityOnMainFrame() {
        let url = URL(string: "http://127.0.0.1:7007/api/media/msg-1?download=1")!
        let attachmentResp = HTTPURLResponse(
            url: url,
            statusCode: 200,
            httpVersion: nil,
            headerFields: ["Content-Disposition": "attachment; filename=\"photo.png\""]
        )
        let inlineResp = HTTPURLResponse(
            url: url,
            statusCode: 200,
            httpVersion: nil,
            headerFields: ["Content-Disposition": "inline; filename=\"preview.pdf\""]
        )

        XCTAssertTrue(WebViewDownloadPolicy.shouldDownloadResponse(
            isForMainFrame: true,
            canShowMIMEType: true,
            response: attachmentResp
        ))
        XCTAssertFalse(WebViewDownloadPolicy.shouldDownloadResponse(
            isForMainFrame: false,
            canShowMIMEType: true,
            response: attachmentResp
        ))
        XCTAssertFalse(WebViewDownloadPolicy.shouldDownloadResponse(
            isForMainFrame: true,
            canShowMIMEType: true,
            response: inlineResp
        ))
        XCTAssertTrue(WebViewDownloadPolicy.shouldDownloadResponse(
            isForMainFrame: true,
            canShowMIMEType: false,
            response: inlineResp
        ))
    }

    func testSanitizedFilenameStripsTraversalAndAppliesMimeFallbacks() {
        XCTAssertEqual(
            WebViewDownloadPolicy.sanitizedFilename(suggestedFilename: "../../evil.png", mimeType: "image/png"),
            "evil.png"
        )
        XCTAssertEqual(
            WebViewDownloadPolicy.sanitizedFilename(suggestedFilename: "Unknown", mimeType: "image/png"),
            "image.png"
        )
        XCTAssertEqual(
            WebViewDownloadPolicy.sanitizedFilename(suggestedFilename: "attachment", mimeType: "video/quicktime"),
            "video.mov"
        )
        XCTAssertEqual(
            WebViewDownloadPolicy.sanitizedFilename(suggestedFilename: "holiday-clip", mimeType: "video/mp4"),
            "holiday-clip.mp4"
        )
        XCTAssertEqual(
            WebViewDownloadPolicy.sanitizedFilename(suggestedFilename: "IMG_1583.jpeg", mimeType: "image/jpeg"),
            "IMG_1583.jpeg"
        )
        XCTAssertEqual(
            WebViewDownloadPolicy.sanitizedFilename(suggestedFilename: "", mimeType: "image/tiff"),
            "image.tiff"
        )
    }
}
