// Package api_test — documents_image_validation_test.go
//
// An image that cannot carry text must be refused at upload with a specific,
// actionable error, instead of being stored and failing later as a generic
// "conversion failed" the reader cannot act on (#2083).
package api_test

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"testing"
)

// solidPNG renders an opaque PNG of the requested size. It is the shape of a
// real upload (a capture, a screenshot), not a fixture file on disk.
func solidPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 200, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode %dx%d PNG: %v", width, height, err)
	}
	return buf.Bytes()
}

// A 1×1 PNG is a placeholder (a tracking pixel or avatar), not a capture: no
// OCR can read it. It must be refused before it is stored, and the refusal must
// name the file, its measured size and the minimum, so the caller knows the file
// was the problem and what to send instead.
func TestDocumentsUpload_RejectsImageTooSmall(t *testing.T) {
	rl := newRunLog(t)
	defer rl.Close()
	skipIfServerDown(t, rl)

	projectID, _ := setupProjectLogged(t, rl)

	resp := doMultipartWithFile(t, "/api/documents/upload", e2eTestToken(), projectID, "file", "share-test.png", solidPNG(t, 1, 1))
	body := mustStatus(t, resp, http.StatusUnprocessableEntity)

	var result map[string]any
	parseBodyJSON(t, body, &result)
	errObj, _ := result["error"].(map[string]any)
	if errObj["code"] != "image_too_small" {
		t.Fatalf("expected error code 'image_too_small', got %v\nbody: %s", errObj["code"], body)
	}

	message, _ := errObj["message"].(string)
	for _, want := range []string{"share-test.png", "1×1 px", "64×64"} {
		assertContains(t, message, want)
	}

	details, _ := errObj["details"].(map[string]any)
	if details["width"] != float64(1) || details["height"] != float64(1) {
		t.Errorf("expected measured width/height 1/1 in details, got %v", details)
	}
	if details["minPixels"] != float64(64*64) {
		t.Errorf("expected minPixels %d in details, got %v", 64*64, details["minPixels"])
	}
	if details["minWidth"] != float64(64) || details["minHeight"] != float64(64) {
		t.Errorf("expected minWidth/minHeight 64 in details, got %v", details)
	}
}

// Bytes that claim to be a PNG but are not one (a truncated download, a
// renamed file) are a different failure from "too small": the message must say
// the file could not be read, not ask for a larger copy.
func TestDocumentsUpload_RejectsUnreadableImage(t *testing.T) {
	rl := newRunLog(t)
	defer rl.Close()
	skipIfServerDown(t, rl)

	projectID, _ := setupProjectLogged(t, rl)

	resp := doMultipartWithFile(t, "/api/documents/upload", e2eTestToken(), projectID, "file", "broken.png", []byte("this is not a PNG, but the name says it is"))
	body := mustStatus(t, resp, http.StatusUnprocessableEntity)

	var result map[string]any
	parseBodyJSON(t, body, &result)
	errObj, _ := result["error"].(map[string]any)
	if errObj["code"] != "image_unreadable" {
		t.Fatalf("expected error code 'image_unreadable', got %v\nbody: %s", errObj["code"], body)
	}
	message, _ := errObj["message"].(string)
	for _, want := range []string{"broken.png", "could not be read", "PNG"} {
		assertContains(t, message, want)
	}
}

// The guard is narrow: a readable capture must still be accepted. The floor is
// pixels in total, not per side, so a full page and a thin banner both pass —
// only a file with no legible glyphs (a 1×1 placeholder, a one-pixel-tall strip)
// is refused.
func TestDocumentsUpload_AcceptsReadableImage(t *testing.T) {
	rl := newRunLog(t)
	defer rl.Close()
	skipIfServerDown(t, rl)

	projectID, _ := setupProjectLogged(t, rl)

	for _, tc := range []struct {
		name          string
		width, height int
	}{
		{"page.png", 1200, 1800},
		{"banner.png", 1200, 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doMultipartWithFile(t, "/api/documents/upload", e2eTestToken(), projectID, "file", tc.name, solidPNG(t, tc.width, tc.height))
			body := mustStatus(t, resp, http.StatusCreated)

			var result map[string]any
			parseBodyJSON(t, body, &result)
			doc, _ := result["document"].(map[string]any)
			if id, _ := doc["id"].(string); id == "" {
				t.Fatalf("expected an uploaded document id, got %s", body)
			}
		})
	}
}
