package schemanorm

import (
	"encoding/json"
	"slices"
	"testing"
)

// TestDeclaredTypeNames pins the declaration names the tolerant parser exposes,
// which is what a case-folded collision check groups. The array format keeps the
// author's order (last-wins depends on it); the map format has no JSON-defined
// order, so it is sorted so the result is stable across runs.
func TestDeclaredTypeNames(t *testing.T) {
	tests := []struct {
		name string
		data json.RawMessage
		want []string
	}{
		{
			name: "nil",
			data: nil,
			want: nil,
		},
		{
			name: "JSON null",
			data: json.RawMessage(`null`),
			want: nil,
		},
		{
			name: "empty array",
			data: json.RawMessage(`[]`),
			want: nil,
		},
		{
			name: "empty object",
			data: json.RawMessage(`{}`),
			want: nil,
		},
		{
			name: "invalid JSON",
			data: json.RawMessage(`not-json`),
			want: nil,
		},
		{
			name: "array preserves declaration order and repeats",
			data: json.RawMessage(`[
				{"name":"Person"},
				{"name":"Note"},
				{"name":"Person"},
				{"name":"person"}
			]`),
			want: []string{"Person", "Note", "Person", "person"},
		},
		{
			name: "array skips missing names",
			data: json.RawMessage(`[{"name":""},{"name":"Person"},{"label":"no name"}]`),
			want: []string{"Person"},
		},
		{
			name: "array entry that is not an object is unreadable",
			data: json.RawMessage(`[{"name":"Person"},42]`),
			want: nil,
		},
		{
			name: "map keys are sorted",
			data: json.RawMessage(`{"person":{"label":"p"},"Note":{},"Person":{}}`),
			want: []string{"Note", "Person", "person"},
		},
		{
			name: "map skips an empty key",
			data: json.RawMessage(`{"":{},"Person":{}}`),
			want: []string{"Person"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DeclaredTypeNames(tc.data)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("DeclaredTypeNames(%s) = %v, want %v", tc.data, got, tc.want)
			}
		})
	}
}
