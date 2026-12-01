package skills

// POST /api/skills/import: install a skill from a source the server fetches —
// a GitHub repository, an HTTPS archive, or an entry in a well-known discovery
// index.
//
// The endpoint plans before it writes: one request body, with `confirm` deciding
// whether the server only answers with the plan (200) or applies it (201). This
// package exposes two entry points rather than one call with a flag, because a
// caller that mis-sets the flag writes a skill: PlanImport and ImportSource own
// that bit themselves, so the request value cannot carry it.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	sdkerrors "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/errors"
)

// The source kinds an install records as `metadata.source`, and the value a plan
// puts in `source.kind`. Domain/skills is the source of truth; the SDK restates
// the strings because it is a separate module and cannot import the server's
// domain packages.
const (
	ImportSourceKindGitHub    = "github"
	ImportSourceKindArchive   = "archive"
	ImportSourceKindWellKnown = "well-known"
)

// The actions a plan reports for a candidate. Action assumes the plan is
// applied: if any candidate reports a conflict, the confirm refuses the whole
// request and no candidate's action happens.
const (
	ImportActionCreate    = "create"
	ImportActionReplace   = "replace"
	ImportActionUnchanged = "unchanged"
)

// The stable machine codes a refusal about the source carries. A refusal about
// something else — the caller's authority, a name the scope already holds, a
// stored cap — keeps the application's own code (forbidden, conflict,
// validation_error, archive_too_large), so the two layers stay tellable apart.
//
// The CLI and the UI branch on these rather than parsing a message, which is why
// they are exported here: a caller switches on ErrorCode(err).
const (
	CodeSourceInvalid        = "source_invalid"
	CodeSourceNotFound       = "source_not_found"
	CodeSourceNoSkill        = "source_no_skill"
	CodeSourceInvalidTree    = "source_invalid_tree"
	CodeSourceHostNotAllowed = "source_host_not_allowed"
	CodeSourceEntryInvalid   = "source_entry_invalid"
	CodeSourceDigestMismatch = "source_digest_mismatch"
	CodeSourceUpstream       = "source_upstream_error"
)

// ImportSkillRequest is the body of POST /api/skills/import.
//
// The zero value is not a valid request: Source is required.
type ImportSkillRequest struct {
	// Source is one of the four accepted forms —
	// github:owner/repo[@ref][#path], a github.com tree URL, an https archive URL
	// on a host the server allows, or a well-known index URL with the entry id in
	// the fragment.
	Source string `json:"source"`
	// Scope is "project", "org" or "global". Omitted derives the organisation of
	// the caller's resolved project, and the response says so (scope.derived).
	Scope string `json:"scope,omitempty"`
	// ScopeID is the project or organisation id, required when Scope is "project"
	// or "org" and ignored for a derived or global scope.
	ScopeID string `json:"scope_id,omitempty"`
	// Confirm is the write intent, and the entry points own it: PlanImport sends
	// false (the key is omitted entirely) and ImportSource sends true. A value a
	// caller sets here is overwritten, so a plan can never be sent as a write.
	Confirm bool `json:"confirm,omitempty"`
	// Select narrows the install to the named candidate names or paths. Empty
	// means every candidate the source yields.
	Select []string `json:"select,omitempty"`
	// Name renames the skill, and is only legal when exactly one candidate is
	// selected.
	Name string `json:"name,omitempty"`
	// Commit is the commit a plan reported. Carrying it into the confirm makes a
	// source that moved between the two calls a 409 instead of an install at a
	// commit the caller never reviewed. It is a 400 for a source that has no
	// commit identity at all — an archive URL, or a well-known entry advertising a
	// raw file — because there is nothing for it to name; a caller that carries
	// the plan's Commit unconditionally must read that 400 as "drop the field",
	// not as a defect in the plan it just received.
	Commit string `json:"commit,omitempty"`
	// Token is a GitHub credential, sent to the server in the JSON body and to no
	// other host: the server uses it only for its GitHub hops and never persists,
	// echoes or logs it. This package therefore never puts it in a URL, a header,
	// a log line or an error message.
	Token string `json:"token,omitempty"`
}

// ImportScope names the tier an install targets, as the server resolved it.
// Derived is true when the request named no scope and the organisation was taken
// from the caller's project.
type ImportScope struct {
	Kind    string `json:"kind"`
	ID      string `json:"id,omitempty"`
	Derived bool   `json:"derived,omitempty"`
}

// ImportSourceInfo names what was resolved, without revision detail beyond the
// commit. Identity is the source's stable identity with no revision in it.
type ImportSourceInfo struct {
	Kind     string `json:"kind"`
	Identity string `json:"identity"`
	Commit   string `json:"commit,omitempty"`
	URL      string `json:"url,omitempty"`
}

// ImportFilePlan is one file as the install would store it. Mode is the POSIX
// file mode as an integer (0644 is 420, 0755 is 493).
type ImportFilePlan struct {
	Path string `json:"path"`
	Size int    `json:"size"`
	Mode int    `json:"mode"`
}

// ImportCandidatePlan is one skill a plan offers.
//
// Conflict is true when a confirm would refuse: the name is held by a skill that
// is not this source. Render Conflict before Action, because the confirm is
// all-or-nothing — when any candidate conflicts, no candidate's Action happens.
type ImportCandidatePlan struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// License is empty when the skill tree declares none; Warnings then carries
	// the unknown-license note.
	License       string           `json:"license"`
	Files         []ImportFilePlan `json:"files"`
	FileCount     int              `json:"file_count"`
	TotalBytes    int              `json:"total_bytes"`
	HasExecutable bool             `json:"has_executable"`
	Conflict      bool             `json:"conflict"`
	// Action is ImportActionCreate, ImportActionReplace or ImportActionUnchanged —
	// what the confirm would do for this candidate if the plan is applied.
	Action   string   `json:"action"`
	Warnings []string `json:"warnings"`
}

// ImportPlanResponse is the 200 a plan answers with. Plan is always true, so a
// caller can tell the two response bodies apart without inspecting the status.
type ImportPlanResponse struct {
	Plan       bool                  `json:"plan"`
	Source     ImportSourceInfo      `json:"source"`
	Commit     string                `json:"commit,omitempty"`
	Scope      ImportScope           `json:"scope"`
	Candidates []ImportCandidatePlan `json:"candidates"`
	Warnings   []string              `json:"warnings"`
}

// ImportInstalledSkill is one skill a confirm wrote. Created is false when the
// install found the row already at this content and wrote nothing, and the entry
// then names the stored skill.
type ImportInstalledSkill struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Created bool   `json:"created"`
}

// ImportInstallResponse is the 201 a confirm answers with. Commit is the commit
// the rows now record, which for a confirm that wrote nothing is the stored one
// rather than the freshly resolved one.
type ImportInstallResponse struct {
	Installed []ImportInstalledSkill `json:"installed"`
	Scope     ImportScope            `json:"scope"`
	Source    ImportSourceInfo       `json:"source"`
	Commit    string                 `json:"commit,omitempty"`
}

// ErrorCode returns the API's machine code for err, or "" when err is not an API
// error. It is the switch a caller branches on — a source refusal carries one of
// the CodeSource* constants, a name conflict carries "conflict", an unauthorized
// scope carries "forbidden":
//
//	_, err := client.Skills.ImportSource(ctx, req)
//	switch skills.ErrorCode(err) {
//	case skills.CodeSourceHostNotAllowed:
//		// tell the operator which setting would allow the host
//	case "conflict":
//		// a name this scope already holds
//	}
func ErrorCode(err error) string {
	var apiErr *sdkerrors.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code
	}
	return ""
}

// ImportClientTimeout is the bound an import call runs under, and it is
// deliberately not the SDK client's default. The server bounds one import
// request at 90 s (ref resolution, the archive fetch, the artifact hops and the
// store writes) and a well-known archive can legitimately spend most of it, so a
// client that expires at or near that bound turns a slow but successful import
// into a client-side error the caller sees instead of the plan — or, worse, into
// a reported failure for an install the server committed. Design D4 fixes 120 s
// for the client that calls this endpoint: the server's bound plus headroom.
//
// It is exported so the server can pin its own budget against it: the two
// numbers live in separate Go modules, and nothing else would fail if the
// server's bound grew past this one. domain/skills asserts
// importRequestBudget < ImportClientTimeout from a test.
const ImportClientTimeout = 120 * time.Second

// importClient derives the client an import is sent through: the SDK client's
// Transport (so a caller's proxy, TLS or tracing setup survives) under this
// package's timeout, and the SDK client's CheckRedirect, which carries
// credentialSafeRedirectPolicy — a derived client that dropped it would leak
// X-API-Key to wherever a redirect pointed, which is the defect the policy
// exists to prevent.
//
// It always derives rather than reusing c.http, so a caller-supplied
// Config.HTTPClient's *timeout* does not shorten an import; its transport and
// redirect policy are kept, and the caller's context is still the tighter bound
// when it has one. This is the shape backups.downloadClient uses for a long
// download, for the same reason.
func (c *Client) importClient() *http.Client {
	transport := c.http.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   ImportClientTimeout,
	}
	// Kept only when the SDK client has one: a nil CheckRedirect is net/http's
	// own policy, which is what a client with no policy configured expects.
	if c.http.CheckRedirect != nil {
		client.CheckRedirect = c.http.CheckRedirect
	}
	return client
}

// PlanImport resolves req.Source and returns the plan a confirm would apply. It
// writes nothing: the request it sends carries no confirm flag at all.
//
// The call runs under its own 120 s bound, above the server's 90 s import budget,
// so a slow source still answers with its plan rather than a client timeout. A
// shorter timeout on the caller's own client does not apply to this call; the
// caller's context does.
func (c *Client) PlanImport(ctx context.Context, req *ImportSkillRequest) (*ImportPlanResponse, error) {
	var result ImportPlanResponse
	if err := c.doImport(ctx, req, false, &result); err != nil {
		return nil, err
	}
	// The endpoint's own contract: a plan's body says plan. A body that does not
	// is not a plan, and returning it as one would let a caller render an empty
	// candidate list for a request the server answered differently.
	if !result.Plan {
		return nil, fmt.Errorf("skills: the server answered a plan request without a plan body")
	}
	return &result, nil
}

// ImportSource applies req.Source and returns what was installed. It always
// confirms: the request it sends carries confirm true, so a source is written
// rather than planned.
//
// It runs under the same 120 s bound PlanImport does, which matters more here: a
// client that expired before the server finished would report a failure for an
// install the server went on to commit, and a retry would find content the caller
// believes was never written.
func (c *Client) ImportSource(ctx context.Context, req *ImportSkillRequest) (*ImportInstallResponse, error) {
	var result ImportInstallResponse
	if err := c.doImport(ctx, req, true, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// doImport posts one import request with the confirm flag its entry point owns.
// It copies the request rather than mutating it, so a caller can use one value
// for a plan and then for the confirm of that plan — which is the flow the
// endpoint is built around — without the first call leaving the flag set.
func (c *Client) doImport(ctx context.Context, req *ImportSkillRequest, confirm bool, result any) error {
	if req == nil {
		return fmt.Errorf("skills import: request is required")
	}
	if req.Source == "" {
		return fmt.Errorf("skills import: request has no source")
	}
	body := *req
	body.Confirm = confirm
	return c.postJSONWithClient(ctx, c.importClient(), c.skillsPath()+"/import", &body, result)
}
