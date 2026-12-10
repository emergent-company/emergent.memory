package documents

import (
	"bytes"
	"fmt"
	"image"
	"mime"
	"net/http"
	"path/filepath"
	"strings"

	// Decoders for the raster types Xberg accepts. png/jpeg/gif are stdlib;
	// bmp/tiff/webp come from golang.org/x/image, already a server dependency
	// (the avatar normaliser uses its webp decoder).
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/xberg"
)

// minImageDimension is the smallest width and height an uploaded image may
// have. OCR reads nothing at that scale, so an image below it can never become
// text: it is a placeholder (an avatar, a 1×1 tracking pixel, a thumbnail)
// rather than the capture the user meant to remember. A real page photo or
// screenshot is thousands of pixels across, so this floor only catches uploads
// that are wrong before they are parsed (#2083).
const minImageDimension = 64

// measurableImageMIMEs are the raster types this server can measure with
// image.DecodeConfig. Xberg also accepts JPEG 2000 and Netpbm, which have no Go
// decoder: those reach the parser unmeasured, because a check the server cannot
// perform must not refuse a valid file.
var measurableImageMIMEs = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/jpg":  true,
	"image/gif":  true,
	"image/webp": true,
	"image/tiff": true,
	"image/bmp":  true,
}

// measurableImageExts resolves a type from the filename when the sniffed MIME is
// missing or generic. Extensions mirror xberg.imageExtensions for the formats
// above only.
var measurableImageExts = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".tif":  "image/tiff",
	".tiff": "image/tiff",
	".bmp":  "image/bmp",
}

// ImageFormatLabel is the human name of a measurable raster type, for messages
// that tell the user what Memory expected the bytes to be.
func ImageFormatLabel(mimeType string) string {
	switch mimeType {
	case "image/png":
		return "PNG"
	case "image/jpeg", "image/jpg":
		return "JPEG"
	case "image/gif":
		return "GIF"
	case "image/webp":
		return "WebP"
	case "image/tiff":
		return "TIFF"
	case "image/bmp":
		return "BMP"
	}
	return "image"
}

// measurableImageMIME resolves the raster type of an upload to a type this
// server can measure, and "" when it cannot measure it. The declared MIME wins
// (it is what Xberg will be told); the extension is the fallback for a missing
// or generic type.
func measurableImageMIME(mimeType, filename string) string {
	normalized := mimeType
	if parsed, _, err := mime.ParseMediaType(mimeType); err == nil {
		normalized = parsed
	}
	normalized = strings.ToLower(strings.TrimSpace(normalized))
	if measurableImageMIMEs[normalized] {
		return normalized
	}
	if filename == "" {
		return ""
	}
	return measurableImageExts[strings.ToLower(filepath.Ext(filename))]
}

// ValidateImageContent rejects an upload that is an image the text pipeline
// cannot read, naming what is actually wrong with it: too small to carry text,
// or bytes that are not the image its type claims. Without this guard the
// upload is stored, the parser finds no text, and the failure surfaces later as
// a generic "conversion failed" — the user is never told that the file itself
// was the problem (#2083).
//
// It is deliberately narrow. A readable image with no text is NOT rejected
// here: a photo of a wall is a capture the user meant to keep, and their
// comment is its text. Only a file no OCR could ever read is refused.
func ValidateImageContent(mimeType, filename string, data []byte) error {
	if len(data) == 0 {
		// An empty file is ValidateUploadContent's empty_file, not an image
		// problem; checking the bytes here would report the wrong cause.
		return nil
	}
	if !xberg.IsImageFile(mimeType, filename) {
		return nil
	}
	declared := measurableImageMIME(mimeType, filename)
	if declared == "" {
		// A format this build has no decoder for (JPEG 2000, Netpbm): pass it
		// through rather than refuse a file on a check we cannot perform.
		return nil
	}

	width, height, ok := MeasureImage(data)
	if !ok {
		return apperror.New(http.StatusUnprocessableEntity, "image_unreadable",
			fmt.Sprintf("%s could not be read as a %s image — the file may be truncated, corrupt or not the type it claims. Re-export or re-share it.",
				displayUploadName(filename), ImageFormatLabel(declared))).
			WithDetails(map[string]any{"mimeType": declared})
	}
	if width < minImageDimension || height < minImageDimension {
		return apperror.New(http.StatusUnprocessableEntity, "image_too_small",
			fmt.Sprintf("%s is %d×%d px — too small to read text from. Share a full-size photo or screenshot (at least %d×%d px).",
				displayUploadName(filename), width, height, minImageDimension, minImageDimension)).
			WithDetails(map[string]any{
				"width":        width,
				"height":       height,
				"minDimension": minImageDimension,
			})
	}
	return nil
}

// MeasureImage returns the pixel dimensions of an encoded raster image. ok is
// false when the bytes are not a format this build can decode, which is not an
// error: it means the caller has no measurement to report.
func MeasureImage(data []byte) (width, height int, ok bool) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

// displayUploadName is the filename as the user will recognise it, with a
// stand-in when the upload arrived unnamed.
func displayUploadName(filename string) string {
	if name := strings.TrimSpace(filename); name != "" {
		return name
	}
	return "the image"
}
