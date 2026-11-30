package agents

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/domain/sandbox"
)

const (
	// sqzCompressThreshold is the stdout size above which sqz compression is
	// attempted. Smaller outputs are cheaper to pass through verbatim.
	sqzCompressThreshold = 8000
)

// sqzRefPattern matches a dedup reference such as "§ref:abc123§". sqz must run
// with --no-cache so this never replaces real output; the check is defence in
// depth because a ref is unexpandable for the model.
var sqzRefPattern = regexp.MustCompile(`^\s*§ref:[^§]+§\s*$`)

// rtkRewritable are the simple read-only commands rtk can proxy.
var rtkRewritable = map[string]bool{
	"ls":   true,
	"find": true,
	"grep": true,
	"rg":   true,
}

// rtkCdWrapperPattern captures the `cd <dir> && ` prefix the coding agent puts
// in front of almost every command. The directory is matched without spaces;
// splitRTKCdWrapper additionally rejects one carrying shell metacharacters.
var rtkCdWrapperPattern = regexp.MustCompile(`^cd\s+(\S+)\s*&&\s*`)

// rtkShellMeta are the characters that make a command unsafe to rewrite: pipes,
// backgrounding, sequencing, redirection, substitution, quoting and backslashes.
const rtkShellMeta = "|&;<>`$()\\\"'\n"

// rewriteRTKCommand rewrites a simple read-only shell command to its rtk
// equivalent. It deliberately refuses anything with shell metacharacters,
// quoting, redirection or substitution so behaviour is never changed: only a
// single plain command is rewritten. Returns cmd unchanged when not eligible.
//
// The one wrapper shape it accepts is a leading `cd <dir> && ` whose directory
// contains no metacharacters: the tail is rewritten and the prefix kept, since
// that is how the coding agent writes nearly every command.
func rewriteRTKCommand(cmd string) string {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return cmd
	}

	if dir, tail, ok := splitRTKCdWrapper(trimmed); ok {
		if rewritten := rewriteRTKSingleCommand(tail); rewritten != tail {
			return "cd " + dir + " && " + rewritten
		}
		return cmd
	}

	if rewritten := rewriteRTKSingleCommand(trimmed); rewritten != trimmed {
		return rewritten
	}
	return cmd
}

// splitRTKCdWrapper splits a leading `cd <dir> && ` from trimmed when the
// directory is inert and a single plain command follows. Anything else is
// reported as not a wrapper so the caller keeps today's behaviour.
func splitRTKCdWrapper(trimmed string) (dir, tail string, ok bool) {
	m := rtkCdWrapperPattern.FindStringSubmatch(trimmed)
	if m == nil {
		return "", "", false
	}
	dir = m[1]
	if strings.ContainsAny(dir, rtkShellMeta) || strings.Contains(dir, `\`) {
		return "", "", false
	}
	tail = strings.TrimSpace(trimmed[len(m[0]):])
	if tail == "" {
		return "", "", false
	}
	return dir, tail, true
}

// rewriteRTKSingleCommand rewrites one plain command, returning it unchanged
// when it carries shell metacharacters/quoting or is not in the rewrite table.
func rewriteRTKSingleCommand(trimmed string) string {
	if trimmed == "" || strings.ContainsAny(trimmed, rtkShellMeta) {
		return trimmed
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return trimmed
	}
	if rtkRewritable[fields[0]] {
		return "rtk " + trimmed
	}
	if fields[0] == "git" && len(fields) > 1 {
		switch fields[1] {
		case "status", "diff", "log":
			return "rtk " + trimmed
		}
	}
	return trimmed
}

// compressWithSQZ compresses oversized stdout inside the workspace container
// using sqz. It returns the compressed text only when sqz is available, exits
// 0, produces non-empty output, and actually shrinks the payload; otherwise the
// caller keeps the original output.
func compressWithSQZ(ctx context.Context, provider sandbox.Provider, providerID, output string) (string, bool) {
	if provider == nil || providerID == "" {
		return "", false
	}
	// A unique path per call avoids clobbering concurrent bash calls; the
	// command removes it again so runs do not leak temp files.
	tmpPath := fmt.Sprintf("/tmp/.agent_sqz_%d", time.Now().UnixNano())
	if err := provider.WriteFile(ctx, providerID, &sandbox.FileWriteRequest{
		FilePath: tmpPath,
		Content:  output,
	}); err != nil {
		return "", false
	}
	// --no-cache: never return a §ref dedup token (unexpandable here).
	// --no-abbrev: identifiers/SHAs/paths must survive verbatim.
	res, err := provider.Exec(ctx, providerID, &sandbox.ExecRequest{
		Command:   "sqz compress --no-cache --no-abbrev < " + tmpPath + "; rc=$?; rm -f " + tmpPath + "; exit $rc",
		TimeoutMs: 30000,
	})
	if err != nil || res == nil || res.ExitCode != 0 {
		return "", false
	}
	compressed := strings.TrimSpace(res.Stdout)
	if compressed == "" || len(compressed) >= len(output) {
		return "", false
	}
	if sqzRefPattern.MatchString(compressed) || strings.Contains(compressed, "§ref:") {
		return "", false
	}
	return compressed, true
}
