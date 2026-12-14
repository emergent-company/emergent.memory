package cmd

// Unit coverage for the convergence CLI surface that does not need a server: the
// flag-to-mapping conversion and the human-readable renderings.

import (
	"bytes"
	"strings"
	"testing"

	sdkschemaregistry "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaregistry"
)

func TestParseMergeMappingsSortsAndDistinguishesDrops(t *testing.T) {
	mapping, err := parseMergeMappings(
		[]string{"tax_id=vat_id", "name=name"},
		[]string{"notes"},
	)
	if err != nil {
		t.Fatalf("parseMergeMappings: %v", err)
	}
	want := []sdkschemaregistry.MergePropertyMapping{
		{From: "name", To: "name"},
		{From: "notes", Drop: true},
		{From: "tax_id", To: "vat_id"},
	}
	if len(mapping) != len(want) {
		t.Fatalf("mapping = %+v, want %+v", mapping, want)
	}
	for i := range want {
		if mapping[i] != want[i] {
			t.Errorf("mapping[%d] = %+v, want %+v", i, mapping[i], want[i])
		}
	}
}

func TestParseMergeMappingsRejectsBadFlags(t *testing.T) {
	cases := []struct {
		name     string
		mappings []string
		drops    []string
		want     string
	}{
		{name: "missing equals", mappings: []string{"tax_id"}, want: "use from=to"},
		{name: "empty destination", mappings: []string{"tax_id="}, want: "use from=to"},
		{name: "empty drop", drops: []string{" "}, want: "property name is required"},
		{name: "duplicate", mappings: []string{"a=b"}, drops: []string{"a"}, want: "more than once"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseMergeMappings(tc.mappings, tc.drops)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestPrintMergeResultDryRunNamesTheGaps(t *testing.T) {
	var out bytes.Buffer
	printMergeResult(&out, &sdkschemaregistry.MergeTypeResult{
		DryRun:                   true,
		Source:                   "Company",
		Target:                   "Organization",
		ObjectCount:              4,
		UnmappedSourceProperties: []string{"tax_id"},
		Mapping:                  []sdkschemaregistry.MergePropertyMapping{{From: "name", To: "name"}},
		KeyConflicts:             []sdkschemaregistry.MergeKeyConflict{{Key: "acme"}},
	})
	rendered := out.String()
	for _, want := range []string{
		"Merge Company -> Organization [dry run]",
		"unmapped:       tax_id",
		"key conflicts:  acme",
		"Dry run: nothing was written",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("output missing %q:\n%s", want, rendered)
		}
	}
}

func TestPrintMergeCandidatesShowsOverlapAndMapping(t *testing.T) {
	var out bytes.Buffer
	printMergeCandidates(&out, &sdkschemaregistry.MergeCandidatesResult{
		Source:           "Company",
		SourceProperties: []string{"address", "name", "tax_id"},
		Candidates: []sdkschemaregistry.MergeCandidate{{
			Name:                     "Organization",
			Origin:                   "catalog",
			Installed:                true,
			PropertyOverlap:          0.667,
			UnmappedSourceProperties: []string{"tax_id"},
		}},
	})
	rendered := out.String()
	for _, want := range []string{"Merge candidates for Company", "Organization", "catalog", "67%", "tax_id"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("output missing %q:\n%s", want, rendered)
		}
	}
}

func TestPrintCatalogueTypesShowsInstalledState(t *testing.T) {
	var out bytes.Buffer
	printCatalogueTypes(&out, &sdkschemaregistry.CatalogueTypesResult{
		Version: "1.16.0",
		Total:   1,
		Types: []sdkschemaregistry.CatalogueType{{
			Name:       "Organization",
			Installed:  true,
			Category:   "business",
			Properties: []string{"name", "url"},
		}},
	})
	rendered := out.String()
	for _, want := range []string{"version 1.16.0", "Organization", "business", "name, url"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("output missing %q:\n%s", want, rendered)
		}
	}
}
