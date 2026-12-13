package xberg

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestError_Error(t *testing.T) {
	tests := []struct {
		name     string
		err      *Error
		expected string
	}{
		{
			name: "message only",
			err: &Error{
				Message: "Something went wrong",
			},
			expected: "Something went wrong",
		},
		{
			name: "message with detail",
			err: &Error{
				Message: "Parse error",
				Detail:  "invalid JSON at line 5",
			},
			expected: "Parse error: invalid JSON at line 5",
		},
		{
			name: "empty message",
			err: &Error{
				Message: "",
			},
			expected: "",
		},
		{
			name: "empty detail is ignored",
			err: &Error{
				Message: "Error occurred",
				Detail:  "",
			},
			expected: "Error occurred",
		},
		{
			name: "full error with status code",
			err: &Error{
				Message:    "Not found",
				Detail:     "file does not exist",
				StatusCode: 404,
			},
			expected: "Not found: file does not exist",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.err.Error()
			if result != tt.expected {
				t.Errorf("Error() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestGetHumanFriendlyMessage(t *testing.T) {
	tests := []struct {
		name      string
		technical string
		detail    string
		expected  string
	}{
		{
			name:      "no txBody found",
			technical: "Parse error",
			detail:    "No txBody found in slide",
			expected:  "This PowerPoint file contains shapes without text content that cannot be parsed.",
		},
		{
			name:      "unsupported file format",
			technical: "Unsupported file format",
			detail:    "",
			expected:  "This file format is not supported for text extraction.",
		},
		{
			name:      "invalid PDF",
			technical: "Invalid PDF structure",
			detail:    "",
			expected:  "This PDF file appears to be corrupted or invalid.",
		},
		{
			name:      "invalid file",
			technical: "Invalid file header",
			detail:    "",
			expected:  "This file appears to be corrupted or in an unrecognized format.",
		},
		{
			name:      "empty content",
			technical: "Empty content returned",
			detail:    "",
			expected:  "No text content could be extracted from this file.",
		},
		{
			name:      "file too large",
			technical: "File too large to process",
			detail:    "",
			expected:  "This file exceeds the maximum size limit for processing.",
		},
		{
			name:      "processing timeout",
			technical: "Processing timeout exceeded",
			detail:    "",
			expected:  "The file took too long to process.",
		},
		{
			name:      "LibreOffice required",
			technical: "LibreOffice conversion failed",
			detail:    "",
			expected:  "This file format requires LibreOffice for conversion, which is not available.",
		},
		{
			name:      "libreoffice lowercase",
			technical: "libreoffice not available",
			detail:    "",
			expected:  "This file format requires LibreOffice for conversion, which is not available.",
		},
		{
			name:      "soffice not found",
			technical: "Command failed",
			detail:    "soffice not found in PATH",
			expected:  "LibreOffice is not installed. Legacy Office formats require LibreOffice.",
		},
		{
			name:      "unknown error with detail",
			technical: "Unknown error",
			detail:    "something specific happened",
			expected:  "Unknown error (something specific happened)",
		},
		{
			name:      "unknown error without detail",
			technical: "Some technical error",
			detail:    "",
			expected:  "Some technical error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getHumanFriendlyMessage(tt.technical, tt.detail)
			if result != tt.expected {
				t.Errorf("getHumanFriendlyMessage(%q, %q) = %q, want %q",
					tt.technical, tt.detail, result, tt.expected)
			}
		})
	}
}

func TestShouldUseXberg(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		filename string
		expected bool
	}{
		// Plain text MIME types - should NOT use Xberg
		{
			name:     "plain text mime type",
			mimeType: "text/plain",
			filename: "document.txt",
			expected: false,
		},
		{
			name:     "markdown mime type",
			mimeType: "text/markdown",
			filename: "README.md",
			expected: false,
		},
		{
			name:     "JSON mime type",
			mimeType: "application/json",
			filename: "data.json",
			expected: false,
		},
		{
			name:     "XML mime type",
			mimeType: "application/xml",
			filename: "config.xml",
			expected: false,
		},
		{
			name:     "YAML mime type",
			mimeType: "application/x-yaml",
			filename: "config.yaml",
			expected: false,
		},
		{
			name:     "CSV mime type",
			mimeType: "text/csv",
			filename: "data.csv",
			expected: false,
		},

		// Plain text extensions (no mime type) - should NOT use Xberg
		{
			name:     "txt extension only",
			mimeType: "",
			filename: "document.txt",
			expected: false,
		},
		{
			name:     "md extension only",
			mimeType: "",
			filename: "README.md",
			expected: false,
		},
		{
			name:     "markdown extension",
			mimeType: "",
			filename: "notes.markdown",
			expected: false,
		},
		{
			name:     "json extension only",
			mimeType: "",
			filename: "config.json",
			expected: false,
		},
		{
			name:     "yaml extension",
			mimeType: "",
			filename: "config.yaml",
			expected: false,
		},
		{
			name:     "yml extension",
			mimeType: "",
			filename: "config.yml",
			expected: false,
		},
		{
			name:     "toml extension",
			mimeType: "",
			filename: "settings.toml",
			expected: false,
		},
		{
			name:     "csv extension only",
			mimeType: "",
			filename: "data.csv",
			expected: false,
		},
		{
			name:     "tsv extension",
			mimeType: "",
			filename: "data.tsv",
			expected: false,
		},
		{
			name:     "xml extension only",
			mimeType: "",
			filename: "config.xml",
			expected: false,
		},

		// Non-plain text types - SHOULD use Xberg
		{
			name:     "PDF file",
			mimeType: "application/pdf",
			filename: "document.pdf",
			expected: true,
		},
		{
			name:     "Word document",
			mimeType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			filename: "document.docx",
			expected: true,
		},
		{
			name:     "PowerPoint file",
			mimeType: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
			filename: "slides.pptx",
			expected: true,
		},
		{
			name:     "unknown file type",
			mimeType: "",
			filename: "unknown.xyz",
			expected: true,
		},
		{
			name:     "no mime or filename",
			mimeType: "",
			filename: "",
			expected: true,
		},

		// Case insensitivity for extensions
		{
			name:     "uppercase TXT extension",
			mimeType: "",
			filename: "DOCUMENT.TXT",
			expected: false,
		},
		{
			name:     "mixed case MD extension",
			mimeType: "",
			filename: "README.Md",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ShouldUseXberg(tt.mimeType, tt.filename)
			if result != tt.expected {
				t.Errorf("ShouldUseXberg(%q, %q) = %v, want %v",
					tt.mimeType, tt.filename, result, tt.expected)
			}
		})
	}
}

func TestCanExtract(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		filename string
		want     bool
	}{
		{"plain text by mime", "text/plain", "notes.txt", true},
		{"markdown by extension only", "application/octet-stream", "notes.md", true},
		{"csv with generic mime", "application/octet-stream", "rows.csv", true},
		{"pdf", "application/pdf", "report.pdf", true},
		{"docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "report.docx", true},
		// Go's content sniffing reports application/octet-stream for OLE
		// containers, so the extension is the only evidence of a document.
		{"legacy doc by extension", "application/octet-stream", "legacy.doc", true},
		{"legacy xls by extension", "application/octet-stream", "sheet.xls", true},
		{"image for OCR", "image/png", "scan.png", true},
		{"email", "message/rfc822", "mail.eml", true},
		{"unknown binary", "application/octet-stream", "data.bin", false},
		{"unknown binary without extension", "application/octet-stream", "blob", false},
		{"unknown text-ish type", "application/x-made-up", "thing.xyz", false},
		// Sniffing and browsers attach parameters; every set in this package
		// keys on the bare media type.
		{"plain text with charset parameter", "text/plain; charset=utf-8", "notes.log", true},
		{"plain text without a known extension", "text/plain; charset=utf-8", "README", true},
		{"pdf with a parameter", "application/pdf; charset=binary", "report.pdf", true},
		{"client-named text subtype", "text/x-python", "script.py", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CanExtract(tt.mimeType, tt.filename); got != tt.want {
				t.Errorf("CanExtract(%q, %q) = %v, want %v", tt.mimeType, tt.filename, got, tt.want)
			}
		})
	}
}

func TestIsAudioFile(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		filename string
		want     bool
	}{
		{"audio by mime", "audio/mpeg", "recording.bin", true},
		{"audio by mime with parameter", "audio/ogg; codecs=opus", "recording.bin", true},
		// A browser or curl sends these as a generic or video type.
		{"flac on a generic sniff", "application/octet-stream", "memo.flac", true},
		{"opus on a generic sniff", "application/octet-stream", "memo.opus", true},
		{"webm sniffed as video", "video/webm", "memo.webm", true},
		{"unknown binary", "application/octet-stream", "data.bin", false},
		{"document", "application/pdf", "report.pdf", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsAudioFile(tt.mimeType, tt.filename); got != tt.want {
				t.Errorf("IsAudioFile(%q, %q) = %v, want %v", tt.mimeType, tt.filename, got, tt.want)
			}
		})
	}
}

func TestIsImageFile(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		filename string
		want     bool
	}{
		{"image by mime", "image/png", "figure.bin", true},
		{"image by mime with parameter", "image/jpeg; charset=binary", "figure.bin", true},
		// SVG is active content served back through a signed URL, so it is not
		// a storable image even though it is a visual document.
		{"svg is not a storable image", "image/svg+xml", "diagram.svg", false},
		{"svg extension alone is not enough", "application/octet-stream", "diagram.svg", false},
		// A client that sends a photo as a generic type still names the extension.
		{"photo on a generic sniff", "application/octet-stream", "scan.JPG", true},
		{"tiff extension", "application/octet-stream", "page.tif", true},
		{"document is not an image", "application/pdf", "report.pdf", false},
		{"unknown binary", "application/octet-stream", "data.bin", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsImageFile(tt.mimeType, tt.filename); got != tt.want {
				t.Errorf("IsImageFile(%q, %q) = %v, want %v", tt.mimeType, tt.filename, got, tt.want)
			}
		})
	}
}

func TestStorableImageMIME(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		want     string
	}{
		{"png", "image/png", "image/png"},
		{"jpeg with parameters", "image/jpeg; charset=binary", "image/jpeg"},
		{"canonicalises case", "IMAGE/PNG", "image/png"},
		{"generic type is not an image", "application/octet-stream", ""},
		// SVG is active content and never storable, whatever names it.
		{"svg", "image/svg+xml", ""},
		{"other image type", "image/x-icon", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StorableImageMIME(tt.mimeType); got != tt.want {
				t.Errorf("StorableImageMIME(%q) = %q, want %q", tt.mimeType, got, tt.want)
			}
		})
	}
}

func TestNormalizeMIMEType(t *testing.T) {
	tests := map[string]string{
		"":                            "",
		"text/plain":                  "text/plain",
		"text/plain; charset=utf-8":   "text/plain",
		"APPLICATION/PDF":             "application/pdf",
		"text/csv; header=present":    "text/csv",
		"application/octet-stream ; ": "application/octet-stream",
	}
	for in, want := range tests {
		if got := normalizeMIMEType(in); got != want {
			t.Errorf("normalizeMIMEType(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsEmailFile(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		filename string
		expected bool
	}{
		// Email MIME types
		{
			name:     "RFC822 mime type",
			mimeType: "message/rfc822",
			filename: "email.eml",
			expected: true,
		},
		{
			name:     "MS Outlook mime type",
			mimeType: "application/vnd.ms-outlook",
			filename: "message.msg",
			expected: true,
		},

		// Email file extensions (no mime type)
		{
			name:     "eml extension only",
			mimeType: "",
			filename: "message.eml",
			expected: true,
		},
		{
			name:     "msg extension only",
			mimeType: "",
			filename: "outlook.msg",
			expected: true,
		},

		// Case insensitivity
		{
			name:     "uppercase EML extension",
			mimeType: "",
			filename: "MESSAGE.EML",
			expected: true,
		},
		{
			name:     "mixed case MSG extension",
			mimeType: "",
			filename: "Email.Msg",
			expected: true,
		},

		// Non-email files
		{
			name:     "PDF file",
			mimeType: "application/pdf",
			filename: "document.pdf",
			expected: false,
		},
		{
			name:     "text file",
			mimeType: "text/plain",
			filename: "notes.txt",
			expected: false,
		},
		{
			name:     "empty inputs",
			mimeType: "",
			filename: "",
			expected: false,
		},
		{
			name:     "unknown extension",
			mimeType: "",
			filename: "file.xyz",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsEmailFile(tt.mimeType, tt.filename)
			if result != tt.expected {
				t.Errorf("IsEmailFile(%q, %q) = %v, want %v",
					tt.mimeType, tt.filename, result, tt.expected)
			}
		})
	}
}

func TestIsXbergSupported(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		expected bool
	}{
		// Supported MIME types
		{
			name:     "PDF",
			mimeType: "application/pdf",
			expected: true,
		},
		{
			name:     "Word docx",
			mimeType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			expected: true,
		},
		{
			name:     "PowerPoint pptx",
			mimeType: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
			expected: true,
		},
		{
			name:     "Excel xlsx",
			mimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
			expected: true,
		},
		{
			name:     "legacy Word doc",
			mimeType: "application/msword",
			expected: true,
		},
		{
			name:     "legacy Excel xls",
			mimeType: "application/vnd.ms-excel",
			expected: true,
		},
		{
			name:     "legacy PowerPoint ppt",
			mimeType: "application/vnd.ms-powerpoint",
			expected: true,
		},
		{
			name:     "HTML",
			mimeType: "text/html",
			expected: true,
		},
		{
			name:     "SVG",
			mimeType: "image/svg+xml",
			expected: true,
		},
		{
			name:     "RTF",
			mimeType: "application/rtf",
			expected: true,
		},
		{
			name:     "ZIP",
			mimeType: "application/zip",
			expected: true,
		},

		// Unsupported MIME types
		{
			name:     "plain text",
			mimeType: "text/plain",
			expected: false,
		},
		{
			name:     "JSON",
			mimeType: "application/json",
			expected: false,
		},
		{
			name:     "unknown type",
			mimeType: "application/unknown",
			expected: false,
		},
		{
			name:     "empty string",
			mimeType: "",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsXbergSupported(tt.mimeType)
			if result != tt.expected {
				t.Errorf("IsXbergSupported(%q) = %v, want %v",
					tt.mimeType, result, tt.expected)
			}
		})
	}
}

func TestPlainTextMIMETypes(t *testing.T) {
	// Verify expected MIME types are in the map
	expectedTypes := []string{
		"text/plain",
		"text/markdown",
		"text/csv",
		"text/tab-separated-values",
		"text/xml",
		"application/json",
		"application/xml",
		"application/x-yaml",
		"text/yaml",
		"application/toml",
	}

	for _, mimeType := range expectedTypes {
		if !PlainTextMIMETypes[mimeType] {
			t.Errorf("PlainTextMIMETypes missing expected type: %q", mimeType)
		}
	}
}

func TestPlainTextExtensions(t *testing.T) {
	// Verify expected extensions are in the map
	expectedExts := []string{
		".txt",
		".md",
		".markdown",
		".csv",
		".tsv",
		".json",
		".xml",
		".yaml",
		".yml",
		".toml",
	}

	for _, ext := range expectedExts {
		if !PlainTextExtensions[ext] {
			t.Errorf("PlainTextExtensions missing expected extension: %q", ext)
		}
	}
}

func TestEmailMIMETypes(t *testing.T) {
	// Verify expected MIME types are in the map
	expectedTypes := []string{
		"message/rfc822",
		"application/vnd.ms-outlook",
	}

	for _, mimeType := range expectedTypes {
		if !EmailMIMETypes[mimeType] {
			t.Errorf("EmailMIMETypes missing expected type: %q", mimeType)
		}
	}
}

func TestEmailExtensions(t *testing.T) {
	// Verify expected extensions are in the map
	expectedExts := []string{
		".eml",
		".msg",
	}

	for _, ext := range expectedExts {
		if !EmailExtensions[ext] {
			t.Errorf("EmailExtensions missing expected extension: %q", ext)
		}
	}
}

// newExtractTestClient returns a Client wired to an httptest server running
// handler, with the same unexported configuration NewClient would produce.
// It lives in the same package so it can set the internal fields.
func newExtractTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Client{
		httpClient: srv.Client(),
		baseURL:    srv.URL,
		timeout:    5 * time.Second,
		enabled:    true,
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// TestExtractText_DecodesSingleResultEnvelope pins the /extract envelope
// contract: the response is {"results":[...],"errors":[...],"summary":{}} (not
// a bare array), and the sole result is decoded into the returned ExtractResult.
func TestExtractText_DecodesSingleResultEnvelope(t *testing.T) {
	var gotPath string
	c := newExtractTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"results": [{
				"content": "hello world",
				"metadata": {"page_count": 2, "title": "Doc"},
				"tables": [],
				"images": []
			}],
			"errors": [],
			"summary": {"num_files": 1}
		}`)
	})

	got, err := c.ExtractText(context.Background(), []byte("pdf-bytes"), "doc.pdf", "application/pdf", nil)
	if err != nil {
		t.Fatalf("ExtractText() error = %v, want nil", err)
	}
	if gotPath != "/extract" {
		t.Errorf("request path = %q, want %q", gotPath, "/extract")
	}
	if got.Content != "hello world" {
		t.Errorf("Content = %q, want %q", got.Content, "hello world")
	}
	if got.Metadata == nil {
		t.Fatal("Metadata = nil, want decoded metadata")
	}
	if got.Metadata.PageCount == nil || *got.Metadata.PageCount != 2 {
		t.Errorf("Metadata.PageCount = %v, want 2", got.Metadata.PageCount)
	}
	if got.Metadata.Title != "Doc" {
		t.Errorf("Metadata.Title = %q, want %q", got.Metadata.Title, "Doc")
	}
}

// TestExtractText_DecodesExtractedImages pins Xberg 1.3.0's image JSON. The
// default `data` field is an integer array; the usable bytes are in
// `data_base64`, the page is `page_number`, and `format` is a bare name.
// Decoding `data` into a string (the previous struct) made every parse whose
// response carried images fail with a json type error.
func TestExtractText_DecodesExtractedImages(t *testing.T) {
	c := newExtractTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"results": [{
				"content": "text around a figure",
				"images": [{
					"data": [137, 80, 78, 71],
					"data_base64": "aGVsbG8=",
					"format": "png",
					"image_index": 0,
					"page_number": 2,
					"width": 10,
					"height": 20,
					"image_kind": "figure"
				}]
			}],
			"errors": []
		}`)
	})

	got, err := c.ExtractText(context.Background(), []byte("pdf-bytes"), "doc.pdf", "application/pdf", &ExtractOptions{ExtractImages: true})
	if err != nil {
		t.Fatalf("ExtractText() error = %v, want nil", err)
	}
	if len(got.Images) != 1 {
		t.Fatalf("Images = %d, want 1", len(got.Images))
	}
	img := got.Images[0]
	if img.DataBase64 != "aGVsbG8=" {
		t.Errorf("DataBase64 = %q, want %q", img.DataBase64, "aGVsbG8=")
	}
	if img.Format != "png" {
		t.Errorf("Format = %q, want %q", img.Format, "png")
	}
	if img.PageNumber != 2 {
		t.Errorf("PageNumber = %d, want 2", img.PageNumber)
	}
}

// TestExtractText_RequestsImageExtraction pins the request config: Xberg 1.3.0
// returns images only when config.images is present (a per-request config
// replaces the server default), and only carries bytes in data_base64 when
// include_data_base64 is set.
func TestExtractText_RequestsImageExtraction(t *testing.T) {
	tests := []struct {
		name       string
		opts       *ExtractOptions
		wantImages bool
	}{
		{name: "images requested", opts: &ExtractOptions{OCRLanguage: "eng", OCRBackend: "tesseract", ExtractImages: true}, wantImages: true},
		{name: "images not requested", opts: &ExtractOptions{OCRLanguage: "eng", OCRBackend: "tesseract"}, wantImages: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotConfig struct {
				Images *struct {
					ExtractImages     bool `json:"extract_images"`
					IncludeDataBase64 bool `json:"include_data_base64"`
					MaxImageDimension int  `json:"max_image_dimension"`
				} `json:"images"`
			}

			c := newExtractTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Fatalf("ParseMultipartForm() error = %v", err)
				}
				raw := r.FormValue("config")
				if raw == "" {
					t.Fatal("config field missing from multipart request")
				}
				if err := json.Unmarshal([]byte(raw), &gotConfig); err != nil {
					t.Fatalf("config is not valid JSON: %v (raw=%q)", err, raw)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"content":"ok"}],"errors":[]}`)
			})

			if _, err := c.ExtractText(context.Background(), []byte("bytes"), "doc.pdf", "application/pdf", tt.opts); err != nil {
				t.Fatalf("ExtractText() error = %v, want nil", err)
			}

			if !tt.wantImages {
				if gotConfig.Images != nil {
					t.Fatalf("config.images = %+v, want it absent when images are not requested", gotConfig.Images)
				}
				return
			}
			if gotConfig.Images == nil {
				t.Fatal("config.images missing: Xberg would return no images at all")
			}
			if !gotConfig.Images.ExtractImages {
				t.Error("config.images.extract_images = false, want true")
			}
			if !gotConfig.Images.IncludeDataBase64 {
				t.Error("config.images.include_data_base64 = false, want true (data is an integer array)")
			}
			if gotConfig.Images.MaxImageDimension <= 0 {
				t.Errorf("config.images.max_image_dimension = %d, want a positive bound", gotConfig.Images.MaxImageDimension)
			}
		})
	}
}

// TestExtractText_SelectsFirstResultFromMultiResultEnvelope pins which result is
// selected when the envelope carries more than one: the client returns
// results[0]. With the current single-file upload there should only ever be one
// result, but the selection rule is deliberate and must not silently change.
func TestExtractText_SelectsFirstResultFromMultiResultEnvelope(t *testing.T) {
	c := newExtractTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"content":"first"},{"content":"second"}],"errors":[],"summary":{}}`)
	})

	got, err := c.ExtractText(context.Background(), []byte("pdf-bytes"), "doc.pdf", "application/pdf", nil)
	if err != nil {
		t.Fatalf("ExtractText() error = %v, want nil", err)
	}
	if got.Content != "first" {
		t.Errorf("Content = %q, want %q (results[0] is selected)", got.Content, "first")
	}
}

// TestExtractText_SurfacesPerInputErrors pins how a per-input failure surfaces:
// when the envelope has no results but carries errors, the first error's `error`
// (falling back to `message`) is run through the friendly-message mapping while
// the joined "file: message" list is preserved as Error.Detail.
func TestExtractText_SurfacesPerInputErrors(t *testing.T) {
	c := newExtractTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"results": [],
			"errors": [{"message": "could not parse", "error": "Invalid PDF", "file": "broken.pdf"}],
			"summary": {"num_files": 1}
		}`)
	})

	_, err := c.ExtractText(context.Background(), []byte("bad-pdf"), "broken.pdf", "application/pdf", nil)
	if err == nil {
		t.Fatal("ExtractText() error = nil, want an error for a per-input failure")
	}

	xe, ok := errors.AsType[*Error](err)
	if !ok {
		t.Fatalf("error = %T (%v), want *xberg.Error", err, err)
	}
	if xe.Message != "This PDF file appears to be corrupted or invalid." {
		t.Errorf("Message = %q, want the friendly Invalid PDF message", xe.Message)
	}
	if xe.Detail != "broken.pdf: could not parse" {
		t.Errorf("Detail = %q, want %q", xe.Detail, "broken.pdf: could not parse")
	}
	// The envelope arrived on a 2xx response, so the synthesized Error carries
	// the HTTP status of the response rather than a dedicated error code.
	if xe.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want %d", xe.StatusCode, http.StatusOK)
	}
}

// TestExtractText_JoinsMultiplePerInputErrors pins the detail join for an
// envelope with several failed inputs.
func TestExtractText_JoinsMultiplePerInputErrors(t *testing.T) {
	c := newExtractTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"results": [],
			"errors": [
				{"error": "Invalid PDF", "file": "a.pdf"},
				{"error": "Unsupported file format", "file": "b.docx"}
			],
			"summary": {"num_files": 2}
		}`)
	})

	_, err := c.ExtractText(context.Background(), []byte("bytes"), "a.pdf", "application/pdf", nil)
	xe, ok := errors.AsType[*Error](err)
	if !ok {
		t.Fatalf("error = %T (%v), want *xberg.Error", err, err)
	}
	wantDetail := "a.pdf: Invalid PDF; b.docx: Unsupported file format"
	if xe.Detail != wantDetail {
		t.Errorf("Detail = %q, want %q", xe.Detail, wantDetail)
	}
}

// TestExtractText_SendsOCRLanguageAsString pins Xberg's documented
// ocr.language contract: a single string, not an array. Multiple languages are
// joined with "+" (e.g. "eng+deu"), exactly as kreuzberg's OcrConfig takes
// them. Sending an array previously made /extract return 400 "invalid type:
// sequence, expected a string".
func TestExtractText_SendsOCRLanguageAsString(t *testing.T) {
	tests := []struct {
		name     string
		language string
	}{
		{name: "single language", language: "eng"},
		{name: "multiple languages joined with plus", language: "eng+deu"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotConfig struct {
				OCR struct {
					Backend  string `json:"backend"`
					Language string `json:"language"`
				} `json:"ocr"`
				ForceOCR bool `json:"force_ocr"`
			}

			c := newExtractTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Fatalf("ParseMultipartForm() error = %v", err)
				}
				files := r.MultipartForm.File["files"]
				if len(files) != 1 || files[0].Filename != "doc.pdf" {
					t.Errorf("files = %v, want one part named doc.pdf", files)
				}
				raw := r.FormValue("config")
				if raw == "" {
					t.Fatal("config field missing from multipart request")
				}

				// The wire type must be a JSON string; decoding into []string
				// succeeds here only after the regression, so assert on the
				// decoded generic value as well as the documented struct.
				var generic struct {
					OCR map[string]any `json:"ocr"`
				}
				if err := json.Unmarshal([]byte(raw), &generic); err != nil {
					t.Fatalf("config is not valid JSON: %v (raw=%q)", err, raw)
				}
				lang, ok := generic.OCR["language"].(string)
				if !ok {
					t.Fatalf("ocr.language = %#v (%T), want a JSON string", generic.OCR["language"], generic.OCR["language"])
				}
				if lang != tt.language {
					t.Errorf("ocr.language = %q, want %q", lang, tt.language)
				}

				if err := json.Unmarshal([]byte(raw), &gotConfig); err != nil {
					t.Fatalf("config does not match documented shape: %v (raw=%q)", err, raw)
				}

				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"content":"ok"}],"errors":[]}`)
			})

			got, err := c.ExtractText(context.Background(), []byte("bytes"), "doc.pdf", "application/pdf", &ExtractOptions{
				OCRLanguage: tt.language,
			})
			if err != nil {
				t.Fatalf("ExtractText() error = %v, want nil", err)
			}
			if got.Content != "ok" {
				t.Errorf("Content = %q, want %q", got.Content, "ok")
			}
			if gotConfig.OCR.Backend != "tesseract" {
				t.Errorf("ocr.backend = %q, want %q", gotConfig.OCR.Backend, "tesseract")
			}
			if gotConfig.OCR.Language != tt.language {
				t.Errorf("ocr.language = %q, want %q", gotConfig.OCR.Language, tt.language)
			}
		})
	}
}
