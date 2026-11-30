package extraction

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/emergent-company/emergent.memory/pkg/embeddings"
	"github.com/emergent-company/emergent.memory/pkg/embeddings/embederr"
)

func TestIsPermanentEmbeddingError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "missing embedding model configured",
			err:  errors.New("no embedding model configured for project 1a3dece4-ca40-4ed3-b88c-80c554a4d058"),
			want: true,
		},
		{
			name: "credential resolver wraps missing model",
			err:  errors.New("embedding credential resolver failed: no embedding model configured for project 1a3dece4-ca40-4ed3-b88c-80c554a4d058 — run 'memory projects set-models --embedding ...'"),
			want: true,
		},
		{
			name: "typed no-model sentinel",
			err:  fmt.Errorf("%w for provider %q", embeddings.ErrEmbeddingModelNotSet, "google"),
			want: true,
		},
		{
			name: "typed unusable-credential sentinel wraps through the resolver",
			err:  fmt.Errorf("embedding credential resolver failed: %w", fmt.Errorf("%w for provider %q", embeddings.ErrEmbeddingCredentialUnusable, "google")),
			want: true,
		},
		{
			name: "typed no-project-context sentinel",
			err:  embeddings.ErrNoProjectContext,
			want: true,
		},
		{
			name: "API error 400",
			err:  errors.New("API error 400: invalid model name"),
			want: true,
		},
		{
			name: "API error 401",
			err:  errors.New("API error 401: invalid credentials"),
			want: true,
		},
		{
			name: "API error 403",
			err:  errors.New("API error 403: forbidden"),
			want: true,
		},
		{
			name: "API error 404",
			err:  errors.New("API error 404: model not found"),
			want: true,
		},
		{
			name: "lowercase openai-compatible api error 403",
			err:  errors.New("api error 403: forbidden"),
			want: true,
		},
		{
			name: "lowercase openai-compatible api error 400",
			err:  errors.New("api error 400: invalid model"),
			want: true,
		},
		{
			name: "generative ai googleapi error 403",
			err:  errors.New("googleapi: Error 403: Permission denied on resource (or it may not exist)"),
			want: true,
		},
		{
			name: "generative ai googleapi error 404",
			err:  errors.New("googleapi: Error 404: model not found"),
			want: true,
		},
		{
			name: "context-length 400 is permanent for that input",
			err:  errors.New("generate embedding: openai embeddings batch 0-2: api error 400: input (2280 tokens) is larger than the max context size: (2048 tokens)"),
			want: true,
		},
		{
			name: "typed input-too-long sentinel",
			err:  fmt.Errorf("generate embedding: %w", fmt.Errorf("%w: api error 400", embederr.ErrInputTooLong)),
			want: true,
		},
		{
			name: "rate limit is transient",
			err:  errors.New("API error 429: quota exceeded"),
			want: false,
		},
		{
			name: "lowercase api error 429 is transient",
			err:  errors.New("api error 429: quota exceeded"),
			want: false,
		},
		{
			name: "generative ai googleapi error 429 is transient",
			err:  errors.New("googleapi: Error 429: quota exceeded"),
			want: false,
		},
		{
			name: "server error is transient",
			err:  errors.New("API error 500: internal server error"),
			want: false,
		},
		{
			name: "generic network error is transient",
			err:  errors.New("dial tcp: connection refused"),
			want: false,
		},
		{
			name: "nil error is not permanent",
			err:  nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isPermanentEmbeddingError(tt.err))
		})
	}
}
