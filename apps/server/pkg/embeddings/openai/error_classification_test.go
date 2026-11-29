package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/embeddings/embederr"
)

// serveErrorEmbeddings replies to every POST /embeddings with status and the
// OpenAI-style error envelope around message. Requests are counted.
func serveErrorEmbeddings(t *testing.T, status int, message string) (*httptest.Server, *int32) {
	t.Helper()
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"message": message,
				"type":    "invalid_request_error",
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

// TestEmbedDocumentsWithUsageThrottleDoesNotSplitBatch proves a 429 whose body
// carries Bedrock's "Too many tokens, please wait before trying again."
// ThrottlingException message is treated as transient: the batch is not
// bisected into ~2n requests and no input is turned into a permanent per-item
// error (issue #1409 review).
func TestEmbedDocumentsWithUsageThrottleDoesNotSplitBatch(t *testing.T) {
	srv, requests := serveErrorEmbeddings(t, http.StatusTooManyRequests,
		"Too many tokens, please wait before trying again.")
	client := newTestClient(srv.URL)

	docs := []string{"one", "two", "three", "four"}
	res, err := client.EmbedDocumentsWithUsage(context.Background(), docs)
	if err == nil {
		t.Fatalf("EmbedDocumentsWithUsage() = %+v, nil; want a transient error", res)
	}
	if res != nil {
		t.Errorf("result = %+v, want nil on a transient batch failure", res)
	}
	if embederr.IsInputTooLong(err) {
		t.Errorf("error = %v, want transient, not input-too-long", err)
	}
	if !embederr.IsTransient(err) {
		t.Errorf("error = %v, want IsTransient = true", err)
	}
	if got := atomic.LoadInt32(requests); got != 1 {
		t.Errorf("requests = %d, want 1 (never split a throttled batch)", got)
	}
}

// TestEmbedDocumentsWithUsageBadRequestThrottleWordingIsTransient covers a
// proxy that rewrites a throttle to 400: the wording must still win over the
// status, and the batch must not be split.
func TestEmbedDocumentsWithUsageBadRequestThrottleWordingIsTransient(t *testing.T) {
	srv, requests := serveErrorEmbeddings(t, http.StatusBadRequest,
		"Too many tokens, please wait before trying again.")
	client := newTestClient(srv.URL)

	_, err := client.EmbedDocumentsWithUsage(context.Background(), []string{"one", "two"})
	if err == nil {
		t.Fatal("EmbedDocumentsWithUsage() error = nil, want transient")
	}
	if embederr.IsInputTooLong(err) {
		t.Errorf("error = %v, want transient, not input-too-long", err)
	}
	if got := atomic.LoadInt32(requests); got != 1 {
		t.Errorf("requests = %d, want 1 (never split a throttled batch)", got)
	}
}

// TestEmbedDocumentsWithUsageServerErrorIsTransient proves a 5xx is transient
// even when its body coincidentally contains context-length wording.
func TestEmbedDocumentsWithUsageServerErrorIsTransient(t *testing.T) {
	srv, requests := serveErrorEmbeddings(t, http.StatusServiceUnavailable,
		"input is larger than the max context size: (2048 tokens)")
	client := newTestClient(srv.URL)

	_, err := client.EmbedDocumentsWithUsage(context.Background(), []string{"one", "two"})
	if err == nil {
		t.Fatal("EmbedDocumentsWithUsage() error = nil, want transient")
	}
	if embederr.IsInputTooLong(err) {
		t.Errorf("error = %v, want transient, not input-too-long", err)
	}
	if got := atomic.LoadInt32(requests); got != 1 {
		t.Errorf("requests = %d, want 1 (never split a provider fault)", got)
	}
}

// TestEmbedQueryWithUsageThrottleIsTransient proves a single-input batch that
// fails with a 429 returns the transient error rather than a permanent
// per-item ErrInputTooLong.
func TestEmbedQueryWithUsageThrottleIsTransient(t *testing.T) {
	srv, requests := serveErrorEmbeddings(t, http.StatusTooManyRequests,
		"Too many tokens, please wait before trying again.")
	client := newTestClient(srv.URL)

	_, err := client.EmbedQueryWithUsage(context.Background(), "one")
	if err == nil {
		t.Fatal("EmbedQueryWithUsage() error = nil, want transient")
	}
	if embederr.IsInputTooLong(err) {
		t.Errorf("error = %v, want transient, not input-too-long", err)
	}
	if got := atomic.LoadInt32(requests); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
}

// TestEmbedDocumentsWithUsageNonJSONServerErrorIsTransient covers an error body
// that is not JSON (a proxy's HTML 502 page): the status code alone must still
// keep the classifier on the transient side.
func TestEmbedDocumentsWithUsageNonJSONServerErrorIsTransient(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>Bad Gateway: too many tokens</html>"))
	}))
	t.Cleanup(srv.Close)
	client := newTestClient(srv.URL)

	_, err := client.EmbedDocumentsWithUsage(context.Background(), []string{"one", "two"})
	if err == nil {
		t.Fatal("EmbedDocumentsWithUsage() error = nil, want transient")
	}
	if embederr.IsInputTooLong(err) {
		t.Errorf("error = %v, want transient, not input-too-long", err)
	}
	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
}

// TestEmbedDocumentsLegacyDoesNotSplit proves the legacy all-or-nothing shape
// reports its error without re-sending the batch: per-item results are
// discarded there, so splitting would only double provider calls.
func TestEmbedDocumentsLegacyDoesNotSplit(t *testing.T) {
	srv, requests := serveContextLimitedEmbeddings(t, 100)
	client := newTestClient(srv.URL)

	docs := []string{"short one", strings.Repeat("word ", 50), "short two"}
	_, err := client.EmbedDocuments(context.Background(), docs)
	if err == nil {
		t.Fatal("EmbedDocuments() error = nil, want input-too-long")
	}
	if !embederr.IsInputTooLong(err) {
		t.Errorf("error = %v, want input-too-long", err)
	}
	if got := atomic.LoadInt32(requests); got != 1 {
		t.Errorf("requests = %d, want 1 (legacy path must not split)", got)
	}
}
