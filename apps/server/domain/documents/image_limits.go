package documents

import (
	"bytes"
	"fmt"
	"image"
	"mime"
	"net/http"
	"path/filepath"
	"strings"

	// Decoders for every raster type the guard measures. PNG/JPEG/GIF are
	// stdlib; BMP/TIFF/WebP come from golang.org/x/image, already a server
	// dependency. They must be imported here: image.DecodeConfig only knows the
	// formats whose decoder package was imported, and relying on another package
	// to link them would make this guard refuse valid files if that package ever
	// dropped the import.
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/xberg"
)

// minImageDimension is the reference side of the smallest image an upload may
// carry: 64×64 px. OCR reads nothing at that scale, so an image that small is a
// placeholder (an avatar, a 1×1 tracking pixel, a thumbnail) rather than the
// capture the user meant to remember. A real page photo or screenshot is
// thousands of pixels across, so this floor only catches uploads that are wrong
// before they are parsed (#2083).
const minImageDimension = 64

// minImagePixels is the smallest area an upload may have: 64×64 px. An area
// floor, not a per-side one, is what makes the rule match what OCR needs: a
// 1×1000 strip has a legible 1000-px side but one-pixel-tall glyphs, while a
// 1200×40 banner is a thin crop of a real capture whose text is legible and
// must not be refused (#2083).
const minImagePixels = minImageDimension * minImageDimension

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
// comment is its text. Only a file no OCR could ever read is refused — and
// "small" means too few pixels in total (minImagePixels), so a long thin crop
// of a real capture still passes.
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
		if undecodableImageFormat(data) {
			// A real capture in a container this build has no decoder for, sent
			// under a type it does not quite match (an iPhone HEIC renamed
			// .jpg, a JPEG 2000 scan). It is not corrupt, so refusing it would
			// reject a valid upload on a check the server cannot perform.
			return nil
		}
		return apperror.New(http.StatusUnprocessableEntity, "image_unreadable",
			fmt.Sprintf("%s could not be read as a %s image — the file may be truncated, corrupt or not the type it claims. Re-export or re-share it.",
				displayUploadName(filename), ImageFormatLabel(declared))).
			WithDetails(map[string]any{"mimeType": declared})
	}
	if width*height < minImagePixels {
		return apperror.New(http.StatusUnprocessableEntity, "image_too_small",
			fmt.Sprintf("%s is %d×%d px (%d pixels) — too small to read text from. Share a full-size photo or screenshot (at least %d×%d px).",
				displayUploadName(filename), width, height, width*height, minImageDimension, minImageDimension)).
			WithDetails(map[string]any{
				"width":     width,
				"height":    height,
				"minPixels": minImagePixels,
				"minWidth":  minImageDimension,
				"minHeight": minImageDimension,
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

// undecodableImageFormat reports whether data is a real image in a container
// this build has no decoder for: JPEG 2000 (JP2 or a raw codestream), Netpbm,
// HEIF/HEIC/AVIF, or SVG. Such a file must pass the guard unmeasured — an
// iPhone photo is frequently a HEIC named .jpg, and refusing it would reject a
// legitimate capture on a check the server cannot perform.
func undecodableImageFormat(data []byte) bool {
	// JPEG 2000: the JP2 signature box, or the raw codestream marker.
	if bytes.HasPrefix(data, []byte{0x00, 0x00, 0x00, 0x0c, 0x6a, 0x50, 0x20, 0x20, 0x0d, 0x0a, 0x87, 0x0a}) ||
		bytes.HasPrefix(data, []byte{0xff, 0x4f, 0xff, 0x51}) {
		return true
	}
	// Netpbm: "P1".."P6" followed by whitespace.
	if len(data) > 2 && data[0] == 'P' && data[1] >= '1' && data[1] <= '6' {
		switch data[2] {
		case ' ', '\t', '\r', '\n':
			return true
		}
	}
	// HEIF family: an ISO base-media file whose major brand is a still-image
	// brand. image.DecodeConfig has no decoder for any of them.
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		switch string(data[8:12]) {
		case "heic", "heix", "hevc", "heim", "heis", "hevm", "hevs", "mif1", "msf1", "avif", "avis":
			return true
		}
	}
	// SVG: an XML document whose root is <svg (Xberg handles it as text).
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	trimmed := bytes.TrimLeft(head, " \t\r\n")
	if bytes.HasPrefix(trimmed, []byte("<svg")) || bytes.HasPrefix(trimmed, []byte("<?xml")) {
		return true
	}
	return false
}

// displayUploadName is the filename as the user will recognise it, with a
// stand-in when the upload arrived unnamed.
func displayUploadName(filename string) string {
	if name := strings.TrimSpace(filename); name != "" {
		return name
	}
	return "the image"
}
