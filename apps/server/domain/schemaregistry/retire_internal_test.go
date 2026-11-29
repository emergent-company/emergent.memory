package schemaregistry

// The archived spelling is duplicated between this package and migration 00330
// (Go has to produce one, SQL produced the other before it), so it is pinned here
// at no database, including the probe's order: eight hex characters of the id,
// four more at a time, and a nonce only once the whole id is in use.

import (
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/schemas"
)

func TestNextArchivedSpellingUsesEightHexCharacters(t *testing.T) {
	// The format 00330 writes: <name>~superseded-<first 8 hex of id>, with the
	// marker a declared name may not contain.
	got, err := nextArchivedSpelling("Person", "abcd1234-0000-4000-8000-000000000000", map[string]struct{}{})
	if err != nil {
		t.Fatalf("nextArchivedSpelling: %v", err)
	}
	want := "Person" + schemas.TypeNameArchiveMarker + "superseded-abcd1234"
	if got != want {
		t.Errorf("spelling = %q, want %q", got, want)
	}
}

func TestNextArchivedSpellingLengthensThenAddsANonce(t *testing.T) {
	const id = "abcdef01-2345-4678-9abc-def012345678"
	flat := strings.ReplaceAll(id, "-", "")

	taken := map[string]struct{}{}
	for _, hexLen := range []int{8, 12, 16, 20, 24} {
		taken[strings.ToLower("Person~superseded-"+flat[:hexLen])] = struct{}{}
	}
	got, err := nextArchivedSpelling("Person", id, taken)
	if err != nil {
		t.Fatalf("nextArchivedSpelling: %v", err)
	}
	if want := "Person~superseded-" + flat[:28]; got != want {
		t.Errorf("spelling = %q, want %q: the probe skips to the shortest free suffix", got, want)
	}

	// With the whole id in use the suffix cannot grow, so the nonce starts at 1.
	for _, hexLen := range []int{28, 32} {
		taken[strings.ToLower("Person~superseded-"+flat[:hexLen])] = struct{}{}
	}
	got, err = nextArchivedSpelling("Person", id, taken)
	if err != nil {
		t.Fatalf("nextArchivedSpelling: %v", err)
	}
	if want := "Person~superseded-" + flat + "-1"; got != want {
		t.Errorf("spelling = %q, want %q", got, want)
	}

	taken[strings.ToLower("Person~superseded-"+flat+"-1")] = struct{}{}
	got, err = nextArchivedSpelling("Person", id, taken)
	if err != nil {
		t.Fatalf("nextArchivedSpelling: %v", err)
	}
	if want := "Person~superseded-" + flat + "-2"; got != want {
		t.Errorf("spelling = %q, want %q: the nonce increments", got, want)
	}
}

func TestNextArchivedSpellingRefusesToLoopForever(t *testing.T) {
	const id = "abcdef01-2345-4678-9abc-def012345678"

	// Every candidate the probe can build, taken: it must fail rather than spin.
	taken := make(map[string]struct{})
	for hexLen := archivedInitialLength; hexLen <= archivedMaxHexLength; hexLen += archivedLengthStep {
		taken[strings.ToLower(archivedSpelling("Person", id, hexLen, 0))] = struct{}{}
	}
	for nonce := 1; nonce <= archivedMaxNonce; nonce++ {
		taken[strings.ToLower(archivedSpelling("Person", id, archivedMaxHexLength, nonce))] = struct{}{}
	}
	if _, err := nextArchivedSpelling("Person", id, taken); err == nil {
		t.Fatal("nextArchivedSpelling returned a spelling after exhausting every candidate")
	} else if !strings.Contains(err.Error(), "cannot find a free archived spelling") {
		t.Errorf("error = %v, want the migration's wording so the two producers read the same", err)
	}
}

// TestArchivedSpellingCannotBeDeclared ties the helper to the reservation it
// depends on: if `~` were ever allowed in a declared name, an archived spelling
// would stop being distinguishable from a real one.
func TestArchivedSpellingCannotBeDeclared(t *testing.T) {
	spelling, err := nextArchivedSpelling("Person", "abcd1234-0000-4000-8000-000000000000", map[string]struct{}{})
	if err != nil {
		t.Fatalf("nextArchivedSpelling: %v", err)
	}
	if err := schemas.ValidateTypeName(spelling); err == nil {
		t.Fatalf("ValidateTypeName accepted the archived spelling %q", spelling)
	}
}
