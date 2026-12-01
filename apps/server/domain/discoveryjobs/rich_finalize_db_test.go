package discoveryjobs

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// These are the tests plan task 5.6 asks for: every create_rich* finalize mode
// receives the project's existing types with parents, and a generated type that
// cannot be placed is recorded instead of installed.
//
// The generation is stubbed at the model seam every existing discovery test uses
// (testModelFactory + testLLM), so What is under test is the resolution and the
// install that follow it, not a model's judgement. The canned response carries
// both a `types` array and a `relationships` array, so the one stub serves
// create_rich (types only), create_rich_combined (both in one answer) and
// create_rich_sequential (two calls, the second reading the same `relationships`
// array).
const richGeneratedSchema = `{
  "types": [
    {"name": "Person", "description": "a person", "properties": {"name": {"type": "string"}}, "required": ["name"]},
    {"name": "Insight", "description": "a conclusion drawn from the document", "properties": {"body": {"type": "string"}}, "required": ["body"]}
  ],
  "relationships": [
    {"name": "KNOWS", "sourceType": "Person", "targetType": "Person", "cardinality": "many-to-many", "description": "one person knows another"}
  ]
}`

// richRootCollisionSchema is the same generation with a type named after the
// reserved root, which must never be installed as a type of its own.
const richRootCollisionSchema = `{
  "types": [
    {"name": "Thing", "description": "the root itself", "properties": {"name": {"type": "string"}}, "required": ["name"]},
    {"name": "Insight", "description": "a conclusion drawn from the document", "properties": {"body": {"type": "string"}}, "required": ["body"]}
  ]
}`

// richCatalogueParentSchema generates a type the shipped catalogue places under
// a real supertype (Movie -> CreativeWork) and one it knows nothing about.
const richCatalogueParentSchema = `{
  "types": [
    {"name": "Movie", "description": "a film", "properties": {"title": {"type": "string"}}, "required": ["title"]},
    {"name": "Klarnak", "description": "a game", "properties": {"rules": {"type": "string"}}, "required": ["rules"]}
  ]
}`

// richFinalizeHarness is a treeHarness plus the identity FinalizeDiscovery
// requires (an authenticated user who is a member of the project's org) and the
// model seam the create_rich* modes generate through.
type richFinalizeHarness struct {
	*treeHarness
	authCtx context.Context
}

func newRichFinalizeHarness(t *testing.T, suffix string) *richFinalizeHarness {
	t.Helper()
	h := newTreeHarness(t, suffix)

	// wireTaxonomy is what NewService's caller runs in production: the catalogue
	// and the built-in type taxonomy. A test must run the pass production runs,
	// not its empty-taxonomy fallback.
	wireTaxonomy(h.svc)
	h.svc.modelFactory = &testModelFactory{model: &testLLM{response: richGeneratedSchema}}

	// FinalizeDiscovery addresses a project through the authenticated caller, so
	// the org needs a membership row for a real user profile (FK on user_id).
	userID := uuid.NewString()
	_, err := h.db.NewRaw(
		`INSERT INTO core.user_profiles (id, zitadel_user_id) VALUES (?, ?)`,
		userID, "zitadel-"+userID).Exec(h.ctx)
	require.NoError(t, err)
	_, err = h.db.NewRaw(
		`INSERT INTO kb.organization_memberships (organization_id, user_id, role) VALUES (?, ?, 'owner')`,
		h.orgID, userID).Exec(h.ctx)
	require.NoError(t, err)

	return &richFinalizeHarness{
		treeHarness: h,
		authCtx:     auth.ContextWithUser(h.ctx, &auth.AuthUser{ID: userID}),
	}
}

// generateWith replaces the canned model answer for the next finalize.
func (h *richFinalizeHarness) generateWith(response string) {
	h.svc.modelFactory = &testModelFactory{model: &testLLM{response: response}}
}

// finalize runs one create_rich* finalize for the mode and returns the created
// pack id, the job the refusals are recorded on, and the response the caller
// received — the surface a refusal has to reach.
func (h *richFinalizeHarness) finalize(t *testing.T, mode string, included []IncludedType) (uuid.UUID, uuid.UUID, *FinalizeDiscoveryResponse) {
	t.Helper()
	job := &DiscoveryJob{
		ID:             uuid.New(),
		OrganizationID: uuid.MustParse(h.orgID),
		ProjectID:      h.projectID,
		Status:         StatusCompleted,
	}
	require.NoError(t, h.repo.Create(h.ctx, job))

	resp, err := h.svc.FinalizeDiscovery(h.authCtx, job.ID, h.projectID, &FinalizeDiscoveryRequest{
		PackName:      "Rich " + mode,
		Mode:          mode,
		IncludedTypes: included,
	})
	require.NoError(t, err, "finalize(%s) must succeed", mode)
	require.NotEqual(t, uuid.Nil, resp.SchemaID)
	return resp.SchemaID, job.ID, resp
}

// packDefinition reads one type out of the pack the finalize created.
func (h *richFinalizeHarness) packDefinition(t *testing.T, packID uuid.UUID, typeName string) map[string]any {
	t.Helper()
	pack, err := h.repo.GetMemorySchema(h.ctx, packID)
	require.NoError(t, err)
	raw, ok := pack.ObjectTypeSchemas[typeName]
	require.True(t, ok, "the pack must declare %s: %v", typeName, schemaKeys(pack.ObjectTypeSchemas))
	def := asPropertyMap(raw)
	require.NotNil(t, def)
	return def
}

// compiledObjectTypes is the read the product serves the project's type tree
// from. It is the surface a second root child actually appears on: a later
// install of the same name shadows the earlier pack's entry.
func (h *richFinalizeHarness) compiledObjectTypes(t *testing.T) []schemas.ObjectTypeSchema {
	t.Helper()
	repo := schemas.NewRepository(h.db, quietLogger())
	compiled, err := repo.GetCompiledTypesByProject(h.ctx, h.projectID.String())
	require.NoError(t, err)
	return compiled.ObjectTypes
}

// servedType returns the one compiled entry a name resolves to (the shadowing
// logic keeps every declaration in the list, so a duplicate is two entries).
func (h *richFinalizeHarness) servedType(t *testing.T, name string) (schemas.ObjectTypeSchema, []schemas.ObjectTypeSchema) {
	t.Helper()
	var all []schemas.ObjectTypeSchema
	var served []schemas.ObjectTypeSchema
	for _, ot := range h.compiledObjectTypes(t) {
		if ot.Name != name {
			continue
		}
		all = append(all, ot)
		if !ot.Shadowed {
			served = append(served, ot)
		}
	}
	require.Len(t, served, 1, "%s must be served by exactly one declaration", name)
	return served[0], all
}

// registryRowCount counts every live registry row for a type name, so a
// duplicate materialisation cannot hide behind a map that keys by name.
func (h *richFinalizeHarness) registryRowCount(t *testing.T, name string) int {
	t.Helper()
	count, err := h.db.NewSelect().
		TableExpr("kb.project_object_schema_registry").
		Where("project_id = ?", h.projectID).
		Where("superseded_at IS NULL").
		Where("type_name = ?", name).
		Count(h.ctx)
	require.NoError(t, err)
	return count
}

// seedRegisteredEdge installs a pack so the project holds Agent (a real parent,
// not a catalogue type) and Person as its child. This is the tree a create_rich*
// mode must not duplicate at the root.
func (h *richFinalizeHarness) seedRegisteredEdge(t *testing.T) {
	t.Helper()
	packID := h.pendingPack(t, JSONMap{
		"Agent": map[string]any{
			"type":       "object",
			"properties": map[string]any{"name": map[string]any{"type": "string"}},
		},
		"Person": map[string]any{
			"type":       "object",
			"parent":     "Agent",
			"properties": map[string]any{"name": map[string]any{"type": "string"}},
		},
	})
	h.apply(t, packID, "Agent", "Person")

	rows := h.registryRows(t)
	require.Contains(t, rows, "Agent", "the fixture's parent type must be registered")
	require.Contains(t, rows, "Person", "the fixture's child type must be registered")
	require.NotNil(t, rows["Person"].ParentType)
	require.Equal(t, "Agent", *rows["Person"].ParentType)
}

var richModes = []string{"create_rich", "create_rich_combined", "create_rich_sequential"}

// TestCreateRichPathsReuseTheRegisteredParent is plan task 5.6's "neither path
// creates a second root", pinned per path. The project already holds Person as a
// child of Agent; every mode generates a bare Person from the document. Installed
// unresolved, that entry is parentless and — because a later install shadows an
// earlier one by name — it replaces the project's edge with a root child. It must
// instead carry the project's stored edge.
func TestCreateRichPathsReuseTheRegisteredParent(t *testing.T) {
	for _, mode := range richModes {
		t.Run(mode, func(t *testing.T) {
			h := newRichFinalizeHarness(t, "rich_second_root_"+strings.ReplaceAll(mode, "_", ""))

			h.seedRegisteredEdge(t)

			packID, _, _ := h.finalize(t, mode, nil)

			person := h.packDefinition(t, packID, "Person")
			require.Equal(t, "Agent", person["parent"],
				"a generated type the project already holds must reuse its stored edge, not become a root child")

			// A name neither the project nor the catalogue declares is a genuine
			// new root-level type; the pass must not invent an edge for it.
			insight := h.packDefinition(t, packID, "Insight")
			require.NotContains(t, insight, "parent",
				"a type with no resolvable parent stays a child of the reserved root")

			require.Equal(t, 1, h.registryRowCount(t, "Person"),
				"the finalize must not materialise a second Person row")

			served, all := h.servedType(t, "Person")
			require.Equal(t, "Agent", served.Parent,
				"the compiled read must serve the project's edge, not a parentless shadow")
			require.Contains(t, served.Ancestors, "Agent")
			for _, entry := range all {
				if entry.Shadowed {
					continue
				}
				require.Equal(t, "Agent", entry.Parent)
			}
		})
	}
}

// TestCreateRichPathsRecordAnUnplaceableGeneratedType is plan task 5.6's
// "recorded instead of silently installed", pinned per path. Two generations
// cannot be placed: a name that collides with the reserved root, and a caller-
// supplied type that declares a parent nothing resolves. Neither may reach the
// pack or the registry, and each must leave a blocked report naming the type and
// the reason.
func TestCreateRichPathsRecordAnUnplaceableGeneratedType(t *testing.T) {
	for _, mode := range richModes {
		t.Run(mode, func(t *testing.T) {
			h := newRichFinalizeHarness(t, "rich_blocked_"+strings.ReplaceAll(mode, "_", ""))
			h.generateWith(richRootCollisionSchema)

			packID, jobID, resp := h.finalize(t, mode, []IncludedType{{
				TypeName:   "Gadget",
				Parent:     "NoSuchParent",
				Properties: map[string]any{"mass": map[string]any{"type": "number"}},
			}})

			pack, err := h.repo.GetMemorySchema(h.ctx, packID)
			require.NoError(t, err)
			require.NotContains(t, pack.ObjectTypeSchemas, "Thing",
				"a generated type named after the reserved root must not be installed")
			require.NotContains(t, pack.ObjectTypeSchemas, "Gadget",
				"a type whose declared parent resolves nowhere must not be installed")
			require.Contains(t, pack.ObjectTypeSchemas, "Insight",
				"the sound type beside a refused one is still installed")

			require.Zero(t, h.registryRowCount(t, "Thing"))
			require.Zero(t, h.registryRowCount(t, "Gadget"))

			blocked, err := h.repo.GetCandidatesByJob(h.ctx, jobID, CandidateStatusBlocked)
			require.NoError(t, err)
			require.Len(t, blocked, 2, "one blocked report per refused generation")

			byType := make(map[string]*DiscoveryTypeCandidate, len(blocked))
			for _, row := range blocked {
				byType[row.TypeName] = row
			}

			root, ok := byType["Thing"]
			require.True(t, ok, "the report must name the type that collided with the root")
			require.NotNil(t, root.ExtractionContext)
			require.Contains(t, *root.ExtractionContext, "Thing")
			require.Contains(t, *root.ExtractionContext, "reserved root")

			gadget, ok := byType["Gadget"]
			require.True(t, ok, "the report must name the type whose parent did not resolve")
			require.NotNil(t, gadget.ExtractionContext)
			require.Contains(t, *gadget.ExtractionContext, "Gadget")
			require.Contains(t, *gadget.ExtractionContext, "NoSuchParent")

			// The caller asked for these types, so the refusal must reach the
			// caller's response and not only a candidate row no reader asks for.
			require.Len(t, resp.BlockedTypes, 2,
				"the finalize response must name every refused type, not just the installed count")
			reasons := make(map[string]string, len(resp.BlockedTypes))
			for _, entry := range resp.BlockedTypes {
				reasons[entry.TypeName] = entry.Reason
			}
			require.Contains(t, reasons, "Thing")
			require.Contains(t, reasons["Thing"], "reserved root")
			require.Contains(t, reasons, "Gadget")
			require.Contains(t, reasons["Gadget"], "NoSuchParent")
			require.Contains(t, resp.Message, `"Thing"`,
				"the message must name the refused types for a caller that only reads it")
			require.Contains(t, resp.Message, `"Gadget"`)
			require.Contains(t, resp.Message, "2 generated types were not installed")
		})
	}
}

// TestCreateRichPathsPlaceAResolvableParent is the reuse-then-parent half: a
// generated type whose parent resolves — inside the generated pack, or in the
// shipped catalogue — comes out with that parent instead of as a root child.
func TestCreateRichPathsPlaceAResolvableParent(t *testing.T) {
	for _, mode := range richModes {
		t.Run(mode, func(t *testing.T) {
			h := newRichFinalizeHarness(t, "rich_parent_"+strings.ReplaceAll(mode, "_", ""))
			h.generateWith(richCatalogueParentSchema)

			// Widget's parent is another type in the same generated pack — the
			// caller supplies the edge explicitly, as an MCP client can.
			packID, jobID, resp := h.finalize(t, mode, []IncludedType{{
				TypeName:   "Widget",
				Parent:     "Movie",
				Properties: map[string]any{"kind": map[string]any{"type": "string"}},
			}})

			movie := h.packDefinition(t, packID, "Movie")
			require.Equal(t, "CreativeWork", movie["parent"],
				"the catalogue's edge must be derived the way the discovery run derives it")

			widget := h.packDefinition(t, packID, "Widget")
			require.Equal(t, "Movie", widget["parent"],
				"a declared parent that resolves inside the generated pack must be kept")

			blocked, err := h.repo.GetCandidatesByJob(h.ctx, jobID, CandidateStatusBlocked)
			require.NoError(t, err)
			require.Empty(t, blocked, "a placeable type must not be recorded as refused")

			require.NotContains(t, h.packDefinition(t, packID, "Klarnak"), "parent",
				"a name with no catalogue edge stays a root child")

			require.Empty(t, resp.BlockedTypes, "a placement that succeeds is not a refusal")
		})
	}
}

// richLabelParentSchema generates a type nothing else declares, so the edge the
// caller supplies is the only thing placing it.
const richLabelParentSchema = `{
  "types": [
    {"name": "Fresco", "description": "a painted wall surface", "properties": {"title": {"type": "string"}}, "required": ["title"]}
  ]
}`

// TestCreateRichPathsNormaliseACatalogueLabelParent is the label half of the
// placement rule. The shipped catalogue answers "work" as a label of
// CreativeWork, so a declared parent spelled that way must be written as the
// canonical name — the only spelling the install tree resolves. Written
// verbatim it is a dangling edge, which the next reconciliation repairs to the
// reserved root: a second root child reached by another route.
func TestCreateRichPathsNormaliseACatalogueLabelParent(t *testing.T) {
	for _, mode := range richModes {
		t.Run(mode, func(t *testing.T) {
			h := newRichFinalizeHarness(t, "rich_label_"+strings.ReplaceAll(mode, "_", ""))
			h.generateWith(richLabelParentSchema)

			packID, jobID, resp := h.finalize(t, mode, []IncludedType{{
				TypeName:           "Fresco",
				Parent:             "work",
				Properties:         map[string]any{"title": map[string]any{"type": "string"}},
				RequiredProperties: []string{"title"},
			}})

			fresco := h.packDefinition(t, packID, "Fresco")
			require.Equal(t, "CreativeWork", fresco["parent"],
				"a catalogue label must be written as the canonical name the install tree resolves")

			blocked, err := h.repo.GetCandidatesByJob(h.ctx, jobID, CandidateStatusBlocked)
			require.NoError(t, err)
			require.Empty(t, blocked, "a resolvable label is not a refusal")
			require.Empty(t, resp.BlockedTypes, "the response must not report a refusal either")
		})
	}
}

// TestCreateRichPathsIgnoreATaxonomyOnlyParent pins the other side of the
// scope: the discovery taxonomy is not the install tree.
//
// s.taxonomy is what wireTaxonomy loads from blueprints.ListBuiltinObjectTypes —
// the shipped catalogue plus every builtin pack that declares `taxonomy: true`.
// No shipped pack declares it today, so the real data cannot produce a
// taxonomy-only name; this test injects the shape wireTaxonomy would produce (a
// type the taxonomy carries and the catalogue does not) so the boundary is
// actually exercised. A name the project does not hold is not in the install
// tree, so admitting it would write a dangling edge that the next
// reconciliation repairs to the reserved root — a second root child by another
// route, which is what the placement check exists to prevent.
func TestCreateRichPathsIgnoreATaxonomyOnlyParent(t *testing.T) {
	for _, mode := range richModes {
		t.Run(mode, func(t *testing.T) {
			h := newRichFinalizeHarness(t, "rich_taxonomy_parent_"+strings.ReplaceAll(mode, "_", ""))
			h.generateWith(richLabelParentSchema)

			taxonomy := append(append([]ExistingType(nil), h.svc.taxonomy...), ExistingType{
				Name:     "Task",
				Label:    "Task",
				Category: "productivity",
			})
			h.svc.SetTaxonomy(taxonomy, h.svc.relationshipTaxonomy)

			packID, jobID, resp := h.finalize(t, mode, []IncludedType{{
				TypeName:   "Kiosk",
				Parent:     "Task",
				Properties: map[string]any{"kind": map[string]any{"type": "string"}},
			}})

			pack, err := h.repo.GetMemorySchema(h.ctx, packID)
			require.NoError(t, err)
			require.NotContains(t, pack.ObjectTypeSchemas, "Kiosk",
				"a parent the install tree cannot resolve must refuse the type, not install a dangling edge")
			require.Contains(t, pack.ObjectTypeSchemas, "Fresco",
				"the sound type beside a refused one is still installed")
			require.Zero(t, h.registryRowCount(t, "Kiosk"))

			blocked, err := h.repo.GetCandidatesByJob(h.ctx, jobID, CandidateStatusBlocked)
			require.NoError(t, err)
			require.Len(t, blocked, 1, "one blocked report for the refused type")
			require.Equal(t, "Kiosk", blocked[0].TypeName)
			require.NotNil(t, blocked[0].ExtractionContext)
			require.Contains(t, *blocked[0].ExtractionContext, "Task")
			require.Contains(t, *blocked[0].ExtractionContext, "resolves in neither")

			require.Len(t, resp.BlockedTypes, 1)
			require.Equal(t, "Kiosk", resp.BlockedTypes[0].TypeName)
			require.Contains(t, resp.BlockedTypes[0].Reason, "Task")
			require.Contains(t, resp.Message, `"Kiosk"`)
		})
	}
}

// TestCreateRichPathsKeepARegisteredTypeWithAnUnplaceableParent closes the hole
// the placement fixpoint had. Placement asks whether a type's *declared* parent
// resolves, but the write path discards that parent for a name the project
// already holds: the pack carries the project's stored edge (reg.Parent). So the
// declared parent is not placement input for a registered name — resolving it
// anyway refused a type that is already placed, dropping it from the pack and
// recording a refusal for a type the project still holds.
func TestCreateRichPathsKeepARegisteredTypeWithAnUnplaceableParent(t *testing.T) {
	for _, mode := range richModes {
		t.Run(mode, func(t *testing.T) {
			h := newRichFinalizeHarness(t, "rich_registered_bad_parent_"+strings.ReplaceAll(mode, "_", ""))
			h.seedRegisteredEdge(t)

			packID, jobID, resp := h.finalize(t, mode, []IncludedType{{
				TypeName:           "Person",
				Parent:             "NoSuchParent",
				Properties:         map[string]any{"name": map[string]any{"type": "string"}},
				RequiredProperties: []string{"name"},
			}})

			pack, err := h.repo.GetMemorySchema(h.ctx, packID)
			require.NoError(t, err)
			require.Contains(t, pack.ObjectTypeSchemas, "Person",
				"a type the project already holds must not be dropped for a parent the reuse branch discards")

			person := h.packDefinition(t, packID, "Person")
			require.Equal(t, "Agent", person["parent"],
				"a registered name is written with its stored edge, never the declared one")

			blocked, err := h.repo.GetCandidatesByJob(h.ctx, jobID, CandidateStatusBlocked)
			require.NoError(t, err)
			require.Empty(t, blocked, "a registered type is placed by definition; it is not a refusal")
			require.Empty(t, resp.BlockedTypes, "the response must not report a refusal either")

			require.Equal(t, 1, h.registryRowCount(t, "Person"),
				"reuse must not materialise a second Person row")

			served, _ := h.servedType(t, "Person")
			require.Equal(t, "Agent", served.Parent,
				"the compiled read must still serve the project's edge")
			require.Contains(t, served.Ancestors, "Agent")
		})
	}
}
