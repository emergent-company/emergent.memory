package extraction

// Schema parity between the two read paths a project's type set has:
//
//   - the extraction view, MemorySchemaProvider.GetProjectSchemas, which is what
//     an extraction run is offered;
//   - the compiled view, schemas.Repository.GetCompiledTypesByProject, which is
//     what the Schema page, the type pickers and every other reader show.
//
// The two must agree on the offered names, each offered type's parent, its
// ancestor chain, its effective property declarations and its effective required
// list. Before task 6.1 they did not: the extraction read merged assignments in
// physical row order and did not resolve inheritance, so a name two packs
// declared could resolve to a different pack's definition on each side and a
// child could be offered without its ancestors' properties.
//
// The comparison used to live only inside a test (schema_provider_parity_db_test.go).
// A rule implemented twice drifts: the test could pass against a comparison the
// CLI and the startup sweep never ran. This file is the one implementation, and
// both the test and emergent-type-tree -parity call it.
//
// A second parity is reported alongside it: schemas.TypeParityReport compares,
// for each compiled offered type, its own declarations with its resolved set.
// Inherited keys are the permitted difference; a Missing entry is a resolution
// bug (task 1.6).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/uptrace/bun"
)

// Kinds of offered-set difference, carried on each report entry. The startup
// metric collapses them into the two classes the task names (offered_set and
// missing); the specific kind stays in the log line.
const (
	// OfferedDiffKindSet means a type is offered by one view and not the other.
	OfferedDiffKindSet = "offered_set"
	// OfferedDiffKindParent means an offered type's declared parent differs.
	OfferedDiffKindParent = "parent"
	// OfferedDiffKindAncestors means an offered type's resolved ancestor chain
	// differs.
	OfferedDiffKindAncestors = "ancestors"
	// OfferedDiffKindProperty means one property declaration is missing on one
	// side, or is declared differently by the two.
	OfferedDiffKindProperty = "property"
	// OfferedDiffKindRequired means the effective required list differs.
	OfferedDiffKindRequired = "required"
	// OfferedDiffKindMissing labels the startup metric for a TypeParityReport
	// Missing entry (a resolved set that dropped an own declaration). It is a
	// metric kind, not an OfferedDiff kind.
	OfferedDiffKindMissing = "missing"
)

// Which view a difference is attributed to. SideBoth means both views carry the
// entry but disagree about its value.
const (
	ParitySideExtraction = "extraction"
	ParitySideCompiled   = "compiled"
	ParitySideBoth       = "both"
)

// SchemaParityAlertMarker is the stable marker on every WARN the startup sweep
// emits about a project it could not verify or found differing. Alerting must
// key on this marker, not on the human-readable message, so a reworded log line
// does not silence the alert.
const SchemaParityAlertMarker = "schema_parity_divergence"

// Sweep bounds. The sweep is log-only, so they bound work rather than latency:
// a hung read on one project must not keep the sweep (or its connection) alive
// forever, and a large deployment must not open one database read per project at
// once.
const (
	schemaParitySweepTimeout     = 5 * time.Minute
	schemaParityProjectTimeout   = 30 * time.Second
	schemaParitySweepConcurrency = 4
)

// ParityViews is one read path projected onto the shape the two paths are
// compared on.
//
// Property declarations are canonicalised through agents.PropertyDef — the model
// the extraction read carries — so the comparison is over everything extraction
// can represent. A JSON-Schema key agents.PropertyDef does not model (title,
// pattern, ...) is dropped on both sides symmetrically; comparing it is out of
// scope for this gate, because the compiled view keeps the raw declaration while
// the extraction view never sees it.
type ParityViews struct {
	// Parent is a type's declared parent (empty when it declares none).
	Parent map[string]string
	// Ancestors is the resolved ancestor chain, nearest-first.
	Ancestors map[string][]string
	// Properties is type → property name → canonical declaration JSON.
	Properties map[string]map[string]string
	// Required is the effective required list.
	Required map[string][]string
}

func newParityViews() *ParityViews {
	return &ParityViews{
		Parent:     map[string]string{},
		Ancestors:  map[string][]string{},
		Properties: map[string]map[string]string{},
		Required:   map[string][]string{},
	}
}

// OfferedDiff is one name-level difference between the extraction view and the
// compiled view.
type OfferedDiff struct {
	// Name is the object type the difference is about.
	Name string
	// Kind is one of the OfferedDiffKind constants.
	Kind string
	// Field is the property name when Kind is OfferedDiffKindProperty, and empty
	// otherwise.
	Field string
	// Side names the view the difference is attributed to: ParitySideExtraction
	// or ParitySideCompiled when only that view offers the entry, and
	// ParitySideBoth when both carry it with different values.
	Side string
	// Extraction and Compiled are the compared values, rendered for a reader.
	Extraction string
	Compiled   string
}

// String renders one difference as a single line naming the type, the field and
// the two values, which is what the CLI prints and the startup log carries.
func (d OfferedDiff) String() string {
	field := d.Name
	if d.Kind == OfferedDiffKindProperty && d.Field != "" {
		field = d.Name + "." + d.Field
	}
	switch d.Side {
	case ParitySideExtraction:
		return fmt.Sprintf("%s: offered by extraction only (absent from the compiled view)", field)
	case ParitySideCompiled:
		return fmt.Sprintf("%s: offered by the compiled view only (absent from extraction)", field)
	}
	return fmt.Sprintf("%s: %s differs — extraction %s, compiled %s", field, d.Kind, d.Extraction, d.Compiled)
}

// ProjectParityReport is one project's parity result. It carries the two
// projected views so a caller can attribute a difference without re-reading
// (the test asserts over them), the differences themselves, and which read — if
// either — failed.
type ProjectParityReport struct {
	ProjectID string
	// Extraction and Compiled are the projected views; nil when that read
	// failed.
	Extraction *ParityViews
	Compiled   *ParityViews
	// DeclaredBy attributes a type name to the live packs declaring it, in
	// install order, so a multi-pack difference can name them. Attribution is
	// auxiliary: a failure here is reported but does not make the project
	// unverified.
	DeclaredBy map[string][]string
	// OfferedDiff is every name-level difference between the two views.
	OfferedDiff []OfferedDiff
	// TypeDiffs is schemas.TypeParityReport over the compiled offered types.
	// Inherited is the permitted difference; Missing is a resolution bug.
	TypeDiffs []schemas.TypeParityDiff

	ExtractionErr error
	CompiledErr   error
}

// Verified reports whether both reads succeeded. A project that could not be
// read is not clean — never report an all-clear for it.
func (r ProjectParityReport) Verified() bool {
	return r.ExtractionErr == nil && r.CompiledErr == nil
}

// MissingTypeDiffs returns the TypeParityReport entries whose resolved set
// dropped an own declaration. A non-empty result is a resolution bug, not a
// permitted difference.
func (r ProjectParityReport) MissingTypeDiffs() []schemas.TypeParityDiff {
	var out []schemas.TypeParityDiff
	for _, diff := range r.TypeDiffs {
		if len(diff.Missing) > 0 {
			out = append(out, diff)
		}
	}
	return out
}

// Differs reports whether the two views disagree in a way that is not merely an
// inherited property. It is only meaningful for a verified report.
func (r ProjectParityReport) Differs() bool {
	return len(r.OfferedDiff) > 0 || len(r.MissingTypeDiffs()) > 0
}

// CheckProjectSchemaParity is the one production implementation of the schema
// parity gate. It constructs both readers from db + log exactly as the callers
// do, projects each onto ParityViews, and applies the comparison rules in
// CompareParityViews. emergent-type-tree -parity, the startup sweep and the 6.1
// DB test all call it, so a rule cannot exist in one and not the others.
//
// A read failure is returned as a non-nil error and reported in
// ExtractionErr/CompiledErr; the report is still returned so a caller can say
// which side could not be read.
func CheckProjectSchemaParity(ctx context.Context, db bun.IDB, log *slog.Logger, projectID string) (ProjectParityReport, error) {
	if log == nil {
		log = slog.Default()
	}
	report := ProjectParityReport{ProjectID: projectID}

	extractionView, err := extractionParityViews(ctx, db, log, projectID)
	if err != nil {
		report.ExtractionErr = err
	} else {
		report.Extraction = extractionView
	}

	compiledView, compiledTypes, err := compiledParityViews(ctx, db, log, projectID)
	if err != nil {
		report.CompiledErr = err
	} else {
		report.Compiled = compiledView
	}

	if report.Extraction != nil && report.Compiled != nil {
		report.OfferedDiff = CompareParityViews(report.Extraction, report.Compiled)
	}

	// The own-vs-resolved report runs over the compiled offered set: the types
	// the compiled read actually presents. Projected rows exist only to carry an
	// ancestor chain and are never offered, so they are excluded here for the
	// same reason the compiled projection excludes them.
	if len(compiledTypes) > 0 {
		typeDiffs, typeErr := schemas.TypeParityReport(compiledTypes)
		if typeErr != nil {
			// Resolution failed, so the offered set cannot be verified.
			report.CompiledErr = fmt.Errorf("own-vs-resolved report: %w", typeErr)
		} else {
			report.TypeDiffs = typeDiffs
		}
	}

	// Attribution is auxiliary and its own read: a failure here is logged and
	// left out of the verification verdict.
	declaredBy, err := parityDeclaredBy(ctx, db, projectID)
	if err != nil {
		log.Warn("schema parity: could not attribute declared types to packs",
			slog.String("project_id", projectID), logger.Error(err))
	} else {
		report.DeclaredBy = declaredBy
	}

	return report, errors.Join(report.ExtractionErr, report.CompiledErr)
}

// CompareParityViews is the pure comparison: two projected views in, every
// name-level difference out, sorted by type then field. It has no database
// access so the fixture test can drive it directly.
func CompareParityViews(extraction, compiled *ParityViews) []OfferedDiff {
	if extraction == nil || compiled == nil {
		return nil
	}
	names := make(map[string]struct{}, len(extraction.Parent)+len(compiled.Parent))
	for name := range extraction.Parent {
		names[name] = struct{}{}
	}
	for name := range compiled.Parent {
		names[name] = struct{}{}
	}

	var diffs []OfferedDiff
	for _, name := range paritySortedKeys(names) {
		extractionParent, inExtraction := extraction.Parent[name]
		compiledParent, inCompiled := compiled.Parent[name]
		switch {
		case !inCompiled:
			diffs = append(diffs, OfferedDiff{
				Name: name,
				Kind: OfferedDiffKindSet,
				Side: ParitySideExtraction,
			})
			continue
		case !inExtraction:
			diffs = append(diffs, OfferedDiff{
				Name: name,
				Kind: OfferedDiffKindSet,
				Side: ParitySideCompiled,
			})
			continue
		}

		if extractionParent != compiledParent {
			diffs = append(diffs, OfferedDiff{
				Name:       name,
				Kind:       OfferedDiffKindParent,
				Side:       ParitySideBoth,
				Extraction: extractionParent,
				Compiled:   compiledParent,
			})
		}
		if !slices.Equal(extraction.Ancestors[name], compiled.Ancestors[name]) {
			diffs = append(diffs, OfferedDiff{
				Name:       name,
				Kind:       OfferedDiffKindAncestors,
				Side:       ParitySideBoth,
				Extraction: strings.Join(extraction.Ancestors[name], ", "),
				Compiled:   strings.Join(compiled.Ancestors[name], ", "),
			})
		}
		diffs = append(diffs, compareParityProperties(name, extraction.Properties[name], compiled.Properties[name])...)
		if !paritySameStringSet(extraction.Required[name], compiled.Required[name]) {
			diffs = append(diffs, OfferedDiff{
				Name:       name,
				Kind:       OfferedDiffKindRequired,
				Side:       ParitySideBoth,
				Extraction: strings.Join(extraction.Required[name], ", "),
				Compiled:   strings.Join(compiled.Required[name], ", "),
			})
		}
	}
	return diffs
}

// compareParityProperties compares one type's canonical property declarations,
// naming each property that is missing on one side or declared differently.
func compareParityProperties(typeName string, extraction, compiled map[string]string) []OfferedDiff {
	var diffs []OfferedDiff
	for _, key := range paritySortedKeys(extraction) {
		other, ok := compiled[key]
		if !ok {
			diffs = append(diffs, OfferedDiff{
				Name:       typeName,
				Kind:       OfferedDiffKindProperty,
				Field:      key,
				Side:       ParitySideExtraction,
				Extraction: extraction[key],
			})
			continue
		}
		if other != extraction[key] {
			diffs = append(diffs, OfferedDiff{
				Name:       typeName,
				Kind:       OfferedDiffKindProperty,
				Field:      key,
				Side:       ParitySideBoth,
				Extraction: extraction[key],
				Compiled:   other,
			})
		}
	}
	for _, key := range paritySortedKeys(compiled) {
		if _, ok := extraction[key]; !ok {
			diffs = append(diffs, OfferedDiff{
				Name:     typeName,
				Kind:     OfferedDiffKindProperty,
				Field:    key,
				Side:     ParitySideCompiled,
				Compiled: compiled[key],
			})
		}
	}
	return diffs
}

// extractionParityViews reads the extraction view and projects it. Property
// declarations are canonicalised through agents.PropertyDef, the model the
// extraction read carries, so both sides are compared in the same shape.
//
// The read deliberately ignores the enable/disable axis (schemaReadOptions
// .includeDisabled): a per-assignment enabledTypes/disabledTypes entry and a
// registry row with enabled = false both withhold a name from what extraction is
// offered, but the compiled read models neither for a pack-declared type — it
// never reads customizations, and a pack declaration carries no enabled field.
// Comparing the filtered offer against the unfiltered compiled set would report a
// supported configuration (a type an operator turned off) as a divergence on every
// CLI run and every startup sweep. (The axis it does model — the enabled flag on
// the authored rows both reads union — is filtered identically on both sides, so
// an authored type switched off is offered by neither.) The exemption is the axis,
// not the type: a disabled type is still in both views, so its parent, ancestors
// and effective properties are compared and a real divergence on it still fails.
func extractionParityViews(ctx context.Context, db bun.IDB, log *slog.Logger, projectID string) (*ParityViews, error) {
	got, err := NewMemorySchemaProvider(db, log).
		getProjectSchemas(ctx, projectID, schemaReadOptions{includeDisabled: true})
	if err != nil {
		return nil, fmt.Errorf("read extraction schemas: %w", err)
	}
	view := newParityViews()
	for name, schema := range got.ObjectSchemas {
		view.Parent[name] = schema.Parent
		view.Ancestors[name] = append([]string(nil), schema.Ancestors...)
		view.Required[name] = append([]string(nil), schema.Required...)
		canonical := make(map[string]string, len(schema.Properties))
		for key, def := range schema.Properties {
			raw, marshalErr := json.Marshal(def)
			if marshalErr != nil {
				return nil, fmt.Errorf("canonicalise extraction property %s.%s: %w", name, key, marshalErr)
			}
			canonical[key] = string(raw)
		}
		view.Properties[name] = canonical
	}
	return view, nil
}

// compiledParityViews reads the compiled view and projects it, excluding the
// rows the extraction view never offers: shadowed declarations (a later install
// won the name) and projected rows (ancestry scaffolding, task 6.2 — never
// offered by definition). The offered set it returns is the input to
// schemas.TypeParityReport.
func compiledParityViews(ctx context.Context, db bun.IDB, log *slog.Logger, projectID string) (*ParityViews, []schemas.ObjectTypeSchema, error) {
	compiled, err := schemas.NewRepository(db, log).GetCompiledTypesByProject(ctx, projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("read compiled types: %w", err)
	}
	view := newParityViews()
	offered := make([]schemas.ObjectTypeSchema, 0, len(compiled.ObjectTypes))
	for _, ct := range compiled.ObjectTypes {
		if ct.Shadowed || ct.Projected {
			continue
		}
		view.Parent[ct.Name] = ct.Parent
		view.Ancestors[ct.Name] = append([]string(nil), ct.Ancestors...)
		view.Required[ct.Name] = append([]string(nil), ct.ResolvedRequired...)

		var raw map[string]json.RawMessage
		if len(ct.ResolvedProperties) > 0 {
			if err := json.Unmarshal(ct.ResolvedProperties, &raw); err != nil {
				return nil, nil, fmt.Errorf("decode resolved properties for %s: %w", ct.Name, err)
			}
		}
		canonical := make(map[string]string, len(raw))
		for key, defRaw := range raw {
			var def agents.PropertyDef
			if err := json.Unmarshal(defRaw, &def); err != nil {
				return nil, nil, fmt.Errorf("decode resolved property %s.%s: %w", ct.Name, key, err)
			}
			marshalled, err := json.Marshal(def)
			if err != nil {
				return nil, nil, fmt.Errorf("canonicalise resolved property %s.%s: %w", ct.Name, key, err)
			}
			canonical[key] = string(marshalled)
		}
		view.Properties[ct.Name] = canonical
		offered = append(offered, ct)
	}
	return view, offered, nil
}

// parityDeclaredBy maps each object type name to the names of the live
// assignments that declare it, in install order. A definition difference on a
// multi-pack name is attributed with this list.
func parityDeclaredBy(ctx context.Context, db bun.IDB, projectID string) (map[string][]string, error) {
	type row struct {
		Name          string `bun:"name"`
		ObjectSchemas string `bun:"object_type_schemas"`
	}
	var rows []row
	err := db.NewRaw(`
		SELECT gs.name AS name, gs.object_type_schemas::text AS object_type_schemas
		FROM kb.project_schemas ptp
		JOIN kb.graph_schemas gs ON gs.id = ptp.schema_id
		WHERE ptp.project_id = ?::uuid AND ptp.active = true AND ptp.removed_at IS NULL
		ORDER BY ptp.installed_at ASC, ptp.created_at ASC, ptp.id ASC`, projectID).Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}

	out := map[string][]string{}
	for _, r := range rows {
		var types map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.ObjectSchemas), &types); err != nil {
			// A list-shaped pack contributes no named object types this helper
			// can attribute; declaring it as a parse failure would blur the
			// fixture, so skip it.
			continue
		}
		for name := range types {
			out[name] = append(out[name], r.Name)
		}
	}
	return out, nil
}

// SchemaParitySweepResult summarises one startup sweep.
type SchemaParitySweepResult struct {
	// Checked is the number of live projects the sweep read.
	Checked int
	// Differing is the number of verified projects whose two views disagree.
	Differing int
	// Unverified is the number of projects the sweep could not read.
	Unverified int
}

// RunSchemaParitySweep runs CheckProjectSchemaParity over every live project. It
// is log-only: it never returns an error and never fails startup. A project that
// differs is logged at WARN with SchemaParityAlertMarker; a project that could
// not be read — or whose check panicked — is logged at WARN too, because an
// unread project is not a clean one. Aggregate counts feed the
// extraction_schema_parity_* metrics.
func RunSchemaParitySweep(ctx context.Context, db bun.IDB, log *slog.Logger) SchemaParitySweepResult {
	if log == nil {
		log = slog.Default()
	}

	projectIDs, err := parityLiveProjectIDs(ctx, db)
	if err != nil {
		log.Warn("schema parity sweep could not list projects; skipping",
			slog.String("alert", SchemaParityAlertMarker), logger.Error(err))
		return SchemaParitySweepResult{}
	}

	return sweepSchemaParityProjects(ctx, log, projectIDs, func(projectCtx context.Context, projectID string) (ProjectParityReport, error) {
		return CheckProjectSchemaParity(projectCtx, db, log, projectID)
	})
}

// parityProjectCheckFunc is one project's check as the sweep runs it. It is a
// parameter rather than a direct call so the panic boundary and the
// continue-past-one-bad-project property can be tested without a database.
type parityProjectCheckFunc func(ctx context.Context, projectID string) (ProjectParityReport, error)

// sweepSchemaParityProjects fans the check out over projectIDs and aggregates the
// reports. The per-project worker runs behind checkParityProjectRecovering, so a
// panic on one project is an unverified result for that project and the rest of
// the sweep still runs: a panic escaping a worker goroutine would take the whole
// process down, and this check is on the startup path (#1660).
func sweepSchemaParityProjects(ctx context.Context, log *slog.Logger, projectIDs []string, check parityProjectCheckFunc) SchemaParitySweepResult {
	result := SchemaParitySweepResult{Checked: len(projectIDs)}

	reports := make([]ProjectParityReport, len(projectIDs))
	semaphore := make(chan struct{}, schemaParitySweepConcurrency)
	var wg sync.WaitGroup
	for i, id := range projectIDs {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			projectCtx, cancel := context.WithTimeout(ctx, schemaParityProjectTimeout)
			defer cancel()
			reports[i] = checkParityProjectRecovering(id, log, func() (ProjectParityReport, error) {
				return check(projectCtx, id)
			})
		}(i, id)
	}
	wg.Wait()

	// A cancelled or timed-out sweep did not verify anything it could not read.
	// Distinguish that from a per-project read failure: on cancellation (server
	// shutdown) no alert must fire, and on the global deadline one line says the
	// sweep did not finish rather than one WARN per project claiming a
	// divergence. Either way the differing-projects gauge is left as it was,
	// never reset to an all-clear.
	if ctxErr := ctx.Err(); ctxErr != nil {
		level := slog.LevelWarn
		if errors.Is(ctxErr, context.Canceled) {
			level = slog.LevelInfo
		}
		log.Log(ctx, level, "schema parity sweep stopped before completing",
			slog.String("alert", SchemaParityAlertMarker), logger.Error(ctxErr))
		return result
	}

	for _, report := range reports {
		if !report.Verified() {
			result.Unverified++
			log.Warn("schema parity could not be verified for project",
				slog.String("alert", SchemaParityAlertMarker),
				slog.String("project_id", report.ProjectID),
				slog.Any("extraction_error", report.ExtractionErr),
				slog.Any("compiled_error", report.CompiledErr))
			continue
		}
		if !report.Differs() {
			log.Debug("schema parity holds", slog.String("project_id", report.ProjectID))
			continue
		}

		result.Differing++
		lines := make([]string, 0, len(report.OfferedDiff))
		for _, diff := range report.OfferedDiff {
			lines = append(lines, diff.String())
			// Every name-level difference between the two views is an
			// offered-set difference; the specific kind is in the log line, not
			// a metric label, so the metric keeps the two classes the task
			// names.
			schemaParityDiffsTotal.WithLabelValues(OfferedDiffKindSet).Inc()
		}
		missingTypes := make([]string, 0, len(report.MissingTypeDiffs()))
		for _, diff := range report.MissingTypeDiffs() {
			missingTypes = append(missingTypes, diff.Name)
			schemaParityDiffsTotal.WithLabelValues(OfferedDiffKindMissing).Inc()
		}
		log.Warn("schema parity divergence detected",
			slog.String("alert", SchemaParityAlertMarker),
			slog.String("project_id", report.ProjectID),
			slog.Int("offered_differences", len(report.OfferedDiff)),
			slog.Int("missing_types", len(missingTypes)),
			slog.Any("differences", lines),
			slog.Any("missing_type_names", missingTypes))
	}

	schemaParityDifferingProjects.Set(float64(result.Differing))
	log.Info("schema parity sweep finished",
		slog.Int("checked", result.Checked),
		slog.Int("differing", result.Differing),
		slog.Int("unverified", result.Unverified))
	return result
}

// checkParityProjectRecovering runs one project's check with a panic boundary of
// its own. The sweep's workers run on their own goroutines, and a panic on any
// goroutine takes the whole process down; the comparison parses stored
// declarations, so a malformed one can panic. A recovered panic is reported as
// this project being unverified — never as a divergence and never as a clean
// result — and is logged with SchemaParityAlertMarker. The sweep continues with
// the other projects, the same property a per-project read error already has.
func checkParityProjectRecovering(projectID string, log *slog.Logger, check func() (ProjectParityReport, error)) (report ProjectParityReport) {
	if log == nil {
		log = slog.Default()
	}
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		// Discard whatever the check had built before panicking: a partially
		// projected view is not a report anyone may act on.
		report = ProjectParityReport{
			ProjectID:     projectID,
			ExtractionErr: fmt.Errorf("schema parity check panicked: %v", recovered),
		}
		log.Error("schema parity check panicked; project unverified",
			slog.String("alert", SchemaParityAlertMarker),
			slog.String("project_id", projectID),
			slog.Any("panic", recovered))
	}()

	report, err := check()
	if report.ProjectID == "" {
		report.ProjectID = projectID
	}
	if err != nil && report.Verified() {
		// Defensive: an error must never read as a verified report.
		report.ExtractionErr = err
	}
	return report
}

// parityLiveProjectIDs lists the projects a sweep checks, in the same order the
// type-tree command resolves them.
func parityLiveProjectIDs(ctx context.Context, db bun.IDB) ([]string, error) {
	var ids []string
	if err := db.NewRaw(`
		SELECT id::text
		FROM kb.projects
		WHERE deleted_at IS NULL
		ORDER BY created_at, id
	`).Scan(ctx, &ids); err != nil {
		return nil, err
	}
	return ids, nil
}

func paritySortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// paritySameStringSet compares two lists as sets: order is not significant, but
// length and membership are.
func paritySameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]struct{}, len(a))
	for _, item := range a {
		set[item] = struct{}{}
	}
	for _, item := range b {
		if _, ok := set[item]; !ok {
			return false
		}
	}
	return true
}
