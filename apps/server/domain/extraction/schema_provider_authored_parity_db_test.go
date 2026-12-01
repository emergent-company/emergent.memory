package extraction

// #1645: a project-authored registry type must be offered by *both* reads. The
// extraction provider has unioned those rows since #1588; the compiled-types
// read only walked pack declarations until #1646, so the two reads disagreed
// about the project's offered set and the schema parity gate reported every
// project that holds a custom type as a divergence.
//
// The compiled read's own assertions live in
// domain/schemas/authored_compiled_types_db_test.go. This test is the parity
// half: one project with a pack, an authored type, a pack child whose parent is
// the authored type, a projected ancestor and the rows neither read may offer,
// read through the production check the CLI and the startup sweep run
// (CheckProjectSchemaParity) and compared field by field.
//
// It is also the gate's regression test for that difference: this project used
// to be the gate's own counter-example, and it must now read clean and leave the
// sweep's divergence metric at zero.

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestAuthoredTypesParityBetweenExtractionAndCompiled(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_authored_parity")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Authored Parity")

	// The pack declares a type and a child of the authored type below.
	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name: "media",
		ObjectTypes: `{
			"Movie":{"parent":"CreativeWork","properties":{"title":{"type":"string"}}},
			"Vessel":{"parent":"Lighthouse","properties":{"tonnage":{"type":"number"}}}
		}`,
		Active:      true,
		InstalledAt: base,
	})

	// A live authored type, a disabled one, a retired one and a projection: the
	// first is an offer on both reads, the middle two are offered by neither,
	// and the projection is scaffolding only (its descendant resolves through
	// it but it is not itself offered).
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled, superseded_at)
		VALUES
			(?::uuid, 'Lighthouse', 'custom', 1,
			 '{"type":"object","properties":{"height":{"type":"number"}},"required":["height"]}'::jsonb,
			 'Thing', false, true, NULL),
			(?::uuid, 'DisabledCustom', 'custom', 1,
			 '{"type":"object","properties":{"note":{"type":"string"}}}'::jsonb,
			 'Thing', false, false, NULL),
			(?::uuid, 'RetiredCustom', 'custom', 1,
			 '{"type":"object","properties":{"note":{"type":"string"}}}'::jsonb,
			 'Thing', false, true, NOW()),
			(?::uuid, 'CreativeWork', 'catalog', 1,
			 '{"type":"object","properties":{"headline":{"type":"string"}}}'::jsonb,
			 'Thing', true, true, NULL)
	`, projectID, projectID, projectID, projectID).Exec(ctx)
	require.NoError(t, err)

	report := parityReport(t, ctx, db, log, projectID)

	require.Contains(t, report.Extraction.Parent, "Lighthouse", "extraction must offer the authored type")
	require.Contains(t, report.Compiled.Parent, "Lighthouse",
		"the compiled view must offer what extraction offers (#1645)")

	// Name for name, the two views must agree — including the pack child of an
	// authored type, its parent edge and its inherited properties.
	parityAssertClean(t, report)
	require.False(t, report.Differs(), "offered-set divergence: %v", offeredDiffStrings(report.OfferedDiff))
	parityAssertAbsent(t, report, "CreativeWork", "DisabledCustom", "RetiredCustom")
	parityAssertTypeParityCoversExtraction(t, report)

	// Before #1646 the compiled read had no authored-type path, so this project
	// made the sweep count a divergence on every start. It must be quiet now.
	result := RunSchemaParitySweep(ctx, db, log)
	require.Equal(t, 1, result.Checked)
	require.Equal(t, 0, result.Differing)
	require.Equal(t, 0, result.Unverified)
	require.Equal(t, float64(0), testutil.ToFloat64(schemaParityDifferingProjects),
		"a project whose only extra type is authored must not count as differing")
}
