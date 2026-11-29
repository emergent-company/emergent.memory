package extraction

import (
	"errors"
	"fmt"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/embeddings/embederr"
	"github.com/emergent-company/emergent.memory/pkg/embeddings/vertex"
)

// TestEmbeddingItemError pins the per-item decision the graph embedding worker
// makes for a batch result: a per-item error fails only that row, a vector means
// success, and a missing/empty vector is an error (issue #1409).
func TestEmbeddingItemError(t *testing.T) {
	tooLong := fmt.Errorf("%w: api error 400", embederr.ErrInputTooLong)

	tests := []struct {
		name    string
		result  *vertex.BatchEmbedResult
		index   int
		wantErr bool
		tooLong bool
	}{
		{
			name: "all inputs embedded",
			result: &vertex.BatchEmbedResult{
				Embeddings: [][]float32{{1, 0}, {0, 1}},
			},
			index: 1,
		},
		{
			name: "per-item context-length error fails only that row",
			result: &vertex.BatchEmbedResult{
				Embeddings: [][]float32{{1, 0}, nil, {0, 1}},
				Errors:     []error{nil, tooLong, nil},
			},
			index:   1,
			wantErr: true,
			tooLong: true,
		},
		{
			name: "sibling rows of a failed row succeed",
			result: &vertex.BatchEmbedResult{
				Embeddings: [][]float32{{1, 0}, nil, {0, 1}},
				Errors:     []error{nil, tooLong, nil},
			},
			index: 2,
		},
		{
			name: "empty vector is an error",
			result: &vertex.BatchEmbedResult{
				Embeddings: [][]float32{{}},
			},
			index:   0,
			wantErr: true,
		},
		{
			name:    "nil result is an error",
			result:  nil,
			index:   0,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := embeddingItemError(tt.result, tt.index)
			if (err != nil) != tt.wantErr {
				t.Fatalf("embeddingItemError() = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.tooLong && !errors.Is(err, embederr.ErrInputTooLong) {
				t.Errorf("embeddingItemError() = %v, want it to wrap ErrInputTooLong", err)
			}
		})
	}
}
