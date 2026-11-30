package sandbox

import "testing"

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
