package blueprints

import (
	"context"
	"fmt"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// CatalogPackOptions names and describes the project schema a catalog
// projection is materialized as.
type CatalogPackOptions struct {
	Name        string
	Version     string
	Description string
	Author      string
}

// CatalogInstallResult reports what a catalog install/reconcile did.
type CatalogInstallResult struct {
	PackID  string `json:"packId"`
	Created bool   `json:"created"`
	// Types are the types the install holds that the caller did not get through
	// the ancestor closure: in additive mode the caller's request unioned with
	// the types this catalog pack already provided; with replace the request is
	// authoritative, so the requested set. Excluded either way: the ancestors the
	// projection added, every name the registry refused to write (reported under
	// Refused), and the reserved root.
	// The root is implicit in every project and the install writes no row for it
	// (design D3), so reporting it here would present a reserved name as an
	// installed type.
	Types         []string `json:"types"`
	Relationships []string `json:"relationships"`
	Deferred      []string `json:"deferred"`
	// Removed are the installed types this install actually stops declaring. It
	// is derived from the new pack, not from the request-vs-installed diff: a
	// replace install that drops one type can still need an ancestor the dropped
	// type shared (install {"Movie","Person"} then replace {"Movie"} keeps
	// CreativeWork because the new pack declares it), so a name the new pack
	// still declares is not removed. The reserved root never appears either: the
	// pack never declares it (design D3) and the install writes no root row, so
	// there is nothing for it to stop declaring. See catalogRemovedTypes.
	Removed []string `json:"removed,omitempty"`
	// Merged are the requested types the caller named in Extend, which the
	// catalog pack now owns: its declaration became the live definition and the
	// property definitions both packs declare were merged additively.
	Merged []string `json:"merged,omitempty"`
	// ProjectedTypes are the catalogue ancestors this install newly wrote a row
	// for so a requested type's declared parent resolves — types the caller did
	// not ask for (design D5). A name appears here only when the install
	// materialised it: it is below the reserved root (which has no row, design
	// D3), it was not already held from this pack (both install modes — an
	// additive install hides held ancestors behind the union, a replace install
	// exposes them in the closure), and the registry did not refuse it. The list
	// is in catalogue declaration order — deterministic, but not topologically
	// sorted. The JSON name here is projectedTypes; the registry's own results
	// call the same idea projected_types, and theirs is empty for a catalogue
	// install because the pack declares the ancestors.
	ProjectedTypes []string `json:"projectedTypes,omitempty"`
	// Refused are the names the registry's plan refused to write, so they have
	// no row from this install and appear under neither Types nor
	// ProjectedTypes. A requested name lands here when the project has retired
	// that declaration: the install still succeeds for the rest of the request
	// and reports the retired name instead of silently subtracting it from
	// Types. A projected ancestor lands here when another pack already provides
	// it (the registry skips it, and ShadowedTypes details that skip). Each name
	// is reported once, in the order the registry's plan surfaced it, so it is
	// deterministic but not catalogue declaration order. The reserved root is
	// never here: the pack does not declare it (design D3), so the registry never
	// refuses it — a request naming only the root is refused as a request before
	// the projection runs (task 4.9). Unknown is the different case of a name the
	// catalogue does not declare at all; a retired catalogue type is not unknown.
	Refused  []string `json:"refused,omitempty"`
	Unknown  []string `json:"unknown,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// CatalogTypeConflict names a requested catalog type whose name another pack
// already provides, so installing it would replace that pack's live definition
// with the catalog's and take the type over, not install a second one.
type CatalogTypeConflict struct {
	Name      string `json:"name"`
	OwnerPack string `json:"ownerPack"`
}

// InstallCatalog materializes the endpoint-gated projection of the built-in
// catalog into a project schema and assigns it. It is idempotent: re-running
// reconciles, so installing a type later activates the deferred relationships
// whose other endpoint just arrived. With replace=true the request is
// authoritative and omitted catalog types are removed from the pack
// (deactivating their relationships); graph objects are untouched.
//
// A requested type whose name another pack already provides is refused unless
// it is named in extend. The platform keeps one type per name and resolves it
// from the newest assignment, so installing such a name replaces the live
// definition with the catalog's declaration and moves the type to the catalog
// pack: the other pack's version is shadowed, and a later replace treats the
// name as a catalog type. Property definitions both declare keep the existing
// one (the registry schema is merged additively), but properties only the other
// pack declared are not part of the catalog's definition. extend makes that
// takeover an explicit, per-type request instead of a side effect of naming a
// type the project already has.
func (s *Service) InstallCatalog(ctx context.Context, projectID, userID string, requested []string, opts CatalogPackOptions, replace bool, extend []string) (*CatalogInstallResult, error) {
	if projectID == "" {
		return nil, apperror.NewBadRequest("project id is required")
	}
	if opts.Name == "" {
		opts.Name = "schemaorg-catalog"
	}
	if opts.Version == "" {
		opts.Version = "1.0.0"
	}

	cat, err := catalog.Load()
	if err != nil {
		return nil, err
	}
	if len(cat.Types) == 0 {
		return nil, apperror.NewBadRequest("built-in catalog is empty")
	}
	catalogTypes := make(map[string]bool, len(cat.Types))
	for _, t := range cat.Types {
		catalogTypes[t.Name] = true
	}

	// The reserved root is refused as a requested name wherever it appears, not
	// only when it is the only one (design D3): naming it installs nothing, so a
	// request that names it beside a real type used to install the other type
	// and silently drop the root from the response.
	//
	// This reads the caller's names, never the union the install derives below.
	// An additive install unions in what the catalog pack already holds, and a
	// project installed in the #1433–#1515 window still holds a root row (and a
	// root declaration in its stored pack) that the catalogue wrote; the
	// reconciliation pass's catalogue-root backfill converges that project, and
	// this path is not what runs it. Exempting the derived set is what keeps such
	// a project re-installable, while a client that echoes its installed set back
	// as a replace request names the root itself and is refused like any caller.
	if named := catalogRequestedReservedRoot(requested); len(named) > 0 {
		return nil, apperror.NewBadRequest(catalogReservedRootMessage(named))
	}

	compiled, err := s.schemasSvc.GetCompiledTypes(ctx, projectID)
	if err != nil {
		return nil, err
	}
	installed := catalogInstalledTypes(compiled, opts.Name)
	// Refuse to rewrite a pack that is not a catalog pack. The pack name is
	// caller-controlled; without this check a name collision could let an
	// additive install (which unions installed types and then drops catalog
	// misses) or a replace install delete an unrelated project pack's types.
	if conflict, ok := catalogPackConflict(catalogTypes, installed); ok {
		return nil, apperror.NewBadRequest(fmt.Sprintf(
			"pack %q already contains non-catalog type %q; catalog install will not rewrite an unrelated pack — choose a different pack name",
			opts.Name, conflict))
	}

	union, removed := planCatalogUnion(installed, requested, replace)
	if len(union) == 0 {
		return nil, apperror.NewBadRequest("no catalog types requested; name at least one type")
	}

	// A name that another pack provides is the same type, not a second one, so
	// installing it would take the name over: the catalog's declaration becomes
	// the live definition and the catalog pack owns it. Refuse unless the caller
	// named it in extend; nothing about that takeover is implicit.
	extendSet := make(map[string]bool, len(extend))
	for _, name := range extend {
		extendSet[name] = true
	}
	if conflicts := catalogTypeConflicts(compiled, catalogTypes, requested, opts.Name, extendSet); len(conflicts) > 0 {
		return nil, apperror.NewBadRequest(catalogConflictMessage(conflicts))
	}
	if unknown := catalogExtendUnknown(extend, requested); len(unknown) > 0 {
		return nil, apperror.NewBadRequest(fmt.Sprintf(
			"extend names types that were not requested: %s", strings.Join(unknown, ", ")))
	}

	proj := catalog.Project(cat, union)
	if len(proj.Types) == 0 {
		return nil, apperror.NewBadRequest("no catalog types requested or installed; name at least one type")
	}

	manifest := catalogPack(proj, opts)
	if len(manifest.ObjectTypes) == 0 {
		// The projection collapsed to the reserved root alone. That can no longer
		// be a root the caller named — that refusal runs above, before the union
		// — so this is the derived root: a project whose catalog pack holds
		// nothing but the stale pre-#1515 root row, asked for a name the catalog
		// does not know. There is no row to install and no type to declare, so
		// the request would only rewrite the pack to empty. The root stays
		// implicit (design D3); a caller that named it got the refusal above.
		return nil, apperror.NewBadRequest(fmt.Sprintf(
			"the catalog projection names only the reserved root %q, which is implicit and has no row to install; name at least one type below it",
			catalog.RootTypeName))
	}
	pack, created, err := s.resolvePack(ctx, projectID, OriginUser, manifest)
	if err != nil {
		return nil, err
	}
	assign, err := s.schemasSvc.AssignPack(ctx, projectID, userID, &schemas.AssignPackRequest{
		SchemaID:      pack.ID,
		MergeTypes:    extend,
		AutoUninstall: true,
	})
	if err != nil {
		return nil, err
	}

	// The projection is this install's report of the ancestor closure. The
	// registry's own ProjectedTypes is empty here because the catalog pack
	// declares the ancestors (#1433), so reporting it would drop the ancestors
	// the caller can see in the pack. What the registry refused to write — a
	// name another pack owns, or a declaration the project retired — has no row
	// from this install: it is reported under Refused, never Types or
	// ProjectedTypes.
	var merged []string
	if assign != nil {
		merged = assign.MergedTypes
	}
	res := describeCatalogInstall(pack.ID, created, proj, installed, catalogRefusedTypes(assign), removed)
	res.Merged = merged
	return res, nil
}

// catalogPack converts a projection into the schema pack the apply path
// consumes. Deferred relationships are excluded by construction.
//
// The pack never declares the reserved root. The root is implicit in every
// project (design D3): it resolves as a parent and as a terminal ancestor
// whether or not a row exists, so declaring it would materialise a synthetic
// registry row that the compiled view, the extraction allowlist, discovery's
// existing-type list and the Schema page would present as an installed type.
// The projection still carries the root — every ancestor chain resolves through
// it — but the pack declares the types below it.
func catalogPack(p catalog.Projection, opts CatalogPackOptions) PackManifest {
	name := opts.Name
	if name == "" {
		name = "catalog"
	}
	version := opts.Version
	if version == "" {
		version = "1.0.0"
	}
	return PackManifest{
		Name:              name,
		Version:           version,
		Description:       opts.Description,
		Author:            opts.Author,
		ObjectTypes:       catalogObjectTypeDefs(withoutReservedRoot(p.Types)),
		RelationshipTypes: catalogRelationshipDefs(p.Relationships),
	}
}

// withoutReservedRoot returns the projection's types minus the reserved root,
// which is implicit in every project and never a pack declaration (design D3).
// The caller's slice is not mutated.
//
// It is still load-bearing now that a request may not name the root: an
// additive install projects the union of the request and what the catalog pack
// already holds, and a project installed in the #1433–#1515 window holds a root
// declaration in its stored pack, so the root can enter the projection from the
// derived side. Dropping it there is what re-declares no root row for such a
// project; the reconciliation pass's backfill removes the stored declaration
// (object-type-hierarchy task 2.14).
func withoutReservedRoot(types []catalog.Type) []catalog.Type {
	out := make([]catalog.Type, 0, len(types))
	for _, t := range types {
		if t.Name == catalog.RootTypeName {
			continue
		}
		out = append(out, t)
	}
	return out
}

// catalogObjectTypeDefs converts catalog types to the pack definition shape.
func catalogObjectTypeDefs(types []catalog.Type) []ObjectTypeDef {
	out := make([]ObjectTypeDef, 0, len(types))
	for _, t := range types {
		out = append(out, ObjectTypeDef{
			Name:        t.Name,
			Label:       t.Label,
			Description: t.Description,
			Category:    t.Category,
			Parent:      t.Parent,
			Properties:  t.Properties,
			Required:    t.Required,
			Labels:      t.Labels,
			UI:          t.UI,
		})
	}
	return out
}

// catalogRelationshipDefs converts catalog relationships to the pack shape.
func catalogRelationshipDefs(rels []catalog.Relationship) []RelationshipTypeDef {
	out := make([]RelationshipTypeDef, 0, len(rels))
	for _, r := range rels {
		out = append(out, RelationshipTypeDef{
			Name:        r.Name,
			Label:       r.Label,
			Description: r.Description,
			SourceType:  r.SourceType,
			TargetType:  r.TargetType,
			Properties:  r.Properties,
			Required:    r.Required,
		})
	}
	return out
}

// catalogTypeOwners maps each effective compiled object type to the pack that
// provides it. Compiled types are ordered by assignment and every losing
// same-name declaration is flagged Shadowed, so the unshadowed row is the
// definition the project actually resolves.
func catalogTypeOwners(compiled *schemas.CompiledTypesResponse) map[string]string {
	owners := make(map[string]string)
	if compiled == nil {
		return owners
	}
	for _, t := range compiled.ObjectTypes {
		if t.Shadowed || t.SchemaName == "" {
			continue
		}
		owners[t.Name] = t.SchemaName
	}
	return owners
}

// catalogTypeConflicts reports the requested catalog types whose name another
// pack already provides and whose takeover the caller did not accept via extend.
func catalogTypeConflicts(compiled *schemas.CompiledTypesResponse, catalogTypes map[string]bool, requested []string, packName string, extend map[string]bool) []CatalogTypeConflict {
	owners := catalogTypeOwners(compiled)
	var out []CatalogTypeConflict
	seen := make(map[string]bool, len(requested))
	for _, name := range requested {
		if seen[name] || extend[name] || !catalogTypes[name] {
			// Unknown names are reported by catalog.Project; a name the caller
			// accepted is taken over on purpose.
			continue
		}
		seen[name] = true
		if owner, ok := owners[name]; ok && owner != packName {
			out = append(out, CatalogTypeConflict{Name: name, OwnerPack: owner})
		}
	}
	return out
}

// catalogExtendUnknown returns the extend names that were not requested; they
// would be silently ignored otherwise.
func catalogExtendUnknown(extend, requested []string) []string {
	inRequest := make(map[string]bool, len(requested))
	for _, name := range requested {
		inRequest[name] = true
	}
	var out []string
	for _, name := range extend {
		if !inRequest[name] {
			out = append(out, name)
		}
	}
	return out
}

// catalogRequestedReservedRoot returns the caller-supplied spellings that name
// the reserved root, deduplicated by folded spelling and in request order.
//
// The match folds case. That is not wider than the registry: every gate that
// refuses the root in a type declaration folds too — a create
// (schemas.ValidateCreateTypeName), a pack declaration
// (reservedRootDeclarationProblems) and a pack install
// (refuseReservedRootInstall). Two matchers stay exact on purpose, and neither is
// a type-declaration gate: the reconciler matches a stored row's spelling, so a
// pre-existing row spelled `THING` is an ordinary type; and an agent's
// `objectTypes` allowlist refuses only the exact spelling, because a case variant
// there may name a live project type adopted by the root
// (agents.ValidateObjectTypesAllowlist). On this path a spelling that differs
// from the root only in case can only be one of two things — the caller meant the
// root, which must be refused, or the name is not a catalogue type at all, which
// the projection would report under `unknown` and install nothing for. So one
// clear refusal loses nothing that would have installed, and it is better than
// answering a caller who meant the root with "unknown type". The one behaviour
// this widens is a mixed request: `{"thing","Movie"}` changes from 200 with
// `unknown=["thing"]` to 400.
//
// It is deliberately a function over the request alone. The install derives a
// larger set from the projection and from what the project already holds, and
// that set may legitimately contain the root: a project installed between #1433
// and #1515 still carries the root row and the stored pack declaration that
// window wrote, and the reconciliation pass's backfill converges it (task 2.14)
// rather than this path. Only a name the caller supplied is a reason to refuse.
func catalogRequestedReservedRoot(requested []string) []string {
	var out []string
	seen := make(map[string]bool, len(requested))
	for _, name := range requested {
		trimmed := strings.TrimSpace(name)
		if !strings.EqualFold(trimmed, catalog.RootTypeName) {
			continue
		}
		folded := strings.ToLower(trimmed)
		if seen[folded] {
			continue
		}
		seen[folded] = true
		out = append(out, trimmed)
	}
	return out
}

// catalogReservedRootMessage is the one explanation for every request that
// names the reserved root, whether it names it alone or beside other types.
// Both shapes get byte-identical text on purpose: the refusal is about the
// caller's names, not about how many of them the projection would have kept, so
// a client that sends the root beside another type learns the same rule and the
// same consequence as one that sends the root alone — the whole request installs
// nothing, which is what stops the silent drop #1515 left behind.
func catalogReservedRootMessage(named []string) string {
	quoted := make([]string, 0, len(named))
	for _, name := range named {
		quoted = append(quoted, fmt.Sprintf("%q", name))
	}
	return fmt.Sprintf(
		"requested types name the reserved root %s: the root is implicit and cannot be installed — it resolves as a parent and as a terminal ancestor without a registry row and its general-object core is built in, so it cannot be installed, alone or beside other types. The request is refused as a whole, so nothing is installed and no other requested name is silently dropped; remove it from \"types\" and retry",
		strings.Join(quoted, ", "))
}

// catalogConflictMessage names every refused type and its owning pack, and the
// flag that accepts the takeover.
func catalogConflictMessage(conflicts []CatalogTypeConflict) string {
	parts := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		parts = append(parts, fmt.Sprintf("%s (already provided by pack %q)", c.Name, c.OwnerPack))
	}
	return fmt.Sprintf(
		"catalog types not installed: %s — a project keeps one type per name and resolves it from the newest install, so installing it would replace that pack's definition with the catalog's; list the names in \"extend\" to install the catalog's definition deliberately",
		strings.Join(parts, ", "))
}

// catalogInstalledTypes returns the object-type names already contributed by the
// named catalog pack in a project's compiled view. It is the reconcile input.
func catalogInstalledTypes(compiled *schemas.CompiledTypesResponse, packName string) []string {
	if compiled == nil || packName == "" {
		return nil
	}
	out := make([]string, 0, len(compiled.ObjectTypes))
	seen := make(map[string]bool, len(compiled.ObjectTypes))
	for _, t := range compiled.ObjectTypes {
		if t.SchemaName != packName || seen[t.Name] {
			continue
		}
		seen[t.Name] = true
		out = append(out, t.Name)
	}
	return out
}

// planCatalogUnion computes the desired type set for an install. Additive
// (replace=false) keeps every installed type and adds the request. Replace
// (replace=true) makes the request authoritative and reports the installed
// types that will be dropped.
func planCatalogUnion(installed, requested []string, replace bool) (union, removed []string) {
	dedupe := func(in []string) []string {
		seen := make(map[string]bool, len(in))
		out := make([]string, 0, len(in))
		for _, s := range in {
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
		return out
	}

	if replace {
		union = dedupe(requested)
		want := make(map[string]bool, len(union))
		for _, s := range union {
			want[s] = true
		}
		for _, s := range dedupe(installed) {
			if !want[s] {
				removed = append(removed, s)
			}
		}
		return union, removed
	}
	return dedupe(append(append([]string{}, installed...), requested...)), nil
}

// catalogRemovedTypes narrows planCatalogUnion's request-vs-installed drop set
// to the names this install actually stops declaring.
//
// planCatalogUnion stays a pure request-vs-installed diff on purpose: its job is
// the union Project is called with, and its unit table pins that. It runs before
// the projection exists, so it cannot know which installed names the new pack
// still declares. The reporting subtraction therefore belongs where the
// projection is known — the report builder, describeCatalogInstall — rather than
// in the planner.
//
// A name survives unless the projection dropped it, because the pack is built
// from the projection (catalogPack declares withoutReservedRoot(p.Types)): every
// projected name is a declaration the install keeps. The case that makes this
// load-bearing is a replace that drops one requested type while another still
// needs a shared ancestor (install {"Movie","Person"} then replace {"Movie"}:
// Person is genuinely dropped, CreativeWork is re-declared for Movie and must
// not be reported).
//
// The reserved root is always kept. The pack never declares it (design D3) and
// the install writes no row for it, so an install can never remove it; a project
// still carrying the pre-#1515 root row therefore must not report Thing, even
// though the compiled view the install reads lists it. Converging that row is
// the reconciliation pass's backfill (object-type-hierarchy task 2.14), not this
// path.
func catalogRemovedTypes(raw []string, p catalog.Projection) []string {
	if len(raw) == 0 {
		return raw
	}
	kept := make(map[string]bool, len(p.Types)+1)
	for _, t := range p.Types {
		kept[t.Name] = true
	}
	kept[catalog.RootTypeName] = true
	out := make([]string, 0, len(raw))
	for _, name := range raw {
		if kept[name] {
			continue
		}
		out = append(out, name)
	}
	return out
}

// catalogPackConflict reports the first installed type that is not part of the
// catalog — evidence the named pack is not a catalog pack.
func catalogPackConflict(catalogTypes map[string]bool, installed []string) (string, bool) {
	for _, name := range installed {
		if !catalogTypes[name] {
			return name, true
		}
	}
	return "", false
}

// catalogRefusedTypes returns the names the registry's plan refused to write,
// deduplicated: a type another pack owns (skipped), a declaration the project
// retired, and the shadowed detail of a skip. A refused name has no row from
// this install, so it is reported under neither Types nor ProjectedTypes.
//
// A requested name cannot reach SkippedTypes through InstallCatalog:
// catalogTypeConflicts refuses such a request with a 400 before the assign, so
// the skipped path is only reachable for a projected ancestor.
//
// A requested name the project has RETIRED reaches RetiredTypes and is reported
// under Refused like every other refusal (see describeCatalogInstall), so it is
// never silently dropped: it is subtracted from Types and ProjectedTypes and
// named in the report. Types' refusal subtraction is proven load-bearing by that
// retired case in TestDescribeCatalogInstallSeparatesProjectionsAndRefusals:
// before #1559 the name was subtracted from Types with no list of its own, so the
// caller saw a short Types with no explanation.
func catalogRefusedTypes(assign *schemas.AssignPackResult) []string {
	if assign == nil {
		return nil
	}
	seen := make(map[string]bool, len(assign.SkippedTypes)+len(assign.RetiredTypes)+len(assign.ShadowedTypes))
	var out []string
	add := func(names []string) {
		for _, name := range names {
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	add(assign.SkippedTypes)
	add(assign.RetiredTypes)
	shadowed := make([]string, 0, len(assign.ShadowedTypes))
	for _, s := range assign.ShadowedTypes {
		shadowed = append(shadowed, s.TypeName)
	}
	add(shadowed)
	return out
}

// describeCatalogInstall builds the install report from the projection.
// installed is what the catalog pack held before this install, and refused names
// the types the registry refused to write (see catalogRefusedTypes). Every refused
// name is reported under Refused and subtracted from Types and ProjectedTypes, so
// a caller can see why a name it sent has no row instead of finding it silently
// dropped.
//
// ProjectedTypes is the ancestors this install newly wrote a row for: the
// projection's added ancestors that are below the reserved root (which has no
// row, design D3), that the registry did not refuse, and that the pack did not
// already hold. Every name in it is one the caller did not request, in catalogue
// declaration order (deterministic, not topologically sorted).
//
// The installed subtraction is what makes the field mean "materialised" under
// replace. An additive install passes installed ∪ requested to Project, so a
// held ancestor is a requested name there and never appears in Projected; a
// replace install passes the request alone (planCatalogUnion), so a held
// ancestor does appear in Projected even though its row is untouched. It stays
// out of Types below because the caller did not request it, and out of
// ProjectedTypes because nothing was written.
//
// Types is the rest of the projection below the root. In additive mode that is
// the requested ∪ already-provided set; with replace the request is
// authoritative and the union is the request, so it is the requested set (minus
// any refused name).
//
// removed is planCatalogUnion's request-vs-installed drop set. It is narrowed
// here, against the projection, to what the install actually stops declaring:
// the projection is the new pack's source, so a projected name survives (see
// catalogRemovedTypes).
func describeCatalogInstall(packID string, created bool, p catalog.Projection, installed, refused, removed []string) *CatalogInstallResult {
	res := &CatalogInstallResult{
		PackID:   packID,
		Created:  created,
		Removed:  catalogRemovedTypes(removed, p),
		Unknown:  p.Unknown,
		Problems: p.Problems,
	}
	refusedSet := make(map[string]bool, len(refused))
	for _, name := range refused {
		if name == "" || refusedSet[name] {
			continue
		}
		refusedSet[name] = true
		res.Refused = append(res.Refused, name)
	}
	held := make(map[string]bool, len(installed))
	for _, name := range installed {
		held[name] = true
	}
	// added is every ancestor the closure put in the report — excluded from Types
	// whether or not this install wrote it. Only the ones below the root, not
	// refused and not already held are reported as newly materialised.
	added := make(map[string]bool, len(p.Projected))
	for _, name := range p.Projected {
		if name == catalog.RootTypeName || refusedSet[name] {
			continue
		}
		added[name] = true
		if held[name] {
			continue
		}
		res.ProjectedTypes = append(res.ProjectedTypes, name)
	}
	for _, t := range p.Types {
		if t.Name == catalog.RootTypeName || added[t.Name] || refusedSet[t.Name] {
			continue
		}
		res.Types = append(res.Types, t.Name)
	}
	for _, r := range p.Relationships {
		res.Relationships = append(res.Relationships, fmt.Sprintf("%s(%s->%s)", r.Name, r.SourceType, r.TargetType))
	}
	for _, r := range p.Deferred {
		res.Deferred = append(res.Deferred, fmt.Sprintf("%s(%s->%s)", r.Name, r.SourceType, r.TargetType))
	}
	return res
}

// CatalogInstallRequest is the HTTP body for POST /api/blueprints/catalog/install.
type CatalogInstallRequest struct {
	Types       []string `json:"types"`
	Name        string   `json:"name,omitempty"`
	Version     string   `json:"version,omitempty"`
	Description string   `json:"description,omitempty"`
	Author      string   `json:"author,omitempty"`
	// Replace makes Types authoritative: catalog types omitted from Types are
	// removed from the pack, deactivating their relationships.
	Replace bool `json:"replace,omitempty"`
	// Extend names requested types the caller accepts installing under the
	// catalog's definition even though another pack already provides the name.
	// Without it such a request is refused: the project resolves one type per
	// name from the newest install, so installing the name replaces the live
	// definition with the catalog's declaration and moves the type to the
	// catalog pack. The registry schema is merged additively (existing property
	// definitions win), but properties only the other pack declared are not
	// part of the catalog's version.
	Extend []string `json:"extend,omitempty"`
}
