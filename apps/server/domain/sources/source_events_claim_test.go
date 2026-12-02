package sources

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
	cryptoutil "github.com/emergent-company/emergent.memory/pkg/crypto"
)

func claimTestRSAKeyPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

// TestClaimIssueDegradesOnPartialLabelWrite is the regression test for issue
// #1438. A successful HTTP response that omits a requested claim label used to
// abort the whole delivery. It must instead retry once, roll the mirror back and
// degrade: the claim result carries the reason and the caller keeps dispatching.
func TestClaimIssueDegradesOnPartialLabelWrite(t *testing.T) {
	keyHex, err := cryptoutil.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := hex.DecodeString(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	sealedKey, err := SealSourceBlob(keyBytes, claimTestRSAKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}

	var labelCreates, labelAdds, removedLabels, removedAssignees int
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/7":
			_, _ = w.Write([]byte(`{"number":7,"title":"fix","state":"open","labels":[],"assignees":[]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/labels/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/labels":
			labelCreates++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/assignees":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/labels":
			labelAdds++
			// Deliberately omit manager: memory-coding to simulate GitHub
			// silently dropping an unknown label. The retry gets the same
			// answer, so the claim must degrade rather than abort.
			_, _ = w.Write([]byte(`[{"name":"status: in-progress"}]`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/issues/7/labels/"):
			removedLabels++
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/owner/repo/issues/7/assignees":
			removedAssignees++
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()

	d := NewSourceEventDispatcher(nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.key = keyBytes
	d.apiBaseURL = fake.URL
	d.minter = githubapp.NewTokenMinter(fake.URL, fake.Client())
	d.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fake.URL, token, fake.Client())
	}

	src := &Source{Config: map[string]any{"assignee_login": "mkucharz"}}
	app := &SourceApp{AppID: 99, PrivateKeyEncrypted: sealedKey}
	p := &githubapp.WebhookPayload{}
	p.Installation.ID = 42
	p.Issue.Number = 7

	claim, err := d.claimIssue(context.Background(), &VerifiedSourceEvent{App: app, Payload: p}, src, "owner/repo", "coding", true, nil)
	if err != nil {
		t.Fatalf("a dropped claim label must degrade, not abort the dispatch: %v", err)
	}
	if claim.degraded == "" {
		t.Fatal("expected the degraded claim to carry the failure reason")
	}
	if !strings.Contains(claim.degraded, "add issue claim labels") {
		t.Fatalf("degraded reason = %q, want the claim-label failure", claim.degraded)
	}
	if labelAdds != 2 {
		t.Fatalf("label adds = %d, want 1 attempt + 1 retry", labelAdds)
	}
	if labelCreates != 4 {
		t.Fatalf("label creates = %d, want 2 labels ensured twice", labelCreates)
	}
	// The mirror stays honest: the partial claim is rolled back.
	if removedLabels != 2 {
		t.Fatalf("removed labels = %d, want 2", removedLabels)
	}
	if removedAssignees != 1 {
		t.Fatalf("removed assignees = %d, want 1", removedAssignees)
	}
	if claim.foreign {
		t.Fatal("a degraded claim is ours, not a peer's")
	}
}

// TestBoardIssueClaimConflict pins the durable, board-side one-owner guard: a
// degraded claim rolls the GitHub labels back, so a later delivery must decide
// ownership from the marker the dispatch wrote to the board instead of reading
// an unclaimed issue and starting a duplicate run (issue #1438).
func TestBoardIssueClaimConflict(t *testing.T) {
	sourceA := uuid.New()
	sourceB := uuid.New()
	for _, tc := range []struct {
		name      string
		obj       *graph.GraphObject
		wantOurs  bool
		wantOther bool
	}{
		{"no board item", nil, false, false},
		{"observation-only mirror", &graph.GraphObject{Properties: map[string]any{
			"source_id": sourceA.String(), "status": "ready",
		}}, false, false},
		{"same source", &graph.GraphObject{Properties: map[string]any{
			"source_id": sourceA.String(), "source_trigger_id": "t1", "dispatched_by": "coding",
		}}, true, false},
		{"another source", &graph.GraphObject{Properties: map[string]any{
			"source_id": sourceB.String(), "source_trigger_id": "t1", "dispatched_by": "coding",
		}}, false, true},
		{"same lane without a source", &graph.GraphObject{Properties: map[string]any{
			"dispatched_by": "coding",
		}}, true, false},
		{"another lane without a source", &graph.GraphObject{Properties: map[string]any{
			"dispatched_by": "peer",
		}}, false, true},
		{"unattributable trigger marker", &graph.GraphObject{Properties: map[string]any{
			"source_trigger_id": "t1",
		}}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ours, foreign := boardIssueClaimConflict(tc.obj, sourceA, "coding")
			if ours != tc.wantOurs || foreign != tc.wantOther {
				t.Fatalf("ours=%v foreign=%v, want ours=%v foreign=%v", ours, foreign, tc.wantOurs, tc.wantOther)
			}
		})
	}
}

// TestClaimIssueHonoursDurableBoardClaim proves a second lane cannot re-claim an
// issue whose degraded dispatch left the mirror clean, and that the owning
// source stays ours.
func TestClaimIssueHonoursDurableBoardClaim(t *testing.T) {
	keyHex, err := cryptoutil.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := hex.DecodeString(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	sealedKey, err := SealSourceBlob(keyBytes, claimTestRSAKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}

	var writes int
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/7":
			_, _ = w.Write([]byte(`{"number":7,"title":"fix","state":"open","labels":[],"assignees":[]}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/"):
			writes++
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()

	d := NewSourceEventDispatcher(nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.key = keyBytes
	d.apiBaseURL = fake.URL
	d.minter = githubapp.NewTokenMinter(fake.URL, fake.Client())
	d.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fake.URL, token, fake.Client())
	}

	src := &Source{Config: map[string]any{"assignee_login": "mkucharz"}}
	src.ID = uuid.New()
	app := &SourceApp{AppID: 99, PrivateKeyEncrypted: sealedKey}
	p := &githubapp.WebhookPayload{}
	p.Installation.ID = 42
	p.Issue.Number = 7

	// Another source already dispatched this issue; its claim write degraded, so
	// the live mirror shows no claim at all.
	other := &graph.GraphObject{Properties: map[string]any{
		"source_id": uuid.NewString(), "source_trigger_id": "t1", "dispatched_by": "peer",
	}}
	claim, err := d.claimIssue(context.Background(), &VerifiedSourceEvent{App: app, Payload: p}, src, "owner/repo", "coding", true, other)
	if err != nil {
		t.Fatal(err)
	}
	if !claim.foreign {
		t.Fatal("a durable claim from another source must be foreign even with a clean mirror")
	}
	if writes != 0 {
		t.Fatalf("claim writes = %d, want 0: a foreign claim must not be written", writes)
	}

	// The same source owns it: no second receipt, and the mirror is healed.
	mine := &graph.GraphObject{Properties: map[string]any{
		"source_id": src.ID.String(), "source_trigger_id": "t1", "dispatched_by": "coding",
	}}
	claim, err = d.claimIssue(context.Background(), &VerifiedSourceEvent{App: app, Payload: p}, src, "owner/repo", "coding", true, mine)
	if err != nil {
		t.Fatal(err)
	}
	if claim.foreign || !claim.ours {
		t.Fatalf("ours=%v foreign=%v, want the same source to stay ours", claim.ours, claim.foreign)
	}
}

// TestPreserveIssueDispatchMarkers pins the non-start half of the dispatch
// contract: a labelled/edited delivery replaces the board property bag, so it
// must carry forward the markers an earlier start wrote, and must never mint
// one for an item that carries none — otherwise a backfilled issue would look
// source-dispatched and the reconciler would enqueue a run for it (issue
// #1438).
func TestPreserveIssueDispatchMarkers(t *testing.T) {
	stamped := &graph.GraphObject{Properties: map[string]any{
		"source_id": "source-1", "source_trigger_id": "trigger-1", agents.SourceDispatchedByProperty: "coding",
	}}
	props := map[string]any{"source_id": "source-1", "status": "ready"}
	preserveIssueDispatchMarkers(stamped, props)
	if props["source_trigger_id"] != "trigger-1" {
		t.Fatalf("source_trigger_id = %v, want the earlier start marker carried forward", props["source_trigger_id"])
	}
	if props[agents.SourceDispatchedByProperty] != "coding" {
		t.Fatalf("dispatched_by = %v, want the earlier start marker carried forward", props[agents.SourceDispatchedByProperty])
	}

	backfill := &graph.GraphObject{Properties: map[string]any{"source_id": "source-1", "status": "ready"}}
	props = map[string]any{"source_id": "source-1", "status": "ready"}
	preserveIssueDispatchMarkers(backfill, props)
	if _, ok := props["source_trigger_id"]; ok {
		t.Fatal("a non-start delivery must not stamp source_trigger_id on a backfilled item")
	}
	if _, ok := props[agents.SourceDispatchedByProperty]; ok {
		t.Fatal("a non-start delivery must not stamp dispatched_by on a backfilled item")
	}

	preserveIssueDispatchMarkers(nil, props)
	if len(props) != 2 {
		t.Fatalf("props = %v, want no marker added without an existing item", props)
	}
}

// TestIssueClaimGate pins the #1478 guard: a delivery for a disabled agent may
// neither write a claim nor even read the live issue, while an enabled agent
// keeps the #1378 C split between a start delivery (writes the claim) and a
// labelled/edit delivery (observes it to mirror labels and refuse a peer's).
func TestIssueClaimGate(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wantStart   bool
		observable  bool
		agentEnable bool
		wantWrite   bool
		wantCheck   bool
	}{
		{"enabled start delivery writes and checks", true, true, true, true, true},
		{"enabled non-start delivery only checks", false, true, true, false, true},
		{"enabled delivery with nothing to observe", false, false, true, false, false},
		{"disabled start delivery never writes or checks", true, true, false, false, false},
		{"disabled non-start delivery never checks", false, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write, check := issueClaimGate(tc.wantStart, tc.observable, tc.agentEnable)
			if write != tc.wantWrite || check != tc.wantCheck {
				t.Fatalf("write=%v check=%v, want write=%v check=%v", write, check, tc.wantWrite, tc.wantCheck)
			}
		})
	}
}

// TestClaimIssueForRunStartClaimsAnIdempotentIssue is the run-start half of
// issue #1729: the agents domain calls this core when a source-dispatched board
// item starts its run, with the source's own App rather than a webhook payload.
// The first call performs the claim (the issue the ingest path left free is
// claimed now); a second call on the now-claimed issue writes nothing.
func TestClaimIssueForRunStartClaimsAnIdempotentIssue(t *testing.T) {
	keyHex, err := cryptoutil.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := hex.DecodeString(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	sealedKey, err := SealSourceBlob(keyBytes, claimTestRSAKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}

	sourceID := uuid.New()
	claimed := false
	writes := 0
	var writePaths []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writePaths = append(writePaths, r.URL.Path)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/7":
			labels := `[]`
			assignees := `[]`
			if claimed {
				labels = `[{"name":"status: in-progress"},{"name":"manager: memory-coding"},{"name":"claimed-by: ` + sourceID.String() + `"}]`
				assignees = `[{"login":"mkucharz"}]`
			}
			_, _ = w.Write([]byte(`{"number":7,"title":"fix","state":"open","labels":` + labels + `,"assignees":` + assignees + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/labels":
			writes++
			claimed = true
			_, _ = w.Write([]byte(`[{"name":"status: in-progress"},{"name":"manager: memory-coding"},{"name":"claimed-by: ` + sourceID.String() + `"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/assignees":
			writes++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/comments":
			writes++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/owner/repo/labels/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/labels":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()

	d := NewSourceEventDispatcher(nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.key = keyBytes
	d.apiBaseURL = fake.URL
	d.minter = githubapp.NewTokenMinter(fake.URL, fake.Client())
	d.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(fake.URL, token, fake.Client())
	}

	src := &Source{Config: map[string]any{"assignee_login": "mkucharz"}}
	src.ID = sourceID
	app := &SourceApp{AppID: 99, PrivateKeyEncrypted: sealedKey}

	claim, err := d.claimIssueFor(context.Background(), src, app, 42, "owner/repo", 7, "coding-agent", true, nil)
	if err != nil {
		t.Fatalf("run-start claim: %v", err)
	}
	if claim.foreign || claim.degraded != "" {
		t.Fatalf("claim = %+v, want a healthy own claim", claim)
	}
	if writes != 3 {
		t.Fatalf("claim writes = %d (%v), want assign + labels + receipt", writes, writePaths)
	}

	// A second dispatch of the same item must observe the claim and write
	// nothing: the claim is idempotent.
	before := writes
	claim, err = d.claimIssueFor(context.Background(), src, app, 42, "owner/repo", 7, "coding-agent", true, nil)
	if err != nil {
		t.Fatalf("idempotent run-start claim: %v", err)
	}
	if !claim.ours {
		t.Fatal("the second claim must observe the issue as ours")
	}
	if writes != before {
		t.Fatalf("claim writes = %d after the second claim, want no write", writes-before)
	}
}
