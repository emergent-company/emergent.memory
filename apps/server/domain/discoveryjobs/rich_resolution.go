package discoveryjobs

// The create_rich* finalize paths' resolution pass (task 5.6, design D13).
//
// create_rich, create_rich_combined and create_rich_sequential all ask the model
// for a whole object-type pack from the document text and install it in one
// call. Unlike the automatic discovery run, they never received the project's
// existing types, so a generated "Person" that the project already holds as a
// child of Agent was installed as a second, parentless type under the reserved
// root — the same defect #1620 fixed for the included-types path, on the three
// modes nobody routes through it.
//
// resolveGeneratedPack runs the generated set through the same branches the run
// and the included-types path run — the semantic classifier, the spelling
// resolver, and the catalogue parent — then reuses the project's stored edge
// for a name it already holds. A generated type that cannot be placed at all (a
// name that collides with the reserved root, a declared parent that resolves
// nowhere) is excluded from the pack and returned as a blocked report instead of
// being installed as a root child.
//
// The review status is a decision, not a copied literal: every mode here is a
// caller-initiated finalize — reached by the MCP finalize-discovery tool, and,
// for create_rich_combined, by the remember agent's own prompt
// (domain/agents/remember_experiments.go), which is that mode's main caller. The
// caller has already chosen to install, so the pack is created with
// richFinalizePendingReview. What makes that immediate install safe is the
// resolution below, not a later review step.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/pkg/typehygiene"
)

// richFinalizePendingReview is the pending_review flag a create_rich* pack is
// created with. The value is unchanged from before this pass: each of the three
// modes carried a bare `false`, and a caller-initiated finalize that generates
// and installs in one request is not a review candidate — the sibling `create`
// mode is `false` for the same reason. What this PR changes is only the
// spelling: one named value the three modes share, instead of three literals
// that could drift from each other.
const richFinalizePendingReview = false

// BlockedGeneratedType is one generated type a create_rich* finalize refused to
// install, with the reason it could not be placed. It is recorded on the job as
// a blocked candidate row, never written into the pack, and it is returned to
// the caller in the finalize response: the caller is the party that asked for
// the type, and the candidate row alone has no reader (the job's candidate
// listings filter by status and none of them asks for CandidateStatusBlocked).
type BlockedGeneratedType struct {
	TypeName string `json:"type_name"`
	Reason   string `json:"reason"`
}

// blockedTypesMessageSuffix names the refused types in a finalize message, so a
// caller that only reads Message still learns the pack is smaller than the
// generation — the message used to report the installed count and stop, leaving
// a caller that asked for six types and got five with no way to see the sixth.
// The per-type reason travels in the response's BlockedTypes field.
func blockedTypesMessageSuffix(blocked []BlockedGeneratedType) string {
	if len(blocked) == 0 {
		return ""
	}
	names := make([]string, 0, len(blocked))
	for _, entry := range blocked {
		names = append(names, strconv.Quote(entry.TypeName))
	}
	if len(blocked) == 1 {
		return fmt.Sprintf("; 1 generated type was not installed: %s", names[0])
	}
	return fmt.Sprintf("; %d generated types were not installed: %s",
		len(blocked), strings.Join(names, ", "))
}

// richPackResolution is the converged pack a create_rich* finalize installs,
// plus the proposals it refused and why.
type richPackResolution struct {
	ObjectTypeSchemas JSONMap
	UIConfigs         JSONMap
	// Extensions are generated types that resolved onto a registered type with a
	// definition the registration does not declare. The pack carries the
	// registered definition; the difference is reported, never written (the same
	// rule as task 5.4's reconcile).
	Extensions []TypeExtension
	// Blocked are generated types excluded from the pack because they could not
	// be placed in the project's tree.
	Blocked []BlockedGeneratedType
	// Renames maps a folded generated spelling onto the canonical name it
	// converged to, so a caller can carry the convergence onto the references
	// that name other types (a relationship type's endpoints, a declared
	// parent) instead of leaving them pointing at a name the pack no longer
	// declares.
	Renames map[string]string
}

// resolveGeneratedPack receives the project's existing types with parents,
// resolves each generated type through the discovery run's pass, and returns the
// pack to install. A type read failure is returned as an error; a refusal is a
// report, not a failure, so one unplaceable type never fails the whole finalize.
func (s *Service) resolveGeneratedPack(
	ctx context.Context,
	projectID uuid.UUID,
	generated JSONMap,
	uiConfigs JSONMap,
) (richPackResolution, error) {
	resolution := richPackResolution{
		ObjectTypeSchemas: generated,
		UIConfigs:         uiConfigs,
		Renames:           map[string]string{},
	}
	if len(generated) == 0 {
		return resolution, nil
	}

	registered, current, err := s.projectSchemaState(ctx, projectID)
	if err != nil {
		return resolution, fmt.Errorf("read the project's schema state: %w", err)
	}
	registeredNames := registeredTypeNames(registered)
	registeredByKey := make(map[string]RegisteredType, len(registered))
	for _, reg := range registered {
		registeredByKey[foldedTypeName(reg.Name)] = reg
	}

	// Convert the generated definitions into the type the pass consumes, keeping
	// the type-level extras (the model writes a `description`) so rebuilding the
	// pack does not drop them.
	names := sortedMapKeys(generated)
	discovered := make([]DiscoveredType, 0, len(names))
	extras := make(map[string]JSONMap, len(names))
	for _, name := range names {
		def := asPropertyMap(generated[name])
		properties := asPropertyMap(def["properties"])
		if properties == nil {
			properties = map[string]any{}
		}
		discovered = append(discovered, DiscoveredType{
			TypeName:           name,
			Description:        stringFieldValue(def, "description"),
			Parent:             stringFieldValue(def, "parent"),
			Properties:         properties,
			RequiredProperties: stringList(def["required"]),
		})
		extra := make(JSONMap)
		for key, value := range def {
			switch key {
			case "type", "required", "properties", "parent":
				continue
			}
			extra[key] = value
		}
		extras[foldedTypeName(name)] = extra
	}

	// Branch 1: the semantic classifier the discovery run runs first. It is a
	// no-op when no classifier is injected, and its failure is the classifier's
	// to log — a finalize is not failed by an unavailable classifier.
	discovered = s.mergeSemanticallySimilarTypes(ctx, discovered, registeredNames, current)
	for _, t := range discovered {
		recordRename(resolution.Renames, t.ProposedName, t.TypeName)
	}

	// Branch 2: the spelling/plural/synonym resolver, built exactly as the run's
	// reconcile builds it — registered names first, then the current pack's.
	resolver := typehygiene.NewResolver()
	for _, name := range registeredNames {
		resolver.Add(name)
	}
	if current != nil {
		for _, name := range sortedMapKeys(current.ObjectTypeSchemas) {
			resolver.ResolveOrAdd(name)
		}
	}
	for i := range discovered {
		proposed := discovered[i].TypeName
		discovered[i].TypeName = resolver.ResolveOrAdd(proposed)
		if discovered[i].ProposedName == "" {
			discovered[i].ProposedName = proposed
		}
		recordRename(resolution.Renames, proposed, discovered[i].TypeName)
	}
	// A generated type may declare another generated type as its parent under a
	// spelling that converged above; carry the convergence onto the edge before
	// the placement check, or a child of a renamed parent would look unplaceable.
	for i := range discovered {
		if canonical, ok := resolution.Renames[foldedTypeName(discovered[i].Parent)]; ok {
			discovered[i].Parent = canonical
		}
	}
	merged := mergeDiscoveredTypes(discovered)

	// Branch 3: the catalogue's parent edge, the same pass the included-types
	// path runs. A registered name keeps the edge below, not the catalogue's.
	merged = s.applyCatalogParents(merged, registeredNames)

	// A declared parent is placed against the scope the install tree can resolve
	// it in: the project's live rows, this pack's own types, and the shipped
	// catalogue — not the discovery taxonomy, which the built-in packs feed and
	// which therefore can carry a type this project does not hold (the install
	// tree cannot resolve one: CatalogueView is keyed on the shipped catalogue
	// alone). An edge the install tree cannot resolve is repaired to the
	// reserved root at the next reconciliation, which is the second root child
	// this pass exists to prevent, so such a type is refused here instead of
	// written.
	catalogueParents := s.catalogueParentScope()

	// Placement is decided to a fixpoint: refusing a type can strand a child of
	// it, so a type whose parent is only declared by another refused type is
	// refused as well rather than installed with a dangling edge.
	survivors := make([]bool, len(merged))
	for i := range merged {
		key := foldedTypeName(merged[i].TypeName)
		if key == "" {
			continue
		}
		if key == foldedTypeName(catalog.RootTypeName) {
			resolution.Blocked = append(resolution.Blocked, BlockedGeneratedType{
				TypeName: merged[i].TypeName,
				Reason:   fmt.Sprintf("the name collides with the reserved root type %s", catalog.RootTypeName),
			})
			continue
		}
		survivors[i] = true
	}
	for changed := true; changed; {
		changed = false
		live := survivingSpellings(merged, survivors)
		for i := range merged {
			if !survivors[i] {
				continue
			}
			// A registered name is placed by the project's own row, not by the
			// declaration: the write path below overwrites its edge with
			// reg.Parent, so a declared parent on that name is not a placement
			// input at all. Resolving it anyway refused a type the project
			// already holds — the pack lost a name it was meant to reuse and a
			// refusal was recorded for a type that was never unplaceable.
			if _, registered := registeredByKey[foldedTypeName(merged[i].TypeName)]; registered {
				continue
			}
			parent := strings.TrimSpace(merged[i].Parent)
			if parent == "" || strings.EqualFold(parent, catalog.RootTypeName) {
				continue
			}
			parentKey := foldedTypeName(parent)
			if _, ok := registeredByKey[parentKey]; ok {
				continue
			}
			if _, ok := catalogueParents[parentKey]; ok {
				continue
			}
			if _, ok := live[parentKey]; ok {
				continue
			}
			survivors[i] = false
			changed = true
			resolution.Blocked = append(resolution.Blocked, BlockedGeneratedType{
				TypeName: merged[i].TypeName,
				Reason: fmt.Sprintf(
					"the parent %q resolves in neither the project's registered types, the catalogue, nor a type this generated pack installs", parent),
			})
		}
	}

	// installable maps a folded name to the spelling the installed pack carries,
	// which is what a surviving child's edge must be normalised onto.
	installable := survivingSpellings(merged, survivors)

	objectSchemas := make(JSONMap, len(merged))
	convergedUI := make(JSONMap, len(merged))
	for i, t := range merged {
		if !survivors[i] {
			continue
		}
		key := foldedTypeName(t.TypeName)
		// Normalise the declared edge onto a spelling the install tree resolves:
		// a catalogue label or alias becomes the catalogue's canonical name, and
		// a registered or generated spelling becomes the one that is installed.
		// Passing a label through verbatim would write an edge nothing resolves.
		if parent := strings.TrimSpace(t.Parent); parent != "" {
			parentKey := foldedTypeName(parent)
			switch {
			case parentKey == foldedTypeName(catalog.RootTypeName):
				t.Parent = catalog.RootTypeName
			default:
				if reg, ok := registeredByKey[parentKey]; ok {
					t.Parent = reg.Name
				} else if spelling, ok := installable[parentKey]; ok {
					t.Parent = spelling
				} else if canonical, ok := catalogueParents[parentKey]; ok {
					t.Parent = canonical
				}
			}
		}

		definition := s.generatedDefinition(t, extras)
		if reg, ok := registeredByKey[key]; ok {
			// A generated name the project already holds is a reuse: the pack
			// carries the registered declaration (verbatim except for the edge,
			// which the compiled read needs) so the install does not widen the
			// type silently. A differing proposal is reported, never written.
			proposal := definition
			if declared, readable := registeredDefinitionMap(reg); readable {
				definition = declared
				if extension, different := extensionFor(t.TypeName, proposal, declared, t); different {
					resolution.Extensions = append(resolution.Extensions, extension)
				}
			}
			// The project's stored edge is the tree's edge: a generated type that
			// resolves onto a registered name must not become a second root child.
			if parent := strings.TrimSpace(reg.Parent); parent != "" {
				definition["parent"] = parent
			} else {
				delete(definition, "parent")
			}
		}
		objectSchemas[t.TypeName] = definition
		if config, ok := lookupUIConfig(uiConfigs, t.TypeName, t.ProposedName); ok {
			convergedUI[t.TypeName] = config
		}
	}

	resolution.ObjectTypeSchemas = objectSchemas
	resolution.UIConfigs = convergedUI
	return resolution, nil
}

// generatedDefinition rebuilds one pack-shaped definition from the converged
// type, re-attaching the type-level extras the generator wrote. The converged
// type's properties/required are authoritative: they are the merged set when two
// generated spellings collapsed onto one name.
func (s *Service) generatedDefinition(t DiscoveredType, extras map[string]JSONMap) map[string]any {
	definition := map[string]any{
		"type":        "object",
		"description": t.Description,
		"required":    t.RequiredProperties,
		"properties":  t.Properties,
	}
	if t.Parent != "" {
		definition["parent"] = t.Parent
	}
	for _, key := range []string{foldedTypeName(t.TypeName), foldedTypeName(t.ProposedName)} {
		for extraKey, value := range extras[key] {
			if _, present := definition[extraKey]; present {
				continue
			}
			definition[extraKey] = value
		}
	}
	return definition
}

// registeredDefinitionMap decodes a registered type's declared json_schema into a
// mutable pack-shaped map. An unreadable declaration is not readable: the caller
// then keeps the generated definition rather than refusing the type on a row it
// cannot read, the same fallback the reconcile makes.
func registeredDefinitionMap(reg RegisteredType) (JSONMap, bool) {
	if len(reg.Definition) == 0 {
		return nil, false
	}
	declared := asPropertyMap(reg.Definition)
	if declared == nil {
		var decoded JSONMap
		if err := json.Unmarshal(reg.Definition, &decoded); err != nil || decoded == nil {
			return nil, false
		}
		declared = decoded
	}
	return declaredDefinition(declared), true
}

// catalogueParentScope maps every spelling the shipped catalogue answers for a
// declared parent to the canonical name the installed pack must record: each
// type's name, and each type's labels as aliases. A canonical name always wins
// over a label, so a label that happens to spell another type's name cannot
// retarget it.
//
// Only the shipped catalogue is in scope. The discovery taxonomy (s.taxonomy)
// is a different thing: blueprints.ListBuiltinObjectTypes feeds it, and that
// adds a shipped pack's object types (Task, Session, …) on top of the catalogue
// for every pack declaring `taxonomy: true` — no shipped pack declares it today,
// so the two currently coincide, but a future one would make the taxonomy wider
// than the install tree. An edge naming a type the project does not hold is one
// the install tree cannot resolve, so the taxonomy is not admitted here whatever
// it carries.
//
// The scope is the vocabulary schemas.CatalogueView carries: its keys are the
// folded canonical names of the shipped catalogue, so a canonical name is the
// only spelling an installed edge can carry. The labels are added on top of it
// so that a declared edge spelled as one can be mapped onto that name instead of
// being written verbatim.
func (s *Service) catalogueParentScope() map[string]string {
	scope := make(map[string]string)
	if s.catalog == nil {
		return scope
	}
	for _, t := range s.catalog.Types {
		if key := foldedTypeName(t.Name); key != "" {
			scope[key] = t.Name
		}
	}
	for _, t := range s.catalog.Types {
		for _, label := range t.Labels {
			key := foldedTypeName(label)
			if key == "" {
				continue
			}
			if _, claimed := scope[key]; claimed {
				continue
			}
			scope[key] = t.Name
		}
	}
	return scope
}

// survivingSpellings maps a folded name to the spelling of each type the pack
// will install, which is what an edge must be normalised onto.
func survivingSpellings(types []DiscoveredType, survivors []bool) map[string]string {
	spellings := make(map[string]string, len(types))
	for i := range types {
		if !survivors[i] {
			continue
		}
		if key := foldedTypeName(types[i].TypeName); key != "" {
			spellings[key] = types[i].TypeName
		}
	}
	return spellings
}

// foldedTypeName is the case- and space-insensitive key the resolver and the
// registry both compare names under.
func foldedTypeName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// recordRename remembers that a generated spelling converged onto another name,
// so references can follow it. A no-op for an unchanged or empty name.
func recordRename(renames map[string]string, from, to string) {
	key := foldedTypeName(from)
	if key == "" || key == foldedTypeName(to) || strings.TrimSpace(to) == "" {
		return
	}
	renames[key] = to
}

// resolveGeneratedRelationships carries the object-type convergence onto the
// generated relationship types' endpoints. A relationship type whose source or
// target was renamed would otherwise reference a name the installed pack no
// longer declares — the same dangling-reference problem resolveIncludedTypes
// fixes for a finalize request's relationships.
func resolveGeneratedRelationships(relationships JSONMap, renames map[string]string) JSONMap {
	if len(relationships) == 0 || len(renames) == 0 {
		return relationships
	}
	out := make(JSONMap, len(relationships))
	for name, raw := range relationships {
		entry := asPropertyMap(raw)
		if entry == nil {
			out[name] = raw
			continue
		}
		rewritten := make(map[string]any, len(entry))
		for key, value := range entry {
			rewritten[key] = value
		}
		for _, key := range []string{"sourceTypes", "targetTypes"} {
			endpoints := stringList(entry[key])
			if len(endpoints) == 0 {
				continue
			}
			for i, endpoint := range endpoints {
				if canonical, ok := renames[foldedTypeName(endpoint)]; ok {
					endpoints[i] = canonical
				}
			}
			rewritten[key] = endpoints
		}
		out[name] = rewritten
	}
	return out
}

// stringFieldValue reads a string field from a decoded definition, tolerating a
// value stored under any other type by returning "".
func stringFieldValue(def map[string]any, key string) string {
	value, _ := def[key].(string)
	return value
}

// lookupUIConfig finds a converged type's UI config under either the canonical
// name or the spelling the generator proposed, so collapsing two spellings onto
// one name does not drop the config the caller supplied.
func lookupUIConfig(uiConfigs JSONMap, names ...string) (any, bool) {
	for _, name := range names {
		if name == "" {
			continue
		}
		if config, ok := uiConfigs[name]; ok {
			return config, true
		}
	}
	return nil, false
}

// recordBlockedGeneratedTypes stores one candidate row per generated type a
// create_rich* finalize refused to install. TypeName is the refused type and
// extraction_context names the reason, so the refusal survives the request.
// Best-effort like recordCandidateExtensions: a failed insert is logged and
// never fails the finalize that already resolved the pack.
func (s *Service) recordBlockedGeneratedTypes(ctx context.Context, jobID uuid.UUID, blocked []BlockedGeneratedType) {
	if len(blocked) == 0 {
		return
	}
	for _, entry := range blocked {
		now := time.Now()
		candidate := &DiscoveryTypeCandidate{
			ID:                 uuid.New(),
			JobID:              jobID,
			TypeName:           entry.TypeName,
			Confidence:         0,
			InferredSchema:     JSONMap{},
			RequiredProperties: JSONArray{},
			ExampleInstances:   JSONArray{},
			ExtractionContext: strPtr(fmt.Sprintf(
				"Generated type %q was not installed: %s", entry.TypeName, entry.Reason)),
			Status:    CandidateStatusBlocked,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := s.repo.CreateTypeCandidate(ctx, candidate); err != nil {
			s.log.Error("failed to store a blocked generated type",
				slog.String("job_id", jobID.String()),
				slog.String("type_name", entry.TypeName),
				slog.Any("err", err))
		}
	}
}
