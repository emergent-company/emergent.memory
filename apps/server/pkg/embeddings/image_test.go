package embeddings

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// discardLogger keeps the unsupported-path tests quiet: the service logs a
// per-project warning for a not-configured project, which these tests are not
// exercising.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestSupportsImageEmbeddings pins the model gate: only the gemini-embedding-2
// family takes image input, and the check must see through the routed
// "slug/model" form the project config stores and the Vertex resource path.
func TestSupportsImageEmbeddings(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{"gemini-embedding-2", true},
		{"gemini-embedding-2-preview", true},
		{"google/gemini-embedding-2", true},
		{"google-eu/gemini-embedding-2-preview", true},
		{"models/gemini-embedding-2", true},
		{"projects/p/locations/l/publishers/google/models/gemini-embedding-2", true},
		{"gemini-embedding-001", false},
		{"text-embedding-004", false},
		{"openai/text-embedding-3-small", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := SupportsImageEmbeddings(tt.model); got != tt.want {
				t.Errorf("SupportsImageEmbeddings(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

// TestEmbedImageRejectsTextOnlyModel pins that a text-only project fails with the
// typed unsupported sentinel instead of quietly substituting another model.
func TestEmbedImageRejectsTextOnlyModel(t *testing.T) {
	svc := NewResolverService(stubResolver{cred: &ResolvedEmbeddingCredential{
		APIKey:         "test-key",
		BaseURL:        "https://openai.example/v1",
		EmbeddingModel: "text-embedding-3-small",
		ProviderSlug:   "openai",
	}}, discardLogger())

	ctx := auth.ContextWithProjectID(context.Background(), "11111111-1111-1111-1111-111111111111")
	_, err := svc.EmbedImageWithUsage(ctx, []byte("png-bytes"), "image/png")
	if !errors.Is(err, ErrImageEmbeddingsUnsupported) {
		t.Fatalf("EmbedImageWithUsage() error = %v, want ErrImageEmbeddingsUnsupported", err)
	}
}

// TestEmbedImageRejectsClientWithoutImageSupport pins the second gate: a project
// that names a multimodal model but resolves to a text-only client (an
// OpenAI-compatible endpoint) is unsupported rather than silently text-embedded.
func TestEmbedImageRejectsClientWithoutImageSupport(t *testing.T) {
	svc := NewResolverService(stubResolver{cred: &ResolvedEmbeddingCredential{
		APIKey:         "test-key",
		BaseURL:        "https://litellm.example/v1",
		EmbeddingModel: "gemini-embedding-2",
		ProviderSlug:   "litellm",
	}}, discardLogger())

	ctx := auth.ContextWithProjectID(context.Background(), "11111111-1111-1111-1111-111111111111")
	_, err := svc.EmbedImageWithUsage(ctx, []byte("png-bytes"), "image/png")
	if !errors.Is(err, ErrImageEmbeddingsUnsupported) {
		t.Fatalf("EmbedImageWithUsage() error = %v, want ErrImageEmbeddingsUnsupported", err)
	}
	if !strings.Contains(err.Error(), "no image embedding client") {
		t.Errorf("error = %q, want it to name the missing client", err.Error())
	}
}

// TestEmbedImageRejectsEmptyInput pins the cheap argument checks: an empty
// payload or a missing MIME type never reaches a provider.
func TestEmbedImageRejectsEmptyInput(t *testing.T) {
	svc := NewResolverService(stubResolver{cred: &ResolvedEmbeddingCredential{
		APIKey:         "test-key",
		BaseURL:        "https://openai.example/v1",
		EmbeddingModel: "text-embedding-3-small",
	}}, discardLogger())
	ctx := auth.ContextWithProjectID(context.Background(), "11111111-1111-1111-1111-111111111111")

	if _, err := svc.EmbedImageWithUsage(ctx, nil, "image/png"); err == nil {
		t.Error("EmbedImageWithUsage(nil data) error = nil, want an error")
	}
	if _, err := svc.EmbedImageWithUsage(ctx, []byte("bytes"), "  "); err == nil {
		t.Error("EmbedImageWithUsage(empty mime) error = nil, want an error")
	}
}
