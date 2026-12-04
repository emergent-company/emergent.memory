package schemas

import (
	"encoding/json"
	"testing"
)

// TestApplyUIConfigFallbackFillsDescription pins the compiled-view half of #1806:
// an installed pack whose object definitions predate the fix carries its type
// descriptions only in ui_configs, and the compiled-types read must serve them
// from there rather than reporting an empty description. A definition's own
// description still wins, and a null ui_configs entry is treated as absent.
func TestApplyUIConfigFallbackFillsDescription(t *testing.T) {
	objectTypes := parseObjectTypeSchemas(json.RawMessage(`[
		{"name":"TurbochargerFrame","properties":{}},
		{"name":"Component","description":"A part of a larger assembly.","properties":{}},
		{"name":"Undocumented","properties":{}}
	]`), "pack-1", "test-schema", "1.0.0")
	if objectTypes == nil {
		t.Fatal("expected non-nil parsed object types")
	}

	uiConfigs := map[string]json.RawMessage{
		"TurbochargerFrame": json.RawMessage(`{"icon":"box","description":" A cast frame that carries the turbocharger. "}`),
		"Component":         json.RawMessage(`{"description":"UI wording that must not shadow the definition."}`),
		"Undocumented":      json.RawMessage(`null`),
	}
	applyUIConfigFallback(objectTypes, uiConfigs)

	byName := make(map[string]ObjectTypeSchema, len(objectTypes))
	for _, ot := range objectTypes {
		byName[ot.Name] = ot
	}

	if got, want := byName["TurbochargerFrame"].Description, "A cast frame that carries the turbocharger."; got != want {
		t.Errorf("TurbochargerFrame description = %q, want %q", got, want)
	}
	if got, want := string(byName["TurbochargerFrame"].UI), `{"icon":"box","description":" A cast frame that carries the turbocharger. "}`; got != want {
		t.Errorf("TurbochargerFrame ui = %s, want %s", got, want)
	}
	if got, want := byName["Component"].Description, "A part of a larger assembly."; got != want {
		t.Errorf("Component description = %q, want the definition's own %q", got, want)
	}
	if got := byName["Undocumented"].Description; got != "" {
		t.Errorf("Undocumented description = %q, want empty", got)
	}
}
