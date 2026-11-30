package backups

import (
	"strings"
	"testing"
)

func TestBindValue(t *testing.T) {
	tests := []struct {
		name    string
		col     dbColumn
		v       any
		wantExp string
		wantArg any
		wantNil bool
		wantErr bool
	}{
		{
			name:    "null value",
			col:     dbColumn{Name: "properties", DataType: "jsonb", UDTName: "jsonb"},
			v:       nil,
			wantExp: "NULL", wantNil: true,
		},
		{
			name:    "vector udt",
			col:     dbColumn{Name: "embedding", DataType: "USER-DEFINED", UDTName: "vector"},
			v:       []any{0.1, 0.2, 0.3},
			wantExp: "?::vector", wantArg: "[0.1,0.2,0.3]",
		},
		{
			name:    "vector empty",
			col:     dbColumn{Name: "embedding", DataType: "USER-DEFINED", UDTName: "vector"},
			v:       []any{},
			wantExp: "NULL", wantNil: true,
		},
		{
			name:    "vector bad type",
			col:     dbColumn{Name: "embedding", DataType: "USER-DEFINED", UDTName: "vector"},
			v:       "not-an-array",
			wantErr: true,
		},
		{
			name:    "halfvec udt",
			col:     dbColumn{Name: "embedding", DataType: "USER-DEFINED", UDTName: "halfvec"},
			v:       []any{1.5, 2.5},
			wantExp: "?::halfvec", wantArg: "[1.5,2.5]",
		},
		{
			name:    "jsonb string (exporter ::text cast)",
			col:     dbColumn{Name: "properties", DataType: "jsonb", UDTName: "jsonb"},
			v:       `{"age": 26}`,
			wantExp: "?::jsonb", wantArg: `{"age": 26}`,
		},
		{
			name:    "jsonb object",
			col:     dbColumn{Name: "properties", DataType: "jsonb", UDTName: "jsonb"},
			v:       map[string]any{"a": float64(1)},
			wantExp: "?::jsonb", wantArg: `{"a":1}`,
		},
		{
			name:    "json datatype string",
			col:     dbColumn{Name: "meta", DataType: "json", UDTName: "json"},
			v:       `[1,2]`,
			wantExp: "?::jsonb", wantArg: `[1,2]`,
		},
		{
			name:    "array string literal (exporter ::text cast)",
			col:     dbColumn{Name: "labels", DataType: "ARRAY", UDTName: "_text"},
			v:       `{note,fact}`,
			wantExp: "?::_text", wantArg: `{note,fact}`,
		},
		{
			name:    "array json array",
			col:     dbColumn{Name: "labels", DataType: "ARRAY", UDTName: "_text"},
			v:       []any{"note", "fact"},
			wantExp: "?::_text", wantArg: `{"note","fact"}`,
		},
		{
			name:    "array uuid json array",
			col:     dbColumn{Name: "created_object_ids", DataType: "ARRAY", UDTName: "_uuid"},
			v:       []any{"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"},
			wantExp: "?::_uuid",
			wantArg: `{"11111111-1111-1111-1111-111111111111","22222222-2222-2222-2222-222222222222"}`,
		},
		{
			name:    "array bad type",
			col:     dbColumn{Name: "labels", DataType: "ARRAY", UDTName: "_text"},
			v:       int64(42),
			wantErr: true,
		},
		{
			name:    "bytea",
			col:     dbColumn{Name: "data", DataType: "bytea", UDTName: "bytea"},
			v:       "aGVsbG8=",
			wantExp: "decode(?::text, 'hex')", wantArg: "68656c6c6f",
		},
		{
			name:    "boolean",
			col:     dbColumn{Name: "flag", DataType: "boolean"},
			v:       true,
			wantExp: "?::boolean", wantArg: "true",
		},
		{
			name:    "integer",
			col:     dbColumn{Name: "count", DataType: "integer"},
			v:       float64(42),
			wantExp: "?::integer", wantArg: "42",
		},
		{
			name:    "default text",
			col:     dbColumn{Name: "name", DataType: "text", UDTName: "text"},
			v:       "hello",
			wantExp: "?::text", wantArg: "hello",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expr, arg, isNull, err := bindValue(tt.col, tt.v)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got expr=%q arg=%v null=%v", expr, arg, isNull)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if expr != tt.wantExp {
				t.Errorf("expr = %q, want %q", expr, tt.wantExp)
			}
			if isNull != tt.wantNil {
				t.Errorf("isNull = %v, want %v", isNull, tt.wantNil)
			}
			if !tt.wantNil && arg != tt.wantArg {
				t.Errorf("arg = %v (%T), want %v (%T)", arg, arg, tt.wantArg, tt.wantArg)
			}
		})
	}
}

func TestFormatArrayLiteral(t *testing.T) {
	tests := []struct {
		name    string
		v       any
		want    string
		wantErr bool
	}{
		{name: "empty", v: []any{}, want: "{}"},
		{name: "strings", v: []any{"a", "b"}, want: `{"a","b"}`},
		{name: "escapes quote and backslash", v: []any{`a"b`, `c\d`}, want: `{"a\"b","c\\d"}`},
		{name: "mixed nil number bool", v: []any{nil, 1.5, true}, want: `{NULL,1.5,true}`},
		{name: "non-array", v: "x", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := formatArrayLiteral(tt.v)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestToFloat32Slice(t *testing.T) {
	got, ok := toFloat32Slice([]any{0.5, 1.5})
	if !ok || len(got) != 2 || got[0] != 0.5 || got[1] != 1.5 {
		t.Fatalf("toFloat32Slice([]any{0.5,1.5}) = %v, %v", got, ok)
	}
	if _, ok := toFloat32Slice("nope"); ok {
		t.Fatal("expected ok=false for non-array")
	}
	if _, ok := toFloat32Slice([]any{"x"}); ok {
		t.Fatal("expected ok=false for non-numeric element")
	}
}

func TestScalarHelpers(t *testing.T) {
	if got := isNumericType("bigint"); !got {
		t.Error("isNumericType(bigint) = false")
	}
	if got := isNumericType("text"); got {
		t.Error("isNumericType(text) = true")
	}
	if got := scalarString("hi"); got != "hi" {
		t.Errorf("scalarString(hi) = %q", got)
	}
	if got := boolString(true); got != "true" {
		t.Errorf("boolString(true) = %q", got)
	}
	if got := stringValue(nil); got != "" {
		t.Errorf("stringValue(nil) = %q", got)
	}
	if got := quoteArrayElement(`a"b`); got != `"a\"b"` {
		t.Errorf("quoteArrayElement = %q", got)
	}
}

func TestChatConversationsNullForeignOwnerUserID(t *testing.T) {
	// The chat_conversations spec must null owner_user_id when it cannot be
	// remapped, so a foreign owner never lands as a dangling FK on clone.
	specs := restoreTableOrder()
	var spec *restoreTableSpec
	for i := range specs {
		if specs[i].name == "chat_conversations" {
			spec = &specs[i]
			break
		}
	}
	if spec == nil {
		t.Fatal("chat_conversations table spec not found")
	}
	if got := spec.refs["owner_user_id"].action; got != refNull {
		t.Fatalf("chat_conversations owner_user_id policy = %q, want %q", got, refNull)
	}

	row := map[string]any{"owner_user_id": "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"}
	skip, err := applyRefs(row, map[string]string{}, spec.refs)
	if err != nil {
		t.Fatalf("applyRefs: %v", err)
	}
	if skip {
		t.Fatal("applyRefs unexpectedly skipped the row")
	}
	if row["owner_user_id"] != nil {
		t.Errorf("owner_user_id = %v, want nil (foreign owner must be nulled on clone)", row["owner_user_id"])
	}
}

func TestFilterCloneMembershipsDropsForeignUsers(t *testing.T) {
	r := &Restorer{}
	m := &membershipFilter{
		sameOrg:         false, // imported archives always filter
		targetOrgUsers:  map[string]bool{"member-1": true},
		createdBy:       "restorer-1",
		targetProjectID: "proj-1",
	}
	rows := []map[string]any{
		{"user_id": "member-1", "role": "project_admin"},
		{"user_id": "foreign-1", "role": "editor"},
	}

	got := r.filterCloneMemberships(rows, m)
	if len(got) != 2 {
		t.Fatalf("filterCloneMemberships returned %d rows, want 2 (member-1 + restorer-1)", len(got))
	}

	seen := map[string]bool{}
	for _, row := range got {
		seen[stringValue(row["user_id"])] = true
	}
	if !seen["member-1"] {
		t.Error("expected member-1 to be retained")
	}
	if seen["foreign-1"] {
		t.Error("expected foreign-1 to be dropped")
	}
	if !seen["restorer-1"] {
		t.Error("expected restorer-1 to be added")
	}
}

func TestApplyRefs(t *testing.T) {
	sourceID := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	targetID := "11111111-1111-1111-1111-111111111111"
	unmapped := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	remap := map[string]string{sourceID: targetID}

	t.Run("value in remap is remapped", func(t *testing.T) {
		row := map[string]any{"schema_id": sourceID}
		skip, err := applyRefs(row, remap, map[string]refPolicy{"schema_id": {action: refSkip}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if skip {
			t.Fatal("expected skip=false for a resolvable reference")
		}
		if got := row["schema_id"]; got != targetID {
			t.Errorf("schema_id = %v, want %s", got, targetID)
		}
	})

	t.Run("unmapped refNull is nulled", func(t *testing.T) {
		row := map[string]any{"parent_document_id": unmapped}
		skip, err := applyRefs(row, remap, map[string]refPolicy{"parent_document_id": {action: refNull}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if skip {
			t.Fatal("expected skip=false for refNull")
		}
		if row["parent_document_id"] != nil {
			t.Errorf("parent_document_id = %v, want nil", row["parent_document_id"])
		}
	})

	t.Run("unmapped refSkip skips row", func(t *testing.T) {
		row := map[string]any{"schema_id": unmapped}
		skip, err := applyRefs(row, remap, map[string]refPolicy{"schema_id": {action: refSkip}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !skip {
			t.Fatal("expected skip=true for refSkip")
		}
	})

	t.Run("unmapped refFail errors", func(t *testing.T) {
		row := map[string]any{"schema_id": unmapped}
		_, err := applyRefs(row, remap, map[string]refPolicy{"schema_id": {action: refFail}})
		if err == nil {
			t.Fatal("expected error for refFail")
		}
	})

	t.Run("unmapped with no policy preserves raw value", func(t *testing.T) {
		row := map[string]any{"schema_id": unmapped}
		skip, err := applyRefs(row, remap, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if skip {
			t.Fatal("expected skip=false")
		}
		if got := row["schema_id"]; got != unmapped {
			t.Errorf("schema_id = %v, want %s", got, unmapped)
		}
	})
}

// TestCloneSchemaLinkSpecsDeclareSkip guards the declared per-column policy for
// GitHub issue #592. Both kb.project_schemas and kb.project_edge_schema_registry
// link a project to a schema UUID, and both can carry a link to the source
// deployment's global builtin schema UUID (absent from a project-scoped
// archive). Each must therefore declare refSkip on schema_id so a clone drops
// the unresolvable row instead of aborting on the schema_id foreign key.
//
// This assertion does not need a database, so it still runs when the DB-backed
// clone regression test skips.
func TestCloneSchemaLinkSpecsDeclareSkip(t *testing.T) {
	specs := map[string]restoreTableSpec{}
	for _, s := range restoreTableOrder() {
		specs[s.name] = s
	}

	for _, table := range []string{"project_schemas", "project_edge_schema_registry"} {
		spec, ok := specs[table]
		if !ok {
			t.Errorf("restore order has no spec for %s", table)
			continue
		}
		policy, ok := spec.refs["schema_id"]
		if !ok {
			t.Errorf("%s declares no ref policy for schema_id; want refSkip", table)
			continue
		}
		if policy.action != refSkip {
			t.Errorf("%s.schema_id policy = %q, want %q", table, policy.action, refSkip)
		}
	}
}

// An exported table with no restore spec is silently dropped on clone: the
// importer only writes the tables restoreTableOrder names, so the archive text
// would be present and never read. kb.skill_files was missed exactly that way
// (the bundle bodies were archived while the skill kept metadata.files_hash), so
// the two lists are kept in step here rather than by review attention.
func TestEveryExportedTableHasARestoreSpec(t *testing.T) {
	specs := make(map[string]struct{}, len(restoreTableOrder()))
	for _, s := range restoreTableOrder() {
		specs[s.name] = struct{}{}
	}
	for _, cfg := range allExportTables() {
		if cfg.derived || cfg.table == "" {
			continue
		}
		if _, ok := specs[cfg.name]; !ok {
			t.Errorf("exported table %q (%s) has no restore spec; an archive of this table would never be imported",
				cfg.name, cfg.table)
		}
	}
}

// A skill's bundle is project-scoped through its skill, not by its own column,
// so the export must join kb.skills and the wipe must follow the same path.
func TestSkillFilesExportAndWipeFollowTheSkill(t *testing.T) {
	var export *tableConfig
	for i, cfg := range allExportTables() {
		if cfg.name == "skill_files" {
			export = &allExportTables()[i]
			break
		}
	}
	if export == nil {
		t.Fatal("skill_files is not exported; a bundle would be dropped from every archive")
	}
	if export.table != "kb.skill_files" {
		t.Errorf("skill_files export table = %q, want kb.skill_files", export.table)
	}
	if !strings.Contains(export.join, "kb.skills") {
		t.Errorf("skill_files export join = %q, want an INNER JOIN on kb.skills", export.join)
	}
	if export.projectFilter != "s.project_id = ?" {
		t.Errorf("skill_files export filter = %q, want s.project_id = ?", export.projectFilter)
	}

	var wipe string
	for _, s := range restoreTableOrder() {
		if s.name == "skill_files" {
			wipe = s.wipeSQL
			break
		}
	}
	if !strings.Contains(wipe, "kb.skills") || !strings.Contains(wipe, "project_id = ?") {
		t.Errorf("skill_files wipe = %q, want a delete scoped through kb.skills.project_id", wipe)
	}
}
