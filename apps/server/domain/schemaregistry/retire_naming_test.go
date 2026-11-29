package schemaregistry

// The archived-spelling probe is the part of retirement that can be proved
// without a database: it has to produce the exact shape migration 00330
// produces, and it has to lengthen and nonce-suffix a candidate until the unique
// index it must satisfy can accept it.

import (
	"strings"
	"testing"
)

const retireTestID = "12345678-90ab-cdef-0123-456789abcdef"

func takenFrom(names ...string) func(string) bool {
	taken := make(map[string]struct{}, len(names))
	for _, name := range names {
		taken[strings.ToLower(name)] = struct{}{}
	}
	return func(candidate string) bool {
		_, exists := taken[strings.ToLower(candidate)]
		return exists
	}
}

func TestArchivedTypeNameUsesTheMigrationShape(t *testing.T) {
	got, err := archivedTypeName("Gadget", retireTestID, takenFrom())
	if err != nil {
		t.Fatalf("archivedTypeName: %v", err)
	}
	if want := "Gadget~superseded-12345678"; got != want {
		t.Fatalf("archived spelling = %q, want %q (the first 8 hex characters of the row id)", got, want)
	}
}

// TestArchivedTypeNameLengthensPastACollision is the probe's first fallback: a
// candidate that folds to an existing spelling is lengthened by four hex
// characters at a time. The collision is a case variant on purpose — the unique
// index folds case, so "gadget~SUPERSEDED-..." must count as taken.
func TestArchivedTypeNameLengthensPastACollision(t *testing.T) {
	taken := takenFrom("GADGET~superseded-12345678")
	got, err := archivedTypeName("Gadget", retireTestID, taken)
	if err != nil {
		t.Fatalf("archivedTypeName: %v", err)
	}
	if want := "Gadget~superseded-1234567890ab"; got != want {
		t.Fatalf("archived spelling = %q, want the lengthened %q", got, want)
	}
}

// TestArchivedTypeNameNonceSuffixesWhenTheWholeIdIsTaken is the probe's second
// fallback: once the full 32-character id is part of the candidate, further
// collisions are broken with a numeric suffix instead of lengthening further.
func TestArchivedTypeNameNonceSuffixesWhenTheWholeIdIsTaken(t *testing.T) {
	taken := takenFrom(
		"Gadget~superseded-12345678",
		"Gadget~superseded-1234567890ab",
		"Gadget~superseded-1234567890abcdef",
		"Gadget~superseded-1234567890abcdef0123",
		"Gadget~superseded-1234567890abcdef01234567",
		"Gadget~superseded-1234567890abcdef0123456789ab",
		"Gadget~superseded-1234567890abcdef0123456789abcdef",
		"Gadget~superseded-1234567890abcdef0123456789abcdef-1",
	)
	got, err := archivedTypeName("Gadget", retireTestID, taken)
	if err != nil {
		t.Fatalf("archivedTypeName: %v", err)
	}
	if want := "Gadget~superseded-1234567890abcdef0123456789abcdef-2"; got != want {
		t.Fatalf("archived spelling = %q, want the nonce-suffixed %q", got, want)
	}
}

// TestArchivedTypeNameFailsRatherThanReusingASpelling: a bounded probe that
// exhausts its candidates is a hard error. Retiring a type under a spelling that
// collides would either violate the unique index or overwrite another row's
// history, so an unretirable type must not be reported as retired.
func TestArchivedTypeNameFailsRatherThanReusingASpelling(t *testing.T) {
	_, err := archivedTypeName("Gadget", retireTestID, func(string) bool { return true })
	if err == nil {
		t.Fatal("archivedTypeName returned a colliding spelling; it must fail instead")
	}
	if !strings.Contains(err.Error(), "free archived spelling") {
		t.Fatalf("error = %v, want one naming the exhausted archived-spelling probe", err)
	}
}

func TestArchivedTypeNameRefusesAnEmptyID(t *testing.T) {
	if _, err := archivedTypeName("Gadget", "", takenFrom()); err == nil {
		t.Fatal("archivedTypeName accepted an empty id; it must refuse to archive without one")
	}
}
