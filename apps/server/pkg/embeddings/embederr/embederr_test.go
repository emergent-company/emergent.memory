package embederr

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestIsInputTooLong(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "sentinel", err: ErrInputTooLong, want: true},
		{name: "wrapped sentinel", err: fmt.Errorf("batch 0-2: %w", ErrInputTooLong), want: true},
		{
			name: "llama.cpp max context size",
			err:  errors.New("api error 400: input (2280 tokens) is larger than the max context size: (2048 tokens)"),
			want: true,
		},
		{
			name: "openai maximum context length",
			err:  errors.New("api error 400: This model's maximum context length is 8192 tokens, however you requested 9000 tokens"),
			want: true,
		},
		{
			name: "generic too long",
			err:  errors.New("input is too long for this model"),
			want: true,
		},
		{
			name: "typed http 400 context length",
			err:  &HTTPError{StatusCode: http.StatusBadRequest, Message: "maximum context length is 8192 tokens"},
			want: true,
		},
		{
			name: "wrapped typed http 400 context length",
			err:  fmt.Errorf("batch 0-2: %w", &HTTPError{StatusCode: http.StatusBadRequest, Message: "input is too long"}),
			want: true,
		},
		{
			name: "typed http 413 payload too large",
			err:  &HTTPError{StatusCode: http.StatusRequestEntityTooLarge, Message: "input too long"},
			want: true,
		},
		{
			name: "typed http 422 unprocessable",
			err:  &HTTPError{StatusCode: http.StatusUnprocessableEntity, Message: "maximum context length exceeded"},
			want: true,
		},
		{
			// AWS Bedrock's ThrottlingException body, forwarded verbatim by an
			// OpenAI-compatible proxy. "too many tokens" alone is not proof of an
			// over-long input.
			name: "bedrock throttling message without status",
			err:  errors.New("Too many tokens, please wait before trying again."),
			want: false,
		},
		{
			name: "typed http 429 bedrock throttling message",
			err:  &HTTPError{StatusCode: http.StatusTooManyRequests, Message: "Too many tokens, please wait before trying again."},
			want: false,
		},
		{
			// A proxy may rewrite a throttle to 400; the wording must still win.
			name: "typed http 400 throttle wording",
			err:  &HTTPError{StatusCode: http.StatusBadRequest, Message: "Too many tokens, please wait before trying again."},
			want: false,
		},
		{
			name: "typed http 400 rate limit wording",
			err:  &HTTPError{StatusCode: http.StatusBadRequest, Message: "rate limit exceeded, please retry"},
			want: false,
		},
		{
			name: "typed http 500 context wording is transient",
			err:  &HTTPError{StatusCode: http.StatusInternalServerError, Message: "maximum context length is 8192 tokens"},
			want: false,
		},
		{
			name: "typed http 503 context wording is transient",
			err:  &HTTPError{StatusCode: http.StatusServiceUnavailable, Message: "input is too long"},
			want: false,
		},
		{
			// Not an invalid-request rejection: an auth failure must not be
			// mistaken for a permanent input error whatever its body says.
			name: "typed http 401 context wording",
			err:  &HTTPError{StatusCode: http.StatusUnauthorized, Message: "maximum context length"},
			want: false,
		},
		{
			name: "too many tokens alone",
			err:  errors.New("too many tokens"),
			want: false,
		},
		{
			name: "too many tokens with context window",
			err:  errors.New("too many tokens for this model's context window"),
			want: true,
		},
		{
			name: "rate limit is not permanent",
			err:  errors.New("api error 429: rate limit exceeded"),
			want: false,
		},
		{
			name: "server error is not permanent",
			err:  errors.New("api error 500: internal error"),
			want: false,
		},
		{
			name: "plain network error",
			err:  errors.New("http: connection refused"),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsInputTooLong(tc.err); got != tc.want {
				t.Errorf("IsInputTooLong(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsTransient(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "typed 429", err: &HTTPError{StatusCode: http.StatusTooManyRequests, Message: "Too many tokens, please wait before trying again."}, want: true},
		{name: "typed 500", err: &HTTPError{StatusCode: http.StatusInternalServerError, Message: "internal"}, want: true},
		{name: "typed 503", err: &HTTPError{StatusCode: http.StatusServiceUnavailable, Message: "unavailable"}, want: true},
		{name: "typed 408", err: &HTTPError{StatusCode: http.StatusRequestTimeout, Message: "timed out"}, want: true},
		{name: "throttling wording without status", err: errors.New("Too many tokens, please wait before trying again."), want: true},
		{name: "typed 400 permanent", err: &HTTPError{StatusCode: http.StatusBadRequest, Message: "invalid model"}, want: false},
		{name: "typed 400 context length", err: &HTTPError{StatusCode: http.StatusBadRequest, Message: "input is too long"}, want: false},
		{name: "connection refused", err: errors.New("dial tcp: connection refused"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransient(tc.err); got != tc.want {
				t.Errorf("IsTransient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestHTTPErrorFormat(t *testing.T) {
	err := &HTTPError{StatusCode: http.StatusBadRequest, Message: "bad input"}
	if got, want := err.Error(), "api error 400: bad input"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}
