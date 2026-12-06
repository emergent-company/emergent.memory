package extraction

import (
	"encoding/base64"
	"io"
	"log/slog"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/xberg"
)

// An image-only document (a photo/scan upload with no OCR-able text) must not
// be failed as an empty parse: the persisted image is the document's content
// (#2002). A text document carrying only a decorative figure still fails, so a
// logo-only DOCX keeps the #243 behaviour.
func TestEmptyParseIsFatal(t *testing.T) {
	cases := []struct {
		name         string
		content      string
		images       int
		visualSource bool
		wantFatal    bool
	}{
		{name: "no text and no images", content: "   \n\t", images: 0, visualSource: false, wantFatal: true},
		{name: "no text, image upload persisted", content: "", images: 1, visualSource: true, wantFatal: false},
		{name: "no text, image upload but persist failed", content: "", images: 0, visualSource: true, wantFatal: true},
		{name: "no text, only a decorative figure", content: "", images: 1, visualSource: false, wantFatal: true},
		{name: "text and no images", content: "hello", images: 0, visualSource: false, wantFatal: false},
		{name: "text and images", content: "hello", images: 2, visualSource: false, wantFatal: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := emptyParseIsFatal(tc.content, tc.images, tc.visualSource); got != tc.wantFatal {
				t.Fatalf("emptyParseIsFatal(%q, %d, %v) = %v, want %v", tc.content, tc.images, tc.visualSource, got, tc.wantFatal)
			}
		})
	}
}

// Xberg 1.3.0 returns image bytes base64-encoded in data_base64, with a bare
// format name and page_number. A malformed payload is skipped, not fatal, so
// one bad figure cannot lose the document's text.
func TestDecodeExtractedImages(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	good := base64.StdEncoding.EncodeToString([]byte("png-bytes"))

	got := decodeExtractedImages([]xberg.ExtractedImage{
		{PageNumber: 1, Format: "png", DataBase64: good},
		{PageNumber: 2, Format: "png", DataBase64: "!!!not-base64!!!"},
		{PageNumber: 3, Format: "png", DataBase64: ""},
		// SVG is active content served back through a signed URL: never stored.
		{PageNumber: 4, Format: "svg", DataBase64: good},
	}, log)

	if len(got) != 1 {
		t.Fatalf("decoded %d images, want 1 (invalid, empty and non-raster payloads skipped)", len(got))
	}
	if got[0].Page != 1 || got[0].MIMEType != "image/png" || string(got[0].Data) != "png-bytes" {
		t.Fatalf("unexpected decoded image: %+v", got[0])
	}
}

func TestDecodeExtractedImagesEmptyInput(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if got := decodeExtractedImages(nil, log); got != nil {
		t.Fatalf("want nil for no images, got %v", got)
	}
}

// A dense PDF can report thousands of raster fragments. Decoding stops at the
// parse cap so one document cannot allocate unbounded memory; the persist path
// would discard the surplus anyway.
func TestDecodeExtractedImagesCapsCount(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	payload := base64.StdEncoding.EncodeToString([]byte("bytes"))

	images := make([]xberg.ExtractedImage, maxImagesPerParse+50)
	for i := range images {
		images[i] = xberg.ExtractedImage{PageNumber: 1, Format: "png", DataBase64: payload}
	}

	if got := decodeExtractedImages(images, log); len(got) != maxImagesPerParse {
		t.Fatalf("decoded %d images, want the %d cap", len(got), maxImagesPerParse)
	}
}
