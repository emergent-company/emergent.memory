// Package genai provides a Google Generative AI embeddings client.
package genai

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"google.golang.org/genai"

	"github.com/emergent-company/emergent.memory/pkg/embeddings/vertex"
)

const (
	// DefaultModel is the default embedding model
	DefaultModel = "gemini-embedding-2-preview"

	// DefaultDimension is the embedding dimension (gemini-embedding-2-preview supports MRL with recommended 768 dims)
	DefaultDimension = 768

	// DefaultMaxRetries is the default number of retries
	DefaultMaxRetries = 3

	// DefaultBaseDelay is the base delay for exponential backoff
	DefaultBaseDelay = 100 * time.Millisecond

	// DefaultMaxDelay is the maximum delay for exponential backoff
	DefaultMaxDelay = 10 * time.Second

	// DefaultBatchSize is the maximum batch size per request
	// Google Generative AI supports up to 100 texts per request
	DefaultBatchSize = 100

	// taskTypeQuery and taskTypeDocument are the task_type values used for the
	// ids kept on the pre-existing task_type path. Only gemini-embedding-001
	// documents that field in the current embeddings guide; the other ids are
	// left as-is because Google still accepts task_type for them and no prefix
	// contract is documented.
	//
	// The task contract itself — including the documented gemini-embedding-2
	// prefixes — lives in pkg/embeddings/vertex, which both Google clients
	// share, so the two cannot drift apart.
	taskTypeQuery    = vertex.TaskTypeQuery
	taskTypeDocument = vertex.TaskTypeDocument
)

// Config holds the configuration for the Generative AI client
type Config struct {
	APIKey string
	Model  string
}

// embedContentCaller is the subset of *genai.Models the client uses. It is an
// interface so tests can capture the exact request shape without calling the
// real Google API.
type embedContentCaller interface {
	EmbedContent(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error)
}

// Client is a Google Generative AI embeddings client
type Client struct {
	model string
	log   *slog.Logger

	// models issues the embedContent calls. In production it is the SDK's
	// Models service; tests substitute a recorder.
	models embedContentCaller

	// Retry configuration
	maxRetries int
	baseDelay  time.Duration
	maxDelay   time.Duration
}

// ClientOption configures the Client
type ClientOption func(*Client)

// WithMaxRetries sets the maximum number of retries
func WithMaxRetries(n int) ClientOption {
	return func(c *Client) {
		c.maxRetries = n
	}
}

// WithBaseDelay sets the base delay for exponential backoff
func WithBaseDelay(d time.Duration) ClientOption {
	return func(c *Client) {
		c.baseDelay = d
	}
}

// WithMaxDelay sets the maximum delay for exponential backoff
func WithMaxDelay(d time.Duration) ClientOption {
	return func(c *Client) {
		c.maxDelay = d
	}
}

// WithLogger sets the logger
func WithLogger(log *slog.Logger) ClientOption {
	return func(c *Client) {
		c.log = log
	}
}

// NewClient creates a new Google Generative AI embeddings client
func NewClient(ctx context.Context, cfg Config, opts ...ClientOption) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("API key is required")
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}

	// Create genai client with API key
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:  cfg.APIKey,
		Backend: genai.BackendGeminiAPI,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create genai client: %w", err)
	}

	c := &Client{
		model:      cfg.Model,
		log:        slog.Default(),
		models:     client.Models,
		maxRetries: DefaultMaxRetries,
		baseDelay:  DefaultBaseDelay,
		maxDelay:   DefaultMaxDelay,
	}

	for _, opt := range opts {
		opt(c)
	}

	return c, nil
}

// EmbedQuery generates an embedding for a single query
func (c *Client) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	result, err := c.EmbedQueryWithUsage(ctx, query)
	if err != nil {
		return nil, err
	}
	if len(result.Embedding) == 0 {
		return nil, fmt.Errorf("no embedding returned")
	}
	return result.Embedding, nil
}

// EmbedDocuments generates embeddings for multiple documents
func (c *Client) EmbedDocuments(ctx context.Context, documents []string) ([][]float32, error) {
	result, err := c.EmbedDocumentsWithUsage(ctx, documents)
	if err != nil {
		return nil, err
	}
	return result.Embeddings, nil
}

// EmbedQueryWithUsage generates an embedding for a single query and reports
// the token usage returned by the API. Provider is "googleai" (the Gemini
// Developer API / Google Generative AI backend).
func (c *Client) EmbedQueryWithUsage(ctx context.Context, query string) (*vertex.EmbedResult, error) {
	embeddings, tokens, err := c.embedWithRetry(ctx, []string{query}, taskTypeQuery)
	if err != nil {
		return nil, err
	}
	if len(embeddings) == 0 {
		return nil, fmt.Errorf("no embedding returned")
	}
	return &vertex.EmbedResult{
		Embedding: embeddings[0],
		Usage:     &vertex.Usage{PromptTokens: tokens, TotalTokens: tokens},
		Model:     c.model,
		Provider:  "googleai",
	}, nil
}

// EmbedDocumentsWithUsage generates embeddings for multiple documents and
// reports the summed token usage returned by the API. Provider is "googleai".
func (c *Client) EmbedDocumentsWithUsage(ctx context.Context, documents []string) (*vertex.BatchEmbedResult, error) {
	if len(documents) == 0 {
		return &vertex.BatchEmbedResult{
			Embeddings: [][]float32{},
			Usage:      &vertex.Usage{},
			Model:      c.model,
			Provider:   "googleai",
		}, nil
	}

	// Process in batches
	var allEmbeddings [][]float32
	totalTokens := 0

	for i := 0; i < len(documents); i += DefaultBatchSize {
		end := i + DefaultBatchSize
		if end > len(documents) {
			end = len(documents)
		}
		batch := documents[i:end]

		embeddings, tokens, err := c.embedWithRetry(ctx, batch, taskTypeDocument)
		if err != nil {
			return nil, fmt.Errorf("failed to embed batch %d-%d: %w", i, end, err)
		}

		allEmbeddings = append(allEmbeddings, embeddings...)
		totalTokens += tokens
	}

	return &vertex.BatchEmbedResult{
		Embeddings: allEmbeddings,
		Usage:      &vertex.Usage{PromptTokens: totalTokens, TotalTokens: totalTokens},
		Model:      c.model,
		Provider:   "googleai",
	}, nil
}

// embedWithRetry embeds a batch of texts with retry logic, returning the
// embeddings and the summed prompt-token count reported by the API (0 when
// the response carries no usage metadata).
func (c *Client) embedWithRetry(ctx context.Context, texts []string, taskType string) ([][]float32, int, error) {
	var lastErr error

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			delay := c.calculateBackoff(attempt)
			c.log.Debug("retrying embedding request",
				slog.Int("attempt", attempt),
				slog.Duration("delay", delay),
			)
			select {
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			case <-time.After(delay):
			}
		}

		embeddings, tokens, err := c.embedBatch(ctx, texts, taskType)
		if err == nil {
			return embeddings, tokens, nil
		}

		// Don't retry on context cancellation
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}

		lastErr = err
		c.log.Warn("embedding request failed",
			slog.Int("attempt", attempt),
			slog.String("error", err.Error()),
		)
	}

	return nil, 0, fmt.Errorf("all retries exhausted: %w", lastErr)
}

func (c *Client) embedBatch(ctx context.Context, texts []string, taskType string) ([][]float32, int, error) {
	embeddings := make([][]float32, 0, len(texts))
	totalTokens := 0

	for _, text := range texts {
		input, cfg := embedRequest(c.model, text, taskType)
		result, err := c.models.EmbedContent(
			ctx,
			c.model,
			genai.Text(input),
			cfg,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to embed text: %w", err)
		}

		if len(result.Embeddings) == 0 {
			return nil, 0, fmt.Errorf("no embeddings returned for text")
		}

		emb := result.Embeddings[0]
		embeddings = append(embeddings, emb.Values)
		totalTokens += embeddingPromptTokens(emb)
	}

	return embeddings, totalTokens, nil
}

// embedRequest builds the text and configuration for one embedContent call.
//
// gemini-embedding-2 documents its task as a text prefix and says task_type
// cannot be used with it, so that model gets the documented prefix and no
// TaskType. Every other family keeps the pre-existing task_type field: only
// gemini-embedding-001 documents that field today, while the other ids are
// left unchanged because Google accepts task_type for them and no prefix
// contract is documented.
func embedRequest(model, text, taskType string) (string, *genai.EmbedContentConfig) {
	outputDim := int32(DefaultDimension)
	cfg := &genai.EmbedContentConfig{OutputDimensionality: &outputDim}
	if usesTaskPrefix(model) {
		return taskPrefixFor(taskType) + text, cfg
	}
	cfg.TaskType = taskType
	return text, cfg
}

// usesTaskPrefix reports whether model documents the task as a text prefix
// rather than a task_type field. Only the GA gemini-embedding-2 does: "You
// cannot use the task_type field for the gemini-embedding-2 model. Instead,
// include the task as an instruction in your prompt."
func usesTaskPrefix(model string) bool {
	return vertex.UsesTaskPrefix(model)
}

// taskPrefixFor maps a task_type value to its documented gemini-embedding-2
// text prefix. An unknown task type yields no prefix rather than a wrong one.
func taskPrefixFor(taskType string) string {
	return vertex.TaskPrefixFor(taskType)
}

// embeddingPromptTokens extracts the prompt-token count reported for a single
// embedding result. The genai SDK exposes the per-input token count on
// ContentEmbedding.Statistics (ContentEmbeddingStatistics.TokenCount). It
// returns 0 when statistics are absent, so callers can still embed without
// usage data.
func embeddingPromptTokens(emb *genai.ContentEmbedding) int {
	if emb == nil || emb.Statistics == nil {
		return 0
	}
	return int(emb.Statistics.TokenCount)
}

// EmbedImageWithUsage embeds one image with the image task and returns the
// vector plus the usage the API reports.
//
// The image is sent as an inline-data part with no task prefix and no task_type.
// The documented gemini-embedding-2 task instruction addresses the text part of
// the request; a prefix in front of pixels is meaningless, and adding one would
// put the stored vector in a different space from the image queries it must
// match (issue #2002).
//
// The embedContent response carries no token counts for image input, so Usage is
// nil and recordEmbeddingUsage deliberately records nothing rather than a
// fabricated count.
func (c *Client) EmbedImageWithUsage(ctx context.Context, data []byte, mimeType string) (*vertex.EmbedResult, error) {
	embedding, err := c.embedImageWithRetry(ctx, data, mimeType)
	if err != nil {
		return nil, err
	}
	return &vertex.EmbedResult{
		Embedding: embedding,
		Model:     c.model,
		Provider:  "googleai",
	}, nil
}

// embedImageWithRetry embeds one image with the client's retry policy, mirroring
// embedWithRetry for the text path.
func (c *Client) embedImageWithRetry(ctx context.Context, data []byte, mimeType string) ([]float32, error) {
	var lastErr error

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			delay := c.calculateBackoff(attempt)
			c.log.Debug("retrying image embedding request",
				slog.Int("attempt", attempt),
				slog.Duration("delay", delay),
			)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}

		embedding, err := c.embedImage(ctx, data, mimeType)
		if err == nil {
			return embedding, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		lastErr = err
		c.log.Warn("image embedding request failed",
			slog.Int("attempt", attempt),
			slog.String("error", err.Error()),
		)
	}

	return nil, fmt.Errorf("all retries exhausted: %w", lastErr)
}

// embedImage issues one embedContent call carrying the image bytes.
func (c *Client) embedImage(ctx context.Context, data []byte, mimeType string) ([]float32, error) {
	outputDim := int32(DefaultDimension)
	cfg := &genai.EmbedContentConfig{OutputDimensionality: &outputDim}

	result, err := c.models.EmbedContent(
		ctx,
		c.model,
		[]*genai.Content{{
			Parts: []*genai.Part{{
				InlineData: &genai.Blob{MIMEType: mimeType, Data: data},
			}},
		}},
		cfg,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to embed image: %w", err)
	}
	if len(result.Embeddings) == 0 || result.Embeddings[0] == nil {
		return nil, fmt.Errorf("no embeddings returned for image")
	}
	return result.Embeddings[0].Values, nil
}

// calculateBackoff calculates the backoff delay for a given attempt
func (c *Client) calculateBackoff(attempt int) time.Duration {
	delay := float64(c.baseDelay) * math.Pow(2, float64(attempt-1))
	if delay > float64(c.maxDelay) {
		delay = float64(c.maxDelay)
	}
	return time.Duration(delay)
}

// Close closes the client
func (c *Client) Close() error {
	// The genai client doesn't have a Close method
	return nil
}
