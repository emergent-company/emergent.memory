package documents

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// encodedImage renders a solid-colour image of the given size in the requested
// encoder, the shape of a real upload rather than a fixture file on disk.
func encodedImage(t *testing.T, w, h int, encode func(*bytes.Buffer, image.Image) error) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 90, G: 90, B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := encode(&buf, img); err != nil {
		t.Fatalf("encode %dx%d image: %v", w, h, err)
	}
	return buf.Bytes()
}

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	return encodedImage(t, w, h, func(buf *bytes.Buffer, img image.Image) error {
		return png.Encode(buf, img)
	})
}

func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	return encodedImage(t, w, h, func(buf *bytes.Buffer, img image.Image) error {
		return jpeg.Encode(buf, img, &jpeg.Options{Quality: 80})
	})
}

// The guard's job is to refuse only files no OCR could ever read: a 1×1
// placeholder or a truncated upload, never a readable image that merely has no
// text in it (the comment becomes that capture's text).
func TestValidateImageContent(t *testing.T) {
	tiny := pngBytes(t, 1, 1)
	onePixelTall := pngBytes(t, 1, 1000) // area 1,000: glyphs one pixel high
	narrowCrop := pngBytes(t, 63, 400)   // area 25,200: thin, but text is legible
	banner := pngBytes(t, 1200, 40)      // area 48,000
	atFloor := pngBytes(t, minImageDimension, minImageDimension)
	page := pngBytes(t, 1200, 1800)
	photo := jpegBytes(t, 800, 600)
	truncatedPNG := tiny[:20] // magic + a partial IHDR
	garbage := []byte("not an image at all, just text pretending to be one")
	jpeg2000 := append([]byte{0x00, 0x00, 0x00, 0x0c, 0x6a, 0x50, 0x20, 0x20, 0x0d, 0x0a, 0x87, 0x0a}, bytes.Repeat([]byte{0}, 32)...)
	heic := append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c'}, bytes.Repeat([]byte{0}, 32)...)
	svg := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" width="800" height="600"></svg>`)

	cases := []struct {
		name     string
		filename string
		mimeType string
		data     []byte
		wantCode string // "" means accepted
		wantText string // substring expected in the message when refused
	}{
		{name: "1x1 placeholder refused", filename: "share-test.png", mimeType: "image/png", data: tiny, wantCode: "image_too_small", wantText: "1×1 px"},
		{name: "one-pixel-tall strip refused", filename: "strip.png", mimeType: "image/png", data: onePixelTall, wantCode: "image_too_small", wantText: "1×1000 px"},
		{name: "thin but legible crop accepted", filename: "crop.png", mimeType: "image/png", data: narrowCrop},
		{name: "wide banner accepted", filename: "banner.png", mimeType: "image/png", data: banner},
		{name: "exactly at the floor accepted", filename: "small.png", mimeType: "image/png", data: atFloor},
		{name: "page sized PNG accepted", filename: "page.png", mimeType: "image/png", data: page},
		{name: "JPEG photo accepted", filename: "photo.jpg", mimeType: "image/jpeg", data: photo},
		{name: "type resolved from the extension", filename: "photo.PNG", mimeType: "application/octet-stream", data: page},
		{name: "truncated PNG refused as unreadable", filename: "half.png", mimeType: "image/png", data: truncatedPNG, wantCode: "image_unreadable", wantText: "could not be read as a PNG image"},
		{name: "garbage claiming to be a PNG refused", filename: "fake.png", mimeType: "image/png", data: garbage, wantCode: "image_unreadable", wantText: "could not be read as a PNG image"},
		{name: "JPEG 2000 passes through unmeasured", filename: "scan.jp2", mimeType: "image/jp2", data: jpeg2000},
		{name: "HEIC renamed to .jpg passes through", filename: "IMG_0001.jpg", mimeType: "image/jpeg", data: heic},
		{name: "JPEG 2000 renamed to .jpg passes through", filename: "scan.jpg", mimeType: "image/jpeg", data: jpeg2000},
		{name: "SVG renamed to .png passes through", filename: "logo.png", mimeType: "image/png", data: svg},
		{name: "PNG bytes under a .jpg name accepted", filename: "mislabeled.jpg", mimeType: "image/jpeg", data: page},
		{name: "text file untouched", filename: "notes.txt", mimeType: "text/plain", data: garbage},
		{name: "empty file left to ValidateUploadContent", filename: "empty.png", mimeType: "image/png", data: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateImageContent(tc.mimeType, tc.filename, tc.data)
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("ValidateImageContent() = %v, want accepted", err)
				}
				return
			}
			appErr, ok := err.(*apperror.Error)
			if !ok {
				t.Fatalf("ValidateImageContent() = %v (%T), want *apperror.Error", err, err)
			}
			if appErr.HTTPStatus != http.StatusUnprocessableEntity {
				t.Errorf("status = %d, want %d", appErr.HTTPStatus, http.StatusUnprocessableEntity)
			}
			if appErr.Code != tc.wantCode {
				t.Errorf("code = %q, want %q", appErr.Code, tc.wantCode)
			}
			if !strings.Contains(appErr.Message, tc.wantText) {
				t.Errorf("message = %q, want it to contain %q", appErr.Message, tc.wantText)
			}
			if !strings.Contains(appErr.Message, tc.filename) {
				t.Errorf("message = %q, want it to name the file", appErr.Message)
			}
		})
	}
}

// The details are what a client renders next to the error; a refusal that says
// "too small" without the measured size is the generic message again.
func TestValidateImageContentTooSmallDetails(t *testing.T) {
	err := ValidateImageContent("image/png", "share-test.png", pngBytes(t, 7, 3))
	appErr, ok := err.(*apperror.Error)
	if !ok {
		t.Fatalf("err = %v (%T), want *apperror.Error", err, err)
	}
	if got := appErr.Details["width"]; got != 7 {
		t.Errorf("details.width = %v, want 7", got)
	}
	if got := appErr.Details["height"]; got != 3 {
		t.Errorf("details.height = %v, want 3", got)
	}
	if got := appErr.Details["minPixels"]; got != minImagePixels {
		t.Errorf("details.minPixels = %v, want %d", got, minImagePixels)
	}
	if got := appErr.Details["minWidth"]; got != minImageDimension {
		t.Errorf("details.minWidth = %v, want %d", got, minImageDimension)
	}
}
