package schemaregistry

import "testing"

// TestDomainRegistryReadLintDetector pins the shapes the lint must classify. The walk
// over the domain tree can only fail on a query that exists; these fixtures make
// the detector itself fail on the shapes that motivated #1259 — a builder read
// it could not see, and two correct writes it wrongly flagged.
//
// What the detector sees, and what it deliberately does not. The walk is only as
// strong as the source shapes this regex-based scan recognises, so the limits
// are named here rather than left to be discovered:
//
//   - raw SQL inside a backtick literal that names
//     kb.project_object_schema_registry in FROM/JOIN (its INSERT/UPDATE/DELETE
//     statements are classified as writes and skipped), and
//   - a `.NewSelect()` chain that names the table as a string literal
//     (`.Table("kb.project_object_schema_registry")`), the entity as a model
//     ((*ProjectObjectSchemaRegistry)(nil), &ProjectObjectSchemaRegistry{}), or
//     `.Model(&x)` where x is declared `var x ProjectObjectSchemaRegistry`.
//
// It does not see, and therefore cannot fail on, `.Model(p)` for a variable or
// parameter p of type *ProjectObjectSchemaRegistry (the regex only follows the
// value declaration and `&x`), nor `.Table(name)` for a constant or variable
// holding the table name (only a string literal matches). The last two fixtures
// pin that blindness: both are unfiltered reads the detector would report if it
// could see them, and both assert zero findings, so widening the detector forces
// this comment and those fixtures to change instead of leaving a stale claim
// behind. Neither shape exists in the domain tree today; they are the residual
// holes in the guard, not a licence to write them.
func TestDomainRegistryReadLintDetector(t *testing.T) {
	tests := []struct {
		name        string
		src         string
		want        int
		wantBuilder bool
	}{
		{
			name: "raw read with the predicate passes",
			src:  "func f() {\n\tq := `\n\t\tSELECT type_name FROM kb.project_object_schema_registry\n\t\tWHERE project_id = ? AND superseded_at IS NULL\n\t`\n\t_ = q\n}\n",
		},
		{
			name: "raw read without the predicate fails",
			src:  "func f() {\n\tq := `\n\t\tSELECT type_name FROM kb.project_object_schema_registry\n\t\tWHERE project_id = ?\n\t`\n\t_ = q\n}\n",
			want: 1,
		},
		{
			name: "a comment cannot satisfy the predicate",
			src:  "func f() {\n\t// superseded_at IS NULL would be needed here.\n\tq := `\n\t\tSELECT type_name FROM kb.project_object_schema_registry\n\t`\n\t_ = q\n}\n",
			want: 1,
		},
		{
			name: "the versions table is historical",
			src:  "func f() {\n\tq := `SELECT type_name FROM kb.project_object_schema_registry_versions`\n\t_ = q\n}\n",
		},
		{
			name: "a DELETE is a write",
			src:  "func f() {\n\tq := `DELETE FROM kb.project_object_schema_registry WHERE id = ?`\n\t_ = q\n}\n",
		},
		{
			name: "a CTE delete is a write",
			src:  "func f() {\n\tq := `\n\t\tWITH s AS (\n\t\t\tSELECT id FROM kb.project_object_schema_registry WHERE enabled = true\n\t\t)\n\t\tDELETE FROM kb.project_object_schema_registry WHERE id IN (SELECT id FROM s)\n\t`\n\t_ = q\n}\n",
		},
		{
			name: "a literal holding a SELECT then a DELETE is a write",
			src:  "func f() {\n\tq := `SELECT count(*) FROM kb.graph_objects; DELETE FROM kb.project_object_schema_registry WHERE id = ?`\n\t_ = q\n}\n",
		},
		{
			name: "a read before a DELETE is still a read",
			src:  "func f() {\n\tq := `SELECT id FROM kb.project_object_schema_registry; DELETE FROM kb.project_object_schema_registry WHERE id = ?`\n\t_ = q\n}\n",
			want: 1,
		},
		{
			name: "a CTE that ends in SELECT is still a read",
			src:  "func f() {\n\tq := `WITH s AS (SELECT 1) SELECT type_name FROM kb.project_object_schema_registry`\n\t_ = q\n}\n",
			want: 1,
		},
		{
			name: "a prose comment naming the table is not a query",
			src:  "// The shape is kb.project_object_schema_registry joined by project id.\nfunc f() {}\n",
		},
		{
			name:        "a builder Table read without the predicate fails",
			src:         "func f() {\n\terr := r.db.NewSelect().\n\t\tTable(\"kb.project_object_schema_registry\").\n\t\tColumn(\"type_name\").\n\t\tWhere(\"project_id = ?\", projectID).\n\t\tScan(ctx, &names)\n\t_ = err\n}\n",
			want:        1,
			wantBuilder: true,
		},
		{
			name: "a builder Table read with the predicate passes",
			src:  "func f() {\n\terr := r.db.NewSelect().\n\t\tTable(\"kb.project_object_schema_registry\").\n\t\tColumn(\"type_name\").\n\t\tWhere(\"project_id = ?\", projectID).\n\t\t// Retired rows are history, not live types.\n\t\tWhere(\"superseded_at IS NULL\").\n\t\tScan(ctx, &names)\n\t_ = err\n}\n",
		},
		{
			name:        "a builder model read without the predicate fails",
			src:         "func f() {\n\texists, err := r.db.NewSelect().\n\t\tModel((*ProjectObjectSchemaRegistry)(nil)).\n\t\tWhere(\"project_id = ?\", projectID).\n\t\tExists(ctx)\n\t_, _ = exists, err\n}\n",
			want:        1,
			wantBuilder: true,
		},
		{
			name:        "a builder model variable read without the predicate fails",
			src:         "func f() {\n\tvar entry ProjectObjectSchemaRegistry\n\terr := r.db.NewSelect().\n\t\tModel(&entry).\n\t\tWhere(\"project_id = ?\", projectID).\n\t\tScan(ctx)\n\t_ = err\n}\n",
			want:        1,
			wantBuilder: true,
		},
		{
			name: "a builder write is not a read",
			src:  "func f() {\n\t_, err := r.db.NewDelete().\n\t\tModel((*ProjectObjectSchemaRegistry)(nil)).\n\t\tWhere(\"id = ?\", id).\n\t\tExec(ctx)\n\t_ = err\n}\n",
		},
		{
			name: "a builder model through a pointer variable is invisible to the detector",
			src:  "func f(p *ProjectObjectSchemaRegistry) {\n\terr := r.db.NewSelect().\n\t\tModel(p).\n\t\tWhere(\"project_id = ?\", projectID).\n\t\tScan(ctx)\n\t_ = err\n}\n",
		},
		{
			name: "a builder Table named by a constant is invisible to the detector",
			src:  "const registryTable = \"kb.project_object_schema_registry\"\n\nfunc f() {\n\terr := r.db.NewSelect().\n\t\tTable(registryTable).\n\t\tWhere(\"project_id = ?\", projectID).\n\t\tScan(ctx)\n\t_ = err\n}\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			findings, checked := findUnfilteredRegistryReads(tt.src)
			if len(findings) != tt.want {
				t.Fatalf("found %d unfiltered reads, want %d: %+v", len(findings), tt.want, findings)
			}
			if tt.want > 0 && checked < tt.want {
				t.Fatalf("checked %d reads, want at least %d", checked, tt.want)
			}
			for _, f := range findings {
				if f.builder != tt.wantBuilder {
					t.Errorf("finding %+v: builder = %v, want %v", f, f.builder, tt.wantBuilder)
				}
			}
		})
	}
}
