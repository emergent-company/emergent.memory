// Package embederr classifies embedding provider errors.
//
// It is a leaf package: embedding clients (pkg/embeddings/openai, …) and the
// service that owns them (pkg/embeddings) both need these sentinels, and the
// parent package imports its clients, so the classification cannot live there
// without an import cycle.
package embederr

import (
	"errors"
	"strings"
)

// ErrInputTooLong reports that a single embedding input is longer than the
// provider's context window. It is permanent for that input — retrying the same
// text can never succeed — but it says nothing about the rest of the batch:
// callers should fail only the offending input and embed the others.
var ErrInputTooLong = errors.New("embedding input exceeds the provider context window")

// contextLengthPhrases are the messages embedding providers use when they
// reject an input for exceeding the context window. They are matched against the
// lower-cased error text so an OpenAI-compatible proxy (llama.cpp, LiteLLM, …)
// is covered even though it is not the vendor that defined the message.
var contextLengthPhrases = []string{
	"larger than the max context size",
	"maximum context length",
	"max context length",
	"context length exceeded",
	"exceeds the context length",
	"too many tokens",
	"input is too long",
	"input too long",
	"reduce the length of the input",
	"reduce your prompt",
}

// IsInputTooLong reports whether err means at least one input was rejected for
// exceeding the provider's context window. A context-length rejection is a
// 400-class, permanent error for the inputs that cause it.
func IsInputTooLong(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrInputTooLong) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, phrase := range contextLengthPhrases {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}
