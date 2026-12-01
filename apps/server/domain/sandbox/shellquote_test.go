package sandbox

import (
	"strings"
	"testing"
)

// TestShellQuoteArg pins the one property the file commands depend on: the
// quoted word is literal to a POSIX shell, so a stored path cannot execute.
func TestShellQuoteArg(t *testing.T) {
	cases := map[string]string{
		"plain/path.md":      "'plain/path.md'",
		"/root/.memory/x.sh": "'/root/.memory/x.sh'",
		"it's.md":            `'it'\''s.md'`,
		"$(touch pwned).sh":  "'$(touch pwned).sh'",
		"`id`.txt":           "'`id`.txt'",
		"a;b|c&d.txt":        "'a;b|c&d.txt'",
	}
	for in, want := range cases {
		if got := shellQuoteArg(in); got != want {
			t.Errorf("shellQuoteArg(%q) = %s, want %s", in, got, want)
		}
	}
}

// TestToolCommandsQuoteArgs pins every shell command the sandbox tool handlers
// build from request data. Go's %q was used before #1607 and is not a shell
// quote, so the metacharacter inputs below would have executed.
func TestToolCommandsQuoteArgs(t *testing.T) {
	cases := map[string]struct{ got, want string }{
		"edit read": {
			got:  editReadCommand("scripts/$(touch pwned).sh"),
			want: `cat 'scripts/$(touch pwned).sh'`,
		},
		"edit read with single quote": {
			got:  editReadCommand("it's.md"),
			want: `cat 'it'\''s.md'`,
		},
		"grep pattern and path": {
			got:  grepToolCommand("`id`", "", "/workspace/a b"),
			want: "grep -rnE '`id`' '/workspace/a b' 2>/dev/null || true",
		},
		"grep include": {
			got:  grepToolCommand("TODO", "$(touch pwned).go", "/workspace"),
			want: "grep -rnE --include='$(touch pwned).go' 'TODO' '/workspace' 2>/dev/null || true",
		},
		"git commit message": {
			got:  gitCommitToolCommand("$(touch pwned)", nil),
			want: `git add -A && git commit -m '$(touch pwned)'`,
		},
		"git commit files": {
			got:  gitCommitToolCommand("it's", []string{"`id`.md", "a;b.go"}),
			want: `git add '` + "`id`" + `.md' 'a;b.go' && git commit -m 'it'\''s'`,
		},
		"git checkout branch": {
			got:  gitCheckoutToolCommand("feat/$(touch pwned)"),
			want: "git checkout -b 'feat/$(touch pwned)' 2>/dev/null || git checkout 'feat/$(touch pwned)'",
		},
	}
	for name, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %s, want %s", name, c.got, c.want)
		}
	}
}

// TestFindListCommandQuotesArgs pins the shared find pipeline: both the gVisor
// and E2B providers run it, and an E2B agent supplies path/pattern directly.
func TestFindListCommandQuotesArgs(t *testing.T) {
	cmd := buildFindListCommand("$(touch pwned)", "`id`/*.go", 0)
	want := `find '$(touch pwned)' \( -path '$(touch pwned)/` + "`id`" + `/*.go' \)`
	if !strings.Contains(cmd, want) {
		t.Errorf("find command does not quote the root and pattern as literal words:\n%s\nwant it to contain:\n%s", cmd, want)
	}
	if strings.Contains(cmd, `"$(touch pwned)"`) {
		t.Errorf("find command double-quotes the root, which still expands:\n%s", cmd)
	}

	// A single quote in the pattern must be escaped, not merely wrapped.
	quoted := buildFindListCommand("/workspace", "it's.md", 0)
	if want := `-path '/workspace/it'\''s.md'`; !strings.Contains(quoted, want) {
		t.Errorf("find command = %s, want it to contain %s", quoted, want)
	}
}
