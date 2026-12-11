package documents

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestStorableImageMIME covers the single choke point every image passes before
// it is stored. The stored MIME becomes the object's Content-Type and the object
// is served through a signed URL, so active content must be refused even when a
// caller declares a raster type.
func TestStorableImageMIME(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\npayload")
	jpeg := []byte("\xff\xd8\xff\xe0payload")
	svg := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	bareSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	html := []byte("<html><body><script>alert(1)</script></body></html>")

	tests := []struct {
		name     string
		mimeType string
		data     []byte
		want     string
	}{
		{"png", "image/png", png, "image/png"},
		{"jpeg with parameters", "image/jpeg; charset=binary", jpeg, "image/jpeg"},
		{"canonicalises case", "IMAGE/PNG", png, "image/png"},
		// SVG is active content: neither the declared type nor a raster
		// declaration may smuggle it past the allow-list.
		{"svg declared as svg", "image/svg+xml", svg, ""},
		{"svg declared as png", "image/png", svg, ""},
		{"bare svg declared as png", "image/png", bareSVG, ""},
		{"html declared as png", "image/png", html, ""},
		{"unknown image type", "image/x-icon", png, ""},
		{"document type", "application/pdf", png, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, storableImageMIME(tt.mimeType, tt.data))
		})
	}
}
