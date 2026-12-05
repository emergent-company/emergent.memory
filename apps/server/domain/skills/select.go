package skills

import "strings"

// SelectForAgent returns the skills a run's agent is entitled to see. It is the
// single selection rule shared by the <available_skills> prompt block, the
// skill tool and the workspace materialiser: before it existed the prompt and
// the tool each implemented their own copy, so the catalog the model read and
// the set the tool could load could disagree.
//
// The rule, in order:
//
//   - a wildcard declaration (["*"]) selects every skill;
//   - an explicitly declared name selects that skill when it exists, in the
//     order declared, and an unknown name is simply absent;
//   - autoLoad merges in every skill named "{agentSlug}.{suffix}"
//     (AgentSkillPrefix), after the explicit names;
//   - excluded names are dropped from that auto-loaded set only. An explicit
//     declaration always wins, so a skill the author named is loaded even when
//     it is also excluded: the exclusion exists to remove a learned skill the
//     agent acquired on its own, not to veto an assignment;
//   - a name selected twice (explicit and auto-loaded, or declared twice)
//     appears once, at its first position.
//
// It returns nil when nothing is declared and auto-load is off, and when the
// declared names match nothing. It never mutates its inputs.
func SelectForAgent(declared []string, autoLoad bool, agentName string, excluded []string, all []*Skill) []*Skill {
	if len(declared) == 1 && declared[0] == "*" {
		return all
	}
	if len(declared) == 0 && !autoLoad {
		return nil
	}

	byName := make(map[string]*Skill, len(all))
	for _, s := range all {
		if s != nil {
			byName[s.Name] = s
		}
	}

	selected := make([]*Skill, 0, len(declared))
	seen := make(map[string]struct{}, len(declared))

	// Explicit names first: they are the agent author's stated intent, so an
	// explicit skill that also matches the auto-load prefix keeps its explicit
	// position rather than being appended a second time.
	for _, name := range declared {
		if name == "*" {
			continue
		}
		s, ok := byName[name]
		if !ok {
			continue
		}
		if _, dup := seen[s.Name]; dup {
			continue
		}
		selected = append(selected, s)
		seen[s.Name] = struct{}{}
	}

	if autoLoad && agentName != "" {
		prefix := AgentSkillPrefix(agentName)
		skip := make(map[string]struct{}, len(excluded))
		for _, name := range excluded {
			skip[name] = struct{}{}
		}
		for _, s := range all {
			if s == nil || !strings.HasPrefix(s.Name, prefix) {
				continue
			}
			if _, dup := seen[s.Name]; dup {
				continue
			}
			if _, out := skip[s.Name]; out {
				continue
			}
			selected = append(selected, s)
			seen[s.Name] = struct{}{}
		}
	}

	if len(selected) == 0 {
		return nil
	}
	return selected
}
