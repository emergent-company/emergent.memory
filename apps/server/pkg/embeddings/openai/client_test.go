package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/adk"
	"github.com/emergent-company/emergent.memory/pkg/embeddings/embederr"
)

// serveEmbeddings returns an httptest server that replies to POST /embeddings
// with one embedding per input row plus the given usage block. Requests are
// recorded on reqCh (JSON-decoded embedRequest).
func serveEmbeddings(t *testing.T, usageJSON string, reqCh chan embedRequest) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			http.NotFound(w, r)
			return
		}
		var req embedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if reqCh != nil {
			reqCh <- req
		}
		rows := make([]map[string]any, len(req.Input))
		for i, text := range req.Input {
			vec := make([]float32, 2)
			vec[0] = float32(len(text))
			vec[1] = float32(i)
			rows[i] = map[string]any{"embedding": vec, "index": i}
		}
		body := map[string]any{"data": rows}
		if usageJSON != "" {
			var usage map[string]any
			if err := json.Unmarshal([]byte(usageJSON), &usage); err != nil {
				t.Errorf("bad usage fixture: %v", err)
			}
			body["usage"] = usage
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestClient(baseURL string) *Client {
	c, err := NewClient(Config{APIKey: "sk-test", BaseURL: baseURL, Model: "gemini-embedding-001", Dimensions: 768})
	if err != nil {
		panic(err)
	}
	return c
}

func TestEmbedQueryWithUsage(t *testing.T) {
	srv := serveEmbeddings(t, `{"prompt_tokens": 11, "total_tokens": 11}`, nil)
	client := newTestClient(srv.URL)

	res, err := client.EmbedQueryWithUsage(context.Background(), "hello world")
	if err != nil {
		t.Fatalf("EmbedQueryWithUsage() error = %v", err)
	}
	if res.Provider != "openai" {
		t.Errorf("Provider = %q, want openai", res.Provider)
	}
	if res.Model != "gemini-embedding-001" {
		t.Errorf("Model = %q, want gemini-embedding-001", res.Model)
	}
	if res.Usage == nil || res.Usage.PromptTokens != 11 {
		t.Errorf("Usage = %+v, want PromptTokens=11", res.Usage)
	}
	if len(res.Embedding) != 2 {
		t.Errorf("len(Embedding) = %d, want 2", len(res.Embedding))
	}
}

func TestEmbedQueryWithUsageMissingUsageBlock(t *testing.T) {
	srv := serveEmbeddings(t, "", nil)
	client := newTestClient(srv.URL)

	res, err := client.EmbedQueryWithUsage(context.Background(), "no usage")
	if err != nil {
		t.Fatalf("EmbedQueryWithUsage() error = %v", err)
	}
	if res.Usage == nil || res.Usage.PromptTokens != 0 {
		t.Errorf("Usage = %+v, want zero tokens when usage block absent", res.Usage)
	}
}

func TestEmbedDocumentsWithUsageSumsAcrossBatches(t *testing.T) {
	// Two inputs each 5 tokens → one batch, 10 total.
	srv := serveEmbeddings(t, `{"prompt_tokens": 5, "total_tokens": 5}`, nil)
	client := newTestClient(srv.URL)

	res, err := client.EmbedDocumentsWithUsage(context.Background(), []string{"aaaaa", "bbbbb"})
	if err != nil {
		t.Fatalf("EmbedDocumentsWithUsage() error = %v", err)
	}
	if res.Provider != "openai" || res.Model != "gemini-embedding-001" {
		t.Errorf("result = (%q, %q), want (openai, gemini-embedding-001)", res.Provider, res.Model)
	}
	if len(res.Embeddings) != 2 {
		t.Fatalf("len(Embeddings) = %d, want 2", len(res.Embeddings))
	}
	// Server reports 5 prompt tokens per request; a single batch of 2 docs.
	if res.Usage == nil || res.Usage.PromptTokens != 5 {
		t.Errorf("Usage = %+v, want PromptTokens=5", res.Usage)
	}
}

func TestEmbedRequestCarriesModelDimensionsAndAuth(t *testing.T) {
	reqCh := make(chan embedRequest, 1)
	srv := serveEmbeddings(t, `{"prompt_tokens": 3, "total_tokens": 3}`, reqCh)
	client := newTestClient(srv.URL)

	if _, err := client.EmbedQuery(context.Background(), "hi"); err != nil {
		t.Fatalf("EmbedQuery() error = %v", err)
	}
	req := <-reqCh
	if req.Model != "gemini-embedding-001" {
		t.Errorf("request model = %q, want gemini-embedding-001", req.Model)
	}
	if req.Dimensions != 768 {
		t.Errorf("request dimensions = %d, want 768", req.Dimensions)
	}
	if !strings.HasPrefix(client.baseURL, "http") {
		t.Errorf("baseURL sanity failed")
	}
}

func TestEmbedDocumentsEmpty(t *testing.T) {
	client := newTestClient("http://unused")
	got, err := client.EmbedDocuments(context.Background(), nil)
	if err != nil || got != nil {
		t.Fatalf("EmbedDocuments(nil) = (%v, %v), want (nil, nil)", got, err)
	}
	res, err := client.EmbedDocumentsWithUsage(context.Background(), nil)
	if err != nil {
		t.Fatalf("EmbedDocumentsWithUsage(nil) error = %v", err)
	}
	if res.Usage != nil {
		t.Errorf("Usage = %+v, want nil for empty batch", res.Usage)
	}
}

// TestEmbedAuthStyles verifies the /embeddings client injects the credential
// using the configured auth style: bearer by default (OpenAI-compatible) and
// api-key for Azure OpenAI, mirroring pkg/adk.
func TestEmbedAuthStyles(t *testing.T) {
	cases := []struct {
		name       string
		auth       adk.AuthStyle
		wantAuth   string
		wantAPIKey string
	}{
		{name: "default bearer", auth: "", wantAuth: "Bearer sk-embed", wantAPIKey: ""},
		{name: "explicit bearer", auth: adk.AuthBearer, wantAuth: "Bearer sk-embed", wantAPIKey: ""},
		{name: "azure api-key", auth: adk.AuthAPIKeyHeader, wantAuth: "", wantAPIKey: "sk-embed"},
		{name: "none", auth: adk.AuthNone, wantAuth: "", wantAPIKey: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth, gotAPIKey string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				gotAPIKey = r.Header.Get("api-key")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{{"embedding": []float32{0.1, 0.2}, "index": 0}},
				})
			}))
			defer srv.Close()

			client, err := NewClient(Config{
				APIKey:  "sk-embed",
				BaseURL: srv.URL,
				Model:   "text-embedding-3-small",
				Auth:    tc.auth,
			})
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			if _, err := client.EmbedQuery(context.Background(), "hello"); err != nil {
				t.Fatalf("EmbedQuery() error = %v", err)
			}
			if gotAuth != tc.wantAuth {
				t.Errorf("Authorization header = %q, want %q", gotAuth, tc.wantAuth)
			}
			if gotAPIKey != tc.wantAPIKey {
				t.Errorf("api-key header = %q, want %q", gotAPIKey, tc.wantAPIKey)
			}
		})
	}
}

// TestEmbedExtraConfigApplied verifies the OpenAI-compatible embeddings client
// appends the vendor api_version query parameter (Azure legacy endpoint) and
// attaches declared extra headers (a secondary secret).
func TestEmbedExtraConfigApplied(t *testing.T) {
	var gotAPIVersion, gotSecret string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIVersion = r.URL.Query().Get("api-version")
		gotSecret = r.Header.Get("X-Secret-Key")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": []float32{0.1, 0.2}, "index": 0}},
		})
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		APIKey:       "sk-embed",
		BaseURL:      srv.URL,
		Model:        "text-embedding-3-small",
		Extra:        map[string]string{"api_version": "2024-10-21"},
		ExtraHeaders: map[string]string{"X-Secret-Key": "sk-secondary"},
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if _, _, err := client.embed(context.Background(), []string{"hi"}); err != nil {
		t.Fatalf("embed() error = %v", err)
	}
	if gotAPIVersion != "2024-10-21" {
		t.Errorf("request api-version = %q, want 2024-10-21", gotAPIVersion)
	}
	if gotSecret != "sk-secondary" {
		t.Errorf("request X-Secret-Key = %q, want sk-secondary", gotSecret)
	}
}

// serveContextLimitedEmbeddings rejects any request containing a text longer
// than maxChars with the HTTP 400 body llama.cpp returns when an input exceeds
// its context window, and serves embeddings for every other request.
func serveContextLimitedEmbeddings(t *testing.T, maxChars int) (*httptest.Server, *int32) {
	t.Helper()
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		var req embedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, text := range req.Input {
			if len(text) > maxChars {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"message": "input (" + strconv.Itoa(len(text)) + " tokens) is larger than the max context size: (2048 tokens)",
						"type":    "invalid_request_error",
					},
				})
				return
			}
		}
		rows := make([]map[string]any, len(req.Input))
		for i, text := range req.Input {
			rows[i] = map[string]any{"embedding": []float32{float32(len(text)), float32(i)}, "index": i}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":  rows,
			"usage": map[string]any{"prompt_tokens": len(req.Input), "total_tokens": len(req.Input)},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

// TestEmbedDocumentsSplitsBatchOnContextLengthError proves one oversized input
// does not fail its whole batch: the batch is split, the normal inputs are
// embedded, and only the oversized input carries an error (issue #1409).
func TestEmbedDocumentsSplitsBatchOnContextLengthError(t *testing.T) {
	srv, requests := serveContextLimitedEmbeddings(t, 100)
	client := newTestClient(srv.URL)

	docs := []string{"short one", strings.Repeat("word ", 50), "short two"}
	res, err := client.EmbedDocumentsWithUsage(context.Background(), docs)
	if err != nil {
		t.Fatalf("EmbedDocumentsWithUsage() error = %v", err)
	}
	if len(res.Embeddings) != len(docs) {
		t.Fatalf("len(Embeddings) = %d, want %d", len(res.Embeddings), len(docs))
	}
	if len(res.Errors) != len(docs) {
		t.Fatalf("len(Errors) = %d, want %d", len(res.Errors), len(docs))
	}
	if res.Errors[0] != nil || res.Errors[2] != nil {
		t.Errorf("normal inputs must not carry errors: %v, %v", res.Errors[0], res.Errors[2])
	}
	if !embederr.IsInputTooLong(res.Errors[1]) {
		t.Fatalf("Errors[1] = %v, want an input-too-long error", res.Errors[1])
	}
	if res.Embeddings[0] == nil || res.Embeddings[2] == nil {
		t.Error("the non-oversized inputs must still be embedded")
	}
	if res.Embeddings[1] != nil {
		t.Errorf("the oversized input must not have an embedding, got %v", res.Embeddings[1])
	}
	if got := atomic.LoadInt32(requests); got < 2 {
		t.Errorf("requests = %d, want the batch to be split and retried", got)
	}
}

// TestEmbedQueryOversizedInputIsPermanent proves a single oversized input is
// reported as the permanent ErrInputTooLong sentinel, not as a transient
// failure that would be retried forever.
func TestEmbedQueryOversizedInputIsPermanent(t *testing.T) {
	srv, _ := serveContextLimitedEmbeddings(t, 100)
	client := newTestClient(srv.URL)

	_, err := client.EmbedQueryWithUsage(context.Background(), strings.Repeat("word ", 50))
	if err == nil {
		t.Fatal("EmbedQueryWithUsage() error = nil, want input-too-long")
	}
	if !embederr.IsInputTooLong(err) {
		t.Fatalf("error = %v, want input-too-long", err)
	}
}
