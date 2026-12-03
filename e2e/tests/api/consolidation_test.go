// Package api_test — consolidation_test.go
//
// End-to-end coverage for the duplicate-consolidation loop shipped in #1865:
// deterministic discovery into the queue, the paged queue read, preview/merge
// of one pair, the merge ledger's refusal to resurrect an absorbed identity,
// and the verdict log's reopen rule.
//
// These tests drive the same MCP tools an agent uses (entity-merge plus the
// entity-* aliases), so they prove the feature is reachable and wired on a
// deployed environment. The DB tests in apps/server/domain/graph cover the
// mechanics; nothing else covers "the tool answers and the scheduler's tables
// are live here".
package api_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// ─────────────────────────────────────────────────────────────────────────────
// Tool helpers
//
// entity-merge returns the shared {ok,data} envelope; entity-query returns a
// bare result. toolPayload unwraps the first and leaves the second alone.
// ─────────────────────────────────────────────────────────────────────────────

func consolidationTool(t *testing.T, projectID, sessionID, toolName string, args map[string]any) map[string]any {
	t.Helper()
	body := callAPIMCPTool(t, projectID, sessionID, toolName, args)
	return toolPayload(t, parseAPIMCPToolResultText(t, body))
}

// consolidationToolError calls a tool that is expected to fail and returns the
// JSON-RPC error message. Tool-handler errors surface as JSON-RPC errors on
// /api/mcp (see toolExecutionErrorResponse), not as isError results.
func consolidationToolError(t *testing.T, projectID, sessionID, toolName string, args map[string]any) string {
	t.Helper()
	body := callAPIMCPTool(t, projectID, sessionID, toolName, args)
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("%s: expected a tool error, got %v", toolName, body)
	}
	msg, _ := errObj["message"].(string)
	if msg == "" {
		t.Fatalf("%s: error response carried no message: %v", toolName, errObj)
	}
	return msg
}

// consolidationInt reads an int field that arrived as JSON number.
func consolidationInt(t *testing.T, m map[string]any, key string) int {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing %q in %v", key, m)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("%q is %T, want number (%v)", key, v, v)
	}
	return int(f)
}

// consolidationCreateEntity creates one entity through entity-create and
// returns its canonical id. The display name is the column discovery keys on;
// properties never rename an object.
func consolidationCreateEntity(t *testing.T, projectID, sessionID, typ, key, name string, props map[string]any) string {
	t.Helper()
	out := consolidationTool(t, projectID, sessionID, "entity-create", map[string]any{
		"entities": []any{map[string]any{
			"type":       typ,
			"key":        key,
			"name":       name,
			"properties": props,
		}},
	})
	results, ok := out["results"].([]any)
	if !ok || len(results) != 1 {
		t.Fatalf("entity-create: expected one result, got %v", out)
	}
	first, _ := results[0].(map[string]any)
	created, _ := first["ok"].(bool)
	if !created {
		created, _ = first["success"].(bool)
	}
	if !created {
		t.Fatalf("entity-create(%s %q) failed: %v", typ, name, first)
	}
	entity, ok := first["entity"].(map[string]any)
	if !ok {
		t.Fatalf("entity-create: no entity in result: %v", first)
	}
	id, _ := entity["id"].(string)
	if id == "" {
		t.Fatalf("entity-create: empty id in %v", entity)
	}
	return id
}

// consolidationQueue reads one page of the proposed queue.
func consolidationQueue(t *testing.T, projectID, sessionID, cursor string, limit int) ([]map[string]any, string) {
	t.Helper()
	args := map[string]any{"action": "queue"}
	if limit > 0 {
		args["limit"] = limit
	}
	if cursor != "" {
		args["cursor"] = cursor
	}
	out := consolidationTool(t, projectID, sessionID, "entity-merge", args)
	raw, _ := out["pairs"].([]any)
	pairs := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if p, ok := item.(map[string]any); ok {
			pairs = append(pairs, p)
		}
	}
	next, _ := out["next_cursor"].(string)
	return pairs, next
}

func consolidationString(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	v, _ := m[key].(string)
	if v == "" {
		t.Fatalf("missing %q in %v", key, m)
	}
	return v
}

func consolidationStringSlice(t *testing.T, m map[string]any, key string) []string {
	t.Helper()
	raw, _ := m[key].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func pairHasType(t *testing.T, pair map[string]any, typ string) bool {
	t.Helper()
	return consolidationString(t, pair, "a_type") == typ || consolidationString(t, pair, "b_type") == typ
}

// ─────────────────────────────────────────────────────────────────────────────
// The whole loop: discover → queue → preview → merge → ledger → converge
// ─────────────────────────────────────────────────────────────────────────────

func TestGraphConsolidation_DiscoverPreviewMerge(t *testing.T) {
	rl := newRunLog(t)
	defer rl.Close()
	skipIfServerDown(t, rl)

	projectID, _ := setupProjectLogged(t, rl)
	sessionID := initUnifiedMCPSession(t)

	ts := time.Now().UnixNano()
	crossName := fmt.Sprintf("Ignis %d", ts)
	sameName := fmt.Sprintf("Plant Seven %d", ts)

	// Three objects of different types carry one display name: a cross-type
	// duplicate group of three, which discovery materialises as n-1 = 2 pairs
	// both anchored on the alphabetically-first type.
	brandID := consolidationCreateEntity(t, projectID, sessionID,
		"ConsolBrand", fmt.Sprintf("consol-brand-%d", ts), crossName,
		map[string]any{"description": "Ignis burner brand", "country": "DE"})
	burnerID := consolidationCreateEntity(t, projectID, sessionID,
		"ConsolBurner", fmt.Sprintf("consol-burner-%d", ts), crossName,
		map[string]any{"description": "A gas burner", "rated_output": "20 kW"})
	siteID := consolidationCreateEntity(t, projectID, sessionID,
		"ConsolSite", fmt.Sprintf("consol-site-%d", ts), crossName,
		map[string]any{"description": "Ignis plant", "plant_code": "P7"})

	// Two same-type objects carry another display name: one same-type pair.
	plantA := consolidationCreateEntity(t, projectID, sessionID,
		"ConsolPlant", fmt.Sprintf("consol-plant-a-%d", ts), sameName,
		map[string]any{"description": "Plant seven north"})
	plantB := consolidationCreateEntity(t, projectID, sessionID,
		"ConsolPlant", fmt.Sprintf("consol-plant-b-%d", ts), sameName,
		map[string]any{"description": "Plant seven south"})

	seeded := map[string]string{
		"ConsolBrand":  brandID,
		"ConsolBurner": burnerID,
		"ConsolSite":   siteID,
	}
	seededKeys := map[string]string{
		"ConsolBrand":  fmt.Sprintf("consol-brand-%d", ts),
		"ConsolBurner": fmt.Sprintf("consol-burner-%d", ts),
		"ConsolSite":   fmt.Sprintf("consol-site-%d", ts),
	}
	rl.LogStep("seeded duplicate groups", map[string]any{
		"project_id": projectID,
		"cross_name": crossName,
		"same_name":  sameName,
		"same_pair":  plantA + "/" + plantB,
	})

	// ── discovery is once-and-only-once ──────────────────────────────────────
	// pairs_queued, not pairs_proposed, is the assertion on a first discover:
	// the hourly consolidation_discovery task may have proposed these same
	// pairs a moment earlier, in which case this run proposes 0.
	first := consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{"action": "discover"})
	if got := consolidationInt(t, first, "pairs_queued"); got != 3 {
		t.Fatalf("first discover left %d pairs queued, want 3 (2 cross-type + 1 same-type)", got)
	}
	if got := consolidationInt(t, first, "pairs_proposed"); got > 3 {
		t.Fatalf("first discover proposed %d pairs, want at most 3", got)
	}

	second := consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{"action": "discover"})
	if got := consolidationInt(t, second, "pairs_proposed"); got != 0 {
		t.Errorf("a second discover proposed %d pairs, want 0 (an unchanged queue costs no writes)", got)
	}
	if got := consolidationInt(t, second, "pairs_queued"); got != 3 {
		t.Errorf("a second discover left %d pairs queued, want the same 3", got)
	}

	// ── the queue pages without overlap ──────────────────────────────────────
	page1, cursor := consolidationQueue(t, projectID, sessionID, "", 2)
	if len(page1) != 2 {
		t.Fatalf("first queue page returned %d pairs, want 2", len(page1))
	}
	if cursor == "" {
		t.Fatal("a full queue page must return a next_cursor")
	}
	page2, cursor2 := consolidationQueue(t, projectID, sessionID, cursor, 2)
	if len(page2) != 1 {
		t.Fatalf("second queue page returned %d pairs, want 1", len(page2))
	}
	if cursor2 != "" {
		t.Errorf("a partial queue page must not return a cursor, got %q", cursor2)
	}
	seen := map[string]bool{}
	for _, p := range append(page1, page2...) {
		id := consolidationString(t, p, "id")
		if seen[id] {
			t.Fatalf("pair %s appeared on both queue pages", id)
		}
		seen[id] = true
	}
	if len(seen) != 3 {
		t.Fatalf("queue paging yielded %d distinct pairs, want 3", len(seen))
	}

	var cross, same []map[string]any
	for _, p := range append(page1, page2...) {
		switch consolidationString(t, p, "band") {
		case "exact_cross_type":
			cross = append(cross, p)
		case "exact_same_type":
			same = append(same, p)
		default:
			t.Fatalf("unexpected band %q", consolidationString(t, p, "band"))
		}
	}
	if len(cross) != 2 || len(same) != 1 {
		t.Fatalf("expected 2 cross-type and 1 same-type pairs, got %d and %d", len(cross), len(same))
	}
	if got := consolidationString(t, same[0], "name_key"); got != strings.ToLower(sameName) {
		t.Errorf("same-type pair name_key = %q, want %q", got, strings.ToLower(sameName))
	}

	// ── preview and merge the cross-type pair, absorbing the anchor ──────────
	// The anchor is the type both cross-type pairs share: discovery pairs every
	// other member with it, so absorbing it settles both pairs.
	pair := cross[0]
	pairID := consolidationString(t, pair, "id")
	aType := consolidationString(t, pair, "a_type")
	bType := consolidationString(t, pair, "b_type")
	if aType == bType {
		t.Fatalf("both sides of pair %s are %q", pairID, aType)
	}
	anchorType := aType
	if !pairHasType(t, cross[1], anchorType) {
		anchorType = bType
	}
	keep, survivorType, absorbedType := "a", aType, bType
	if anchorType == aType {
		// The a side is the anchor; keep b so the merge absorbs the anchor.
		keep, survivorType, absorbedType = "b", bType, aType
	}
	if absorbedType != anchorType {
		t.Fatalf("pair sides are not ordered as expected: anchor=%q a=%q b=%q", anchorType, aType, bType)
	}

	preview := consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{
		"action":  "preview",
		"pair_id": pairID,
		"keep":    keep,
	})
	if got := consolidationString(t, preview, "keep"); got != keep {
		t.Errorf("preview echoed keep=%q, want %q", got, keep)
	}
	plan, ok := preview["plan"].(map[string]any)
	if !ok {
		t.Fatalf("preview returned no plan: %v", preview)
	}
	if got := consolidationString(t, plan, "keep_type"); got != survivorType {
		t.Errorf("plan.keep_type = %q, want the survivor's type %q", got, survivorType)
	}
	if changed, _ := plan["type_changed"].(bool); changed {
		t.Error("plan.type_changed is true, but the survivor keeps its own type")
	}
	filled := consolidationStringSlice(t, plan, "properties_filled")
	if !containsString(filled, "country") {
		t.Errorf("plan.properties_filled = %v, want the absorbed object's \"country\"", filled)
	}
	conflicting := consolidationStringSlice(t, plan, "properties_conflicting")
	if !containsString(conflicting, "description") {
		t.Errorf("plan.properties_conflicting = %v, want \"description\"", conflicting)
	}
	for _, key := range append(filled, conflicting...) {
		if strings.HasPrefix(key, "_") {
			t.Errorf("provenance key %q must never be a fill or a conflict", key)
		}
	}

	// A merge that is not explicitly confirmed must be refused: it tombstones
	// an object and repoints every edge that touched it.
	if msg := consolidationToolError(t, projectID, sessionID, "entity-merge", map[string]any{
		"action":  "merge",
		"pair_id": pairID,
		"keep":    keep,
	}); !strings.Contains(msg, "confirm=true") {
		t.Errorf("unconfirmed merge refused with %q, want it to name confirm=true", msg)
	}

	merged := consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{
		"action":     "merge",
		"pair_id":    pairID,
		"keep":       keep,
		"confirm":    true,
		"reason":     "e2e: one real-world thing typed twice",
		"decided_by": "e2e-consolidation",
	})
	if got := consolidationInt(t, merged, "pairs_settled"); got != 2 {
		t.Errorf("merge settled %d pairs, want 2 (the merged pair plus the one naming the absorbed anchor)", got)
	}
	if _, ok := merged["merged_version_id"].(string); !ok {
		t.Errorf("merge returned no merged_version_id: %v", merged)
	}
	rl.LogStep("merged cross-type pair", map[string]any{
		"pair_id":       pairID,
		"keep":          keep,
		"survivor_type": survivorType,
	})

	// The pair this merge decided is the verdict log; a decided pair is not
	// proposed any more, so a second verdict must be refused.
	if msg := consolidationToolError(t, projectID, sessionID, "entity-merge", map[string]any{
		"action":  "distinct",
		"pair_id": pairID,
		"reason":  "late verdict",
	}); !strings.Contains(msg, "not proposed") {
		t.Errorf("distinct on a merged pair refused with %q, want it to say the pair is not proposed", msg)
	}

	// The queue holds only the untouched same-type pair now: the merged pair is
	// settled and the cross-type pair naming the absorbed anchor is stale.
	afterMerge, _ := consolidationQueue(t, projectID, sessionID, "", 50)
	if len(afterMerge) != 1 {
		t.Fatalf("queue after merge holds %d pairs, want 1 (the untouched same-type pair)", len(afterMerge))
	}
	if got := consolidationString(t, afterMerge[0], "band"); got != "exact_same_type" {
		t.Errorf("remaining pair band = %q, want exact_same_type", got)
	}

	// ── the absorbed identity cannot be resurrected ──────────────────────────
	survivorID := seeded[survivorType]
	if survivorID == "" {
		t.Fatalf("no seeded id for survivor type %q", survivorType)
	}
	absorbedKey := seededKeys[absorbedType]
	if absorbedKey == "" {
		t.Fatalf("no seeded key for absorbed type %q", absorbedType)
	}
	// entity-create reports a per-entity failure inside a successful tool
	// transport result: the JSON-RPC result carries the {ok:false,error,...}
	// envelope, and the refusal text is on the item. Read the envelope for the
	// ok, the item for the message.
	envelope := parseAPIMCPToolResultText(t, callAPIMCPTool(t, projectID, sessionID, "entity-create", map[string]any{
		"entities": []any{map[string]any{
			"type": absorbedType,
			"key":  absorbedKey,
			"name": crossName,
			"properties": map[string]any{
				"description": "re-extracted from another document",
			},
		}},
	}))
	if ok, _ := envelope["ok"].(bool); ok {
		t.Fatalf("re-creating the absorbed identity succeeded: %v", envelope)
	}
	recreated, _ := envelope["data"].(map[string]any)
	msg := ""
	if results, _ := recreated["results"].([]any); len(results) == 1 {
		if item, _ := results[0].(map[string]any); item != nil {
			if ok, _ := item["ok"].(bool); !ok {
				msg, _ = item["error"].(string)
			}
		}
	}
	if msg == "" {
		msg, _ = recreated["error"].(string)
	}
	if !strings.Contains(msg, "was merged into canonical") {
		t.Errorf("re-creating the absorbed identity failed with %q, want a merge-ledger refusal", msg)
	}
	if !strings.Contains(msg, survivorID) {
		t.Errorf("the refusal must name the survivor %s, got %q", survivorID, msg)
	}

	// ── the survivor is the union, and the queue converges ───────────────────
	read := consolidationTool(t, projectID, sessionID, "entity-query", map[string]any{
		"type_name":          survivorType,
		"ids":                []any{survivorID},
		"include_properties": true,
		"field_strategy":     "full",
	})
	entities, _ := read["entities"].([]any)
	if len(entities) != 1 {
		t.Fatalf("entity-query by id returned %d entities, want 1: %v", len(entities), read)
	}
	entity, _ := entities[0].(map[string]any)
	props, _ := entity["properties"].(map[string]any)
	if got, _ := props["country"].(string); got != "DE" {
		t.Errorf("survivor properties.country = %v, want the absorbed object's \"DE\" filled in", props["country"])
	}
	wantDesc := map[string]string{
		"ConsolBurner": "A gas burner",
		"ConsolSite":   "Ignis plant",
	}[survivorType]
	if got, _ := props["description"].(string); got != wantDesc {
		t.Errorf("survivor description = %q, want the survivor's own %q (enrich does not overwrite)", got, wantDesc)
	}

	// Discovery keeps converging: the name group still has two live heads
	// (survivor + the third object), so the queue gains one pair. The queued
	// count is the assertion, not this run's proposed count, because the hourly
	// scheduler may have proposed the same pair a moment earlier.
	third := consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{"action": "discover"})
	if got := consolidationInt(t, third, "pairs_queued"); got != 2 {
		t.Fatalf("discover after the merge left %d pairs queued, want 2 (remaining duplicate + same-type pair)", got)
	}
	next, _ := consolidationQueue(t, projectID, sessionID, "", 50)
	var followUp map[string]any
	for _, p := range next {
		if consolidationString(t, p, "band") == "exact_cross_type" {
			followUp = p
		}
	}
	if followUp == nil {
		t.Fatalf("no cross-type follow-up pair in %v", next)
	}
	followKeep := "a"
	if consolidationString(t, followUp, "a_canonical_id") != survivorID {
		followKeep = "b"
	}
	if got := consolidationString(t, followUp, followKeep+"_canonical_id"); got != survivorID {
		t.Fatalf("follow-up pair does not contain the survivor %s: %v", survivorID, followUp)
	}
	consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{
		"action":     "merge",
		"pair_id":    consolidationString(t, followUp, "id"),
		"keep":       followKeep,
		"confirm":    true,
		"reason":     "e2e: last duplicate of the name group",
		"decided_by": "e2e-consolidation",
	})
	drained := consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{"action": "discover"})
	if got := consolidationInt(t, drained, "pairs_proposed"); got != 0 {
		t.Errorf("a drained name group proposed %d more pairs, want 0", got)
	}
	if got := consolidationInt(t, drained, "pairs_queued"); got != 1 {
		t.Errorf("queue after draining the name group = %d, want 1 (the untouched same-type pair)", got)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// The verdict log: distinct and deferred reopen only on new evidence
// ─────────────────────────────────────────────────────────────────────────────

func TestGraphConsolidation_VerdictsReopenOnNewVersion(t *testing.T) {
	rl := newRunLog(t)
	defer rl.Close()
	skipIfServerDown(t, rl)

	projectID, _ := setupProjectLogged(t, rl)
	sessionID := initUnifiedMCPSession(t)

	ts := time.Now().UnixNano()
	name := fmt.Sprintf("Harbour Office %d", ts)
	left := consolidationCreateEntity(t, projectID, sessionID,
		"ConsolOffice", fmt.Sprintf("consol-office-left-%d", ts), name,
		map[string]any{"description": "Harbour office, north side"})
	right := consolidationCreateEntity(t, projectID, sessionID,
		"ConsolOffice", fmt.Sprintf("consol-office-right-%d", ts), name,
		map[string]any{"description": "Harbour office, south side"})

	discover := func() (int, int) {
		out := consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{"action": "discover"})
		return consolidationInt(t, out, "pairs_proposed"), consolidationInt(t, out, "pairs_queued")
	}
	onlyPairID := func() string {
		pairs, _ := consolidationQueue(t, projectID, sessionID, "", 50)
		if len(pairs) != 1 {
			t.Fatalf("queue holds %d pairs, want 1", len(pairs))
		}
		return consolidationString(t, pairs[0], "id")
	}

	if proposed, queued := discover(); proposed != 1 || queued != 1 {
		t.Fatalf("discover proposed=%d queued=%d, want 1 and 1", proposed, queued)
	}
	pairID := onlyPairID()

	// A distinct verdict drains the queue and must survive a re-run: nothing
	// about either head changed, so there is no new evidence.
	distinct := consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{
		"action":     "distinct",
		"pair_id":    pairID,
		"reason":     "two separately surveyed offices",
		"decided_by": "e2e-consolidation",
	})
	if got := consolidationString(t, distinct, "status"); got != "distinct" {
		t.Fatalf("distinct returned status %q", got)
	}
	if pairs, _ := consolidationQueue(t, projectID, sessionID, "", 50); len(pairs) != 0 {
		t.Fatalf("queue holds %d pairs after a distinct verdict, want 0", len(pairs))
	}
	if proposed, queued := discover(); proposed != 0 || queued != 0 {
		t.Fatalf("discover re-proposed a distinct pair with no new evidence: proposed=%d queued=%d", proposed, queued)
	}

	// Advancing one head is new evidence: the same pair identity reopens.
	consolidationTool(t, projectID, sessionID, "entity-update", map[string]any{
		"entity_id":  left,
		"properties": map[string]any{"revision_note": "re-surveyed 2026"},
	})
	if _, queued := discover(); queued != 1 {
		t.Fatalf("discover after a version bump left %d pairs queued, want the reopened pair", queued)
	}
	if got := onlyPairID(); got != pairID {
		t.Fatalf("the reopened pair is %s, want the same pair identity %s", got, pairID)
	}

	// A deferred verdict parks the pair; the other head advancing reopens it.
	deferred := consolidationTool(t, projectID, sessionID, "entity-merge", map[string]any{
		"action":     "defer",
		"pair_id":    pairID,
		"reason":     "needs an owner decision",
		"decided_by": "e2e-consolidation",
	})
	if got := consolidationString(t, deferred, "status"); got != "deferred" {
		t.Fatalf("defer returned status %q", got)
	}
	if proposed, queued := discover(); proposed != 0 || queued != 0 {
		t.Fatalf("discover re-proposed a deferred pair with no new evidence: proposed=%d queued=%d", proposed, queued)
	}
	consolidationTool(t, projectID, sessionID, "entity-update", map[string]any{
		"entity_id":  right,
		"properties": map[string]any{"revision_note": "re-surveyed 2026"},
	})
	if _, queued := discover(); queued != 1 {
		t.Fatalf("discover after the second version bump left %d pairs queued, want the reopened pair", queued)
	}
	if got := onlyPairID(); got != pairID {
		t.Fatalf("the reopened pair is %s, want the same pair identity %s", got, pairID)
	}
}
