package embeddings

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/emergent-company/emergent.memory/pkg/embeddings/vertex"
)

// ErrImageEmbeddingsUnsupported reports that the project's embedding model
// cannot embed image content. This is a property of the configuration, not a
// transient provider failure: retrying the same request against the same model
// cannot succeed, so callers should skip the image rather than retry it.
//
// It is deliberately *not* part of IsNotConfigured: a text-only model is a
// perfectly valid configuration, and the image leg is optional.
var ErrImageEmbeddingsUnsupported = errors.New("embedding model does not support image input")

// imageEmbeddingClient is implemented by clients whose model accepts an image
// part and returns a vector in the same space as its text embeddings. The
// Google clients implement it; the OpenAI-compatible client does not, because
// those models are text-only today.
type imageEmbeddingClient interface {
	EmbedImageWithUsage(ctx context.Context, data []byte, mimeType string) (*vertex.EmbedResult, error)
}

// SupportsImageEmbeddings reports whether a model id can embed image content in
// the same space as text. Only the gemini-embedding-2 family documents
// multimodal input; gemini-embedding-001 and every text-embedding-* model are
// text-only.
//
// The id may be bare ("gemini-embedding-2"), the routed form the project config
// stores ("google/gemini-embedding-2"), or a Vertex resource path, so only the
// last path segment is compared. The check is a prefix, not equality, so the
// -preview and future point releases of the family are included.
func SupportsImageEmbeddings(model string) bool {
	return strings.HasPrefix(bareModelID(model), "gemini-embedding-2")
}

// bareModelID reduces a model reference to its last path segment.
func bareModelID(model string) string {
	m := vertex.CanonicalModelID(model)
	if i := strings.LastIndex(m, "/"); i != -1 {
		m = m[i+1:]
	}
	return m
}

// EmbedImageWithUsage embeds one image with the project's configured model and
// returns the vector plus the usage the provider reports.
//
// The image is embedded as content, with no task prefix and no task_type: the
// documented gemini-embedding-2 task instruction belongs to the text part, and
// the whole point of the image leg is a vector that compares with text vectors
// rather than with query text.
//
// Several providers report no token counts for image input (the embedContent
// response carries none), in which case Usage is nil and no cost is recorded.
// That is a property of the API, not an omission here: inventing a token count
// would put fabricated spend in the usage ledger.
func (s *Service) EmbedImageWithUsage(ctx context.Context, data []byte, mimeType string) (*vertex.EmbedResult, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("embed image: empty image data")
	}
	if strings.TrimSpace(mimeType) == "" {
		return nil, fmt.Errorf("embed image: missing MIME type")
	}
	if s.isTestLLM(ctx) {
		return &vertex.EmbedResult{
			Embedding: cannedEmbedding(mimeType),
			Model:     "test-llm",
			Provider:  "test-llm",
		}, nil
	}

	client, model, provider, err := s.resolveClientWithMeta(ctx)
	if err != nil {
		return nil, err
	}
	if !SupportsImageEmbeddings(model) {
		return nil, fmt.Errorf("%w: project embedding model %q is text-only", ErrImageEmbeddingsUnsupported, model)
	}
	if c, ok := client.(imageEmbeddingClient); ok {
		return c.EmbedImageWithUsage(ctx, data, mimeType)
	}
	return nil, fmt.Errorf("%w: provider %q has no image embedding client", ErrImageEmbeddingsUnsupported, provider)
}
