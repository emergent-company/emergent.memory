package embederr

import (
	"errors"
	"fmt"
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
