package extraction

import (
	"encoding/base64"
	"io"
	"log/slog"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/xberg"
)

// An image-only document (a scan with no OCR-able text) must not be failed as
// an empty parse: the persisted image is the document's content (#2002).
func TestEmptyParseIsFatal(t *testing.T) {
	cases := []struct {
		name      string
		content   string
		images    int
		wantFatal bool
	}{
		{name: "no text and no images", content: "   \n\t", images: 0, wantFatal: true},
		{name: "no text but an image", content: "", images: 1, wantFatal: false},
		{name: "text and no images", content: "hello", images: 0, wantFatal: false},
		{name: "text and images", content: "hello", images: 2, wantFatal: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := emptyParseIsFatal(tc.content, tc.images); got != tc.wantFatal {
				t.Fatalf("emptyParseIsFatal(%q, %d) = %v, want %v", tc.content, tc.images, got, tc.wantFatal)
			}
		})
	}
}

// Xberg returns image bytes base64-encoded. A malformed payload is skipped, not
// fatal, so one bad figure cannot lose the document's text.
func TestDecodeExtractedImages(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	good := base64.StdEncoding.EncodeToString([]byte("png-bytes"))

	got := decodeExtractedImages([]xberg.ExtractedImage{
		{Page: 1, MimeType: "image/png", Data: good},
		{Page: 2, MimeType: "image/png", Data: "!!!not-base64!!!"},
		{Page: 3, MimeType: "image/png", Data: ""},
	}, log)

	if len(got) != 1 {
		t.Fatalf("decoded %d images, want 1 (invalid and empty payloads skipped)", len(got))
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
