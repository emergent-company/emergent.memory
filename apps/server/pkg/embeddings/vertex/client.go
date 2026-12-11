// Package vertex provides a Google Vertex AI embeddings client.
package vertex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	// DefaultModel is the default embedding model
	DefaultModel = "gemini-embedding-2-preview"

	// DefaultDimension is the embedding dimension every request asks for. It is
	// not a per-model preference: the vector columns are declared
	// `vector(768)` (kb.graph_objects, kb.graph_relationships, kb.chunks), so a
	// model that cannot emit 768 dimensions cannot be used here. The Gemini
	// embedding families all support 768 through MRL truncation, and Google
	// lists 768 among its recommended sizes.
	DefaultDimension = 768

	// DefaultMaxRetries is the default number of retries
	DefaultMaxRetries = 3

	// DefaultBaseDelay is the base delay for exponential backoff
	DefaultBaseDelay = 100 * time.Millisecond

	// DefaultMaxDelay is the maximum delay for exponential backoff
	DefaultMaxDelay = 10 * time.Second

	// DefaultTimeout is the default HTTP timeout
	DefaultTimeout = 30 * time.Second

	// DefaultBatchSize is the maximum batch size per request
	DefaultBatchSize = 100

	// TaskTypeQuery and TaskTypeDocument are the documented retrieval task
	// types. Vertex AI documents task types for text-embedding-005,
	// text-multilingual-embedding-002 and gemini-embedding-001, and requires
	// RETRIEVAL_DOCUMENT for the indexed corpus and RETRIEVAL_QUERY for search
	// queries.
	TaskTypeQuery    = "RETRIEVAL_QUERY"
	TaskTypeDocument = "RETRIEVAL_DOCUMENT"

	// TaskPrefixQuery and TaskPrefixDocument are the documented gemini-embedding-2
	// task instructions. That model does not accept a task_type field at all;
	// the task is part of the text instead:
	//   query:    task: search result | query: {content}
	//   document: title: {title} | text: {content}  (title: none when absent)
	TaskPrefixQuery    = "task: search result | query: "
	TaskPrefixDocument = "title: none | text: "
)

// CanonicalModelID reduces a configured model id to its short name so
// "models/gemini-embedding-2" and "publishers/google/models/gemini-embedding-2"
// both match "gemini-embedding-2".
func CanonicalModelID(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(m, "/models/"); idx != -1 {
		m = m[idx+len("/models/"):]
	}
	return strings.TrimPrefix(m, "models/")
}

// UsesTaskPrefix reports whether model documents its task as a text prefix
// rather than a task_type field. Only the GA gemini-embedding-2 does: Vertex AI
// documents task types for text-embedding-005, text-multilingual-embedding-002
// and gemini-embedding-001, and gemini-embedding-2 rejects task_type ("You
// cannot use the task_type field for the gemini-embedding-2 model").
func UsesTaskPrefix(model string) bool {
	return CanonicalModelID(model) == "gemini-embedding-2"
}

// TaskPrefixFor maps a task type to its documented gemini-embedding-2 text
// prefix. An unknown task type yields no prefix rather than a wrong one.
func TaskPrefixFor(taskType string) string {
	switch taskType {
	case TaskTypeQuery:
		return TaskPrefixQuery
	case TaskTypeDocument:
		return TaskPrefixDocument
	default:
		return ""
	}
}

// Config holds the configuration for the Vertex AI client
type Config struct {
	ProjectID string
	Location  string
	Model     string
	Timeout   time.Duration
}

// Client is a Vertex AI embeddings client
type Client struct {
	projectID       string
	location        string
	model           string
	httpClient      *http.Client
	tokenSrc        *google.Credentials
	credentialsJSON []byte // explicit SA JSON; if set, overrides ADC
	log             *slog.Logger

	// send issues one :predict call and returns the decoded response. NewClient
	// wires it to the real HTTP path; tests substitute a recorder so the exact
	// request body can be asserted without calling Google.
	send func(ctx context.Context, url string, body []byte) (*predictResponse, error)

	// sendEmbedContent issues one :embedContent call (the multimodal endpoint).
	// Wired and substituted exactly like send.
	sendEmbedContent func(ctx context.Context, url string, body []byte) (*embedContentResponse, error)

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

// WithCredentialsJSON provides explicit service account JSON credentials,
// overriding Application Default Credentials. The JSON should be the content
// of a GCP service account key file.
func WithCredentialsJSON(saJSON []byte) ClientOption {
	return func(c *Client) {
		c.credentialsJSON = saJSON
	}
}

// NewClient creates a new Vertex AI embeddings client
func NewClient(ctx context.Context, cfg Config, opts ...ClientOption) (*Client, error) {
	if cfg.ProjectID == "" {
		return nil, fmt.Errorf("project ID is required")
	}
	if cfg.Location == "" {
		return nil, fmt.Errorf("location is required")
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultTimeout
	}

	c := &Client{
		projectID: cfg.ProjectID,
		location:  cfg.Location,
		model:     cfg.Model,
		httpClient: &http.Client{
			Timeout: cfg.Timeout,
		},
		log:        slog.Default(),
		maxRetries: DefaultMaxRetries,
		baseDelay:  DefaultBaseDelay,
		maxDelay:   DefaultMaxDelay,
	}
	c.send = c.doRequest
	c.sendEmbedContent = c.doEmbedContent

	// Apply options first so WithCredentialsJSON takes effect before ADC fallback
	for _, opt := range opts {
		opt(c)
	}

	// Resolve credentials: explicit SA JSON takes priority over ADC
	if len(c.credentialsJSON) > 0 {
		creds, err := google.CredentialsFromJSON(ctx, c.credentialsJSON, "https://www.googleapis.com/auth/cloud-platform")
		if err != nil {
			return nil, fmt.Errorf("failed to parse service account credentials: %w", err)
		}
		c.tokenSrc = creds
	} else {
		// Fall back to Application Default Credentials
		creds, err := google.FindDefaultCredentials(ctx, "https://www.googleapis.com/auth/cloud-platform")
		if err != nil {
			return nil, fmt.Errorf("failed to find default credentials: %w", err)
		}
		c.tokenSrc = creds
	}

	return c, nil
}

// predictRequest is the request body for the predict API
type predictRequest struct {
	Instances  []instance         `json:"instances"`
	Parameters *predictParameters `json:"parameters,omitempty"`
}

type predictParameters struct {
	OutputDimensionality int `json:"outputDimensionality"`
}

type instance struct {
	Content string `json:"content"`
	// TaskType is omitted for gemini-embedding-2, which rejects the field: the
	// task travels as a text prefix instead (see UsesTaskPrefix).
	TaskType string `json:"task_type,omitempty"`
}

// embedContentRequest is the request body for :embedContent. Multimodal input
// is only accepted here: a :predict instance carries text content, while an
// image travels as an inlineData part inside content.parts (#2002).
type embedContentRequest struct {
	Content              embedContentContent `json:"content"`
	OutputDimensionality int                 `json:"outputDimensionality"`
}

type embedContentContent struct {
	Parts []embedContentPart `json:"parts"`
}

type embedContentPart struct {
	InlineData *embedInlineData `json:"inlineData,omitempty"`
}

type embedInlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

// embedContentResponse is the :embedContent response. It carries one embedding
// and, for image input, no token counts.
type embedContentResponse struct {
	Embedding struct {
		Values []float32 `json:"values"`
	} `json:"embedding"`
}

// predictResponse is the response from the predict API
type predictResponse struct {
	Predictions []prediction `json:"predictions"`
}

type prediction struct {
	Embeddings embeddingResult `json:"embeddings"`
}

type embeddingResult struct {
	Values     []float32      `json:"values"`
	Statistics embeddingStats `json:"statistics"`
}

type embeddingStats struct {
	TokenCount int `json:"token_count"`
}

// buildPredictRequest assembles the :predict body for one batch.
//
// gemini-embedding-2 rejects task_type; its task travels as a text prefix
// instead. Every other model keeps the documented task_type field. The output
// dimension is always DefaultDimension because the vector columns are
// vector(768) — see the constant's comment.
func buildPredictRequest(model string, texts []string, taskType string) predictRequest {
	instances := make([]instance, len(texts))
	for i, text := range texts {
		if UsesTaskPrefix(model) {
			instances[i] = instance{Content: TaskPrefixFor(taskType) + text}
			continue
		}
		instances[i] = instance{Content: text, TaskType: taskType}
	}
	return predictRequest{
		Instances:  instances,
		Parameters: &predictParameters{OutputDimensionality: DefaultDimension},
	}
}

// EmbedResult contains the embedding result with usage data
type EmbedResult struct {
	Embedding []float32
	Usage     *Usage
	Model     string // the model name that produced this embedding
	Provider  string // "vertex", "googleai", or "openai"
}

// BatchEmbedResult contains batch embedding results with usage data
type BatchEmbedResult struct {
	Embeddings [][]float32
	// Errors is parallel to Embeddings and is nil when every input was
	// embedded. A non-nil Errors[i] means input i could not be embedded (for
	// example it exceeds the provider context window) while the rest of the
	// batch succeeded; Embeddings[i] is then nil and must be treated as absent.
	// It lets a caller fail one row without discarding the rest of the batch.
	Errors   []error
	Usage    *Usage
	Model    string // the model name that produced these embeddings
	Provider string // "vertex", "googleai", or "openai"
}

// ItemError returns the error for the i-th input of the batch, or nil when it
// was embedded successfully (or the batch carries no per-item errors).
func (r *BatchEmbedResult) ItemError(i int) error {
	if r == nil || i < 0 || i >= len(r.Errors) {
		return nil
	}
	return r.Errors[i]
}

// Usage contains token usage information
type Usage struct {
	PromptTokens int
	TotalTokens  int
}

// EmbedQuery generates an embedding for a single query
func (c *Client) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	result, err := c.EmbedQueryWithUsage(ctx, query)
	if err != nil {
		return nil, err
	}
	return result.Embedding, nil
}

// EmbedQueryWithUsage generates an embedding for a search query with usage data.
//
// A query is embedded with the RETRIEVAL_QUERY task, which is the asymmetric
// retrieval shape Google documents: the corpus is indexed with
// RETRIEVAL_DOCUMENT (see EmbedDocumentsWithUsage) and only a search string goes
// through here. Ingest paths must not use this method — writing corpus text with
// the query task would put a query-format vector in a column that every search
// compares against document-format vectors (issue #615).
func (c *Client) EmbedQueryWithUsage(ctx context.Context, query string) (*EmbedResult, error) {
	embs, tokens, err := c.embedBatch(ctx, []string{query}, TaskTypeQuery)
	if err != nil {
		return nil, err
	}
	if len(embs) == 0 {
		return nil, fmt.Errorf("no embedding returned")
	}
	return &EmbedResult{
		Embedding: embs[0],
		Usage:     &Usage{PromptTokens: tokens, TotalTokens: tokens},
		Model:     c.model,
		Provider:  "vertex",
	}, nil
}

// EmbedDocuments generates embeddings for multiple documents
func (c *Client) EmbedDocuments(ctx context.Context, documents []string) ([][]float32, error) {
	result, err := c.EmbedDocumentsWithUsage(ctx, documents)
	if err != nil {
		return nil, err
	}
	return result.Embeddings, nil
}

// EmbedDocumentsWithUsage generates embeddings for multiple documents with usage data
func (c *Client) EmbedDocumentsWithUsage(ctx context.Context, documents []string) (*BatchEmbedResult, error) {
	if len(documents) == 0 {
		return &BatchEmbedResult{
			Embeddings: [][]float32{},
			Usage:      &Usage{},
			Model:      c.model,
			Provider:   "vertex",
		}, nil
	}

	// Process in batches
	var allEmbeddings [][]float32
	var totalTokens int

	for i := 0; i < len(documents); i += DefaultBatchSize {
		end := i + DefaultBatchSize
		if end > len(documents) {
			end = len(documents)
		}
		batch := documents[i:end]

		embs, tokens, err := c.embedBatch(ctx, batch, TaskTypeDocument)
		if err != nil {
			return nil, fmt.Errorf("failed to embed batch %d-%d: %w", i, end, err)
		}

		allEmbeddings = append(allEmbeddings, embs...)
		totalTokens += tokens
	}

	return &BatchEmbedResult{
		Embeddings: allEmbeddings,
		Usage: &Usage{
			PromptTokens: totalTokens,
			TotalTokens:  totalTokens,
		},
		Model:    c.model,
		Provider: "vertex",
	}, nil
}

// EmbedImageWithUsage embeds one image through :embedContent and returns the
// vector plus usage.
//
// The image is sent as an inlineData part with no task prefix and no task_type:
// the documented gemini-embedding-2 task instruction addresses the text part,
// and a prefix in front of pixels would move the stored vector out of the space
// image queries compare against (#2002).
//
// The response carries no token counts for image input, so Usage is nil and no
// spend is recorded — an absent count is not a zero count to invent.
func (c *Client) EmbedImageWithUsage(ctx context.Context, data []byte, mimeType string) (*EmbedResult, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("embed image: empty image data")
	}
	if strings.TrimSpace(mimeType) == "" {
		return nil, fmt.Errorf("embed image: missing MIME type")
	}

	url := fmt.Sprintf(
		"https://%s-aiplatform.googleapis.com/v1/projects/%s/locations/%s/publishers/google/models/%s:embedContent",
		c.location, c.projectID, c.location, c.model,
	)
	reqBody := embedContentRequest{
		Content: embedContentContent{
			Parts: []embedContentPart{{
				InlineData: &embedInlineData{
					MIMEType: mimeType,
					Data:     base64.StdEncoding.EncodeToString(data),
				},
			}},
		},
		OutputDimensionality: DefaultDimension,
	}
	reqBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal image request: %w", err)
	}

	var resp *embedContentResponse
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

		resp, lastErr = c.sendEmbedContent(ctx, url, reqBytes)
		if lastErr == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c.log.Warn("image embedding request failed",
			slog.Int("attempt", attempt),
			slog.String("error", lastErr.Error()),
		)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("all retries exhausted: %w", lastErr)
	}
	if resp == nil || len(resp.Embedding.Values) == 0 {
		return nil, fmt.Errorf("no embedding returned for image")
	}

	return &EmbedResult{
		Embedding: resp.Embedding.Values,
		Model:     c.model,
		Provider:  "vertex",
	}, nil
}

// embedBatch embeds a single batch of texts for the given task type.
func (c *Client) embedBatch(ctx context.Context, documents []string, taskType string) ([][]float32, int, error) {
	url := fmt.Sprintf(
		"https://%s-aiplatform.googleapis.com/v1/projects/%s/locations/%s/publishers/google/models/%s:predict",
		c.location, c.projectID, c.location, c.model,
	)

	reqBody := buildPredictRequest(c.model, documents, taskType)
	reqBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Execute with retries
	var resp *predictResponse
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

		resp, lastErr = c.send(ctx, url, reqBytes)
		if lastErr == nil {
			break
		}

		// Don't retry on context cancellation
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}

		c.log.Warn("embedding request failed",
			slog.Int("attempt", attempt),
			slog.String("error", lastErr.Error()),
		)
	}

	if lastErr != nil {
		return nil, 0, fmt.Errorf("all retries exhausted: %w", lastErr)
	}

	// Extract embeddings and token counts
	embeddings := make([][]float32, len(resp.Predictions))
	totalTokens := 0

	for i, pred := range resp.Predictions {
		embeddings[i] = pred.Embeddings.Values
		totalTokens += pred.Embeddings.Statistics.TokenCount
	}

	return embeddings, totalTokens, nil
}

// doRequest executes a single HTTP request against the predict endpoint.
func (c *Client) doRequest(ctx context.Context, url string, body []byte) (*predictResponse, error) {
	var result predictResponse
	if err := c.postJSON(ctx, url, body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// doEmbedContent executes a single HTTP request against the embedContent
// endpoint. It exists beside doRequest because multimodal input is only
// accepted there: the predict API's instances carry text content, while an
// image travels as an inlineData part in a Content (#2002).
func (c *Client) doEmbedContent(ctx context.Context, url string, body []byte) (*embedContentResponse, error) {
	var result embedContentResponse
	if err := c.postJSON(ctx, url, body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// postJSON sends one authenticated POST and decodes the response into out.
func (c *Client) postJSON(ctx context.Context, url string, body []byte, out any) error {
	// Get access token with a deadline so a hung oauth2 endpoint doesn't
	// block the job worker indefinitely. We use a separate child context with
	// a generous-but-finite timeout rather than the job context directly, so
	// that a short per-request deadline doesn't interfere with the overall job.
	tokenCtx, tokenCancel := context.WithTimeout(ctx, 30*time.Second)
	defer tokenCancel()
	token, err := fetchTokenWithContext(tokenCtx, c.tokenSrc.TokenSource)
	if err != nil {
		return fmt.Errorf("failed to get access token: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		// Check if retryable
		if resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusServiceUnavailable ||
			resp.StatusCode >= 500 {
			return &retryableError{
				statusCode: resp.StatusCode,
				body:       string(respBody),
			}
		}
		return fmt.Errorf("API error %d: %s", resp.StatusCode, string(respBody))
	}

	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return nil
}

// calculateBackoff calculates the backoff delay for a given attempt
func (c *Client) calculateBackoff(attempt int) time.Duration {
	delay := float64(c.baseDelay) * math.Pow(2, float64(attempt-1))
	if delay > float64(c.maxDelay) {
		delay = float64(c.maxDelay)
	}
	return time.Duration(delay)
}

// retryableError is an error that can be retried
type retryableError struct {
	statusCode int
	body       string
}

func (e *retryableError) Error() string {
	return fmt.Sprintf("retryable API error %d: %s", e.statusCode, e.body)
}

// fetchTokenWithContext fetches an oauth2 token while respecting the provided
// context deadline. The standard golang.org/x/oauth2 TokenSource.Token() does
// not accept a context, so a hanging oauth2 endpoint can block indefinitely.
// This wrapper runs the blocking call in a goroutine and returns when either
// the token arrives or the context is cancelled.
func fetchTokenWithContext(ctx context.Context, ts interface{ Token() (*oauth2.Token, error) }) (*oauth2.Token, error) {
	type result struct {
		tok *oauth2.Token
		err error
	}
	ch := make(chan result, 1)
	go func() {
		tok, err := ts.Token()
		ch <- result{tok, err}
	}()
	select {
	case r := <-ch:
		return r.tok, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("token fetch cancelled: %w", ctx.Err())
	}
}
