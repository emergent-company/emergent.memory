import Foundation

/// What the share sheet handed us, normalised.
///
/// The share sheet is deliberately loose: Safari hands over a URL plus the page
/// title, Photos hands over a file-backed image (often HEIC), Files hands over a
/// security-scoped file of any type, and some apps only supply text. This
/// flattens all of that into the one thing the compose sheet can render.
///
/// Lives in `Shared/` rather than beside the loader so the host app's test
/// bundle can exercise the preview rules; both targets compile this folder.
struct SharedPayload {
    enum Kind: Equatable {
        /// A link (optionally with selected text and a page title).
        case link
        /// A file to upload.
        case file
        /// Plain text that is not a link.
        case text
    }

    var kind: Kind
    var url: URL?
    var title: String?
    var text: String?
    /// File bytes, copied out of the provider's temporary location.
    var fileData: Data?
    var fileName: String?
    var contentType: String?

    var isFile: Bool {
        kind == .file
    }

    var hasContent: Bool {
        switch kind {
        case .link: url != nil
        case .file: fileData != nil
        case .text: !(text ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        }
    }

    /// What the compose sheet shows above the comment field.
    var previewTitle: String {
        switch kind {
        case .link:
            if let title, !title.isEmpty {
                return title
            }
            return url?.host() ?? url?.absoluteString ?? ""
        case .file:
            return fileName ?? "Shared file"
        case .text:
            return (text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        }
    }

    /// The second line of the preview card. Only a link (host and selection) and
    /// a file (type and size) say something the title does not; a text capture's
    /// title *is* the text, so any detail here would repeat it.
    var previewDetail: String {
        switch kind {
        case .link:
            var parts: [String] = []
            if let host = url?.host() {
                parts.append(host)
            }
            if let text, !text.isEmpty {
                parts.append(text.count > 120 ? String(text.prefix(120)) + "…" : text)
            }
            return parts.joined(separator: " · ")
        case .file:
            let size = ByteCountFormatter.string(
                fromByteCount: Int64(fileData?.count ?? 0), countStyle: .file
            )
            return [contentType ?? "file", size].joined(separator: " · ")
        case .text:
            return ""
        }
    }

    var symbolName: String {
        switch kind {
        case .link: "link"
        case .file: "doc"
        case .text: "text.quote"
        }
    }
}
