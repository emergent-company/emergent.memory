package a2ui

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

// iosCatalogFixture is the checked-in copy of BasicCatalog that the iOS chat
// renderer's parity test reads (ChatSurfaceParityTests.swift). The iOS suite
// cannot import Go, so it derives its "every catalog card" list from this file
// instead of typing the ids by hand; this test keeps the copy equal to the live
// catalog. Adding a component to BasicCatalog therefore fails here — with the
// instructions to update the fixture and the renderer — rather than reaching the
// phone as a raw prop dump (#1706).
const iosCatalogFixture = "../../../../apps/ios/VoiceAgentTests/Fixtures/a2ui-basic-catalog.json"

func TestIOSCatalogFixtureMatchesBasicCatalog(t *testing.T) {
	raw, err := os.ReadFile(iosCatalogFixture)
	if err != nil {
		t.Fatalf("read iOS catalog fixture: %v", err)
	}
	var fixture struct {
		CatalogID  string   `json:"catalogId"`
		Components []string `json:"components"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode %s: %v", iosCatalogFixture, err)
	}
	if fixture.CatalogID != CatalogID {
		t.Fatalf("fixture catalogId is %q, want %q", fixture.CatalogID, CatalogID)
	}

	want := append([]string(nil), BasicCatalog.IDs()...)
	sort.Strings(want)
	got := append([]string(nil), fixture.Components...)
	sort.Strings(got)

	if len(got) != len(want) {
		t.Fatalf("iOS catalog fixture lists %d components, BasicCatalog has %d: update %s and A2UICardKind in apps/ios/VoiceAgent/Chat/ChatUISurfaceView.swift",
			len(got), len(want), iosCatalogFixture)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("iOS catalog fixture component %d is %q, BasicCatalog has %q: update %s and A2UICardKind in apps/ios/VoiceAgent/Chat/ChatUISurfaceView.swift",
				i, got[i], want[i], iosCatalogFixture)
		}
	}
}
