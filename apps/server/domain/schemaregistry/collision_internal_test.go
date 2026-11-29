package schemaregistry

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The winner rule is pure, so its ordering is pinned here without a database.
// The DB suite covers the same shapes end to end; these tests make the rule
// itself readable and fast to check.

func ptr(s string) *string { return &s }

func TestChooseWinnerPrefersTheLivePackOfferedSpelling(t *testing.T) {
	older := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	newer := older.Add(24 * time.Hour)
	group := []registryRow{
		{ID: "note-pack", TypeName: "Note", SchemaVersion: 1, UpdatedAt: older},
		{ID: "note-empty", TypeName: "note", SchemaVersion: 1, UpdatedAt: newer},
	}
	assignments := []packAssignment{{
		ID:       "assignment",
		PackName: "agent-notes",
		Types:    json.RawMessage(`[{"name":"Note","properties":{"content":{"type":"string"}}}]`),
		Source:   ptr("builtin"),
	}}

	winner, losers := chooseWinner(group, "", assignments, map[string]int64{"Note": 20})
	require.Equal(t, "note-pack", winner.ID, "the spelling extraction reads must win, even when written first")
	require.Len(t, losers, 1)
	require.Equal(t, "note-empty", losers[0].ID)
}

func TestChooseWinnerPrefersASpellingCarryingObjects(t *testing.T) {
	older := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	newer := older.Add(24 * time.Hour)
	group := []registryRow{
		{ID: "widget-old", TypeName: "Widget", SchemaVersion: 1, UpdatedAt: older},
		{ID: "widget-new", TypeName: "widget", SchemaVersion: 2, UpdatedAt: newer},
	}

	winner, _ := chooseWinner(group, "", nil, map[string]int64{"Widget": 1})
	require.Equal(t, "widget-old", winner.ID, "moving objects must outrank the recency/version tiebreak")
}

func TestChooseWinnerFallsBackToCatalogueThenRecency(t *testing.T) {
	older := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	newer := older.Add(24 * time.Hour)

	catalogue := []registryRow{
		{ID: "person-lower", TypeName: "person", SchemaVersion: 1, UpdatedAt: newer},
		{ID: "person-catalogue", TypeName: "Person", SchemaVersion: 1, UpdatedAt: older},
	}
	winner, _ := chooseWinner(catalogue, "Person", nil, map[string]int64{"Person": 1, "person": 1})
	require.Equal(t, "person-catalogue", winner.ID, "the catalogue spelling breaks an otherwise equal pair")

	tiebreak := []registryRow{
		{ID: "widget-v1", TypeName: "Widget", SchemaVersion: 1, UpdatedAt: older},
		{ID: "widget-v2", TypeName: "widget", SchemaVersion: 2, UpdatedAt: newer},
	}
	winner, _ = chooseWinner(tiebreak, "", nil, nil)
	require.Equal(t, "widget-v2", winner.ID, "nothing else decides, so the migration's tiebreak applies")
}

func TestLostTypeRefusalDistinguishesBuiltinPacks(t *testing.T) {
	loser := registryRow{TypeName: "note"}
	types := json.RawMessage(`[{"name":"note","properties":{"content":{"type":"string"}}}]`)

	manual := lostTypeRefusal(loser, []packAssignment{{
		ID: "manual", PackName: "legacy", Types: types, Source: ptr("manual"),
	}})
	require.Contains(t, manual, "release a pack version")
	require.NotContains(t, manual, "only be resolved by the product")

	builtin := lostTypeRefusal(loser, []packAssignment{{
		ID: "builtin", PackName: "agent-notes", Types: types, Source: ptr("builtin"),
	}})
	require.Contains(t, builtin, "can only be resolved by the product")
	require.Contains(t, builtin, "built-in pack")
	require.NotContains(t, builtin, "release a pack version", "an operator cannot publish a built-in pack")
}
