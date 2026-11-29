package main

import (
	"testing"

	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/internal/config"
)

// TestFxGraphValidates is the regression test for the crash-loop that took the
// dev deployment down: an fx cycle only reachable with the agents feature on
// (agents -> mcp -> projects -> agents) that no unit test touched, because
// nothing in CI built the real dependency graph.
//
// fx.ValidateApp walks the graph exactly as fx.New(opts...).Run() would —
// resolving every invoke's dependency chain and detecting cycles — without
// calling a single constructor, so it needs no database, no object store and no
// network, and still fails on the shape that refuses to boot.
//
// The feature sets asserted here are the ones the server actually ships with
// (internal/config defaults). Combinations that are already impossible for
// unrelated, pre-existing reasons are deliberately absent rather than papered
// over:
//   - agents without sandbox: *agents.AgentExecutor requires
//     *sandbox.AutoProvisioner, provided by sandbox.Module;
//   - agents without mcp: *agents.ToolPool requires *mcp.Service;
//   - mcp (or "everything", i.e. agents) without the agents module:
//     *projects.Service requires *agents.Repository, so it is not optional.
func TestFxGraphValidates(t *testing.T) {
	tests := []struct {
		name     string
		features config.FeatureSet
	}{
		{
			// config.FeatureSet's env defaults minus FEATURE_DEVTOOLS
			// (production), plus devtools so every conditional fx option —
			// including the agents/backups invoke pair — is built at least once.
			name: "all features enabled",
			features: config.FeatureSet{
				Chat:          true,
				Agents:        true,
				MCP:           true,
				MCPRegistry:   true,
				MCPRelay:      true,
				Sandbox:       true,
				SandboxImages: true,
				Backups:       true,
				Monitoring:    true,
				Tracing:       true,
				Devtools:      true,
				SuperAdmin:    true,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := []fx.Option{coreFxOptions()}
			opts = append(opts, featureFxOptions(tc.features)...)
			opts = append(opts, fx.NopLogger)

			if err := fx.ValidateApp(opts...); err != nil {
				t.Fatalf("fx graph does not validate (the server would exit 1 on startup): %v", err)
			}
		})
	}
}
