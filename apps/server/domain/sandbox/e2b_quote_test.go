package sandbox

import (
	"strings"
	"testing"
)

// The E2B provider interpolates caller-supplied paths into shell commands, and
// skills.Materialize made that reachable with a path an importer chose. %q is
// not a shell quote — `$(...)` and backticks still expand inside double quotes —
// so each command is built by a function and pinned here: the path must stay one
// literal word.
func TestE2BCommandsQuotePaths(t *testing.T) {
	hostile := "scripts/$(touch pwned).sh"

	for name, cmd := range map[string]string{
		"path type": e2bPathTypeCommand(hostile),
		"list dir":  e2bListDirCommand(hostile),
		"mkdir":     e2bMkdirCommand(hostile),
		"exec cd":   e2bExecScript(hostile, 30),
	} {
		if !strings.Contains(cmd, "'"+hostile+"'") {
			t.Errorf("%s command does not carry the path as one literal word:\n%s", name, cmd)
		}
		if strings.Contains(cmd, `"`+hostile+`"`) {
			t.Errorf("%s command double-quotes the path, which still expands:\n%s", name, cmd)
		}
	}

	// A path containing a single quote must be escaped, not merely wrapped.
	quoted := e2bMkdirCommand("it's/here.md")
	if want := `'it'\''s/here.md'`; !strings.Contains(quoted, want) {
		t.Errorf("mkdir command = %s, want it to contain %s", quoted, want)
	}
}
