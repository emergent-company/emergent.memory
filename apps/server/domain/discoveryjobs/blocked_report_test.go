package discoveryjobs

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/mcp"
)

// These pin the surface #1669 is about: a create_rich* finalize that refuses a
// generated type must tell the caller. The refusal used to be written only to a
// CandidateStatusBlocked row, and no reader asks for that status, so a caller
// that asked for six types and got five learned nothing about the sixth.
// TestCreateRichPathsRecordAnUnplaceableGeneratedType covers the end-to-end
// wiring (DB-backed); the tests here are the pure parts that must not drift.

func TestBlockedTypesMessageSuffix(t *testing.T) {
	tests := []struct {
		name    string
		blocked []BlockedGeneratedType
		want    string
	}{
		{
			name:    "no refusal leaves the message unchanged",
			blocked: nil,
			want:    "",
		},
		{
			name:    "one refused type is named in the singular",
			blocked: []BlockedGeneratedType{{TypeName: "Thing", Reason: "reserved root"}},
			want:    `; 1 generated type was not installed: "Thing"`,
		},
		{
			name: "several refused types are named, in the order reported",
			blocked: []BlockedGeneratedType{
				{TypeName: "Thing", Reason: "reserved root"},
				{TypeName: "Gadget", Reason: "parent did not resolve"},
			},
			want: `; 2 generated types were not installed: "Thing", "Gadget"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, blockedTypesMessageSuffix(tc.blocked))
		})
	}
}

// The reason is what makes the response actionable — "Gadget is missing" alone
// leaves the caller unable to fix the generation, which is the complaint the
// issue raises about the response naming only the installed count.
func TestFinalizeDiscoveryResponseMarshalsBlockedTypes(t *testing.T) {
	resp := FinalizeDiscoveryResponse{
		SchemaID: uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		Message:  `Created enriched schema "Pack" with 1 types; 1 generated type was not installed: "Thing"`,
		BlockedTypes: []BlockedGeneratedType{
			{TypeName: "Thing", Reason: `generated type "Thing" is the reserved root and cannot be installed as a type of its own`},
		},
	}

	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"schema_id": "11111111-1111-1111-1111-111111111111",
		"message": "Created enriched schema \"Pack\" with 1 types; 1 generated type was not installed: \"Thing\"",
		"blocked_types": [
			{
				"type_name": "Thing",
				"reason": "generated type \"Thing\" is the reserved root and cannot be installed as a type of its own"
			}
		]
	}`, string(raw))
}

func TestFinalizeDiscoveryResponseOmitsEmptyBlockedTypes(t *testing.T) {
	raw, err := json.Marshal(FinalizeDiscoveryResponse{
		SchemaID: uuid.MustParse("22222222-2222-2222-2222-222222222222"),
		Message:  `Created enriched schema "Pack" with 2 types`,
	})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "blocked_types",
		"a finalize that refused nothing must not carry an empty list: its absence is the clean signal")
}

// The agent that called finalize-discovery is the caller that asked for the
// types, so the MCP adapter must carry the refusal report too; the adapter used
// to return only schema_id and message. The adapter returns mcp's exported
// DiscoveryFinalizeResponse, so this test pins the wire shape the caller sees
// rather than a private mirror that could drift from it.
func TestMCPFinalizeResponseCarriesBlockedTypes(t *testing.T) {
	resp := mcp.DiscoveryFinalizeResponse{
		SchemaID: "33333333-3333-3333-3333-333333333333",
		Message:  `Created enriched schema "Pack" with 1 types; 1 generated type was not installed: "Gadget"`,
		BlockedTypes: blockedTypesForMCP([]BlockedGeneratedType{
			{TypeName: "Gadget", Reason: `declared parent "NoSuchParent" resolves in neither the project's types nor the shipped catalogue`},
		}),
	}

	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"schema_id": "33333333-3333-3333-3333-333333333333",
		"message": "Created enriched schema \"Pack\" with 1 types; 1 generated type was not installed: \"Gadget\"",
		"blocked_types": [
			{
				"type_name": "Gadget",
				"reason": "declared parent \"NoSuchParent\" resolves in neither the project's types nor the shipped catalogue"
			}
		]
	}`, string(raw))

	require.Nil(t, blockedTypesForMCP(nil), "no refusal must marshal as an absent field, not an empty list")
}
