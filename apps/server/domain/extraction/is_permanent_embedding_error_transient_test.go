package extraction

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/emergent-company/emergent.memory/pkg/embeddings/embederr"
)

// TestIsPermanentEmbeddingErrorTransientThrottling pins the classification of
// throttling responses that carry context-length-looking wording. AWS Bedrock's
// ThrottlingException body is "Too many tokens, please wait before trying
// again."; a proxy can forward it verbatim or rewrite the status to 400. Either
// way retrying is the right move, so the job must not be marked failed for good.
func TestIsPermanentEmbeddingErrorTransientThrottling(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "429 with bedrock throttling message",
			err:  errors.New("api error 429: Too many tokens, please wait before trying again."),
		},
		{
			name: "400 proxy rewrite with bedrock throttling message",
			err:  errors.New("generate embedding: openai embeddings batch 0-2: api error 400: Too many tokens, please wait before trying again."),
		},
		{
			name: "typed 429 http error",
			err:  &embederr.HTTPError{StatusCode: http.StatusTooManyRequests, Message: "Too many tokens, please wait before trying again."},
		},
		{
			name: "typed 503 with context wording",
			err:  &embederr.HTTPError{StatusCode: http.StatusServiceUnavailable, Message: "input is larger than the max context size"},
		},
		{
			name: "rate limit wording",
			err:  errors.New("api error 400: rate limit exceeded, please retry"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.False(t, isPermanentEmbeddingError(tt.err), "throttling must stay retryable")
		})
	}

	// The genuine permanent case must keep working.
	assert.True(t, isPermanentEmbeddingError(
		errors.New("generate embedding: openai embeddings batch 0-2: api error 400: input (2280 tokens) is larger than the max context size: (2048 tokens)"),
	))
}
