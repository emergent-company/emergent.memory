// Package embederr classifies embedding provider errors.
//
// It is a leaf package: embedding clients (pkg/embeddings/openai, …) and the
// service that owns them (pkg/embeddings) both need these sentinels, and the
// parent package imports its clients, so the classification cannot live there
// without an import cycle.
package embederr

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ErrInputTooLong reports that a single embedding input is longer than the
// provider's context window. It is permanent for that input — retrying the same
// text can never succeed — but it says nothing about the rest of the batch:
// callers should fail only the offending input and embed the others.
var ErrInputTooLong = errors.New("embedding input exceeds the provider context window")

// HTTPError is a non-2xx response from an embedding provider's HTTP API. It
// carries the status code because the same body text can mean opposite things
// with different statuses: a 400 rejecting an over-long input is permanent,
// while a 429 throttling response is transient and must be retried.
type HTTPError struct {
	StatusCode int
	Message    string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("api error %d: %s", e.StatusCode, e.Message)
}

// contextLengthPhrases are the messages embedding providers use when they
// reject an input for exceeding the context window. They are matched against the
// lower-cased error text so an OpenAI-compatible proxy (llama.cpp, LiteLLM, …)
// is covered even though it is not the vendor that defined the message.
//
// Only unambiguous context/size wording belongs here. "too many tokens" does
// not: AWS Bedrock's ThrottlingException says "Too many tokens, please wait
// before trying again." and reaches this client through OpenAI-compatible
// proxies, so treating the bare phrase as a context rejection would turn a
// transient throttle into permanent, per-input loss. It is handled by
// ambiguousContextPhrases below, which requires co-occurring size wording.
var contextLengthPhrases = []string{
	"larger than the max context size",
	"maximum context length",
	"max context length",
	"context length exceeded",
	"exceeds the context length",
	"input is too long",
	"input too long",
	"reduce the length of the input",
	"reduce your prompt",
}

// ambiguousContextPhrases are context-length messages that are only meaningful
// when size wording appears alongside them (see contextSizeWords).
var ambiguousContextPhrases = []string{
	"too many tokens",
}

// contextSizeWords disambiguate ambiguousContextPhrases from throttling copy.
var contextSizeWords = []string{
	"context",
	"window",
	"length",
	"exceed",
	"maximum",
	"max",
}

// transientPhrases are wording providers and proxies use for throttling,
// timeouts, overload and quota pressure. They are checked before the context
// phrases, including when no status code survived a proxy: however the message
// is worded, a throttle must not be classified as a permanent input rejection.
var transientPhrases = []string{
	"throttl", // ThrottlingException / request throttled
	"rate limit",
	"rate_limit",
	"too many requests",
	"try again",
	"please wait",
	"temporarily",
	"temporary failure",
	"timed out",
	"timeout",
	"overloaded",
	"over capacity",
	"at capacity",
	"slow down",
	"unavailable",
	"quota",
}

// IsTransient reports whether err is a retryable failure — throttling, a
// provider-side 5xx, an overloaded endpoint or a timeout — rather than a
// permanent rejection of the request or its input.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	if httpErr, ok := errors.AsType[*HTTPError](err); ok {
		switch {
		case httpErr.StatusCode == http.StatusRequestTimeout,
			httpErr.StatusCode == http.StatusTooManyRequests,
			httpErr.StatusCode == http.StatusTooEarly,
			httpErr.StatusCode >= 500:
			return true
		}
	}
	return containsAny(strings.ToLower(err.Error()), transientPhrases)
}

// IsInputTooLong reports whether err means at least one input was rejected for
// exceeding the provider's context window. A context-length rejection is a
// 400-class, permanent error for the inputs that cause it.
//
// Status and transient wording win over phrase matching. A 429 (throttling) or
// 5xx (provider fault) is transient however its body reads, and a proxy that
// rewrites a throttle to 400 — or drops the status entirely — still surfaces
// throwaway wording such as "please wait" or "try again". Misclassifying those
// as a permanent input rejection fails a whole flush with no vectors and is
// never retried, so the conservative answer is "not an input error".
func IsInputTooLong(err error) bool {
	if err == nil {
		return false
	}
	// A per-item error the client already classified carries the sentinel; it
	// was produced only after a status-aware check, so trust it.
	if errors.Is(err, ErrInputTooLong) {
		return true
	}

	if httpErr, ok := errors.AsType[*HTTPError](err); ok {
		// Only invalid-request shapes can be a permanent context-window
		// rejection. Everything else is transient for this decision, most
		// importantly 429 and 5xx.
		switch httpErr.StatusCode {
		case http.StatusBadRequest,
			http.StatusRequestEntityTooLarge,
			http.StatusUnprocessableEntity:
			// Plausible input rejection; keep checking the message.
		default:
			return false
		}
	}

	msg := strings.ToLower(err.Error())
	if containsAny(msg, transientPhrases) {
		return false
	}
	if containsAny(msg, contextLengthPhrases) {
		return true
	}
	if containsAny(msg, ambiguousContextPhrases) && containsAny(msg, contextSizeWords) {
		return true
	}
	return false
}

func containsAny(s string, phrases []string) bool {
	for _, phrase := range phrases {
		if strings.Contains(s, phrase) {
			return true
		}
	}
	return false
}
