package main

import (
	"encoding/json"
	"net/url"
	"testing"
)

func TestParseRuleTriggersAndTransitions(t *testing.T) {
	triggers := parseRuleTriggers("ready | claim it\n\nrevision | rework")
	if len(triggers) != 2 {
		t.Fatalf("triggers = %#v", triggers)
	}
	if triggers[0].Status != "ready" || triggers[0].Prompt != "claim it" {
		t.Fatalf("first trigger = %#v", triggers[0])
	}
	if triggers[1].Status != "revision" || triggers[1].Prompt != "rework" {
		t.Fatalf("second trigger = %#v", triggers[1])
	}
	trans := parseRuleTransitions("in_progress -> review\nblocked -> ready\nnonsense")
	if len(trans) != 2 || trans[0].From != "in_progress" || trans[0].To != "review" {
		t.Fatalf("transitions = %#v", trans)
	}
}

func TestValidateGatewayWorkRules(t *testing.T) {
	props, _ := json.Marshal(map[string]any{"title": map[string]any{"type": "string"}})
	compiled := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "in_progress", "review", "done"}, Properties: props},
	}}
	def := &AgentDefinition{
		Name: "worker",
		WorkConfig: &AgentWorkConfig{
			Status: AgentWorkStatusConfig{Ready: "ready", InProgress: "in_progress", Review: "review", Done: "done"},
			ObjectRules: []AgentObjectRule{{
				ObjectType: "Task",
				Triggers:   []AgentWorkTrigger{{Status: "ready"}},
				Fields:     []string{"title"},
			}},
		},
	}
	if err := validateGatewayWorkRules(def, compiled); err != nil {
		t.Fatalf("valid rules rejected: %v", err)
	}
	def.WorkConfig.ObjectRules[0].Triggers = []AgentWorkTrigger{{Status: "review"}}
	if err := validateGatewayWorkRules(def, compiled); err == nil {
		t.Fatal("review trigger accepted")
	}
	def.WorkConfig.ObjectRules[0].Triggers = []AgentWorkTrigger{{Status: "ready"}}
	def.WorkConfig.ObjectRules[0].Fields = []string{"nope"}
	if err := validateGatewayWorkRules(def, compiled); err == nil {
		t.Fatal("unknown field accepted")
	}
	def.WorkConfig.ObjectRules[0].Fields = nil

	// Claim actions are a closed vocabulary; the UI must not persist a spelling
	// the runtime tool will never accept.
	def.WorkConfig.ObjectRules[0].ClaimActions = []string{"take", "hold", "hand_off"}
	if err := validateGatewayWorkRules(def, compiled); err != nil {
		t.Fatalf("valid claim actions rejected: %v", err)
	}
	def.WorkConfig.ObjectRules[0].ClaimActions = []string{"grab"}
	if err := validateGatewayWorkRules(def, compiled); err == nil {
		t.Fatal("unknown claim action accepted")
	}
	def.WorkConfig.ObjectRules[0].ClaimActions = []string{"take", "take"}
	if err := validateGatewayWorkRules(def, compiled); err == nil {
		t.Fatal("duplicate claim action accepted")
	}
}

func TestApplyWorkBoardItemsPerType(t *testing.T) {
	types := []CompiledType{
		{Name: "Bug", BoardEnabled: true, AllowedStatuses: []string{"open", "triaged", "closed"}},
		{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "in_progress", "done"}},
		{Name: "Empty", BoardEnabled: true, AllowedStatuses: []string{"a", "b"}},
	}
	items := []WorkItem{
		{Type: "Task", Status: "ready", CanonicalID: "t1"},
		{Type: "Bug", Status: "open", CanonicalID: "b1"},
		{Type: "Bug", Status: "open", CanonicalID: "b2"},
	}
	data := workData{
		ObjectTypes: types,
		BoardTypes:  boardTypesFromCompiled(&CompiledSchemaTypes{ObjectTypes: types}),
	}
	applyWorkBoardItems(&data, items, nil)
	// One type per page: the first board type (alphabetical) is selected when no
	// ?type= is given.
	if data.SelectedType != "Bug" || data.Matrix.Type != "Bug" {
		t.Fatalf("selected type = %q matrix = %q, want Bug", data.SelectedType, data.Matrix.Type)
	}
	if len(data.Matrix.Columns) != 3 || data.Matrix.Columns[0].Status != "open" || data.Matrix.Columns[0].Count != 2 {
		t.Fatalf("Bug columns = %#v", data.Matrix.Columns)
	}
	// The per-type counts cover every board type; the matrix covers the one selected.
	if data.TypeCounts["Bug"] != 2 || data.TypeCounts["Task"] != 1 || data.TypeCounts["Empty"] != 0 {
		t.Fatalf("type counts = %#v", data.TypeCounts)
	}

	// An explicit type renders that type's lanes even when it has no items.
	filtered := workData{
		ObjectTypes: types,
		BoardTypes:  data.BoardTypes,
	}
	applyWorkBoardItems(&filtered, items, url.Values{"type": {"Empty"}})
	if filtered.SelectedType != "Empty" || filtered.Matrix.Type != "Empty" {
		t.Fatalf("explicit type = %q matrix = %q, want Empty", filtered.SelectedType, filtered.Matrix.Type)
	}
	if len(filtered.Matrix.Columns) != 2 || filtered.Matrix.Total != 0 {
		t.Errorf("Empty matrix = %+v, want 2 empty lanes", filtered.Matrix)
	}

	// The execution filter narrows the matrix, not the per-type counts: load-more
	// reads them against the fetch window, so a filter that hides every Bug card
	// must not make Bug look exhausted.
	blocked := workData{
		ObjectTypes: types,
		BoardTypes:  data.BoardTypes,
	}
	applyWorkBoardItems(&blocked, items, url.Values{"type": {"Bug"}, "execFilter": {"1"}, "exec": {"blocked"}})
	if blocked.Matrix.Total != 0 {
		t.Fatalf("blocked-only matrix = %+v, want empty", blocked.Matrix)
	}
	if blocked.TypeCounts["Bug"] != 2 || blocked.TypeCounts["Task"] != 1 {
		t.Fatalf("per-type counts = %#v, want the unfiltered counts", blocked.TypeCounts)
	}
}

func TestParseRuleInvocation(t *testing.T) {
	inv, err := parseRuleInvocation(`{"model":"provider/model","credential":{"kind":"github_app","permissions":{"contents":"write"}}}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if inv["model"] != "provider/model" {
		t.Fatalf("inv = %#v", inv)
	}
	if _, err := parseRuleInvocation(`[]`); err == nil {
		t.Fatal("array accepted as invocation")
	}
	if inv, err := parseRuleInvocation("  "); err != nil || inv != nil {
		t.Fatalf("empty = %#v, %v", inv, err)
	}
}
