package mcp

import (
	"slices"
	"strings"
	"testing"
)

// legacyStaticToolNames is the static catalog's name order as it stood when the
// table moved out of service.go. The move was meant to be behaviour free, and
// catalog order is observable (consolidation folds definitions in this order and
// the advertised catalog lists the survivors), so the order is pinned here.
var legacyStaticToolNames = []string{
	"project-get",
	"project-list",
	"project-use",
	"project-update",
	"project-create",
	"schema-version",
	"entity-type-list",
	"entity-query",
	"entity-history",
	"entity-search",
	"entity-edges-get",
	"schema-list",
	"schema-get",
	"schema-list-available",
	"schema-list-installed",
	"schema-pack-claims",
	"schema-assign",
	"schema-assignment-update",
	"schema-uninstall",
	"schema-create",
	"schema-delete",
	"schema-history",
	"schema-compiled-types",
	"schema-icon-list",
	"entity-create",
	"relationship-create",
	"entity-update",
	"entity-delete",
	"entity-bulk-update",
	"entity-restore",
	"entity-specialise",
	"entity-reclassify",
	"entity-merge",
	"session-get-messages",
	"graph-branch-list",
	"graph-branch-get",
	"graph-branch-create",
	"graph-branch-update",
	"graph-branch-merge",
	"graph-branch-merge-readiness",
	"graph-branch-fork",
	"graph-branch-delete",
	"search-hybrid",
	"search-semantic",
	"search-similar",
	"graph-traverse",
	"relationship-list",
	"relationship-update",
	"relationship-delete",
	"tag-list",
	"schema-migration-preview",
	"migration-archive-list",
	"migration-archive-get",
	"schema-migrate-preview",
	"schema-migrate-execute",
	"schema-migrate-rollback",
	"schema-migrate-commit",
	"schema-migration-job-status",
}

// TestStaticLegacyToolCatalogOrder proves the split static catalog still holds
// every tool, in the same order, each with a description: splitting the table
// into per-resource groups must not drop, duplicate or reorder a definition.
func TestStaticLegacyToolCatalogOrder(t *testing.T) {
	tools := staticLegacyToolCatalog((&Service{}).effectiveEntityQueryFullMaxLimit())
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Name
		if tool.Description == "" {
			t.Errorf("%s: empty description", tool.Name)
		}
	}
	if !slices.Equal(names, legacyStaticToolNames) {
		t.Fatalf("static catalog order drifted from the pinned list:\n got: %v\nwant: %v", names, legacyStaticToolNames)
	}
}

// TestStaticLegacyToolCatalogThreadsEntityQueryLimit proves the two definitions
// that advertise the enforced entity-query cap get it from the caller: the
// catalog is a pure function of that limit, as it was when it was a method body.
func TestStaticLegacyToolCatalogThreadsEntityQueryLimit(t *testing.T) {
	const limit = 7
	tools := staticLegacyToolCatalog(limit)
	found := map[string]bool{}
	for _, tool := range tools {
		for _, prop := range tool.InputSchema.Properties {
			if strings.Contains(prop.Description, "capped to 7") {
				found[tool.Name] = true
			}
		}
	}
	for _, name := range []string{"entity-query", "search-hybrid"} {
		if !found[name] {
			t.Errorf("%s: description does not advertise the enforced cap of %d", name, limit)
		}
	}
}

// TestStaticLegacyToolCatalogReturnsFreshSlice proves the table is built per
// call rather than shared package state: legacyToolDefinitionsForProject
// replaces entries in the slice it is handed, and that must not leak into the
// next caller's catalog.
func TestStaticLegacyToolCatalogReturnsFreshSlice(t *testing.T) {
	first := staticLegacyToolCatalog(5)
	first[0] = ToolDefinition{Name: "mutated"}
	if second := staticLegacyToolCatalog(5); second[0].Name != "project-get" {
		t.Fatalf("static catalog shares state between calls: first tool is %q", second[0].Name)
	}
}

// TestLegacyToolDefinitionsStartsFromStaticCatalog proves the method keeps the
// static table at the head of the per-verb catalog before appending the dynamic
// builders and handler-provided tools.
func TestLegacyToolDefinitionsStartsFromStaticCatalog(t *testing.T) {
	svc := &Service{}
	static := staticLegacyToolCatalog(svc.effectiveEntityQueryFullMaxLimit())
	legacy := svc.legacyToolDefinitions()
	if len(legacy) <= len(static) {
		t.Fatalf("legacy catalog has %d tools, want more than the %d static ones (dynamic builders must still be appended)", len(legacy), len(static))
	}
	got := make([]string, len(static))
	for i := range static {
		got[i] = legacy[i].Name
	}
	if !slices.Equal(got, legacyStaticToolNames) {
		t.Fatalf("legacy catalog does not start with the static table:\n got: %v\nwant: %v", got, legacyStaticToolNames)
	}
}
