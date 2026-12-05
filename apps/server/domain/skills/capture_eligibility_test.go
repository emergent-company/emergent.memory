package skills

import "testing"

// agentOptsInToCapture decides which agents the background review is allowed to
// look at. Learning and loading are separate choices, so a declared skill list
// or an explicit "suggest" override opts in even when auto-loading is off —
// accepting the capture is what turns loading on. The project policy remains
// the master switch, and an explicit "auto" on the agent is not an extra
// opt-in (an override may only narrow).
func TestAgentOptsInToCapture(t *testing.T) {
	str := func(s string) *string { return &s }
	capWith := func(mode string) *AgentSkillCapture {
		return &AgentSkillCapture{Mode: str(mode)}
	}

	tests := []struct {
		name string
		in   AfterRunInput
		want bool
	}{
		{
			name: "nothing opted in",
			in:   AfterRunInput{},
			want: false,
		},
		{
			name: "auto-load on",
			in:   AfterRunInput{AutoLoadSkills: true},
			want: true,
		},
		{
			name: "declared skills, loading off",
			in:   AfterRunInput{DeclaredSkills: []string{"deploy-checklist"}},
			want: true,
		},
		{
			name: "explicit suggest override, loading off",
			in:   AfterRunInput{AgentCapture: capWith(string(SkillCaptureSuggest))},
			want: true,
		},
		{
			name: "explicit suggest override is case and space tolerant",
			in:   AfterRunInput{AgentCapture: capWith("  SUGGEST  ")},
			want: true,
		},
		{
			name: "explicit off override narrows",
			in:   AfterRunInput{AgentCapture: capWith(string(SkillCaptureOff))},
			want: false,
		},
		{
			name: "auto override alone is not an opt-in",
			in:   AfterRunInput{AgentCapture: capWith(string(SkillCaptureAuto))},
			want: false,
		},
		{
			name: "an empty override blob is not an opt-in",
			in:   AfterRunInput{AgentCapture: &AgentSkillCapture{}},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := agentOptsInToCapture(tc.in); got != tc.want {
				t.Errorf("agentOptsInToCapture(%+v) = %v; want %v", tc.in, got, tc.want)
			}
		})
	}
}
