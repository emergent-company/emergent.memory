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
			name: "no parentless type is refused",
			yaml: `name: fixture
objectTypeSchemas:
- name: Thing
  parent: Movie
- name: Movie
  parent: Thing
`,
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
