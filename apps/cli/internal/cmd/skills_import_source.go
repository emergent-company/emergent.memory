package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/client"
	sdkerrors "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/errors"
	sdkskills "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
	"github.com/spf13/cobra"
)

// The source form of `memory skills import`:
//
//	memory skills import github:owner/repo[@ref][#path]
//	memory skills import https://github.com/owner/repo/tree/<ref>/<path>
//	memory skills import https://<allowed-host>/skills/pdf.tar.gz
//	memory skills import https://<allowed-host>/.well-known/agent-skills/index.json#pdf
//
// The server fetches a source and answers a plan; the CLI prints it, asks, and
// then confirms the plan's commit so a ref that moved between the two requests
// is refused instead of installed. A local path keeps its client-side behaviour:
// this client reads the directory and uploads it, and no server-side fetch
// happens.
//
// Nothing here re-implements the server's source parser or its policy. The
// classification below only decides path-or-source; validity, the host
// allowlist, the ref rules and the tree walk belong to the endpoint, whose
// refusals carry the machine codes a script branches on (skills.ErrorCode).

// skillSourceForms names the four accepted source forms in one place, so every
// refusal that explains the alternative to a local path says the same thing —
// and says exactly what the server accepts.
const skillSourceForms = "github:owner/repo[@ref][#path], a github.com tree URL " +
	"(https://github.com/owner/repo/tree/<ref>/<path>), an https archive URL (.zip or .tar.gz) " +
	"on a host the server allows, or a well-known index URL with #id"

// sourceImportScope is the destination a source import targets.
//
// kind "" means the request names no scope and lets the server derive the
// organisation from the caller's project; derivedFrom names the project it is
// derived from, so the plan can say so instead of leaving the destination
// implicit.
type sourceImportScope struct {
	kind        string // "", "project", "org" or "global"
	id          string
	derivedFrom string
}

// label names the destination the way the plan prints it.
func (s sourceImportScope) label() string {
	switch s.kind {
	case "global":
		return "global scope"
	case "project":
		return "project " + s.id
	case "org":
		if s.derivedFrom != "" {
			return fmt.Sprintf("organisation %s (derived from project %s)", s.id, s.derivedFrom)
		}
		return "organisation " + s.id
	default:
		if s.derivedFrom != "" {
			return fmt.Sprintf("the organisation of project %s", s.derivedFrom)
		}
		return "the organisation of the resolved project"
	}
}

// isSkillSource reports whether arg is spelled as one of the four source forms
// rather than a local path. It is a shape test, not a validator: the server owns
// source validity, and its refusal carries the machine code the caller branches
// on, so duplicating its parser here would only let the two drift. A string with
// the github: prefix or any scheme is a source; everything else is left to the
// local-path branch and, when no such path exists, the both-forms refusal.
func isSkillSource(arg string) bool {
	s := strings.TrimSpace(arg)
	if hasPrefixFold(s, "github:") {
		return true
	}
	return strings.Contains(s, "://")
}

// skillSourceIsGitHub reports whether a source is one of the two GitHub forms.
// A caller-supplied token is a GitHub credential (design D1): the server never
// sends it anywhere else, and this is the guard that keeps the CLI from handing
// it over for an archive or index source at all.
func skillSourceIsGitHub(source string) bool {
	s := strings.TrimSpace(source)
	if hasPrefixFold(s, "github:") {
		return true
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), "github.com")
}

// hasPrefixFold is strings.HasPrefix ignoring case, so GITHUB:owner/repo reads
// the same as github:owner/repo — the server's own cutPrefixFold rule.
func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// applySkillImportRef folds --ref into a GitHub shorthand
// (github:owner/repo[@ref][#path]). The endpoint's request body has no ref field
// — a ref is part of the source, which is what makes a plan's identity and its
// resolved commit unambiguous — so the flag is a spelling convenience, and a
// tree URL or an already-named ref is refused rather than guessed at.
func applySkillImportRef(source, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return source, nil
	}
	if !skillSourceIsGitHub(source) {
		return "", fmt.Errorf("--ref applies only to a GitHub source; %s names its own location", source)
	}
	body := strings.TrimSpace(source)
	// A github:owner/repo shorthand is not a URL, even though url.Parse reads its
	// prefix as a scheme, so only a non-shorthand source can be a tree URL.
	if !hasPrefixFold(body, "github:") {
		return "", fmt.Errorf("--ref cannot be combined with a GitHub tree URL — the ref is the /tree/<ref> segment; name it there, or use github:owner/repo@%s#path", ref)
	}
	body = body[len("github:"):]
	repoAndRef, pathPart, hasPath := strings.Cut(body, "#")
	repo, existingRef, hasRef := strings.Cut(repoAndRef, "@")
	if hasRef && existingRef != "" {
		return "", fmt.Errorf("the source already names @%s and --ref %s also names a ref; keep one of them", existingRef, ref)
	}
	if strings.TrimSpace(repo) == "" {
		return "", fmt.Errorf("--ref needs a repository: use github:owner/repo@%s", ref)
	}
	out := "github:" + repo + "@" + ref
	if hasPath {
		out += "#" + pathPart
	}
	return out, nil
}

// parseSkillImportSelect splits --select a,b into the candidate names or paths
// the install is narrowed to. Empty entries are dropped; a flag that names
// nothing is an error rather than an empty selection, because an empty selection
// means "every candidate" and that is the opposite of what the user typed.
func parseSkillImportSelect(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := make([]string, 0, strings.Count(raw, ",")+1)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--select names no candidates; pass names or paths separated by commas")
	}
	return out, nil
}

// resolveSourceImportScope resolves the scope a source import targets.
//
// An explicit flag wins. With no flag, the destination is the organisation of the
// resolved project — one install then serves every project of the organisation —
// and the organisation is derived here, from the project itself, so the plan can
// name it before anything is installed. A project token cannot read the project
// it is bound to (no projects:read), so it takes the documented body-omitted
// route instead: the request names no scope and the server derives the
// organisation from the token's own project, naming it in the response.
//
// A local import never reaches this function: it keeps today's scope resolution
// unchanged.
func resolveSourceImportScope(ctx context.Context, c *client.Client, projectID string) (sourceImportScope, error) {
	if skillGlobalFlag {
		return sourceImportScope{kind: "global"}, nil
	}
	if skillOrgFlag != "" {
		return sourceImportScope{kind: "org", id: skillOrgFlag}, nil
	}
	if skillProjectFlag != "" {
		if projectID == "" {
			return sourceImportScope{}, fmt.Errorf("--project needs a project id")
		}
		return sourceImportScope{kind: "project", id: projectID}, nil
	}
	if projectID == "" {
		return sourceImportScope{}, fmt.Errorf(
			"scope required: a source import installs into the organisation of your project, so pass --project <id>, --org <id>, or --global")
	}

	// A project-scoped token can only reach its own project and may lack
	// projects:read; the server derives the organisation from the token itself.
	if c.HasProjectToken() {
		return sourceImportScope{derivedFrom: projectID}, nil
	}

	// A project may be named rather than identified; the organisation read needs
	// the id.
	id := projectID
	if !isUUID(id) {
		resolved, err := resolveProjectNameOrID(c, id)
		if err != nil {
			return sourceImportScope{}, fmt.Errorf("could not resolve project %s to derive its organisation: %w; pass --org <id> to name the destination", projectID, err)
		}
		id = resolved
	}
	project, err := c.SDK.Projects.Get(ctx, id, nil)
	if err != nil {
		if sdkerrors.IsForbidden(err) {
			return sourceImportScope{}, fmt.Errorf(
				"could not derive the organisation of project %s: this credential cannot read the project (projects:read); pass --org <id> to name the destination", projectID)
		}
		return sourceImportScope{}, fmt.Errorf("could not derive the organisation of project %s: %w; pass --org <id> to name the destination", projectID, err)
	}
	if project == nil || project.OrgID == "" {
		return sourceImportScope{}, fmt.Errorf(
			"project %s has no organisation; pass --org <id> to name the destination", projectID)
	}
	return sourceImportScope{kind: "org", id: project.OrgID, derivedFrom: id}, nil
}

// importSkillSource plans a source import, shows the plan, asks, and confirms it.
//
// The order is the contract (design D3): the plan is printed before any prompt, a
// conflict is refused before the prompt because the confirm would refuse the
// whole request anyway, --dry-run returns before the prompt, and the confirm
// sends the plan's commit back so a ref that moved is a 409 rather than an
// install at a commit nobody reviewed.
//
// --json is a document mode, not a confirmation shortcut: stdout carries exactly
// one JSON value and never prose — the plan for --dry-run, the install response
// for a real import, and {"error":{"code","message"}} for every refusal once the
// plan has been requested (no candidate, conflict, missing confirmation,
// cancelled) — so a script that reaches a decision can decode stdout whole. A
// malformed invocation that never reaches the plan (an invalid --ref, a missing
// scope) is a usage error: it exits non-zero with the message on stderr and
// writes nothing to stdout. The prompt and every diagnostic go to stderr.
func importSkillSource(cmd *cobra.Command, c *client.Client, projectID, source string) error {
	out := cmd.OutOrStdout()
	asJSON := skillImportWantsJSON()
	ctx := context.Background()

	// --ref is folded into the source, and a token is a GitHub credential: the
	// two are resolved before anything is sent, so a misdirected credential is
	// refused locally and appears in no request, no output and no error.
	source, err := applySkillImportRef(source, skillImportRefFlag)
	if err != nil {
		return err
	}
	token := skillImportTokenFlag
	if token != "" && !skillSourceIsGitHub(source) {
		return fmt.Errorf(
			"--token is a GitHub credential and %q is not a GitHub source; it is never sent to an archive or index host, so drop --token", source)
	}
	selects, err := parseSkillImportSelect(skillImportSelectFlag)
	if err != nil {
		return err
	}

	scope, err := resolveSourceImportScope(ctx, c, projectID)
	if err != nil {
		return err
	}

	req := &sdkskills.ImportSkillRequest{
		Source:  source,
		Scope:   scope.kind,
		ScopeID: scope.id,
		Select:  selects,
		Name:    skillImportNameFlag,
		Token:   token,
	}

	plan, err := c.SDK.Skills.PlanImport(ctx, req)
	if err != nil {
		return jsonRefusal(cmd, asJSON, skillImportError(err))
	}

	// A body-omitted scope is derived by the server, which names the organisation
	// it resolved in the plan; prefer that name over the intent.
	label := scope.label()
	if scope.kind == "" && plan.Scope.ID != "" {
		label = sourceImportScope{kind: "org", id: plan.Scope.ID, derivedFrom: scope.derivedFrom}.label()
	}

	if skillImportDryRunFlag {
		// A dry run's document is the plan — the machine-readable form of the
		// review a human would read.
		if asJSON {
			return json.NewEncoder(out).Encode(plan)
		}
		printImportPlan(cmd, label, plan)
		_, _ = fmt.Fprintln(out, "\nDry run: nothing installed.")
		return nil
	}

	// The plan is prose, so --json suppresses it: stdout carries the install
	// document and nothing else.
	if !asJSON {
		printImportPlan(cmd, label, plan)
	}

	// Every refusal from here on is a decision the caller can act on, so in
	// JSON mode it is a document with a code: "nothing to do" (source_no_skill)
	// reads differently from a conflict, a missing confirmation, or a cancel.
	if len(plan.Candidates) == 0 {
		return jsonRefusal(cmd, asJSON, &importRefusal{
			code:    refusalSourceNoSkill,
			message: "the source yielded no candidates to install",
		})
	}
	if conflicts := countImportConflicts(plan); conflicts > 0 {
		return jsonRefusal(cmd, asJSON, &importRefusal{
			code: refusalConflict,
			message: fmt.Sprintf(
				"%d of %d candidate(s) conflict with a skill in this scope — the install is all-or-nothing and writes nothing; rename or select another candidate",
				conflicts, len(plan.Candidates)),
		})
	}
	if err := confirmSourceInstall(cmd, asJSON); err != nil {
		return jsonRefusal(cmd, asJSON, err)
	}

	// The plan's commit is what the user reviewed. Sending it back is the whole
	// point: a ref that moved since the plan is refused 409 by the server.
	req.Commit = plan.Commit
	install, err := c.SDK.Skills.ImportSource(ctx, req)
	if err != nil {
		return jsonRefusal(cmd, asJSON, sourceInstallError(ctx, c, req, plan, err))
	}

	if asJSON {
		return json.NewEncoder(out).Encode(install)
	}
	printImportInstall(cmd, label, install)
	return nil
}

// skillImportWantsJSON is the command tree's one JSON selector, so --json means
// the same thing here as in every sibling command.
func skillImportWantsJSON() bool {
	return skillJSONFlag || output == "json"
}

// Refusal codes a --json caller branches on. Every one is a decision reached
// after the plan was requested, so each is emitted as a document rather than
// only as an exit status and stderr text.
const (
	// refusalSourceNoSkill is a source with nothing to install: "nothing to do"
	// rather than a failure, but still a refusal to write.
	refusalSourceNoSkill = "source_no_skill"
	// refusalConflict is a plan whose install would be refused all-or-nothing.
	refusalConflict = "conflict"
	// refusalConfirmationRequired is a non-interactive caller that passed no
	// --yes: the command will not default to writing.
	refusalConfirmationRequired = "confirmation_required"
	// refusalCancelled is a prompt answered with anything but yes, or ended.
	refusalCancelled = "cancelled"
)

// importRefusal is a typed API refusal, kept structured so one refusal can be
// rendered twice: as the "<code>: <message>" text the CLI prints, and as the
// {"error":{"code","message"}} document a --json caller decodes.
type importRefusal struct {
	code    string
	message string
}

func (e *importRefusal) Error() string {
	return e.code + ": " + e.message
}

// jsonRefusal writes the refusal document when the caller asked for JSON, and
// returns the error either way so the exit status is unchanged. Only a typed
// refusal carries a code worth emitting; anything else stays a text error with
// stdout left empty, so a JSON reader never sees half a document.
func jsonRefusal(cmd *cobra.Command, asJSON bool, err error) error {
	var refusal *importRefusal
	if !asJSON || !errors.As(err, &refusal) {
		return err
	}
	_ = json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
		"error": map[string]string{"code": refusal.code, "message": refusal.message},
	})
	return err
}

// sourceInstallError renders a failed confirm. A 409 on a plan that named a
// commit is either a moved ref or a name conflict, and the re-plan's commit is
// what tells them apart: the endpoint checks the asserted commit before it plans,
// so a name conflict resolves the same commit again while a moved ref resolves a
// new one.
//
//   - same commit (or no re-plan): a name conflict, and the server's own message
//     names the row that holds the name — so it is reported as the conflict it
//     is rather than as a move;
//   - a new commit: the tree moved under the plan, so nothing is installed and
//     the message names both commits.
func sourceInstallError(ctx context.Context, c *client.Client, req *sdkskills.ImportSkillRequest, plan *sdkskills.ImportPlanResponse, err error) error {
	code := sdkskills.ErrorCode(err)
	if code != "conflict" || plan.Commit == "" {
		return skillImportError(err)
	}
	replan := *req
	replan.Commit = ""
	fresh, planErr := c.SDK.Skills.PlanImport(ctx, &replan)
	if planErr != nil || fresh.Commit == "" || fresh.Commit == plan.Commit {
		// Same commit, or the re-plan failed: not a moved ref. The server's
		// message (which names the existing row) stands.
		return skillImportError(err)
	}
	return &importRefusal{code: code, message: fmt.Sprintf(
		"the source moved — the plan resolved %s, %s now resolves %s; nothing was installed, so re-run to plan the new commit",
		plan.Commit, req.Source, fresh.Commit)}
}

// skillImportError renders a typed API refusal as "<code>: <message>", the shape
// the CLI uses so a refusal a user can act on exits non-zero with the code
// visible (`source_host_not_allowed: … is not in SKILL_IMPORT_ALLOWED_HOSTS`).
// An error with no code keeps its own text.
func skillImportError(err error) error {
	var apiErr *sdkerrors.Error
	if errors.As(err, &apiErr) && apiErr.Code != "" {
		return &importRefusal{code: apiErr.Code, message: apiErr.Message}
	}
	return err
}

// confirmSourceInstall asks before a write. --yes skips the prompt; a
// non-interactive caller without it is refused rather than defaulted to yes, and
// the refusal names both ways forward (--yes, or --dry-run to only print). The
// prompt is a diagnostic, so in JSON mode it goes to stderr and cannot corrupt
// the document on stdout.
func confirmSourceInstall(cmd *cobra.Command, asJSON bool) error {
	if skillImportYesFlag {
		return nil
	}
	if isNonInteractive() {
		return &importRefusal{
			code:    refusalConfirmationRequired,
			message: "refusing to install without confirmation — re-run with --yes, or --dry-run to print the plan only",
		}
	}
	prompt := cmd.OutOrStdout()
	if asJSON {
		prompt = cmd.ErrOrStderr()
	}
	_, _ = fmt.Fprint(prompt, "\nInstall these skills? [y/N]: ")
	scanner := bufio.NewScanner(cmd.InOrStdin())
	cancelled := &importRefusal{
		code:    refusalCancelled,
		message: "install cancelled — nothing was written",
	}
	if !scanner.Scan() {
		return cancelled
	}
	answer := strings.TrimSpace(strings.ToLower(scanner.Text()))
	if answer != "y" && answer != "yes" {
		return cancelled
	}
	return nil
}

// printImportPlan renders the plan a confirm would apply: the commit the user is
// about to trust, the source's identity and URL, and per candidate what the
// confirm would do, its license, its files with modes, and any conflict or
// warning. An `unchanged` candidate reads as nothing to do, because that is what
// the confirm does for it.
func printImportPlan(cmd *cobra.Command, scopeLabel string, plan *sdkskills.ImportPlanResponse) {
	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(out, "Scope:      %s\n", scopeLabel)
	if plan.Source.Kind != "" {
		_, _ = fmt.Fprintf(out, "Source:     %s\n", plan.Source.Kind)
	}
	if plan.Source.Identity != "" {
		_, _ = fmt.Fprintf(out, "Identity:   %s\n", plan.Source.Identity)
	}
	if plan.Commit != "" {
		_, _ = fmt.Fprintf(out, "Commit:     %s\n", plan.Commit)
	}
	if plan.Source.URL != "" {
		_, _ = fmt.Fprintf(out, "URL:        %s\n", plan.Source.URL)
	}
	_, _ = fmt.Fprintf(out, "Candidates: %d\n", len(plan.Candidates))
	for _, w := range plan.Warnings {
		_, _ = fmt.Fprintf(out, "  ! %s\n", w)
	}

	for i, cand := range plan.Candidates {
		_, _ = fmt.Fprintf(out, "\n  %d. %s — %s\n", i+1, cand.Name, truncate(cand.Description, 80))
		_, _ = fmt.Fprintf(out, "     path:    %s\n", displaySourcePath(cand.Path))
		_, _ = fmt.Fprintf(out, "     action:  %s\n", describeImportAction(cand.Action))
		if cand.License != "" {
			_, _ = fmt.Fprintf(out, "     license: %s\n", cand.License)
		} else {
			_, _ = fmt.Fprintf(out, "     license: unknown (the tree declares none)\n")
		}
		_, _ = fmt.Fprintf(out, "     files:   %d (%s)\n", cand.FileCount, formatByteSize(cand.TotalBytes))
		for _, f := range cand.Files {
			_, _ = fmt.Fprintf(out, "       %04o  %9s  %s\n", f.Mode, formatByteSize(f.Size), f.Path)
		}
		if cand.HasExecutable {
			_, _ = fmt.Fprintf(out, "     ! this bundle contains an executable file (mode 0755); its scripts run only in a sandbox\n")
		}
		if cand.Conflict {
			_, _ = fmt.Fprintf(out, "     ! conflict: this scope already holds a skill of this name from another source — the install is all-or-nothing and writes nothing\n")
		}
		for _, w := range cand.Warnings {
			_, _ = fmt.Fprintf(out, "     ! %s\n", w)
		}
	}
}

// printImportInstall reports what the confirm wrote. `created: false` means the
// row already held this exact skill, so the entry says nothing was written rather
// than claiming a create.
func printImportInstall(cmd *cobra.Command, scopeLabel string, res *sdkskills.ImportInstallResponse) {
	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(out, "\nInstalled %d skill(s) into %s:\n", len(res.Installed), scopeLabel)
	for _, inst := range res.Installed {
		state := "created"
		if !inst.Created {
			state = "already installed at this content — nothing written"
		}
		_, _ = fmt.Fprintf(out, "  • %s (%s)  id=%s\n", inst.Name, state, inst.ID)
	}
	if res.Commit != "" {
		_, _ = fmt.Fprintf(out, "Provenance: %s at commit %s\n", res.Source.Identity, res.Commit)
	} else if res.Source.Identity != "" {
		_, _ = fmt.Fprintf(out, "Provenance: %s\n", res.Source.Identity)
	}
}

// describeImportAction renders a candidate's plan action as what a human acts on.
func describeImportAction(action string) string {
	switch action {
	case sdkskills.ImportActionCreate:
		return "create (installs a new skill)"
	case sdkskills.ImportActionReplace:
		return "replace (updates the skill this origin already owns)"
	case sdkskills.ImportActionUnchanged:
		return "unchanged (nothing to do — this scope already holds this exact skill)"
	default:
		return action
	}
}

// countImportConflicts counts the candidates a confirm would refuse on.
func countImportConflicts(plan *sdkskills.ImportPlanResponse) int {
	n := 0
	for _, cand := range plan.Candidates {
		if cand.Conflict {
			n++
		}
	}
	return n
}

// displaySourcePath names the candidate's path in the source tree; the source
// root itself has none.
func displaySourcePath(path string) string {
	if path == "" {
		return "(the source root)"
	}
	return path
}

// formatByteSize renders a size the way a person reads it.
func formatByteSize(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	}
}
