// Package openai provides an OpenAI-compatible embeddings client.
// It works with OpenAI directly and with any OpenAI-compatible proxy
// such as LiteLLM, which can serve Google Gemini embedding models.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/pkg/adk"
	"github.com/emergent-company/emergent.memory/pkg/embeddings/embederr"
	"github.com/emergent-company/emergent.memory/pkg/embeddings/vertex"
)

const (
	// DefaultBaseURL is the OpenAI API base URL.
	DefaultBaseURL = "https://api.openai.com/v1"

	// DefaultModel is the default OpenAI embedding model.
	DefaultModel = "text-embedding-3-small"

	// DefaultBatchSize is the maximum number of texts per request.
	DefaultBatchSize = 100

	// DefaultTimeout is the HTTP client timeout.
	DefaultTimeout = 60 * time.Second
)

// Config holds client configuration.
type Config struct {
	APIKey     string
	BaseURL    string // defaults to DefaultBaseURL
	Model      string // the model name passed to the API
	Dimensions int    // output dimension; 0 = provider default
	// Auth is the credential-injection style used for /embeddings requests.
	// Empty defaults to bearer. Azure OpenAI declares "api-key"; other
	// OpenAI-compatible vendors use bearer. Mirrors pkg/adk's ApplyAuth.
	Auth adk.AuthStyle
	// Extra carries vendor-specific request config (e.g. Azure "api_version",
	// applied as a query parameter). May be nil.
	Extra map[string]string
	// ExtraHeaders are additional request headers from vendor extra fields.
	ExtraHeaders map[string]string
}

// Client is an OpenAI-compatible embeddings client.
type Client struct {
	apiKey       string
	baseURL      string
	model        string
	dimensions   int // 0 = provider default
	authStyle    adk.AuthStyle
	extra        map[string]string
	extraHeaders map[string]string
	httpClient   *http.Client
	log          *slog.Logger
}

// ClientOption configures the Client.
type ClientOption func(*Client)

// WithLogger sets the logger.
func WithLogger(log *slog.Logger) ClientOption {
	return func(c *Client) { c.log = log }
}

// WithTimeout sets the HTTP client timeout.
func WithTimeout(d time.Duration) ClientOption {
	return func(c *Client) { c.httpClient.Timeout = d }
}

// NewClient creates a new OpenAI-compatible embeddings client.
func NewClient(cfg Config, opts ...ClientOption) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("openai embeddings: APIKey is required")
	}
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	model := cfg.Model
	if model == "" {
		model = DefaultModel
	}
	c := &Client{
		apiKey:       cfg.APIKey,
		baseURL:      baseURL,
		model:        model,
		dimensions:   cfg.Dimensions,
		authStyle:    cfg.Auth,
		extra:        cfg.Extra,
		extraHeaders: cfg.ExtraHeaders,
		httpClient:   &http.Client{Timeout: DefaultTimeout},
		log:          slog.Default(),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// EmbedQuery generates an embedding for a single query string.
func (c *Client) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	result, err := c.EmbedQueryWithUsage(ctx, query)
	if err != nil {
		return nil, err
	}
	if result == nil || len(result.Embedding) == 0 {
		return nil, fmt.Errorf("openai embeddings: no embedding returned")
	}
	return result.Embedding, nil
}

// EmbedDocuments generates embeddings for multiple documents.
//
// This legacy shape reports one error for the whole call, so there is no
// per-item result to preserve: an input over the provider's context window
// fails the call without splitting the batch. Callers that can keep the rest of
// a batch should use EmbedDocumentsWithUsage, which does split and reports the
// offending input as a per-item error.
func (c *Client) EmbedDocuments(ctx context.Context, documents []string) ([][]float32, error) {
	if len(documents) == 0 {
		return nil, nil
	}
	var all [][]float32
	for i := 0; i < len(documents); i += DefaultBatchSize {
		end := i + DefaultBatchSize
		if end > len(documents) {
			end = len(documents)
		}
		batch, _, err := c.embed(ctx, documents[i:end])
		if err != nil {
			return nil, fmt.Errorf("openai embeddings batch %d-%d: %w", i, end, err)
		}
		all = append(all, batch...)
	}
	return all, nil
}

// EmbedQueryWithUsage generates an embedding for a single query and reports
// the token usage returned by the API. Provider is "openai", which covers
// OpenAI directly and OpenAI-compatible proxies such as LiteLLM.
func (c *Client) EmbedQueryWithUsage(ctx context.Context, query string) (*vertex.EmbedResult, error) {
	embeddings, tokens, err := c.embed(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	if len(embeddings) == 0 {
		return nil, fmt.Errorf("openai embeddings: no embedding returned")
	}
	return &vertex.EmbedResult{
		Embedding: embeddings[0],
		Usage:     &vertex.Usage{PromptTokens: tokens, TotalTokens: tokens},
		Model:     c.model,
		Provider:  "openai",
	}, nil
}

// EmbedDocumentsWithUsage generates embeddings for multiple documents and
// reports the summed token usage returned by the API. Provider is "openai".
func (c *Client) EmbedDocumentsWithUsage(ctx context.Context, documents []string) (*vertex.BatchEmbedResult, error) {
	if len(documents) == 0 {
		return &vertex.BatchEmbedResult{
			Embeddings: nil,
			Usage:      nil,
			Model:      c.model,
			Provider:   "openai",
		}, nil
	}

	var all [][]float32
	var allErrs []error
	totalTokens := 0
	for i := 0; i < len(documents); i += DefaultBatchSize {
		end := i + DefaultBatchSize
		if end > len(documents) {
			end = len(documents)
		}
		batch, itemErrs, tokens, err := c.embedBatch(ctx, documents[i:end])
		if err != nil {
			return nil, fmt.Errorf("openai embeddings batch %d-%d: %w", i, end, err)
		}
		all = append(all, batch...)
		allErrs = append(allErrs, itemErrs...)
		totalTokens += tokens
	}

	result := &vertex.BatchEmbedResult{
		Embeddings: all,
		Usage:      &vertex.Usage{PromptTokens: totalTokens, TotalTokens: totalTokens},
		Model:      c.model,
		Provider:   "openai",
	}
	// Only attach per-item errors when something actually failed, so a fully
	// successful batch keeps its zero-value (nil) Errors field.
	if firstItemError(allErrs) != nil {
		result.Errors = allErrs
	}
	return result, nil
}

// embedBatch posts texts and returns one embedding per input, plus a parallel
// slice of per-item errors. When the provider rejects the batch because an input
// exceeds its context window, the batch is split in halves and each half is
// retried: only the offending input ends up with an error, the rest are
// embedded. Any other failure aborts the whole call, preserving the previous
// all-or-nothing behaviour for transient errors (429, 5xx, network).
//
// Token usage is summed over the requests that succeeded; it under-reports when
// an input was rejected, which is the safe direction for cost accounting.
func (c *Client) embedBatch(ctx context.Context, texts []string) ([][]float32, []error, int, error) {
	embeddings, tokens, err := c.embed(ctx, texts)
	if err == nil {
		// Keep the per-item error slice aligned with texts so a split half can
		// be concatenated without shifting indexes.
		return embeddings, make([]error, len(texts)), tokens, nil
	}
	if !embederr.IsInputTooLong(err) {
		return nil, nil, 0, err
	}

	// A single input that is still rejected is the offending one: report it as
	// a permanent, per-item failure rather than failing the whole batch.
	if len(texts) == 1 {
		return [][]float32{nil}, []error{fmt.Errorf("%w: %v", embederr.ErrInputTooLong, err)}, 0, nil
	}

	mid := len(texts) / 2
	leftEmbeddings, leftErrs, leftTokens, leftErr := c.embedBatch(ctx, texts[:mid])
	if leftErr != nil {
		return nil, nil, 0, leftErr
	}
	rightEmbeddings, rightErrs, rightTokens, rightErr := c.embedBatch(ctx, texts[mid:])
	if rightErr != nil {
		return nil, nil, 0, rightErr
	}

	combined := make([][]float32, 0, len(texts))
	combined = append(combined, leftEmbeddings...)
	combined = append(combined, rightEmbeddings...)
	combinedErrs := make([]error, 0, len(texts))
	combinedErrs = append(combinedErrs, leftErrs...)
	combinedErrs = append(combinedErrs, rightErrs...)
	return combined, combinedErrs, leftTokens + rightTokens, nil
}

// firstItemError returns the first non-nil per-item error, or nil when every
// input was embedded.
func firstItemError(errs []error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

type embedRequest struct {
	Model      string   `json:"model"`
	Input      []string `json:"input"`
	Dimensions int      `json:"dimensions,omitempty"`
}

// embedUsage mirrors the usage block OpenAI-compatible /embeddings responses
// return (OpenAI and LiteLLM both include prompt_tokens/total_tokens).
type embedUsage struct {
	PromptTokens int `json:"prompt_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

type embedResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
	Usage *embedUsage `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

// embed posts a single batch to /embeddings and returns the vectors plus the
// prompt-token count reported in the response usage block (0 when absent).
func (c *Client) embed(ctx context.Context, texts []string) ([][]float32, int, error) {
	payload, err := json.Marshal(embedRequest{Model: c.model, Input: texts, Dimensions: c.dimensions})
	if err != nil {
		return nil, 0, fmt.Errorf("marshal: %w", err)
	}

	// Azure OpenAI's legacy dated endpoint requires ?api-version=<v>; other
	// vendors leave the extra unset and the URL unchanged.
	requestURL := adk.AppendQueryParam(c.baseURL+"/embeddings", "api-version", c.extra["api_version"])
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		requestURL, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Inject the credential using the vendor's declared auth style. Azure
	// OpenAI expects "api-key"; OpenAI-compatible vendors expect bearer.
	if err := adk.ApplyAuth(req, c.authStyle, c.apiKey); err != nil {
		return nil, 0, fmt.Errorf("auth: %w", err)
	}
	adk.ApplyExtraHeaders(req, c.extraHeaders)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, fmt.Errorf("read body: %w", err)
	}

	var result embedResponse
	if err := json.Unmarshal(body, &result); err != nil {
		// A non-JSON error body (a proxy's HTML 502 page, say) still carries a
		// status code, and the classifier needs it to tell a transient provider
		// fault from a permanent input rejection.
		if resp.StatusCode != http.StatusOK {
			return nil, 0, &embederr.HTTPError{
				StatusCode: resp.StatusCode,
				Message:    strings.TrimSpace(string(body)),
			}
		}
		return nil, 0, fmt.Errorf("unmarshal (status=%d body=%s): %w", resp.StatusCode, body, err)
	}
	if resp.StatusCode != http.StatusOK {
		// Keep the status attached to the error: the same message text can be a
		// permanent 400 input rejection or a transient 429 throttle.
		msg := strings.TrimSpace(string(body))
		if result.Error != nil && result.Error.Message != "" {
			msg = result.Error.Message
		}
		return nil, 0, &embederr.HTTPError{StatusCode: resp.StatusCode, Message: msg}
	}
	if result.Error != nil {
		return nil, 0, fmt.Errorf("api error %d: %s", resp.StatusCode, result.Error.Message)
	}

	// Re-order by index (API may return out of order).
	embeddings := make([][]float32, len(texts))
	for _, d := range result.Data {
		if d.Index < len(embeddings) {
			embeddings[d.Index] = d.Embedding
		}
	}
	for i, e := range embeddings {
		if e == nil {
			return nil, 0, fmt.Errorf("openai embeddings: missing embedding for index %d", i)
		}
	}

	tokens := 0
	if result.Usage != nil {
		tokens = result.Usage.PromptTokens
	}
	return embeddings, tokens, nil
}
