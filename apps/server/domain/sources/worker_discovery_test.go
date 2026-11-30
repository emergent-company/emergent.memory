package sources

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/pipeline"
)

// fakeDiscoveryStarter records the calls the sync worker's gate makes. It is a
// pure unit double: the gate is the toggle's only enforcement point, so the
// spec scenarios (enabled → delegate, disabled → skip, unreadable setting →
// skip, pipeline mode off → skip, unreadable mode → skip) must be pinned
// without a database.
type fakeDiscoveryStarter struct {
	enabled     bool
	lookupErr   error
	mode        string
	modeErr     error
	startErr    error
	lookupCalls int
	modeCalls   int
	startCalls  int
	gotProject  uuid.UUID
	gotIDs      []uuid.UUID
}

func (f *fakeDiscoveryStarter) AutoDiscoveryEnabled(ctx context.Context, projectID uuid.UUID) (bool, error) {
	f.lookupCalls++
	return f.enabled, f.lookupErr
}

func (f *fakeDiscoveryStarter) PipelineMode(ctx context.Context, projectID uuid.UUID) (string, error) {
	f.modeCalls++
	return f.mode, f.modeErr
}

func (f *fakeDiscoveryStarter) Enqueue(ctx context.Context, projectID uuid.UUID, documentIDs []uuid.UUID) error {
	f.startCalls++
	f.gotProject = projectID
	f.gotIDs = documentIDs
	return f.startErr
}

// TestDelegateDiscovery pins the sync worker's discovery gate: the project
// setting and the pipeline mode decide whether a sync spends model calls, and
// an unreadable value of either fails closed instead of guessing. Mode off must
// suppress the enqueue even with auto_discovery_enabled on, which is what made
// `pipeline set off` inert before #1584.
func TestDelegateDiscovery(t *testing.T) {
	projectID := uuid.New()
	docA := uuid.New()
	docB := uuid.New()

	cases := []struct {
		name string
		// fake configuration
		starter   *fakeDiscoveryStarter
		noStarter bool
		// sync outcome
		created []string
		// expectations
		wantLookup string // "yes" | "no"
		wantMode   string // "yes" | "no"
		wantStart  bool
		wantIDs    []uuid.UUID
	}{
		{
			name:       "setting on under suggest delegates the ingested documents",
			starter:    &fakeDiscoveryStarter{enabled: true, mode: pipeline.ModeSuggest},
			created:    []string{docA.String(), docB.String()},
			wantLookup: "yes",
			wantMode:   "yes",
			wantStart:  true,
			wantIDs:    []uuid.UUID{docA, docB},
		},
		{
			name:       "setting off skips discovery without reading the mode",
			starter:    &fakeDiscoveryStarter{enabled: false, mode: pipeline.ModeSuggest},
			created:    []string{docA.String()},
			wantLookup: "yes",
			wantMode:   "no",
			wantStart:  false,
		},
		{
			name:       "unreadable setting fails closed",
			starter:    &fakeDiscoveryStarter{enabled: true, lookupErr: errors.New("db is down")},
			created:    []string{docA.String()},
			wantLookup: "yes",
			wantMode:   "no",
			wantStart:  false,
		},
		{
			name:       "pipeline mode off skips discovery even with the setting on",
			starter:    &fakeDiscoveryStarter{enabled: true, mode: pipeline.ModeOff},
			created:    []string{docA.String(), docB.String()},
			wantLookup: "yes",
			wantMode:   "yes",
			wantStart:  false,
		},
		{
			name:       "unreadable pipeline mode fails closed",
			starter:    &fakeDiscoveryStarter{enabled: true, mode: pipeline.ModeSuggest, modeErr: errors.New("db is down")},
			created:    []string{docA.String()},
			wantLookup: "yes",
			wantMode:   "yes",
			wantStart:  false,
		},
		{
			name:       "a start failure does not retry or fail the sync",
			starter:    &fakeDiscoveryStarter{enabled: true, mode: pipeline.ModeSuggest, startErr: errors.New("409 discovery already running")},
			created:    []string{docA.String()},
			wantLookup: "yes",
			wantMode:   "yes",
			wantStart:  true,
			wantIDs:    []uuid.UUID{docA},
		},
		{
			name:       "no new documents makes no call at all",
			starter:    &fakeDiscoveryStarter{enabled: true, mode: pipeline.ModeSuggest},
			created:    nil,
			wantLookup: "no",
			wantMode:   "no",
			wantStart:  false,
		},
		{
			name:       "unparsable document ids are dropped",
			starter:    &fakeDiscoveryStarter{enabled: true, mode: pipeline.ModeSuggest},
			created:    []string{"not-a-uuid", docA.String()},
			wantLookup: "yes",
			wantMode:   "yes",
			wantStart:  true,
			wantIDs:    []uuid.UUID{docA},
		},
		{
			name:       "only unparsable ids start nothing",
			starter:    &fakeDiscoveryStarter{enabled: true, mode: pipeline.ModeSuggest},
			created:    []string{"nope"},
			wantLookup: "yes",
			wantMode:   "yes",
			wantStart:  false,
		},
		{
			name:       "a container without the discovery module skips silently",
			noStarter:  true,
			created:    []string{docA.String()},
			wantLookup: "no",
			wantMode:   "no",
			wantStart:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := &SyncWorker{
				log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			if !tc.noStarter {
				w.discovery = tc.starter
			}

			w.delegateDiscovery(context.Background(), projectID, tc.created, w.log)

			if tc.starter != nil {
				wantLookups := 0
				if tc.wantLookup == "yes" {
					wantLookups = 1
				}
				if tc.starter.lookupCalls != wantLookups {
					t.Fatalf("setting lookups = %d, want %d", tc.starter.lookupCalls, wantLookups)
				}
				wantModes := 0
				if tc.wantMode == "yes" {
					wantModes = 1
				}
				if tc.starter.modeCalls != wantModes {
					t.Fatalf("mode lookups = %d, want %d", tc.starter.modeCalls, wantModes)
				}
				if tc.wantStart != (tc.starter.startCalls > 0) {
					t.Fatalf("StartDiscovery called %d times, want called=%v", tc.starter.startCalls, tc.wantStart)
				}
				if tc.starter.startCalls > 1 {
					t.Fatalf("StartDiscovery called %d times; a failed delegation must not be retried", tc.starter.startCalls)
				}
				if tc.wantStart {
					if tc.starter.gotProject != projectID {
						t.Fatalf("project = %s, want %s", tc.starter.gotProject, projectID)
					}
					if len(tc.starter.gotIDs) != len(tc.wantIDs) {
						t.Fatalf("document ids = %v, want %v", tc.starter.gotIDs, tc.wantIDs)
					}
					for i := range tc.wantIDs {
						if tc.starter.gotIDs[i] != tc.wantIDs[i] {
							t.Fatalf("document ids = %v, want %v", tc.starter.gotIDs, tc.wantIDs)
						}
					}
				}
			}
		})
	}
}
