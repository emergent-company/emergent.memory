package skills

// The SDK restates the import endpoint's wire literals because it is a separate
// Go module (apps/server/pkg/sdk/go.mod) and cannot import this package. Nothing
// in the SDK can notice a rename here, and the CLI and the web UI switch on these
// values, so the comparison lives where both copies are importable: the server
// module, whose go.mod replaces the SDK with ./pkg/sdk.
//
// Precedent: domain/mcp imports pkg/sdk/schemaicon from a test for the same
// reason. A test-only import adds no production edge.

import (
	"testing"

	sdkskills "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
)

func TestSDKImportConstantsMatchTheServer(t *testing.T) {
	pairs := []struct {
		what   string
		server string
		sdk    string
	}{
		{"source kind github", SourceGitHub, sdkskills.ImportSourceKindGitHub},
		{"source kind archive", SourceArchive, sdkskills.ImportSourceKindArchive},
		{"source kind well-known", SourceWellKnown, sdkskills.ImportSourceKindWellKnown},

		{"action create", ImportActionCreate, sdkskills.ImportActionCreate},
		{"action replace", ImportActionReplace, sdkskills.ImportActionReplace},
		{"action unchanged", ImportActionUnchanged, sdkskills.ImportActionUnchanged},

		{"code source_invalid", CodeSourceInvalid, sdkskills.CodeSourceInvalid},
		{"code source_not_found", CodeSourceNotFound, sdkskills.CodeSourceNotFound},
		{"code source_no_skill", CodeSourceNoSkill, sdkskills.CodeSourceNoSkill},
		{"code source_invalid_tree", CodeSourceInvalidTree, sdkskills.CodeSourceInvalidTree},
		{"code source_host_not_allowed", CodeSourceHostNotAllowed, sdkskills.CodeSourceHostNotAllowed},
		{"code source_entry_invalid", CodeSourceEntryInvalid, sdkskills.CodeSourceEntryInvalid},
		{"code source_digest_mismatch", CodeSourceDigestMismatch, sdkskills.CodeSourceDigestMismatch},
		{"code source_upstream_error", CodeSourceUpstream, sdkskills.CodeSourceUpstream},
	}

	if len(pairs) != 14 {
		t.Fatalf("this test pins 14 literals, has %d", len(pairs))
	}
	for _, pair := range pairs {
		if pair.server != pair.sdk {
			t.Errorf("%s drifts: server %q, SDK %q", pair.what, pair.server, pair.sdk)
		}
	}
}

// TestImportRequestBudgetFitsInsideTheSDKClientTimeout pins the cross-module
// half of D4's invariant. The server bounds one import request
// (importRequestBudget) and the SDK bounds the call it makes
// (sdkskills.ImportClientTimeout); the client bound has to stay the larger of
// the two, or every import through the SDK times out client-side on a request
// the server is still completing — a failure the caller reports as a broken
// source. Neither number can reference the other in production code (the SDK is
// a separate Go module), so the assertion lives here, where both are importable.
func TestImportRequestBudgetFitsInsideTheSDKClientTimeout(t *testing.T) {
	if importRequestBudget >= sdkskills.ImportClientTimeout {
		t.Fatalf("importRequestBudget %s must stay below the SDK's import client timeout %s: "+
			"an import that outlives the client is a client-side failure for a request the server is still completing",
			importRequestBudget, sdkskills.ImportClientTimeout)
	}
}
