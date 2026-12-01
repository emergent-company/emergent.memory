package schemas

import "testing"

// TestDropReservedRootObjectType covers #1570's read-side rule: a pack installed
// before #1515 still declares the reserved root, and the compiled view must not
// offer it — a picker that writes an object-type allowlist would send `Thing`
// back to a write that refuses it.
func TestDropReservedRootObjectType(t *testing.T) {
	compiled := []ObjectTypeSchema{
		{Name: "Thing"},
		{Name: "Person"},
		{Name: "Thing "},
		{Name: "Movie"},
	}

	got := dropReservedRootObjectType(compiled)

	if len(got) != 2 {
		t.Fatalf("dropReservedRootObjectType returned %d types, want 2: %+v", len(got), got)
	}
	if got[0].Name != "Person" || got[1].Name != "Movie" {
		t.Errorf("filtered types = %+v, want Person and Movie in order", got)
	}
}

// TestDropReservedRootObjectTypeKeepsCaseVariants pins the matching rule: only
// the exact reserved spelling (modulo surrounding space) is the root. A live
// project type spelled differently only in case is a type of its own (design
// D3/D8, task 2.10), and hiding it would remove a legitimate picker entry the
// allowlist write accepts.
func TestDropReservedRootObjectTypeKeepsCaseVariants(t *testing.T) {
	compiled := []ObjectTypeSchema{{Name: "thing"}, {Name: "THING"}}

	got := dropReservedRootObjectType(compiled)

	if len(got) != 2 {
		t.Fatalf("a case variant of the root must stay in the compiled view, got %+v", got)
	}
	if got[0].Name != "thing" || got[1].Name != "THING" {
		t.Errorf("filtered types = %+v, want the case variants unchanged", got)
	}
}

func TestDropReservedRootObjectTypeLeavesASetWithoutTheRootAlone(t *testing.T) {
	compiled := []ObjectTypeSchema{{Name: "Person"}, {Name: "Movie"}}

	got := dropReservedRootObjectType(compiled)

	if len(got) != 2 {
		t.Fatalf("dropReservedRootObjectType returned %d types, want the input unchanged", len(got))
	}
	if got := dropReservedRootObjectType(nil); len(got) != 0 {
		t.Errorf("dropReservedRootObjectType(nil) = %+v, want empty", got)
	}
}
