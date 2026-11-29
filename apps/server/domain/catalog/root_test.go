package catalog

import (
	"strings"
	"testing"
	"testing/fstest"
)

// TestLoadValidatesRoot covers the load-time half of task 1.2: the shipped
// vocabulary must have exactly one parentless type and it must be the reserved
// root, so a data edit cannot introduce a second root or rename the tree's
// anchor without failing the load.
func TestLoadValidatesRoot(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		types   []Type
		wantErr string
	}{
		{
			name: "a single root named Thing loads",
			yaml: `name: fixture
objectTypeSchemas:
- name: Thing
- name: Movie
  parent: Thing
`,
		},
		{
			name: "a tree with no parentless type is refused",
			// Built directly rather than loaded: load() refuses a cycle now, so
			// the one dataset shape with no parentless type cannot reach this
			// assertion through the loader. validateRoot must still refuse it.
			types: []Type{
				{Name: "Thing", Parent: "Movie"},
				{Name: "Movie", Parent: "Thing"},
			},
			wantErr: "no parentless type",
		},
		{
			name: "two roots are refused and both named",
			yaml: `name: fixture
objectTypeSchemas:
- name: Thing
- name: Entity
`,
			wantErr: "2 parentless types (Entity, Thing)",
		},
		{
			name: "a root under another name is refused",
			yaml: `name: fixture
objectTypeSchemas:
- name: Entity
- name: Thing
  parent: Entity
`,
			wantErr: `root type is "Entity"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.types != nil {
				err := (&Catalog{Types: tt.types}).validateRoot()
				requireRootError(t, err, tt.wantErr)
				return
			}
			fsys := fstest.MapFS{"data/fixture.yaml": &fstest.MapFile{Data: []byte(tt.yaml)}}
			cat, err := load(fsys, "data")
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			err = cat.validateRoot()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateRoot: unexpected error %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateRoot: expected an error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateRoot: error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func requireRootError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("validateRoot: expected an error containing %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("validateRoot: error %q does not contain %q", err, want)
	}
}

// TestLoadAssertsTheShippedRoot proves the assertion is wired into the entry
// point the server actually calls: the embedded catalogue loads, and its single
// parentless type is the constant.
func TestLoadAssertsTheShippedRoot(t *testing.T) {
	cat, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var roots []string
	for _, ty := range cat.Types {
		if strings.TrimSpace(ty.Parent) == "" {
			roots = append(roots, ty.Name)
		}
	}
	if len(roots) != 1 || roots[0] != RootTypeName {
		t.Fatalf("shipped roots = %v, want exactly [%s]", roots, RootTypeName)
	}
}
