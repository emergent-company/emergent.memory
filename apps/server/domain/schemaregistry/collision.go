package schemaregistry

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// Case-insensitive type-name collisions, and their one supported repair.
//
// kb.project_object_schema_registry is keyed by (project_id, type_name) today, so
// a project can hold both "Person" and "person". The object-type hierarchy change
// makes (project_id, lower(type_name)) unique, which turns such a pair into a
// blocking migration finding: the index cannot be created over it, and picking a
// winner by SQL would strand one set of kb.graph_objects under a spelling the
// registry no longer holds.
//
// This file is the explicit operator repair the plan requires (design D8, task
// 2.10). It runs against the pre-migration schema, reports what it will do and
// changes nothing without --confirm, and it is the only place in the change that
// renames a *live* type (the migration only archives a retired row's spelling). It
// exists because the alternatives are silent stranding or a permanently blocked
// deploy.
//
// Two rules shape everything below:
//
//   - A pack is the definition payload: extraction builds its offered set from
//     the pack JSON, so renaming only the registry row leaves an active pack
//     offering a spelling with no definition behind it. The repair therefore
//     refuses a losing type that an active assignment still offers, and refuses a
//     *declared* winning type when the merge would add a property the pack does
//     not carry (that pack's next install would drop it).
//   - Every definition survives. Losing rows' version snapshots are re-pointed to
//     the winner and renumbered above the winner's highest version, never
//     overwritten, and the winner is advanced past them in the same transaction.

// Catalogue is the shipped vocabulary the repair needs: the exact spelling for
// each case-folded name, and each type's definition in the same shape the
// registry stores ({"type":"object","properties":...,"required":...}).
type Catalogue struct {
	// Spelling maps lower(type name) to the catalogue's spelling.
	Spelling map[string]string
	// Definitions maps a catalogue spelling to its registry-shaped definition.
	Definitions map[string]json.RawMessage
}

// CatalogueFrom builds the repair's Catalogue from the shipped catalogue. The
// command uses this; tests build a small Catalogue by hand.
func CatalogueFrom(cat *catalog.Catalog) Catalogue {
	out := Catalogue{
		Spelling:    make(map[string]string, len(cat.Types)),
		Definitions: make(map[string]json.RawMessage, len(cat.Types)),
	}
	for _, t := range cat.Types {
		out.Spelling[strings.ToLower(t.Name)] = t.Name
		def, err := json.Marshal(map[string]any{
			"type":        "object",
			"description": t.Description,
			"properties":  t.Properties,
			"required":    t.Required,
		})
		if err != nil {
			// The catalogue is embedded and validated at load; an encode failure
			// here is impossible for its map[string]any payloads, and dropping
			// one definition would be worse than the zero value.
			continue
		}
		out.Definitions[t.Name] = def
	}
	return out
}

// CaseCollisionRefusalError is returned when the repair cannot proceed without an
// operator or pack change. Reasons is never empty and every reason names what to
// fix.
type CaseCollisionRefusalError struct {
	Reasons []string
}

func (e *CaseCollisionRefusalError) Error() string {
	return "cannot resolve case collision:\n  - " + strings.Join(e.Reasons, "\n  - ")
}

// CaseCollisionCandidate is one side of a collision: the registry row as it is,
// with how much data moves with it.
type CaseCollisionCandidate struct {
	ID            string
	TypeName      string
	SchemaVersion int
	Source        string
	// Objects is the number of kb.graph_objects rows carrying this spelling,
	// including retired and branch rows: they all move.
	Objects int64
	// Versions is the number of historical snapshots the row owns.
	Versions int
}

// CaseCollisionRepair is one loser (or one lone row that case-matches the
// catalogue) folded onto a winner.
type CaseCollisionRepair struct {
	// Collision is the case-folded name the rows share.
	Collision string
	Winner    CaseCollisionCandidate
	Loser     CaseCollisionCandidate
	// Rename is set when Loser has no winner row: a lone spelling is renamed to
	// the catalogue's, merging the catalogue definition into it.
	Rename bool
	// AddedProperties are the loser's properties the winner lacked and gains.
	AddedProperties []string
	// NewlyRequired are the properties the merged definition requires that the
	// winner did not: the loser's own constraints are kept, so an existing
	// winner object that never carried one is still stored but fails the next
	// write's validation. The plan reports them rather than dropping them.
	NewlyRequired []string
	// LoserLiveConfig names the loser's live-column settings (enabled,
	// description, namespace, ui_config, extraction_config) that the pair
	// repair drops with its row. They survive in the carried snapshots, and
	// most are catalogued above, but a customized extraction config is worth
	// saying out loud before the operator confirms.
	LoserLiveConfig []string
	// CarriedFrom is the first version number the loser's snapshots occupy under
	// the winner, and is zero when Rename is set (a renamed row keeps its own
	// history in place). NextVersion is where the merged definition is recorded.
	CarriedFrom int
	NextVersion int
	// MergedDefinition is what the winner (or the renamed row) holds afterwards.
	MergedDefinition json.RawMessage
}

// CaseCollisionPlan is everything the repair would do for one project.
type CaseCollisionPlan struct {
	ProjectID string
	Repairs   []CaseCollisionRepair
}

// Empty reports whether the project has nothing to repair.
func (p *CaseCollisionPlan) Empty() bool { return len(p.Repairs) == 0 }

// CaseCollisionRepairer plans and applies the repair for one project at a time.
type CaseCollisionRepairer struct {
	db        bun.IDB
	catalogue Catalogue
}

// NewCaseCollisionRepairer builds a repairer over db with the shipped catalogue.
func NewCaseCollisionRepairer(db bun.IDB, catalogue Catalogue) *CaseCollisionRepairer {
	return &CaseCollisionRepairer{db: db, catalogue: catalogue}
}

// Plan reports what Apply would do and writes nothing. It returns the same
// refusals Apply would: a plan with a refusal would not run either.
func (r *CaseCollisionRepairer) Plan(ctx context.Context, projectID string) (*CaseCollisionPlan, error) {
	return r.plan(ctx, r.db, projectID)
}

// Apply executes the plan for one project in a single transaction, under the same
// advisory lock the ancestry reconciliation uses, so two runs cannot interleave.
// The plan is rebuilt inside the transaction, so what runs is what the database
// holds now, not what a previous report read.
func (r *CaseCollisionRepairer) Apply(ctx context.Context, projectID string) (*CaseCollisionPlan, error) {
	var applied *CaseCollisionPlan
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`SELECT pg_advisory_xact_lock(hashtext(?))`, projectID).Exec(ctx); err != nil {
			return fmt.Errorf("take advisory lock for project %s: %w", projectID, err)
		}
		plan, err := r.plan(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if err := r.execute(ctx, tx, plan); err != nil {
			return err
		}
		applied = plan
		return nil
	})
	if err != nil {
		return nil, err
	}
	return applied, nil
}

// registryRow is the subset of kb.project_object_schema_registry the repair reads.
type registryRow struct {
	ID            string          `bun:"id"`
	TypeName      string          `bun:"type_name"`
	SchemaVersion int             `bun:"schema_version"`
	Source        string          `bun:"source"`
	JSONSchema    json.RawMessage `bun:"json_schema"`
	// The live half of the row. A pair repair drops it with the loser, since
	// two type names cannot both keep a display config; the plan reports
	// whatever the loser had set rather than folding it into the winner.
	Enabled          bool            `bun:"enabled"`
	Description      *string         `bun:"description"`
	Namespace        *string         `bun:"namespace"`
	UIConfig         json.RawMessage `bun:"ui_config"`
	ExtractionConfig json.RawMessage `bun:"extraction_config"`
	CreatedAt        time.Time       `bun:"created_at"`
	UpdatedAt        time.Time       `bun:"updated_at"`
	// Folded is the database's own lower(type_name), so grouping here matches the
	// unique index the migration creates. Folding in Go would let a name the two
	// collations disagree about (a non-ASCII one) read as "no collision" while
	// the index creation still fails.
	Folded string `bun:"folded"`
}

type versionSummary struct {
	RegistryID string `bun:"registry_id"`
	Versions   int    `bun:"versions"`
	MaxVersion int    `bun:"max_version"`
}

func (r *CaseCollisionRepairer) plan(ctx context.Context, q bun.IDB, projectID string) (*CaseCollisionPlan, error) {
	var rows []registryRow
	// Every row is a candidate. This runs against the pre-hierarchy schema,
	// which has no superseded_at column, so a retired row cannot be excluded
	// here; by the same token the migration that adds the column has not run,
	// and it is that migration which makes a re-run unnecessary. A later
	// command run against the post-migration schema would see retired rows and
	// must filter superseded_at before retyping objects onto an archived
	// spelling.
	if err := q.NewRaw(`
		SELECT id, type_name, lower(type_name) AS folded, schema_version, source,
		       json_schema, enabled, description, namespace, ui_config,
		       extraction_config, created_at, updated_at
		FROM kb.project_object_schema_registry
		WHERE project_id = ?
		ORDER BY type_name, schema_version DESC, updated_at DESC, id DESC
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read type registry: %w", err)
	}

	plan := &CaseCollisionPlan{ProjectID: projectID}
	if len(rows) == 0 {
		return plan, nil
	}

	var versions []versionSummary
	if err := q.NewRaw(`
		SELECT registry_id, count(*) AS versions, max(schema_version) AS max_version
		FROM kb.project_object_schema_registry_versions
		WHERE project_id = ?
		GROUP BY registry_id
	`, projectID).Scan(ctx, &versions); err != nil {
		return nil, fmt.Errorf("read type version history: %w", err)
	}
	byRegistry := make(map[string]versionSummary, len(versions))
	for _, v := range versions {
		byRegistry[v.RegistryID] = v
	}

	var objectCounts []struct {
		Type  string `bun:"type"`
		Count int64  `bun:"count"`
	}
	if err := q.NewRaw(`
		SELECT type, count(*) AS count FROM kb.graph_objects
		WHERE project_id = ? GROUP BY type
	`, projectID).Scan(ctx, &objectCounts); err != nil {
		return nil, fmt.Errorf("count graph objects: %w", err)
	}
	objectsByType := make(map[string]int64, len(objectCounts))
	for _, c := range objectCounts {
		objectsByType[c.Type] = c.Count
	}

	assignments, err := loadPackAssignments(ctx, q, projectID)
	if err != nil {
		return nil, err
	}

	groups := groupByFoldedName(rows)
	var refusals []string
	foldedNames := make([]string, 0, len(groups))
	for name := range groups {
		foldedNames = append(foldedNames, name)
	}
	sort.Strings(foldedNames)

	for _, folded := range foldedNames {
		group := groups[folded]
		if len(group) == 1 {
			row := group[0]
			// The catalogue lookup folds with Go's ToLower, not the group key:
			// every catalogue name is ASCII, so a non-ASCII row can never match
			// one, and the group key is the database's fold.
			catalogueName, ok := r.catalogue.Spelling[strings.ToLower(row.TypeName)]
			if !ok || catalogueName == row.TypeName {
				continue
			}
			// A lone spelling that case-matches the catalogue: the one-row
			// shape (task 2.10). The migration reports it rather than failing;
			// this command renames it, which is why an operator runs it first.
			if reason := r.loneRowRefusals(row, catalogueName, assignments); reason != "" {
				refusals = append(refusals, reason)
				continue
			}
			if reason, err := retypeClash(ctx, q, projectID, catalogueName, row.TypeName); err != nil {
				return nil, err
			} else if reason != "" {
				refusals = append(refusals, reason)
				continue
			}
			repair, err := r.loneRepair(row, folded, catalogueName, byRegistry, objectsByType)
			if err != nil {
				refusals = append(refusals, err.Error())
				continue
			}
			plan.Repairs = append(plan.Repairs, repair)
			continue
		}

		winner, losers := chooseWinner(group, r.catalogueNameIn(group))
		merged := winner.JSONSchema
		// version is the highest version number the winner owns, counting both
		// its row and its snapshots. Carried snapshots start above it, so none
		// is ever overwritten.
		version := maxInt(winner.SchemaVersion, byRegistry[winner.ID].MaxVersion)
		var allAdded, allRequired []string
		for _, loser := range losers {
			loserVersions := byRegistry[loser.ID].Versions
			mergedNext, added, required, err := mergeDefinitions(merged, loser.JSONSchema, winner.TypeName, loser.TypeName)
			if err != nil {
				refusals = append(refusals, err.Error())
				continue
			}
			allAdded = append(allAdded, added...)
			allRequired = append(allRequired, required...)
			if reason := r.declaredWinnerRefusal(winner.TypeName, mergedNext, allAdded, assignments); reason != "" {
				refusals = append(refusals, reason)
				continue
			}
			if reason := lostTypeRefusal(loser, assignments); reason != "" {
				refusals = append(refusals, reason)
				continue
			}
			if reason, err := retypeClash(ctx, q, projectID, winner.TypeName, loser.TypeName); err != nil {
				return nil, err
			} else if reason != "" {
				refusals = append(refusals, reason)
				continue
			}
			repair := CaseCollisionRepair{
				Collision:        folded,
				Winner:           candidateOf(winner, byRegistry, objectsByType),
				Loser:            candidateOf(loser, byRegistry, objectsByType),
				AddedProperties:  added,
				NewlyRequired:    append([]string(nil), allRequired...),
				LoserLiveConfig:  droppedLiveConfig(loser),
				CarriedFrom:      version + 1,
				NextVersion:      version + loserVersions + 1,
				MergedDefinition: mergedNext,
			}
			plan.Repairs = append(plan.Repairs, repair)
			merged = mergedNext
			version = repair.NextVersion
		}
	}

	if len(refusals) > 0 {
		return nil, &CaseCollisionRefusalError{Reasons: refusals}
	}
	return plan, nil
}

// loneRepair builds the one-row shape: retype the objects, rename the row to the
// catalogue spelling, and merge the catalogue definition in at the next free
// version. No row is removed.
func (r *CaseCollisionRepairer) loneRepair(row registryRow, folded, catalogueName string, versions map[string]versionSummary, objects map[string]int64) (CaseCollisionRepair, error) {
	merged, added, required, err := mergeDefinitions(row.JSONSchema, r.catalogue.Definitions[catalogueName], row.TypeName, catalogueName)
	if err != nil {
		return CaseCollisionRepair{}, err
	}
	next := maxInt(row.SchemaVersion, versions[row.ID].MaxVersion) + 1
	loser := candidateOf(row, versions, objects)
	winner := loser
	winner.TypeName = catalogueName
	winner.SchemaVersion = next
	return CaseCollisionRepair{
		Collision:        folded,
		Winner:           winner,
		Loser:            loser,
		Rename:           true,
		AddedProperties:  added,
		NewlyRequired:    required,
		NextVersion:      next,
		MergedDefinition: merged,
	}, nil
}

// loneRowRefusals applies the pack rules to the one-row shape: the lone spelling
// is the loser, so it must not still be offered by an active assignment, and a
// pack that already declares the catalogue spelling must already carry what the
// merge adds — the same rule a declared winner gets.
func (r *CaseCollisionRepairer) loneRowRefusals(row registryRow, catalogueName string, assignments []packAssignment) string {
	if reason := lostTypeRefusal(row, assignments); reason != "" {
		return reason
	}
	merged, added, _, err := mergeDefinitions(row.JSONSchema, r.catalogue.Definitions[catalogueName], row.TypeName, catalogueName)
	if err != nil {
		return err.Error()
	}
	return r.declaredWinnerRefusal(catalogueName, merged, added, assignments)
}

// droppedLiveConfig names the loser's live-column settings that the pair repair
// drops with its row, so the operator sees a customized extraction config go
// before confirming. They are kept in the snapshots carried onto the winner.
func droppedLiveConfig(row registryRow) []string {
	var dropped []string
	if !row.Enabled {
		dropped = append(dropped, "disabled")
	}
	if row.Description != nil && strings.TrimSpace(*row.Description) != "" {
		dropped = append(dropped, "description")
	}
	if row.Namespace != nil && strings.TrimSpace(*row.Namespace) != "" {
		dropped = append(dropped, "namespace")
	}
	if len(row.UIConfig) > 0 && string(row.UIConfig) != "null" {
		dropped = append(dropped, "ui_config")
	}
	if len(row.ExtractionConfig) > 0 && string(row.ExtractionConfig) != "null" {
		dropped = append(dropped, "extraction_config")
	}
	return dropped
}

func candidateOf(row registryRow, versions map[string]versionSummary, objects map[string]int64) CaseCollisionCandidate {
	return CaseCollisionCandidate{
		ID:            row.ID,
		TypeName:      row.TypeName,
		SchemaVersion: row.SchemaVersion,
		Source:        row.Source,
		Objects:       objects[row.TypeName],
		Versions:      versions[row.ID].Versions,
	}
}

// groupByFoldedName groups rows by the database's lower(type_name), preserving
// the deterministic order the query returned (version, updated_at, id
// descending). The fold comes from the database so grouping matches the unique
// index the migration creates.
func groupByFoldedName(rows []registryRow) map[string][]registryRow {
	groups := make(map[string][]registryRow)
	for _, row := range rows {
		groups[row.Folded] = append(groups[row.Folded], row)
	}
	return groups
}

// catalogueNameIn returns the catalogue spelling one row of the group already
// uses, or "" when none does. Catalogue names are ASCII, so Go's fold is enough
// to decide the match even where the database's fold differs for other names.
func (r *CaseCollisionRepairer) catalogueNameIn(group []registryRow) string {
	for _, row := range group {
		if name, ok := r.catalogue.Spelling[strings.ToLower(row.TypeName)]; ok {
			return name
		}
	}
	return ""
}

// chooseWinner picks the survivor. A row spelled exactly like the catalogue wins,
// because that is the spelling every other project and the extraction prompt use;
// otherwise the same tiebreak the migration uses for exact duplicates applies —
// highest schema_version, then latest updated_at, then highest id — so one rule
// decides both the exact-duplicate retirement and this one.
func chooseWinner(group []registryRow, catalogueName string) (registryRow, []registryRow) {
	ordered := make([]registryRow, len(group))
	copy(ordered, group)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if (a.TypeName == catalogueName) != (b.TypeName == catalogueName) {
			return a.TypeName == catalogueName
		}
		return winnerBefore(a, b)
	})
	return ordered[0], ordered[1:]
}

func winnerBefore(a, b registryRow) bool {
	if a.SchemaVersion != b.SchemaVersion {
		return a.SchemaVersion > b.SchemaVersion
	}
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	return a.ID > b.ID
}

// lostTypeRefusal refuses a losing type an assignment still offers. The pack
// would keep offering a spelling the registry no longer holds, reintroducing the
// split on the next extraction run.
//
// "Offers" means what extraction reads, which is `active = true` and nothing
// else: superseding an assignment sets removed_at without clearing active
// (schemas.Repository.SupersedeAssignments), so a superseded pack still feeds
// extraction. Filtering on removed_at here would let the repair pass while
// extraction re-creates the very split it is preventing, so both cases refuse —
// the message differs only in how to fix it.
func lostTypeRefusal(loser registryRow, assignments []packAssignment) string {
	for _, a := range assignments {
		offers, err := a.offers(loser.TypeName)
		if err != nil {
			return fmt.Sprintf("pack %q (assignment %s): %v; fix that pack's type payload or mark the assignment inactive, then re-run",
				a.PackName, a.ID, err)
		}
		if !offers {
			continue
		}
		if a.Superseded {
			return fmt.Sprintf("the losing type %q is still offered by pack %q (assignment %s), which was superseded but is still active, and extraction reads active assignments; mark that assignment inactive or drop %q from its types, then re-run",
				loser.TypeName, a.PackName, a.ID, loser.TypeName)
		}
		return fmt.Sprintf("the losing type %q is still offered by pack %q (assignment %s); release a pack version that stops declaring %q, install it, then re-run",
			loser.TypeName, a.PackName, a.ID, loser.TypeName)
	}
	return ""
}

// declaredWinnerRefusal refuses when a pack declares the winning type and the
// merge would add a property that pack does not carry, or carries incompatibly:
// the pack's next install writes its own definition and would drop or retype it.
// A declared winner whose pack already carries every added property, compatibly,
// makes the merge a no-op, which is allowed.
func (r *CaseCollisionRepairer) declaredWinnerRefusal(winnerName string, merged json.RawMessage, added []string, assignments []packAssignment) string {
	if len(added) == 0 {
		return ""
	}
	mergedProps, _ := decodeDefinition(merged)["properties"].(map[string]any)
	for _, a := range assignments {
		declared, err := parsePackTypes(a.Types)
		if err != nil {
			return fmt.Sprintf("pack %q (assignment %s): %v; fix that pack's type payload or mark the assignment inactive, then re-run",
				a.PackName, a.ID, err)
		}
		props, ok := declared[winnerName]
		if !ok {
			continue
		}
		var missing, incompatible []string
		for _, key := range added {
			declaration, carried := props[key]
			switch {
			case !carried:
				missing = append(missing, key)
			case !declarationsCompatible(declaration, mergedProps[key]):
				incompatible = append(incompatible, fmt.Sprintf("%s (%s vs %s)",
					key, describeDeclaration(declaration), describeDeclaration(mergedProps[key])))
			}
		}
		if len(missing) == 0 && len(incompatible) == 0 {
			continue
		}
		if len(missing) > 0 {
			return fmt.Sprintf("the winning type %q is declared by pack %q (assignment %s), which does not carry the properties the merge would add (%s); add them to the pack under %q and install it, then re-run",
				winnerName, a.PackName, a.ID, strings.Join(missing, ", "), winnerName)
		}
		return fmt.Sprintf("the winning type %q is declared by pack %q (assignment %s), which declares the merged properties differently (%s); declare them compatibly in the pack and install it, then re-run",
			winnerName, a.PackName, a.ID, strings.Join(incompatible, ", "))
	}
	return ""
}

// retypeClash refuses when moving the loser's objects would collide with the
// winner's on the (project_id, branch_id, type, key) partial unique index: two
// live heads with the same key would become one key twice, and merging two
// objects is not a repair an operator would expect from a rename.
func retypeClash(ctx context.Context, q bun.IDB, projectID, winner, loser string) (string, error) {
	var keys []string
	err := q.NewRaw(`
		SELECT l.key FROM kb.graph_objects l
		JOIN kb.graph_objects w
		  ON w.project_id = l.project_id
		 AND w.branch_id IS NOT DISTINCT FROM l.branch_id
		 AND w.type = ?
		 AND w.key = l.key
		 AND w.deleted_at IS NULL AND w.supersedes_id IS NULL
		WHERE l.project_id = ? AND l.type = ?
		  AND l.key IS NOT NULL
		  AND l.deleted_at IS NULL AND l.supersedes_id IS NULL
		ORDER BY l.key
	`, winner, projectID, loser).Scan(ctx, &keys)
	if err != nil {
		return "", fmt.Errorf("check object key collisions: %w", err)
	}
	if len(keys) == 0 {
		return "", nil
	}
	return fmt.Sprintf("%d graph object key(s) exist live under both %q and %q and would collide after retyping (%s); resolve those objects by hand first",
		len(keys), loser, winner, strings.Join(keys, ", ")), nil
}

// execute applies one plan in the caller's transaction. Repairs are ordered, and
// each winner's version advances past the snapshots it just absorbed, so the next
// ordinary write lands above every carried row.
func (r *CaseCollisionRepairer) execute(ctx context.Context, tx bun.Tx, plan *CaseCollisionPlan) error {
	for _, repair := range plan.Repairs {
		if repair.Rename {
			if _, err := tx.NewRaw(`
				UPDATE kb.graph_objects SET type = ?, updated_at = now()
				WHERE project_id = ? AND type = ?
			`, repair.Winner.TypeName, plan.ProjectID, repair.Loser.TypeName).Exec(ctx); err != nil {
				return fmt.Errorf("retype objects %s -> %s: %w", repair.Loser.TypeName, repair.Winner.TypeName, err)
			}
			if _, err := tx.NewRaw(`
				UPDATE kb.project_object_schema_registry
				SET type_name = ?, schema_version = ?, json_schema = ?, updated_at = now()
				WHERE id = ?
			`, repair.Winner.TypeName, repair.NextVersion, string(repair.MergedDefinition), repair.Winner.ID).Exec(ctx); err != nil {
				return fmt.Errorf("rename %s -> %s: %w", repair.Loser.TypeName, repair.Winner.TypeName, err)
			}
			continue
		}

		if _, err := tx.NewRaw(`
			UPDATE kb.graph_objects SET type = ?, updated_at = now()
			WHERE project_id = ? AND type = ?
		`, repair.Winner.TypeName, plan.ProjectID, repair.Loser.TypeName).Exec(ctx); err != nil {
			return fmt.Errorf("retype objects %s -> %s: %w", repair.Loser.TypeName, repair.Winner.TypeName, err)
		}

		// Re-point the loser's snapshots onto the winner above its highest
		// version. type_name keeps the spelling in force at that version: the
		// history stays true, and the (registry_id, schema_version) key holds.
		if _, err := tx.NewRaw(`
			WITH moved AS (
				SELECT id, row_number() OVER (ORDER BY schema_version, created_at, id) AS rn
				FROM kb.project_object_schema_registry_versions
				WHERE registry_id = ?
			)
			UPDATE kb.project_object_schema_registry_versions v
			SET registry_id = ?, schema_version = ? + m.rn
			FROM moved m
			WHERE v.id = m.id
		`, repair.Loser.ID, repair.Winner.ID, repair.CarriedFrom-1).Exec(ctx); err != nil {
			return fmt.Errorf("carry version history %s -> %s: %w", repair.Loser.TypeName, repair.Winner.TypeName, err)
		}

		// Advance the winner past the carried rows. This happens even when the
		// merge added nothing: leaving the row at the carried maximum would make
		// its next ordinary bump reuse a version a carried snapshot owns.
		if _, err := tx.NewRaw(`
			UPDATE kb.project_object_schema_registry
			SET schema_version = ?, json_schema = ?, updated_at = now()
			WHERE id = ?
		`, repair.NextVersion, string(repair.MergedDefinition), repair.Winner.ID).Exec(ctx); err != nil {
			return fmt.Errorf("advance %s to version %d: %w", repair.Winner.TypeName, repair.NextVersion, err)
		}

		if _, err := tx.NewRaw(`
			DELETE FROM kb.project_object_schema_registry WHERE id = ?
		`, repair.Loser.ID).Exec(ctx); err != nil {
			return fmt.Errorf("remove retired row %s: %w", repair.Loser.TypeName, err)
		}
	}
	return nil
}

// --- pack declarations -------------------------------------------------------

// packAssignment is one assignment still feeding extraction.
type packAssignment struct {
	ID       string
	PackName string
	Types    json.RawMessage
	// Customized is the assignment's customizations column.
	Customized json.RawMessage
	// Superseded is set when removed_at is not null while active is still true:
	// the pack version was replaced, but extraction reads active assignments
	// only, so it still offers this one's types.
	Superseded bool
}

// offers reports whether the assignment would offer name to extraction: the pack
// declares it and the assignment's customizations do not disable it (or, when
// enabledTypes is set, still enable it). An unreadable pack payload is an error,
// not "declares nothing": the caller is about to rename a type whose spelling an
// unreadable pack might still be offering.
func (a packAssignment) offers(name string) (bool, error) {
	declared, err := parsePackTypes(a.Types)
	if err != nil {
		return false, err
	}
	if _, ok := declared[name]; !ok {
		return false, nil
	}
	var custom struct {
		EnabledTypes  []string `json:"enabledTypes"`
		DisabledTypes []string `json:"disabledTypes"`
	}
	if len(a.Customized) > 0 {
		// A malformed customizations column is treated as "no overrides", which
		// is the permissive reading and therefore the one that keeps offering.
		_ = json.Unmarshal(a.Customized, &custom)
	}
	for _, t := range custom.DisabledTypes {
		if t == name {
			return false, nil
		}
	}
	if len(custom.EnabledTypes) > 0 {
		for _, t := range custom.EnabledTypes {
			if t == name {
				return true, nil
			}
		}
		return false, nil
	}
	return true, nil
}

func loadPackAssignments(ctx context.Context, q bun.IDB, projectID string) ([]packAssignment, error) {
	var rows []struct {
		ID         string          `bun:"id"`
		PackName   string          `bun:"pack_name"`
		Types      json.RawMessage `bun:"object_type_schemas"`
		Customized json.RawMessage `bun:"customizations"`
		Superseded bool            `bun:"superseded"`
	}
	// The filter is active = true alone, matching the extraction provider
	// (extraction.MemorySchemaProvider.GetProjectSchemas). removed_at is
	// reported, not filtered on: SupersedeAssignments sets it without clearing
	// active, so a superseded assignment is still what extraction reads and the
	// repair must refuse on it rather than pass and let extraction re-split.
	if err := q.NewRaw(`
		SELECT ps.id, gs.name AS pack_name, gs.object_type_schemas, ps.customizations,
		       (ps.removed_at IS NOT NULL) AS superseded
		FROM kb.project_schemas ps
		JOIN kb.graph_schemas gs ON gs.id = ps.schema_id
		WHERE ps.project_id = ? AND ps.active = true
		ORDER BY ps.installed_at DESC, ps.created_at DESC, ps.id DESC
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read pack assignments: %w", err)
	}
	out := make([]packAssignment, 0, len(rows))
	for _, row := range rows {
		out = append(out, packAssignment{
			ID: row.ID, PackName: row.PackName, Types: row.Types,
			Customized: row.Customized, Superseded: row.Superseded,
		})
	}
	return out, nil
}

// parsePackTypes reads a pack's object_type_schemas, which is stored as a JSON
// array of {name, properties, ...} or as a map keyed by name. It returns name ->
// own properties.
//
// An empty payload declares nothing; a non-empty payload in neither shape is an
// error. Swallowing it would make both pack refusals fail open — an active pack
// this command cannot read could still be offering the spelling being retired,
// which is the one outcome the refusals exist to prevent.
func parsePackTypes(raw json.RawMessage) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}
	if len(raw) == 0 || string(raw) == "null" {
		return out, nil
	}
	var asArray []struct {
		Name       string         `json:"name"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &asArray); err == nil {
		for _, t := range asArray {
			if t.Name != "" {
				out[t.Name] = t.Properties
			}
		}
		return out, nil
	}
	var asMap map[string]struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &asMap); err == nil {
		for name, t := range asMap {
			if name != "" {
				out[name] = t.Properties
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("its type payload is not an array of type definitions or a map keyed by type name, so the types it offers cannot be read")
}

// --- definition merge --------------------------------------------------------

// mergeDefinitions folds loser into winner under D9's inherited-property rule: a
// compatible property the winner lacks is added, a declaration compatible on both
// keeps the winner's, and a pair that declares the same key with a different type
// or format is refused rather than resolved by ordering. It returns the merged
// definition, the property keys the winner gained, and the keys the merged
// `required` list newly requires — the loser's own constraints are kept, so the
// caller reports a tightening of validation rather than applying it silently.
func mergeDefinitions(winner, loser json.RawMessage, winnerName, loserName string) (json.RawMessage, []string, []string, error) {
	winnerDoc := decodeDefinition(winner)
	loserDoc := decodeDefinition(loser)

	winnerProps, _ := winnerDoc["properties"].(map[string]any)
	if winnerProps == nil {
		winnerProps = map[string]any{}
	}
	loserProps, _ := loserDoc["properties"].(map[string]any)

	var added []string
	keys := make([]string, 0, len(loserProps))
	for key := range loserProps {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if existing, ok := winnerProps[key]; ok {
			if !declarationsCompatible(existing, loserProps[key]) {
				return nil, nil, nil, fmt.Errorf("%q and %q declare property %q incompatibly (%s vs %s); reconcile the two definitions by hand, then re-run",
					winnerName, loserName, key, describeDeclaration(existing), describeDeclaration(loserProps[key]))
			}
			continue
		}
		winnerProps[key] = loserProps[key]
		added = append(added, key)
	}

	winnerDoc["properties"] = winnerProps
	winnerRequired := stringList(winnerDoc["required"])
	required := unionStrings(winnerRequired, stringList(loserDoc["required"]))
	var newlyRequired []string
	if len(required) > 0 {
		known := make(map[string]bool, len(winnerRequired))
		for _, key := range winnerRequired {
			known[key] = true
		}
		for _, key := range required {
			if !known[key] {
				newlyRequired = append(newlyRequired, key)
			}
		}
		winnerDoc["required"] = required
	}

	merged, err := json.Marshal(winnerDoc)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode merged definition: %w", err)
	}
	return merged, added, newlyRequired, nil
}

func decodeDefinition(raw json.RawMessage) map[string]any {
	doc := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &doc)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	// A definition stored as a bare property map (no "properties" wrapper) is
	// normalised: the registry's writers all store the wrapper, but the merge
	// must not silently drop a differently-shaped legacy row.
	if _, ok := doc["properties"]; !ok && len(doc) > 0 {
		if looksLikePropertyMap(doc) {
			return map[string]any{"type": "object", "properties": doc}
		}
	}
	return doc
}

// looksLikePropertyMap reports whether every value is an object that names a
// JSON-Schema type — the shape of a property map rather than a definition.
func looksLikePropertyMap(doc map[string]any) bool {
	for _, value := range doc {
		m, ok := value.(map[string]any)
		if !ok {
			return false
		}
		if _, ok := m["type"]; !ok {
			return false
		}
	}
	return len(doc) > 0
}

// declarationsCompatible compares the two fields D9 names: a property that both
// sides declare with a different type or format is a conflict. A field only one
// side declares is unconstrained, so it is compatible.
func declarationsCompatible(a, b any) bool {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if !aok || !bok {
		return true
	}
	return sameDeclarationField(am, bm, "type") && sameDeclarationField(am, bm, "format")
}

func sameDeclarationField(a, b map[string]any, field string) bool {
	av, aok := a[field]
	bv, bok := b[field]
	if !aok || !bok {
		return true
	}
	return fmt.Sprint(av) == fmt.Sprint(bv)
}

func describeDeclaration(decl any) string {
	m, ok := decl.(map[string]any)
	if !ok {
		return fmt.Sprint(decl)
	}
	parts := make([]string, 0, 2)
	for _, field := range []string{"type", "format"} {
		if v, ok := m[field]; ok {
			parts = append(parts, fmt.Sprintf("%s=%v", field, v))
		}
	}
	if len(parts) == 0 {
		return "no type or format"
	}
	return strings.Join(parts, " ")
}

func stringList(value any) []string {
	switch v := value.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// unionStrings keeps the winner's order and appends the loser's additions sorted,
// so the merged `required` list is stable across runs.
func unionStrings(winner, loser []string) []string {
	seen := make(map[string]bool, len(winner)+len(loser))
	out := make([]string, 0, len(winner)+len(loser))
	for _, s := range winner {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	var extra []string
	for _, s := range loser {
		if !seen[s] {
			seen[s] = true
			extra = append(extra, s)
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
