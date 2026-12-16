package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
)

// --- view models ---

// SchemaListView is the Schema list view model: the compiled types plus the
// resolved blueprint provenance per kind-qualified type name ("object:person" /
// "relationship:knows"). FlashMsg/FlashErr carry PRG feedback from install/
// derive actions.
type SchemaListView struct {
	Compiled   *CompiledSchemaTypes
	Provenance map[string]*ProvenanceInfo
	// Discovery is the schema-discovery card's state (newest job + document
	// count). Nil renders a card that can still start a run.
	Discovery *SchemaDiscoveryView
	// ShadowedObjectTypes counts compiled object rows hidden from the tree
	// because a higher-precedence declaration of the same name won. The tree
	// states the count so a dropped duplicate is a decision the reader can see,
	// not a row that vanished.
	ShadowedObjectTypes int
	FlashMsg            string
	FlashErr            error
}

// SchemaObjectTypeView is the object-type detail view model: the type, its
// inbound relationships, resolved blueprint provenance, and the schema history
// for the type's owning pack.
type SchemaObjectTypeView struct {
	Detail        *ObjectTypeDetail
	Relationships []RelationshipTypeDetail
	Icon          string
	Color         string
	Provenance    *ProvenanceInfo
	SchemaName    string
	SchemaVersion string
	History       []SchemaHistoryItem
	HistoryErr    bool
	FlashMsg      string
	// WarnMsg is the non-blocking re-parent warning ("N live objects still use
	// this type"). It coexists with FlashMsg: the save succeeded, and the
	// warning only says the stored data did not move with the parent.
	WarnMsg  string
	FlashErr error
}

// SchemaAddView is the "Add schema" view model: the installable pack list.
type SchemaAddView struct {
	Available []AvailableSchemaItem
	Err       error
}

// SchemaEditView is the object-type editor view model. Detail == nil means the
// type could not be resolved (unknown-type state). Icon/Color carry the
// type-level ui accent so the editor can prefill them. SaveErr is a non-fatal
// save failure rendered above the form with the user's edited values preserved;
// Err is a fatal load failure.
type SchemaEditView struct {
	Detail     *ObjectTypeDetail
	Provenance *ProvenanceInfo
	Icon       string
	Color      string
	// Parent is the type's current declared parent, normalised so the reserved
	// root reads as "" (top level). ParentOptions is the legal parent set for
	// this type; ParentUnavailable carries a stored parent that is not in the
	// compiled set so the editor can say why it is not selectable.
	Parent            string
	ParentOptions     []parentOption
	ParentUnavailable string
	SaveErr           error
	Err               error
}

// --- Schema browser handlers ---

// uiSchema renders the compiled schema browser: object and relationship types
// merged across active blueprint installs, with blueprint provenance resolved
// per object type.
func (s *Server) uiSchema(c echo.Context) error {
	ctx := c.Request().Context()
	compiled, err := s.memory.GetCompiledTypes(ctx)
	if err != nil {
		return s.page(c, pageTitle("Schema"), SchemaPage(nil, userFacingError(err)))
	}
	visible := &CompiledSchemaTypes{
		Root:              compiled.Root,
		ObjectTypes:       visibleCompiledTypes(compiled.ObjectTypes),
		RelationshipTypes: visibleCompiledTypes(compiled.RelationshipTypes),
	}
	sortCompiledTypesByName(visible.ObjectTypes)
	sortCompiledTypesByName(visible.RelationshipTypes)
	index := s.buildProvenanceIndex(ctx)
	// Keyed by type kind and name ("object:person", "relationship:knows"): object
	// and relationship types are separate namespaces, so a single name-keyed map
	// let one kind's blueprint leak onto the other kind's heading. The index
	// resolves by pack (name+version), which both kinds carry, so relationship
	// groups show their owning blueprint too.
	prov := map[string]*ProvenanceInfo{}
	for _, kind := range []struct {
		prefix string
		types  []CompiledType
	}{
		{provenanceKindObject, visible.ObjectTypes},
		{provenanceKindRelationship, visible.RelationshipTypes},
	} {
		for _, t := range kind.types {
			if p := provenanceFor(index, t); p != nil {
				prov[kind.prefix+":"+t.Name] = p
			}
		}
	}
	flashMsg := flashFromQuery(c, []flashParam{
		{key: "installed", msg: "Schema installed."},
		{key: "discovered", msg: "Schema discovery started."},
		{key: "cancelled", msg: "Discovery run cancelled. Its results were discarded."},
	})
	return s.page(c, pageTitle("Schema"), SchemaPage(&SchemaListView{
		Compiled:   visible,
		Provenance: prov,
		Discovery:  s.loadSchemaDiscovery(ctx),
		// Every compiled row not in the visible set was shadowed by a
		// higher-precedence declaration of the same name; the tree reports the
		// count instead of dropping them silently.
		ShadowedObjectTypes: len(compiled.ObjectTypes) - len(visible.ObjectTypes),
		FlashMsg:            flashMsg,
		FlashErr:            flashError(c),
	}, nil))
}

// visibleCompiledTypes drops shadowed (losing) duplicates from a compiled-type
// slice, so the browser renders only the effective winner per name. Order is
// preserved; an all-shadowed input yields an empty slice.
func visibleCompiledTypes(types []CompiledType) []CompiledType {
	out := make([]CompiledType, 0, len(types))
	for _, t := range types {
		if !t.Shadowed {
			out = append(out, t)
		}
	}
	return out
}

// relationshipDetailsFor lists the visible (non-shadowed) relationship types
// touching one object type, deduplicated by the compiled-type visibility rule so
// an overridden declaration cannot render a second row.
func relationshipDetailsFor(name string, relTypes []CompiledType) []RelationshipTypeDetail {
	var out []RelationshipTypeDetail
	for _, r := range visibleCompiledTypes(relTypes) {
		if r.SourceType == name || r.TargetType == name {
			out = append(out, RelationshipTypeDetail{
				Name:        r.Name,
				Label:       r.Label,
				Description: r.Description,
				SourceType:  r.SourceType,
				TargetType:  r.TargetType,
			})
		}
	}
	sortRelationshipDetailsByName(out)
	return out
}

// sortCompiledTypesByName sorts compiled types by name (case-insensitive,
// stable) so the schema browser renders a deterministic alphabetical list.
func sortCompiledTypesByName(types []CompiledType) {
	sort.SliceStable(types, func(i, j int) bool {
		return strings.ToLower(types[i].Name) < strings.ToLower(types[j].Name)
	})
}

// uiSchemaObjectType renders one compiled object type: its description,
// properties, resolved blueprint provenance, schema history, and the
// relationship types that reference it (as source or target).
func (s *Server) uiSchemaObjectType(c echo.Context) error {
	ctx := c.Request().Context()
	name := pathUnescape(c.Param("name"))
	compiled, err := s.memory.GetCompiledTypes(ctx)
	if err != nil {
		return s.page(c, pageTitle("Object type"), SchemaObjectTypePage(nil, userFacingError(err)))
	}
	found := findCompiledObjectType(compiled, name)
	if found == nil {
		return s.page(c, pageTitle("Object type"), SchemaObjectTypePage(nil, fmt.Errorf("object type %q not found", name)))
	}
	view := &SchemaObjectTypeView{
		Detail: &ObjectTypeDetail{
			Name:            found.Name,
			Label:           found.Label,
			Description:     found.Description,
			Properties:      compiledProperties(found.Properties),
			BoardEnabled:    found.BoardEnabled,
			AllowedStatuses: found.AllowedStatuses,
		},
		Icon:          compiledTypeIcon(*found),
		Color:         compiledTypeColor(*found),
		SchemaName:    found.SchemaName,
		SchemaVersion: found.SchemaVersion,
	}
	view.Relationships = relationshipDetailsFor(name, compiled.RelationshipTypes)
	view.Provenance = provenanceFor(s.buildProvenanceIndex(ctx), *found)
	s.attachSchemaHistory(ctx, view, found.SchemaID)
	if c.QueryParam("updated") != "" {
		view.FlashMsg = "Object type saved."
	}
	if raw := c.QueryParam("reparented"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			view.WarnMsg = reparentWarningMessage(n)
		}
	}
	view.FlashErr = flashError(c)
	return s.page(c, pageTitle(objectTypeLabel(view.Detail)), SchemaObjectTypePage(view, nil))
}

// attachSchemaHistory resolves the type's schema history (best-effort): a
// failed history call marks the view unavailable without hiding the type.
func (s *Server) attachSchemaHistory(ctx context.Context, view *SchemaObjectTypeView, schemaID string) {
	if schemaID == "" {
		return
	}
	history, err := s.memory.GetSchemaHistory(ctx)
	if err != nil {
		view.HistoryErr = true
		return
	}
	view.History = filterHistoryBySchema(history, schemaID)
}

// filterHistoryBySchema keeps only the history entries for one schema id.
func filterHistoryBySchema(items []SchemaHistoryItem, schemaID string) []SchemaHistoryItem {
	var out []SchemaHistoryItem
	for _, it := range items {
		if it.SchemaID == schemaID {
			out = append(out, it)
		}
	}
	return out
}

// findCompiledObjectType returns the named compiled object type, preferring the
// effective (non-shadowed) winner when a project-owned override pack shadows a
// blueprint pack of the same type name. Falls back to the shadowed entry only
// when no winner exists.
func findCompiledObjectType(compiled *CompiledSchemaTypes, name string) *CompiledType {
	if compiled == nil {
		return nil
	}
	var fallback *CompiledType
	for i := range compiled.ObjectTypes {
		if compiled.ObjectTypes[i].Name != name {
			continue
		}
		if !compiled.ObjectTypes[i].Shadowed {
			return &compiled.ObjectTypes[i]
		}
		if fallback == nil {
			fallback = &compiled.ObjectTypes[i]
		}
	}
	return fallback
}

// pathUnescape decodes a URL path parameter, falling back to the raw value.
func pathUnescape(v string) string {
	if u, err := url.PathUnescape(v); err == nil {
		return u
	}
	return v
}

// sortRelationshipDetailsByName sorts relationship type details by name
// (case-insensitive, stable) for the object-type detail page.
func sortRelationshipDetailsByName(rels []RelationshipTypeDetail) {
	sort.SliceStable(rels, func(i, j int) bool {
		return strings.ToLower(rels[i].Name) < strings.ToLower(rels[j].Name)
	})
}

// compiledTypeLabel is the display label of a compiled type, falling back to
// the machine name when no label is set.
func compiledTypeLabel(t CompiledType) string {
	if t.Label != "" {
		return t.Label
	}
	return t.Name
}

// objectTypeLabel is the display label of an object type detail, falling back
// to the machine name when no label is set.
func objectTypeLabel(d *ObjectTypeDetail) string {
	if d == nil {
		return ""
	}
	if d.Label != "" {
		return d.Label
	}
	return d.Name
}

// compiledProperties decodes a compiled type's raw properties JSON (a map of
// propName → {type, description, required, ...}) into the shared detail form.
func compiledProperties(raw json.RawMessage) []PropertyDetail {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return propertiesFromMap(m)
}

// compiledTypeCountLabel renders the total compiled type count with correct
// pluralisation ("3 types" / "1 type").
func compiledTypeCountLabel(compiled *CompiledSchemaTypes) string {
	if compiled == nil {
		return "0 types"
	}
	return countLabel(len(compiled.ObjectTypes)+len(compiled.RelationshipTypes), "type", "types")
}

// compiledTypeSchemaLabel renders a type's source schema, e.g.
// "personal-memory v1.0.0", or "—" when the schema name is unknown.
func compiledTypeSchemaLabel(t CompiledType) string {
	if t.SchemaName == "" {
		return "—"
	}
	if t.SchemaVersion != "" {
		return t.SchemaName + " v" + t.SchemaVersion
	}
	return t.SchemaName
}

// packOriginFor returns the schema pack a tree row must name for itself: the
// hierarchy has no origin heading, so a project-authored type would otherwise
// not say which pack owns it (or link it) even though the origin-grouped list
// did. Blueprint-derived types are named by their blueprint badge, and a
// projected ancestor has no pack of its own, so both report no pack.
func packOriginFor(t CompiledType, prov *ProvenanceInfo) (label, id string) {
	if prov != nil || t.Projected || t.SchemaName == "" {
		return "", ""
	}
	return compiledTypeSchemaLabel(t), t.SchemaID
}

// compiledTypeGroup is one origin group in the Schema page's type list: every
// compiled type that comes from the same blueprint or schema pack. Grouping
// lets the list render the origin once as a heading instead of repeating a
// provenance chip on every row.
type compiledTypeGroup struct {
	// Key is the stable identity of the origin ("blueprint:<id>" or
	// "pack:<name>@<version>"), exposed as a data attribute for tests.
	Key string
	// Label is the origin as displayed: the blueprint name + version when a
	// blueprint claims the type, otherwise the source schema name + version.
	Label string
	// BlueprintID is set only for blueprint-derived groups, which link to the
	// blueprint page.
	BlueprintID string
	// PackID is the source schema pack's id for pack-only groups, which link to
	// the schema pack page. Empty when the API omitted it (the heading then
	// renders unlinked) or for blueprint groups, whose heading links the
	// blueprint instead.
	PackID string
	Types  []CompiledType
}

// Provenance map keys are qualified by type kind: object and relationship types
// share names across separate namespaces, so an unqualified name could pick up
// the other kind's blueprint.
const (
	provenanceKindObject       = "object"
	provenanceKindRelationship = "relationship"
)

// provenanceKindForList names the provenance namespace a type list belongs to.
func provenanceKindForList(endpoints bool) string {
	if endpoints {
		return provenanceKindRelationship
	}
	return provenanceKindObject
}

// groupCompiledTypes buckets compiled types by origin. Blueprint-derived
// groups come first (they are the ones a user can open and reason about), then
// pack-only groups; both orders are case-insensitive by label so the list is
// stable between requests. Types inside a group are ordered by display label.
// provenance is keyed by kind-qualified type name (see provenanceKindObject), so
// both type kinds resolve their own blueprint; it may be nil, in which case
// every type groups by its source schema.
func groupCompiledTypes(types []CompiledType, provenance map[string]*ProvenanceInfo, kind string) []compiledTypeGroup {
	index := make(map[string]int, len(types))
	groups := make([]compiledTypeGroup, 0, len(types))
	for _, t := range types {
		key, label, blueprintID := "pack:"+t.SchemaName+"@"+t.SchemaVersion, compiledTypeSchemaLabel(t), ""
		packID := t.SchemaID
		if p := provenance[kind+":"+t.Name]; p != nil {
			key, label, blueprintID, packID = "blueprint:"+p.BlueprintID, typeProvenanceLabel(p), p.BlueprintID, ""
		}
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, compiledTypeGroup{Key: key, Label: label, BlueprintID: blueprintID, PackID: packID})
		} else if groups[i].PackID == "" && blueprintID == "" {
			// The API may omit schema ids on some types; keep the first one that
			// carries one so the pack heading can link.
			groups[i].PackID = packID
		}
		groups[i].Types = append(groups[i].Types, t)
	}
	for i := range groups {
		slice := groups[i].Types
		sort.SliceStable(slice, func(a, b int) bool {
			return strings.ToLower(compiledTypeLabel(slice[a])) < strings.ToLower(compiledTypeLabel(slice[b]))
		})
		groups[i].Types = slice
	}
	sort.SliceStable(groups, func(a, b int) bool {
		leftBlueprint, rightBlueprint := groups[a].BlueprintID != "", groups[b].BlueprintID != ""
		if leftBlueprint != rightBlueprint {
			return leftBlueprint
		}
		return strings.ToLower(groups[a].Label) < strings.ToLower(groups[b].Label)
	})
	return groups
}

// schemaOriginLabel renders a schema name/version pair for the object-type
// origin line, or "" when no schema name is known.
func schemaOriginLabel(name, version string) string {
	if name == "" {
		return ""
	}
	if version != "" {
		return name + " v" + version
	}
	return name
}

// propertyTypeOptions is the editor's fixed set of property type values. It
// mirrors the types the memory schema registry accepts and interprets and drives
// both the existing rows and the add-row template so they never drift.
func propertyTypeOptions() []string {
	return []string{
		"string", "url", "email", "phone", "number", "boolean", "date", "time",
		"country", "currency", "md5", "sha1", "sha256", "sha512", "array", "object",
	}
}

// propertyWidgetOption is one choice in the editor's per-property widget select.
type propertyWidgetOption struct {
	Value string
	Label string
}

// propertyWidgetOptions is the editor's fixed set of widget hints. An empty
// value means "auto": the object editor picks the widget from the property's
// data type (see propertyInput).
func propertyWidgetOptions() []propertyWidgetOption {
	return []propertyWidgetOption{
		{Value: "", Label: "Auto"},
		{Value: "input", Label: "Single line"},
		{Value: "textarea", Label: "Text area"},
	}
}

// schemaColorPresets is the object-type editor's quick-pick accent palette for
// the color field. It seeds ui.ColorPicker with a small, tasteful spread so a
// type can be accented without typing a hex value; the paired text input still
// accepts any CSS color.
var schemaColorPresets = []string{
	"#4F46E5", // indigo
	"#7C3AED", // violet
	"#0EA5E9", // sky
	"#10B981", // emerald
	"#F59E0B", // amber
	"#EF4444", // red
	"#EC4899", // pink
	"#64748B", // slate
}

// compiledTypeIcon returns the schema-declared UI icon for a type (from its
// optional {"ui":{"icon":...}} block), or "" when none is declared. Icon
// values are free-form (iconify names, emoji, …) — consumers decide how to
// render them; empty means "use the default box icon".
func compiledTypeIcon(t CompiledType) string {
	return compiledTypeUIValue(t, "icon")
}

// compiledTypeColor returns the schema-declared UI color for a type (from its
// optional {"ui":{"color":...}} block), or "" when none is declared.
func compiledTypeColor(t CompiledType) string {
	return compiledTypeUIValue(t, "color")
}

// compiledTypeUIValue reads one key from a compiled type's raw ui block.
func compiledTypeUIValue(t CompiledType, key string) string {
	if len(t.UI) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(t.UI, &m); err != nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// --- "Add schema" handlers (design D6) ---

// uiSchemaAdd renders the Schema-area "Add schema" action: the installable
// blueprint list (published blueprints in scope) with one-action install.
func (s *Server) uiSchemaAdd(c echo.Context) error {
	ctx := c.Request().Context()
	records, err := s.memory.ListBlueprints(ctx)
	if err != nil {
		captureError(err)
		records = nil
	}
	applied, err := s.memory.ListAppliedBlueprints(ctx)
	captureError(err)
	return s.page(c, pageTitle("Add schema"), SchemaAddPage(&SchemaAddView{
		Available: buildAvailableList(records, applied),
		Err:       flashError(c),
	}))
}

// uiSchemaInstall installs the selected blueprint in place by id, reusing the
// blueprint apply path.
func (s *Server) uiSchemaInstall(c echo.Context) error {
	ctx := c.Request().Context()
	schemaID := c.FormValue("schemaId")
	if schemaID == "" {
		return c.Redirect(http.StatusSeeOther, "/schema/add?err=1")
	}
	if _, err := s.memory.ApplyBlueprint(ctx, schemaID); err != nil {
		return redirectWithError(c, "/schema/add", err)
	}
	return c.Redirect(http.StatusSeeOther, "/schema?installed=1")
}

// --- object-type editor handlers ---

// uiSchemaObjectTypeEdit renders the object-type editor (immutable name,
// editable description and properties) prefilled from the effective type.
func (s *Server) uiSchemaObjectTypeEdit(c echo.Context) error {
	ctx := c.Request().Context()
	name := pathUnescape(c.Param("name"))
	compiled, err := s.memory.GetCompiledTypes(ctx)
	if err != nil {
		return s.page(c, pageTitle("Edit object type"), SchemaObjectTypeEditPage(&SchemaEditView{Err: userFacingError(err)}))
	}
	found := findCompiledObjectType(compiled, name)
	if found == nil {
		return s.page(c, pageTitle("Edit object type"), SchemaObjectTypeEditPage(&SchemaEditView{Err: fmt.Errorf("object type %q not found", name)}))
	}
	view := &SchemaEditView{
		Detail: &ObjectTypeDetail{
			Name:            found.Name,
			Label:           found.Label,
			Description:     found.Description,
			Properties:      compiledProperties(found.Properties),
			BoardEnabled:    found.BoardEnabled,
			AllowedStatuses: found.AllowedStatuses,
		},
		Icon:          compiledTypeIcon(*found),
		Color:         compiledTypeColor(*found),
		Provenance:    provenanceFor(s.buildProvenanceIndex(ctx), *found),
		ParentOptions: parentPickerOptions(compiled.ObjectTypes, found.Name),
	}
	// A declared parent that names the reserved root is rendered as top level:
	// the root is the tree header, not a pickable parent.
	view.Parent = found.Parent
	if view.Parent == compiledRootTypeName(compiled) {
		view.Parent = ""
	}
	if view.Parent != "" && !parentOptionValues(view.ParentOptions, view.Parent) {
		view.ParentUnavailable = view.Parent
	}
	return s.page(c, pageTitle("Edit "+name), SchemaObjectTypeEditPage(view))
}

// uiSchemaObjectTypeUpdate persists an object-type edit. A project-authored
// type writes through to its owning pack; a blueprint-derived or builtin/shared
// type is copied into the project-owned override pack instead (design D1). The
// type name is immutable.
//
// The editor form is distinct from the JSON API: it posts _ui=1 and, on a
// validation or backend error, gets the editor back (200) with the submitted
// values preserved and an inline error — never a raw JSON body. The JSON API
// path keeps the existing status-code contract.
func (s *Server) uiSchemaObjectTypeUpdate(c echo.Context) error {
	ctx := c.Request().Context()
	name := pathUnescape(c.Param("name"))
	if err := c.Request().ParseForm(); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid form"})
	}
	uiForm := isHTMLForm(c)

	edit := objectTypeEditFromForm(name, c)
	if err := validateObjectTypeEdit(edit, c); err != nil {
		if uiForm {
			return s.renderEditorError(c, name, err)
		}
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	compiled, err := s.memory.GetCompiledTypes(ctx)
	if err != nil {
		if uiForm {
			return s.renderEditorError(c, name, err)
		}
		return blueprintMemoryError(c, err)
	}
	found := findCompiledObjectType(compiled, name)
	if found == nil {
		if uiForm {
			return s.page(c, pageTitle("Edit object type"), SchemaObjectTypeEditPage(&SchemaEditView{Err: fmt.Errorf("object type %q not found", name)}))
		}
		return c.JSON(http.StatusNotFound, map[string]string{"error": fmt.Sprintf("object type %q not found", name)})
	}
	// The editor renders a subset of each property's JSON-Schema keys, so merge
	// its edit onto the effective type's existing definitions — otherwise enum,
	// default, x-embedding-target, … would be dropped by the save.
	edit.Properties = mergePropertyEdits(found.Properties, edit.Properties)
	// Task 9.3: re-parenting a type that live objects still carry is
	// non-blocking — the write below succeeds — but the user must be told their
	// stored data did not move with it. The count comes from the server's
	// existing type-filtered count endpoint, not a new one. A count failure
	// drops the warning, never the save.
	oldParent := normalizedDeclaredParent(found.Parent, compiled.ObjectTypes)
	reparented := edit.ParentSet && strings.TrimSpace(edit.Parent) != oldParent
	liveObjects := 0
	if reparented {
		if n, err := s.memory.CountObjects(ctx, "", name); err == nil {
			liveObjects = n
		}
	}
	prov := provenanceFor(s.buildProvenanceIndex(ctx), *found)
	if prov != nil {
		// Blueprint-derived type: copy into the project-owned override pack
		// (design D1); the blueprint's own pack is never mutated.
		if err := s.upsertOverrideType(ctx, edit); err != nil {
			return s.objectTypeUpdateError(c, uiForm, name, err)
		}
	} else {
		if found.SchemaID == "" {
			err := fmt.Errorf("object type has no project-owned pack to edit")
			if uiForm {
				return s.renderEditorError(c, name, err)
			}
			return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		// A project-authored type is edited in place only when its owning pack
		// is actually project-owned. Builtin/shared packs (source="builtin",
		// project_id NULL) are not directly editable — copy them into the
		// override pack instead.
		owned, err := s.schemaPackOwnedByProject(ctx, found.SchemaID)
		if err != nil {
			return s.objectTypeUpdateError(c, uiForm, name, err)
		}
		if !owned {
			if err := s.upsertOverrideType(ctx, edit); err != nil {
				return s.objectTypeUpdateError(c, uiForm, name, err)
			}
		} else {
			if err := s.memory.UpdateSchemaPack(ctx, found.SchemaID, edit); err != nil {
				return s.objectTypeUpdateError(c, uiForm, name, err)
			}
		}
	}
	target := "/schema/object-types/" + url.PathEscape(name) + "?updated=1"
	if reparented && liveObjects > 0 {
		target += "&reparented=" + strconv.Itoa(liveObjects)
	}
	return c.Redirect(http.StatusSeeOther, target)
}

// normalizedDeclaredParent renders a type's declared parent for comparison: a
// parent that names the reserved root is the same as "no parent" for the tree,
// so removing an explicit root edge is not a re-parent.
func normalizedDeclaredParent(parent string, types []CompiledType) string {
	parent = strings.TrimSpace(parent)
	if parent == rootTypeName(types) {
		return ""
	}
	return parent
}

// compiledRootTypeName resolves the reserved root's name from the compiled
// payload: the implicit root descriptor when present, else the data-derived
// ancestor terminal.
func compiledRootTypeName(compiled *CompiledSchemaTypes) string {
	if compiled == nil {
		return ""
	}
	if compiled.Root != nil && compiled.Root.Name != "" {
		return compiled.Root.Name
	}
	return rootTypeName(compiled.ObjectTypes)
}

// reparentWarningMessage is the non-blocking notice shown after a type is
// re-parented while live objects still carry it: the save succeeded, and the
// stored objects keep their data.
func reparentWarningMessage(liveObjects int) string {
	verb := "use"
	if liveObjects == 1 {
		verb = "uses"
	}
	return fmt.Sprintf("Re-parented: %s still %s this type. Stored data is unchanged; only the type's declared parent moved.",
		countLabel(liveObjects, "live object", "live objects"), verb)
}

// objectTypeUpdateError renders an object-type update failure: the editor
// (200) with the inline error for a browser form, or the JSON status-code
// contract otherwise.
func (s *Server) objectTypeUpdateError(c echo.Context, uiForm bool, name string, err error) error {
	if uiForm {
		return s.renderEditorError(c, name, err)
	}
	return blueprintMemoryError(c, err)
}

// schemaPackOwnedByProject reports whether schemaID names a pack the project
// owns and can therefore edit in place. The project-scoped catalog
// (ListAllSchemas) excludes builtin/shared packs (source="builtin",
// project_id NULL), so an unknown schemaID means the type must be edited via
// the copy-on-write override pack (design D1) instead of in place.
func (s *Server) schemaPackOwnedByProject(ctx context.Context, schemaID string) (bool, error) {
	if schemaID == "" {
		return false, nil
	}
	schemas, err := s.memory.ListAllSchemas(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(schemas, func(sc SchemaInfo) bool { return sc.ID == schemaID }), nil
}

// renderEditorError re-renders the object-type editor with the submitted values
// preserved and err shown above the form. Provenance is re-resolved so the
// derived-type confirmation gate is still armed on retry.
func (s *Server) renderEditorError(c echo.Context, name string, failure error) error {
	ctx := c.Request().Context()
	view := &SchemaEditView{
		Detail:  objectTypeDetailFromForm(name, c),
		Icon:    c.FormValue("icon"),
		Color:   c.FormValue("color"),
		Parent:  strings.TrimSpace(c.FormValue("parent")),
		SaveErr: redactBackendError(failure),
	}
	if compiled, err := s.memory.GetCompiledTypes(ctx); err == nil {
		view.ParentOptions = parentPickerOptions(compiled.ObjectTypes, name)
		if found := findCompiledObjectType(compiled, name); found != nil {
			view.Provenance = provenanceFor(s.buildProvenanceIndex(ctx), *found)
		}
	}
	if view.Parent != "" && !parentOptionValues(view.ParentOptions, view.Parent) {
		view.ParentUnavailable = view.Parent
	}
	return s.page(c, pageTitle("Edit "+name), SchemaObjectTypeEditPage(view))
}

// objectTypeDetailFromForm rebuilds the editor's detail view from the submitted
// form, preserving the row order the user saw (unlike the map-backed compiled
// form, which sorts). Blank property names are skipped.
func objectTypeDetailFromForm(name string, c echo.Context) *ObjectTypeDetail {
	return &ObjectTypeDetail{
		Name:        name,
		Description: c.FormValue("description"),
		Properties:  objectTypePropertiesFromForm(c),
	}
}

// objectTypePropertiesFromForm reads the editor's parallel property arrays into
// order-preserving property details. Blank property names are skipped.
func objectTypePropertiesFromForm(c echo.Context) []PropertyDetail {
	form := c.Request().Form
	names := form["property_name"]
	labels := form["property_label"]
	types := form["property_type"]
	widgets := form["property_widget"]
	descriptions := form["property_description"]
	required := form["property_required"]
	out := make([]PropertyDetail, 0, len(names))
	for i, raw := range names {
		pn := strings.TrimSpace(raw)
		if pn == "" {
			continue
		}
		out = append(out, PropertyDetail{
			Name:        pn,
			Title:       strings.TrimSpace(formValueAt(labels, i)),
			Type:        formValueAt(types, i),
			Widget:      formValueAt(widgets, i),
			Description: formValueAt(descriptions, i),
			Required:    formValueAt(required, i) != "",
		})
	}
	return out
}

// validateObjectTypeEdit rejects a malformed property definition: a blank type,
// an unknown widget hint, or two properties with the same name. The message
// names the offending row so the editor can show a precise inline error.
func validateObjectTypeEdit(edit ObjectTypeEdit, c echo.Context) error {
	seen := map[string]bool{}
	for _, p := range objectTypePropertiesFromForm(c) {
		if p.Type == "" {
			return fmt.Errorf("property %q needs a type", p.Name)
		}
		if !validPropertyWidget(p.Widget) {
			return fmt.Errorf("property %q has an unknown widget %q", p.Name, p.Widget)
		}
		if seen[p.Name] {
			return fmt.Errorf("duplicate property %q", p.Name)
		}
		seen[p.Name] = true
	}
	return nil
}

// validPropertyWidget reports whether a property's widget hint is one the
// object editor understands. Empty means "auto" (the type-driven default).
func validPropertyWidget(w string) bool {
	switch w {
	case "", "input", "textarea":
		return true
	default:
		return false
	}
}

// objectTypeEditFromForm builds an ObjectTypeEdit from the editor form's
// parallel property arrays. Blank property names are skipped.
func objectTypeEditFromForm(name string, c echo.Context) ObjectTypeEdit {
	form := c.Request().Form
	props := map[string]any{}
	names := form["property_name"]
	labels := form["property_label"]
	types := form["property_type"]
	widgets := form["property_widget"]
	descriptions := form["property_description"]
	required := form["property_required"]
	for i, pn := range names {
		pn = strings.TrimSpace(pn)
		if pn == "" {
			continue
		}
		p := map[string]any{"type": formValueAt(types, i)}
		if l := strings.TrimSpace(formValueAt(labels, i)); l != "" {
			p["title"] = l
		}
		if w := formValueAt(widgets, i); w != "" {
			p["widget"] = w
		}
		if d := formValueAt(descriptions, i); d != "" {
			p["description"] = d
		}
		if formValueAt(required, i) != "" {
			p["required"] = true
		}
		props[pn] = p
	}
	return ObjectTypeEdit{
		Name:        name,
		Description: c.FormValue("description"),
		Icon:        c.FormValue("icon"),
		Color:       c.FormValue("color"),
		Parent:      strings.TrimSpace(c.FormValue("parent")),
		// The picker always posts parent_set=1, so an empty parent is an explicit
		// "top level", while its absence means the caller did not submit the
		// field at all and the stored edge is preserved.
		ParentSet:  c.FormValue("parent_set") != "",
		Properties: props,
	}
}

// isHTMLForm reports whether the request is a UI form submission (the editor
// and derive dialogs post _ui=1) as opposed to the JSON API. Callers must have
// parsed the form first.
func isHTMLForm(c echo.Context) bool {
	return c.Request().FormValue("_ui") != ""
}

// formValueAt returns values[i], or "" when the index is out of range.
func formValueAt(values []string, i int) string {
	if i >= 0 && i < len(values) {
		return values[i]
	}
	return ""
}

// --- blueprint derivation handlers (design D5) ---

// deriveBlueprintRequest is the body for deriving a new blueprint draft.
type deriveBlueprintRequest struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
}

// deriveBlueprintVersionRequest is the body for deriving a new version.
type deriveBlueprintVersionRequest struct {
	Version     string `json:"version"`
	Description string `json:"description"`
}

// deriveSchemaBlueprint creates a draft blueprint from the project's effective
// types (POST /schema/blueprints/derive). The JSON API returns 201; the Schema
// area form (posted with _ui=1) redirects to the blueprints gallery with the
// draft visible.
func (s *Server) deriveSchemaBlueprint(c echo.Context) error {
	_ = c.Request().ParseForm()
	if isHTMLForm(c) {
		return s.deriveSchemaBlueprintUI(c)
	}
	var in deriveBlueprintRequest
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid body"})
	}
	if in.Name == "" || in.Version == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "name and version required"})
	}
	rec, err := s.deriveBlueprintDraft(c.Request().Context(), in.Name, in.Version, in.Description)
	if err != nil {
		return deriveError(c, err)
	}
	return c.JSON(http.StatusCreated, rec)
}

// deriveSchemaBlueprintUI is the Schema-area form path for a new blueprint.
func (s *Server) deriveSchemaBlueprintUI(c echo.Context) error {
	name := strings.TrimSpace(c.FormValue("name"))
	version := strings.TrimSpace(c.FormValue("version"))
	description := strings.TrimSpace(c.FormValue("description"))
	if name == "" || version == "" {
		return redirectWithError(c, "/schema", fmt.Errorf("name and version are required"))
	}
	rec, err := s.deriveBlueprintDraft(c.Request().Context(), name, version, description)
	if err != nil {
		return redirectWithError(c, "/schema", err)
	}
	return c.Redirect(http.StatusSeeOther, "/blueprints?derived="+url.QueryEscape(draftLabel(rec, name)))
}

// deriveSchemaBlueprintVersion creates a new draft version of an existing
// blueprint from the project's effective types
// (POST /schema/blueprints/:id/versions/derive). The JSON API returns 201; the
// blueprints gallery form (posted with _ui=1) redirects back to the blueprint
// detail with a flash naming the new version.
func (s *Server) deriveSchemaBlueprintVersion(c echo.Context) error {
	_ = c.Request().ParseForm()
	if isHTMLForm(c) {
		return s.deriveSchemaBlueprintVersionUI(c)
	}
	var in deriveBlueprintVersionRequest
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid body"})
	}
	if in.Version == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "version required"})
	}
	rec, err := s.deriveBlueprintVersionDraft(c.Request().Context(), c.Param("id"), in.Version, in.Description)
	if err != nil {
		return deriveError(c, err)
	}
	return c.JSON(http.StatusCreated, rec)
}

// deriveSchemaBlueprintVersionUI is the gallery form path for a new version.
func (s *Server) deriveSchemaBlueprintVersionUI(c echo.Context) error {
	id := pathUnescape(c.Param("id"))
	version := strings.TrimSpace(c.FormValue("version"))
	description := strings.TrimSpace(c.FormValue("description"))
	back := "/blueprints/" + url.PathEscape(id)
	if version == "" {
		return redirectWithError(c, back, fmt.Errorf("a version label is required"))
	}
	rec, err := s.deriveBlueprintVersionDraft(c.Request().Context(), id, version, description)
	if err != nil {
		return redirectWithError(c, back, err)
	}
	return c.Redirect(http.StatusSeeOther, back+"?derived="+url.QueryEscape(draftLabel(rec, version)))
}

// draftLabel renders the derived draft's name@version for the redirect flash,
// falling back to the submitted values when the record omits them.
func draftLabel(rec *BlueprintRecord, fallback string) string {
	if rec != nil && rec.Name != "" && rec.Version != "" {
		return rec.Name + " " + rec.Version
	}
	return fallback
}

// deriveBlueprintDraft assembles the effective-type manifest and creates a
// draft blueprint from it.
func (s *Server) deriveBlueprintDraft(ctx context.Context, name, version, description string) (*BlueprintRecord, error) {
	compiled, err := s.memory.GetCompiledTypes(ctx)
	if err != nil {
		return nil, err
	}
	manifest, err := buildDerivedManifest(name, version, description, compiled)
	if err != nil {
		return nil, err
	}
	return s.memory.CreateBlueprint(ctx, &createBlueprintRequest{
		Name:        name,
		Version:     version,
		Description: description,
		Manifest:    manifest,
	})
}

// deriveBlueprintVersionDraft forks a new draft version of an existing
// blueprint, then replaces its manifest with the project's effective types
// (design D5: new-version then manifest-replace).
func (s *Server) deriveBlueprintVersionDraft(ctx context.Context, baseID, version, description string) (*BlueprintRecord, error) {
	compiled, err := s.memory.GetCompiledTypes(ctx)
	if err != nil {
		return nil, err
	}
	base, err := s.memory.GetBlueprint(ctx, baseID)
	if err != nil {
		return nil, err
	}
	packName := base.Name
	var bm blueprintManifest
	if json.Unmarshal(base.Manifest, &bm) == nil && len(bm.Packs) > 0 && bm.Packs[0].Name != "" {
		packName = bm.Packs[0].Name
	}
	manifest, err := buildDerivedManifest(packName, version, description, compiled)
	if err != nil {
		return nil, err
	}
	created, err := s.memory.CreateBlueprintVersion(ctx, baseID, &CreateBlueprintVersionRequest{
		Version:     version,
		Description: description,
	})
	if err != nil {
		return nil, err
	}
	newID := baseID
	if created != nil && created.ID != "" {
		newID = created.ID
	}
	return s.memory.UpdateBlueprint(ctx, newID, &UpdateBlueprintRequest{
		Name:        base.Name,
		Version:     version,
		Description: description,
		Manifest:    manifest,
	})
}

// deriveError maps a derivation failure onto its HTTP status.
func deriveError(c echo.Context, err error) error {
	if err != nil && strings.Contains(err.Error(), errNothingToDerive.Error()) {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	if isMemoryConflict(err) {
		return c.JSON(http.StatusConflict, map[string]string{"error": err.Error()})
	}
	return blueprintMemoryError(c, err)
}
