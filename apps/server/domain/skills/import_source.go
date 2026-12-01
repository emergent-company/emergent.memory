package skills

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"

	"github.com/emergent-company/emergent.memory/internal/github"
	"github.com/emergent-company/emergent.memory/internal/outbound"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/githubfetch"
)

// This file is the source half of an install-from-a-source: it turns the one
// string a caller submits into a Source, and (for the GitHub form) resolves that
// source to a commit and to the skill directories it contains. It fetches
// nothing: the tarball, the archive and the discovery index are their own hops,
// which take the resolved commit and the candidates this file returns.
//
// Three host classes are stated once here so they cannot drift:
//
//  1. GitHub (fixed). The API hop goes to the deployment's GITHUB_API_BASE_URL
//     (default api.github.com) and the tarball hop to codeload.github.com. No
//     part of the caller's string can choose either host: it chooses
//     owner/repo/ref/path, validated below.
//  2. Generic archive and well-known index (operator allowlist).
//     SKILL_IMPORT_ALLOWED_HOSTS, empty by default, so both forms are refused
//     until an operator names a host and no request is made for a refused one.
//  3. An index's advertised location. It is chosen by the index rather than the
//     caller, so it is checked against the same allowlist before it is fetched.
//
// A caller-supplied token is a GitHub credential. It reaches the API hop (this
// file) and the codeload tarball hop, and it never reaches a class-2/3 host.

// Error codes a source refusal or resolution failure carries.
const (
	// CodeSourceInvalid is the caller's own source string: an unaccepted form,
	// a malformed owner/repo/ref/path, credentials in a URL, a host outside the
	// operator allowlist, or a path that escapes the repository root.
	CodeSourceInvalid = "source_invalid"
	// CodeSourceNotFound is GitHub's indistinguishable 404 — an unknown
	// repository, an unknown ref and a private repository without a token all
	// answer it — reported as a 404 with the token hint in the message.
	CodeSourceNotFound = "source_not_found"
	// CodeSourceNoSkill is a subtree that resolved but holds no SKILL.md.
	CodeSourceNoSkill = "source_no_skill"
	// CodeSourceInvalidTree is a resolved tree that cannot be imported: a skill
	// directory whose SKILL.md is a symbolic link, or a path that is a git
	// submodule, whose content lives in another repository.
	CodeSourceInvalidTree = "source_invalid_tree"
	// CodeSourceUpstream is any other upstream failure, including a rate limit,
	// reported as a 502.
	CodeSourceUpstream = "source_upstream_error"
)

// ErrNotASource marks an input that is not a source at all — a local directory,
// a bare relative path, an empty string — as opposed to a source this grammar
// understands and refuses. A caller that accepts either a source or a local
// path uses errors.Is to keep the local-import path for these inputs instead of
// reporting an unsupported source (see the CLI's local import, which reads the
// directory itself and uploads it).
var ErrNotASource = errors.New("not a skill import source")

// SourceForm is the shape the caller wrote. The GitHub form has two spellings
// that end in the same fetch, so the four source forms the API accepts are the
// four values below.
type SourceForm string

const (
	// FormGitHubShorthand is github:owner/repo[@ref][#path], or the same without
	// the github: prefix.
	FormGitHubShorthand SourceForm = "github-shorthand"
	// FormGitHubTree is a browsable https://github.com/owner/repo URL, optionally
	// followed by /tree/<ref>[/<path>].
	FormGitHubTree SourceForm = "github-tree-url"
	// FormArchiveURL is an https .zip or .tar.gz URL on an allowlisted host.
	FormArchiveURL SourceForm = "archive-url"
	// FormWellKnown is an entry in a well-known discovery index: an https index
	// URL, with the entry id in the fragment.
	FormWellKnown SourceForm = "well-known"
)

// AcceptedForms is the refusal text for an unaccepted source form. It names
// every accepted spelling, because the only thing a caller can act on is the
// grammar.
const AcceptedForms = "github:owner/repo[@ref][#path], https://github.com/owner/repo[/tree/<ref>[/<path>]], " +
	"an https .zip or .tar.gz URL on an allowed host, or https://<allowed-host>/.well-known/agent-skills/index.json#<id>"

// HostClass is the policy a source's hosts are fetched under.
type HostClass string

const (
	// HostClassGitHub is the fixed GitHub API origin plus codeload.github.com. No
	// caller string and no operator setting widens it.
	HostClassGitHub HostClass = "github"
	// HostClassOperatorAllowlist is SKILL_IMPORT_ALLOWED_HOSTS, empty by default.
	HostClassOperatorAllowlist HostClass = "operator-allowlist"
)

// githubHost is the only host a GitHub tree URL may name. A repository's API
// and tarball hosts are deployment settings; this one is only the browsable
// form a user copies out of a browser.
const githubHost = "github.com"

// wellKnownIndexPath is the path a discovery index is served from. The suffix
// (rather than a fixed origin) is what identifies the form; the host is
// whichever allowlisted host the caller named.
const wellKnownIndexPath = "/.well-known/agent-skills/index.json"

// Source is a parsed import source. Parse it with ParseSource (or
// (*SourceResolver).Parse) and treat it as read-only afterwards: every host
// decision it implies has already been made against the operator policy.
//
// The fields are grouped by form. Only the group its Form names is populated.
type Source struct {
	// Raw is the caller's string exactly as submitted, trimmed of surrounding
	// space. It is what an error message should quote.
	Raw  string
	Form SourceForm

	// GitHub form. Owner and Repo are canonical: GitHub treats both as
	// case-insensitive, so they are lowercased at parse and Acme/Skills and
	// acme/skills name one source. Raw keeps the caller's spelling for display.
	Owner string
	Repo  string
	// Ref is a branch, tag, qualified ref or commit id, or "" for the
	// repository's default branch. It is never normalised here; ResolveGitHub
	// turns it into a commit.
	Ref string
	// Path is the repository-relative subtree the source names, "" for the
	// repository root. It is validated: relative, no "." or ".." segment.
	Path string

	// Archive form.
	ArchiveURL string

	// Well-known form. IndexID is the entry to select, and "" means the index was
	// named without one.
	IndexURL string
	IndexID  string
}

// HostClass reports which policy this source's hosts are fetched under.
func (s Source) HostClass() HostClass {
	switch s.Form {
	case FormArchiveURL, FormWellKnown:
		return HostClassOperatorAllowlist
	case FormGitHubShorthand, FormGitHubTree:
		return HostClassGitHub
	}
	return ""
}

// IsGitHub reports whether the source is resolved against the GitHub API.
func (s Source) IsGitHub() bool {
	return s.Form == FormGitHubShorthand || s.Form == FormGitHubTree
}

// Describe renders the source as owner/repo[@ref][#path] for an error message,
// with the canonical (lowercase) owner and repository. It never renders a token:
// a token is not a field of Source.
func (s Source) Describe() string {
	switch {
	case s.IsGitHub():
		var b strings.Builder
		b.WriteString(s.Owner)
		b.WriteByte('/')
		b.WriteString(s.Repo)
		if s.Ref != "" {
			b.WriteByte('@')
			b.WriteString(s.Ref)
		}
		if s.Path != "" {
			b.WriteByte('#')
			b.WriteString(s.Path)
		}
		return b.String()
	case s.Form == FormWellKnown:
		if s.IndexID != "" {
			return s.IndexURL + "#" + s.IndexID
		}
		return s.IndexURL
	case s.Form == FormArchiveURL:
		return s.ArchiveURL
	}
	return s.Raw
}

// Identity is the canonical identity of one source: the string a stored
// provenance record and the idempotency check compare, so the same repository
// written two ways is one source and not two. GitHub's owner and repository
// names are case-insensitive and are lowercased at parse; a ref and a path are
// case-sensitive in git and are kept exactly as written. Stored rows should
// carry Identity(), not Describe(), because the form-specific prefix is what
// keeps an archive URL from colliding with a repository of the same name.
func (s Source) Identity() string {
	switch {
	case s.IsGitHub():
		return "github:" + s.Describe()
	case s.Form == FormWellKnown:
		return "well-known:" + s.Describe()
	case s.Form == FormArchiveURL:
		return "archive:" + s.ArchiveURL
	}
	return s.Raw
}

// ParseSource parses one caller-supplied source string under policy, the
// operator allowlist for non-GitHub hosts (config.Skills.ImportPolicy()).
//
// The returned Source is policy-legal: a GitHub source's hosts are fixed, an
// archive or well-known source's host was on the allowlist, and a host that is
// not was refused here — with ErrNotASource distinguishing "this is a local
// path" from "this is a source I refuse". Nothing here opens a connection, so
// every refusal in this function costs no request.
func ParseSource(raw string, policy outbound.Policy) (Source, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Source{}, notASource("a source string is required")
	}
	if strings.Contains(trimmed, "://") {
		return parseSourceURL(trimmed, policy)
	}
	if rest, ok := cutPrefixFold(trimmed, "github:"); ok {
		return parseGitHubShorthand(trimmed, rest)
	}
	if looksLikeLocalPath(trimmed) {
		return Source{}, notASource(fmt.Sprintf(
			"%q is a local path, not a skill source; accepted source forms are %s", trimmed, AcceptedForms))
	}
	return parseGitHubShorthand(trimmed, trimmed)
}

// parseSourceURL parses the three URL forms. The scheme is https for all three:
// a caller-supplied URL is fetched by the server, so plain http is refused
// rather than upgraded implicitly.
func parseSourceURL(raw string, policy outbound.Policy) (Source, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return Source{}, sourceInvalid(fmt.Sprintf("%q is not a valid source URL; accepted source forms are %s", raw, AcceptedForms))
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return Source{}, sourceInvalid(fmt.Sprintf(
			"source URL scheme %q is not accepted (only https); accepted source forms are %s", u.Scheme, AcceptedForms))
	}
	if u.User != nil {
		return Source{}, sourceInvalid("a source URL must not contain credentials")
	}
	// Exact host comparison: a port (github.com:8443) names the GitHub host but is
	// not it, and is refused here rather than being read as a generic host.
	if strings.EqualFold(u.Hostname(), githubHost) {
		if !strings.EqualFold(u.Host, githubHost) {
			return Source{}, sourceInvalid("a GitHub URL must not carry a port")
		}
		return parseGitHubTreeURL(raw, u)
	}
	return parseGenericSourceURL(raw, u, policy)
}

// parseGitHubTreeURL parses https://github.com/owner/repo[/tree/<ref>[/<path>]].
//
// The first segment after tree/ is the ref, so a ref that contains a slash is
// written with the shorthand (@ref), which has no ambiguity. A query or fragment
// is refused rather than interpreted: the shorthand is what spells a path, and
// silently ignoring a fragment would report success for a different source.
func parseGitHubTreeURL(raw string, u *url.URL) (Source, error) {
	invalid := func(msg string) (Source, error) { return Source{}, sourceInvalid(msg) }

	if u.RawQuery != "" || u.Fragment != "" {
		return invalid(fmt.Sprintf(
			"a GitHub URL must not carry a query or fragment; use owner/repo@ref#path for a ref and a path, and accepted source forms are %s", AcceptedForms))
	}
	// modelref:allow — this splits a GitHub URL path into owner/repo/ref/path
	// segments, not a routed model name, so modelref.Parse does not apply.
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return invalid(fmt.Sprintf("a GitHub URL must name owner/repo; accepted source forms are %s", AcceptedForms))
	}
	// GitHub's owner and repository names are case-insensitive, so the canonical
	// fields are lowercased here; Raw keeps the caller's spelling.
	src := Source{Raw: raw, Form: FormGitHubTree,
		Owner: strings.ToLower(parts[0]), Repo: strings.ToLower(strings.TrimSuffix(parts[1], ".git"))}
	if !githubfetch.OrgRepoRe.MatchString(src.Owner) || !githubfetch.OrgRepoRe.MatchString(src.Repo) ||
		src.Owner == "." || src.Owner == ".." || src.Repo == "." || src.Repo == ".." {
		return invalid("a GitHub URL has a malformed owner or repository name")
	}

	switch {
	case len(parts) == 2:
		// The repository root.
	case len(parts) >= 4 && parts[2] == "tree":
		src.Ref = parts[3]
		if err := validateRef(src.Ref); err != nil {
			return invalid(err.Error())
		}
		repoPath, err := normalizeRepoPath(strings.Join(parts[4:], "/"))
		if err != nil {
			return invalid(err.Error())
		}
		src.Path = repoPath
	default:
		return invalid(fmt.Sprintf(
			"a GitHub URL must be owner/repo or owner/repo/tree/<ref>[/<path>]; accepted source forms are %s", AcceptedForms))
	}
	return src, nil
}

// parseGenericSourceURL parses the archive and well-known forms and applies the
// operator allowlist. A well-known index is identified by its path, so the same
// host can serve both forms; only the well-known form carries an entry id, in the
// fragment.
func parseGenericSourceURL(raw string, u *url.URL, policy outbound.Policy) (Source, error) {
	host := strings.ToLower(u.Hostname())
	if len(policy.AllowedHosts) == 0 {
		return Source{}, sourceInvalid(
			"archive and well-known sources are disabled: SKILL_IMPORT_ALLOWED_HOSTS is empty")
	}
	if !outbound.HostAllowed(host, policy.AllowedHosts) {
		return Source{}, sourceInvalid(fmt.Sprintf(
			"source host %q is not in SKILL_IMPORT_ALLOWED_HOSTS", host))
	}

	if strings.HasSuffix(u.Path, wellKnownIndexPath) {
		id := u.Fragment
		if strings.ContainsAny(id, "\x00\n\r\t ") {
			return Source{}, sourceInvalid("a well-known entry id may not contain whitespace or control characters")
		}
		// The index URL is stored without the fragment: the entry id is a separate
		// field, and keeping both in the URL would render it twice in a message.
		indexURL := *u
		indexURL.Fragment = ""
		return Source{
			Raw:      raw,
			Form:     FormWellKnown,
			IndexURL: indexURL.String(),
			IndexID:  id,
		}, nil
	}

	// Everything else on an allowlisted host is expected to be an archive: the
	// fetch refuses a body it cannot extract, so the extension is the cheap
	// check that keeps an obvious mistake from costing a download.
	lowerPath := strings.ToLower(u.Path)
	if !strings.HasSuffix(lowerPath, ".zip") && !strings.HasSuffix(lowerPath, ".tar.gz") &&
		!strings.HasSuffix(lowerPath, ".tgz") {
		return Source{}, sourceInvalid(fmt.Sprintf(
			"an archive source must be an https .zip or .tar.gz URL; accepted source forms are %s", AcceptedForms))
	}
	if u.Fragment != "" {
		return Source{}, sourceInvalid("an archive URL must not carry a fragment")
	}
	return Source{Raw: raw, Form: FormArchiveURL, ArchiveURL: u.String()}, nil
}

// parseGitHubShorthand parses owner/repo[@ref][#path], with or without the
// github: prefix. It is tried last, so a string that is path-shaped is reported
// as a local path (ErrNotASource) instead of being read as an owner/repo pair.
func parseGitHubShorthand(raw, body string) (Source, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return Source{}, sourceInvalid(fmt.Sprintf(
			"a source is required after \"github:\"; accepted source forms are %s", AcceptedForms))
	}

	src := Source{Raw: raw, Form: FormGitHubShorthand}
	if before, pathPart, ok := strings.Cut(body, "#"); ok {
		body = before
		repoPath, err := normalizeRepoPath(pathPart)
		if err != nil {
			return Source{}, sourceInvalid(err.Error())
		}
		src.Path = repoPath
	}
	if before, ref, ok := strings.Cut(body, "@"); ok {
		body = before
		if err := validateRef(ref); err != nil {
			return Source{}, sourceInvalid(err.Error())
		}
		src.Ref = ref
	}

	// modelref:allow — this splits a GitHub owner/repo shorthand, not a routed
	// model name, so modelref.Parse does not apply.
	parts := strings.Split(body, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Source{}, sourceInvalid(fmt.Sprintf(
			"%q is not a recognised source; accepted source forms are %s", raw, AcceptedForms))
	}
	// A trailing .git is accepted on both GitHub spellings, so a URL copied as a
	// clone command and the same repository written as owner/repo are one source.
	// Owner and repository names are case-insensitive in GitHub; lowercasing them
	// is what makes Acme/Skills and acme/skills one canonical identity.
	src.Owner = strings.ToLower(parts[0])
	src.Repo = strings.ToLower(strings.TrimSuffix(parts[1], ".git"))
	if !githubfetch.OrgRepoRe.MatchString(src.Owner) || !githubfetch.OrgRepoRe.MatchString(src.Repo) ||
		src.Owner == "." || src.Owner == ".." || src.Repo == "." || src.Repo == ".." {
		return Source{}, sourceInvalid(fmt.Sprintf(
			"%q has a malformed owner or repository name; accepted source forms are %s", raw, AcceptedForms))
	}
	return src, nil
}

// maxRefBytes bounds a ref. Git documents no length cap, but a ref is a
// sequence of path components on whatever host checks the repository out, and a
// component longer than 255 bytes is refused by common filesystems; a ref past
// that is a mistake or a probe, not a branch.
const maxRefBytes = 255

// validateRef accepts a ref git itself can hold and that the request path can
// carry: per segment, no empty segment (so no leading, trailing or doubled "/"),
// no component beginning with "." (which covers "." and ".."), no component
// ending in "." or ".lock", and only the characters githubfetch.RefRe admits.
//
// It runs at parse time on purpose. A ref like "a/./b" used to pass the old
// checks and then fail inside the request path with a plain error, which the
// resolver classified as a 502 "could not reach GitHub"; a malformed ref is the
// caller's 400 and costs no request.
func validateRef(ref string) error {
	if ref == "" {
		return errors.New("a source names an empty ref; drop the @ or name a branch, tag or commit")
	}
	if len(ref) > maxRefBytes {
		return fmt.Errorf("ref %q is longer than %d bytes", ref, maxRefBytes)
	}
	if !githubfetch.RefRe.MatchString(ref) || strings.Contains(ref, "..") {
		return fmt.Errorf("ref %q is invalid", ref)
	}
	// modelref:allow — this splits a git ref into segments to refuse an empty
	// component, a dot-leading component and a .lock component, not a routed
	// model name, so modelref.Parse does not apply.
	for _, segment := range strings.Split(ref, "/") {
		switch {
		case segment == "":
			return fmt.Errorf("ref %q has an empty segment", ref)
		case strings.HasPrefix(segment, "."):
			return fmt.Errorf("ref %q has a segment beginning with a dot", ref)
		case strings.HasSuffix(segment, "."):
			return fmt.Errorf("ref %q has a segment ending with a dot", ref)
		case strings.HasSuffix(segment, ".lock"):
			return fmt.Errorf("ref %q has a .lock segment, which git refuses", ref)
		}
	}
	return nil
}

// normalizeRepoPath validates the subtree a source names. It is a repository
// path, not a filesystem path: absolute paths, backslashes and "." or ".."
// segments are refused before anything is looked up, and a doubled separator is
// refused rather than collapsed so a typo is reported instead of guessed at.
func normalizeRepoPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path %q must be relative to the repository root", p)
	}
	if strings.Contains(p, `\`) {
		return "", fmt.Errorf("path %q must use forward slashes", p)
	}
	if strings.ContainsAny(p, "\x00\n\r") {
		return "", fmt.Errorf("path %q contains a control character", p)
	}
	// modelref:allow — this splits a repository subtree into segments to refuse
	// "." and "..", not a routed model name, so modelref.Parse does not apply.
	segments := strings.Split(p, "/")
	for _, segment := range segments {
		switch segment {
		case "":
			return "", fmt.Errorf("path %q has an empty segment", p)
		case ".", "..":
			return "", fmt.Errorf("path %q escapes the repository root", p)
		}
	}
	return strings.Join(segments, "/"), nil
}

// cutPrefixFold is strings.CutPrefix with a case-insensitive prefix, so
// GITHUB:owner/repo reads the same as github:owner/repo.
func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return s, false
	}
	return s[len(prefix):], true
}

// looksLikeLocalPath reports whether an input is shaped like a local path rather
// than a GitHub shorthand. A single segment is a directory or file name; a
// leading ".", "/" or "~" is a filesystem path; a backslash or a trailing
// separator is too. A two-segment name that passes the shorthand grammar is
// accepted as owner/repo — the two are genuinely indistinguishable, which is why
// the CLI decides local-vs-source by looking at the filesystem.
//
// A space is not a signal: a repository path is allowed to contain one, so a
// shorthand like acme/skills#skill dir keeps its path rather than being read as
// a local directory. A single word with a space is still a path by the
// single-segment rule.
func looksLikeLocalPath(s string) bool {
	switch {
	case strings.HasPrefix(s, "."), strings.HasPrefix(s, "/"),
		strings.HasPrefix(s, "~"), strings.HasPrefix(s, `\`):
		return true
	case strings.Contains(s, `\`):
		return true
	case strings.HasSuffix(s, "/"):
		return true
	}
	return !strings.Contains(s, "/")
}

// notASource is a 400 whose cause is ErrNotASource, so a caller can tell "this
// is a local path" from a refusal of a source it understands. Constructed
// directly so the call site does not grow the apperror Style A ratchet.
func notASource(message string) *apperror.Error {
	return &apperror.Error{
		HTTPStatus: http.StatusBadRequest,
		Code:       CodeSourceInvalid,
		Message:    message,
		Internal:   ErrNotASource,
	}
}

// sourceInvalid is a 400: the caller's own source string is not acceptable.
func sourceInvalid(message string) *apperror.Error {
	return apperror.New(http.StatusBadRequest, CodeSourceInvalid, message)
}

// SourceCandidate is one directory at or under the requested root that holds a
// SKILL.md. It is a candidate, not a parsed bundle: the name, description, files
// and license are read from the tree once the caller has chosen what to install.
type SourceCandidate struct {
	// Path is the repository-relative directory. "" is the repository root.
	Path string
	// Name is the directory's base name (the repository name for the root). The
	// SKILL.md frontmatter is authoritative; this is what a plan can show before
	// the bundle is parsed.
	Name string
}

// ResolvedSource is a GitHub source bound to a commit, with the skill
// directories it contains.
type ResolvedSource struct {
	Source Source
	// Commit is the 40-hex lowercase commit the ref resolved to, and the revision
	// every later hop (the tarball, the stored provenance) uses.
	Commit string
	// Candidates is one entry per skill directory, sorted by path. The first is
	// the requested root when the root is itself a skill.
	Candidates []SourceCandidate
}

// SourceResolverConfig configures a SourceResolver.
type SourceResolverConfig struct {
	// APIBaseURL is the deployment's GitHub REST origin (GITHUB_API_BASE_URL);
	// empty means api.github.com. A caller string can never influence it, and the
	// operator allowlist does not apply to it.
	APIBaseURL string
	// Policy is the operator allowlist non-GitHub hosts are fetched under
	// (config.Skills.ImportPolicy()). The zero policy allows no host, so every
	// archive and well-known source is refused.
	Policy outbound.Policy
	// HTTPClient overrides the transport of the GitHub API hop. Empty means the
	// default transport. Tests inject the httptest server's client here; nothing
	// in the request policy can be widened by it.
	HTTPClient *http.Client
}

// SourceResolver parses sources and resolves the GitHub form. It holds no
// credential: the caller's token travels per call and is never stored.
type SourceResolver struct {
	cfg SourceResolverConfig
}

// NewSourceResolver builds a resolver. There is nothing to validate: an empty
// API base URL means the public GitHub API and an empty policy means no
// non-GitHub host is allowed.
func NewSourceResolver(cfg SourceResolverConfig) *SourceResolver {
	return &SourceResolver{cfg: cfg}
}

// Parse parses raw under the resolver's host policy.
func (r *SourceResolver) Parse(raw string) (Source, error) {
	return ParseSource(raw, r.cfg.Policy)
}

// ResolveGitHub resolves a GitHub-form source to a commit and to the skill
// directories it contains: the ref (or the default branch when the source names
// none) is resolved through the GitHub API, then the repository tree at that
// commit is enumerated and searched for SKILL.md.
//
// An empty token resolves anonymously: the client is built with
// Config.Anonymous, so no Authorization header is sent. A supplied token is used
// for this hop only — it is a GitHub credential and this method is the only hop
// that is one.
//
// The subtree rules: the root is itself a skill when it holds a SKILL.md, and
// then it is the one candidate (its subtree is that skill's bundle); otherwise
// every directory at or under the root that holds a SKILL.md is a candidate. A
// root that does not exist in the tree is the caller's error, and a root that
// exists but holds no SKILL.md is a 422 naming the paths it did find.
func (r *SourceResolver) ResolveGitHub(ctx context.Context, src Source, token string) (ResolvedSource, error) {
	if !src.IsGitHub() {
		return ResolvedSource{}, sourceInvalid(fmt.Sprintf(
			"only a GitHub source is resolved against the GitHub API; %q is a %s source", src.Raw, src.Form))
	}
	client, err := r.client(token)
	if err != nil {
		return ResolvedSource{}, apperror.NewInternal("failed to build the GitHub client", err)
	}

	repo := src.Owner + "/" + src.Repo
	var commit string
	if src.Ref == "" {
		// The default branch's head comes from the commit list in one request, so a
		// source without a ref costs what a ref'd source costs: one resolution and
		// one tree read. (The commit endpoint takes a branch name, so resolving the
		// default branch through it would need the metadata read first.)
		commit, err = client.HeadCommit(ctx, repo)
	} else {
		commit, err = client.ResolveRef(ctx, src.Owner, src.Repo, src.Ref)
	}
	if err != nil {
		return ResolvedSource{}, r.upstreamError(err, src)
	}
	entries, err := client.ListTreeEntries(ctx, repo, commit)
	if err != nil {
		return ResolvedSource{}, r.upstreamError(err, src)
	}
	candidates, err := expandCandidates(src, commit, entries)
	if err != nil {
		return ResolvedSource{}, err
	}
	return ResolvedSource{Source: src, Commit: commit, Candidates: candidates}, nil
}

// client builds the GitHub client for one call. An empty token is accepted only
// because Config.Anonymous is set here: every other caller of the package keeps
// the fail-closed rule that a client without credentials is a configuration
// error.
func (r *SourceResolver) client(token string) (*github.Client, error) {
	cfg := github.Config{BaseURL: r.cfg.APIBaseURL, HTTPClient: r.cfg.HTTPClient}
	if strings.TrimSpace(token) == "" {
		cfg.Anonymous = true
	}
	return github.NewWithConfig(github.Credentials{Token: token}, cfg)
}

// upstreamError classifies a failure of a resolution hop. GitHub answers 404 for
// an unknown repository, an unknown ref and a private repository without a token
// alike and deliberately does not distinguish them, so that 404 keeps its status
// and the message names the likely cause instead of guessing between a typo and
// credentials. Every other failure — a rate limit, a 5xx, a transport failure —
// is an upstream failure, and reporting it as the caller's bad source would be a
// lie that makes a transient outage look permanent.
func (r *SourceResolver) upstreamError(err error, src Source) error {
	if httpErr, ok := errors.AsType[*github.HTTPError](err); ok {
		switch httpErr.StatusCode {
		case http.StatusNotFound:
			return apperror.New(http.StatusNotFound, CodeSourceNotFound, fmt.Sprintf(
				"source %s was not found: GitHub answers 404 for an unknown repository, an unknown ref and a private repository alike, "+
					"so check the spelling or supply a token — a private repository needs one", src.Describe()))
		case http.StatusForbidden, http.StatusTooManyRequests:
			return sourceUpstream(fmt.Sprintf(
				"GitHub answered %d for %s (a rate limit, or a permission the token lacks); anonymous resolution is limited to "+
					"60 requests/hour per IP, so supply a token to raise the limit", httpErr.StatusCode, src.Describe()))
		default:
			return sourceUpstream(fmt.Sprintf("GitHub answered %d for %s", httpErr.StatusCode, src.Describe()))
		}
	}
	if errors.Is(err, github.ErrTruncatedTree) {
		return sourceUpstream(fmt.Sprintf(
			"the repository tree for %s is too large for GitHub to enumerate, so name a path inside it", src.Describe()))
	}
	return &apperror.Error{
		HTTPStatus: http.StatusBadGateway,
		Code:       CodeSourceUpstream,
		Message:    fmt.Sprintf("could not reach GitHub to resolve %s", src.Describe()),
		Internal:   err,
	}
}

// sourceUpstream is a 502 carrying only the classification: the upstream detail
// is in the message, never in an Internal field, because the message already
// names the status a caller can act on.
func sourceUpstream(message string) *apperror.Error {
	return apperror.New(http.StatusBadGateway, CodeSourceUpstream, message)
}

// invalidTree is a 422: the tree resolved, but what it holds where the source
// points cannot be installed (or read at all, for a submodule). The message
// names the path, because the caller's next move is to look at exactly it.
func invalidTree(message string) *apperror.Error {
	return apperror.New(http.StatusUnprocessableEntity, CodeSourceInvalidTree, message)
}

// expandCandidates finds the skill directories a resolved tree holds, under the
// subtree src.Path names.
func expandCandidates(src Source, commit string, entries []github.TreeEntry) ([]SourceCandidate, error) {
	root := src.Path
	inRoot := func(p string) bool {
		return root == "" || p == root || strings.HasPrefix(p, root+"/")
	}

	// A requested root that is a submodule, or that lies inside one, is in the
	// tree but its content is not: name the submodule rather than reporting a
	// path that plainly exists as missing.
	if root != "" {
		for _, entry := range entries {
			if entry.IsSubmodule() && (entry.Path == root || strings.HasPrefix(root, entry.Path+"/")) {
				return nil, invalidTree(fmt.Sprintf(
					"path %q is a git submodule (%s) in %s at %s; a submodule's content lives in another repository, "+
						"so import the skill from that repository instead",
					root, entry.Path, src.Describe(), commit))
			}
		}
	}

	// A symlinked SKILL.md cannot be installed: both extractors refuse every
	// non-regular entry, so this names the path before a candidate is offered for
	// something the install would then fail on.
	for _, entry := range entries {
		if inRoot(entry.Path) && path.Base(entry.Path) == SkillDirFile && entry.IsSymlink() {
			return nil, invalidTree(fmt.Sprintf(
				"%s in %s at %s is a symbolic link, which a skill import cannot install; replace it with a regular file",
				entry.Path, src.Describe(), commit))
		}
	}

	dirs := make(map[string]struct{})
	exists := root == ""
	for _, entry := range entries {
		if !inRoot(entry.Path) {
			continue
		}
		exists = true
		if entry.Type != "blob" || path.Base(entry.Path) != SkillDirFile {
			continue
		}
		dir := path.Dir(entry.Path)
		if dir == "." {
			dir = ""
		}
		dirs[dir] = struct{}{}
	}

	if !exists {
		return nil, sourceInvalid(fmt.Sprintf(
			"path %q does not exist in %s at %s", root, src.Describe(), commit))
	}

	repoName := src.Repo
	candidate := func(dir string) SourceCandidate {
		name := repoName
		if dir != "" {
			name = path.Base(dir)
		}
		return SourceCandidate{Path: dir, Name: name}
	}

	// A root that is itself a skill is one candidate: its subtree is that skill's
	// bundle, not a collection.
	if _, ok := dirs[root]; ok {
		return []SourceCandidate{candidate(root)}, nil
	}

	paths := make([]string, 0, len(dirs))
	for dir := range dirs {
		if root == "" || strings.HasPrefix(dir, root+"/") {
			paths = append(paths, dir)
		}
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return nil, noSkillBelow(src, commit, entries, root)
	}
	out := make([]SourceCandidate, len(paths))
	for i, dir := range paths {
		out[i] = candidate(dir)
	}
	return out, nil
}

// noSkillBelow is the 422 for a subtree that resolved but holds no skill. It
// names the paths that are there, because "no SKILL.md" alone leaves a caller
// guessing whether the path was right.
func noSkillBelow(src Source, commit string, entries []github.TreeEntry, root string) *apperror.Error {
	paths := make([]string, 0, maxNamedPaths)
	seen := make(map[string]struct{})
	for _, entry := range entries {
		if root != "" && entry.Path != root && !strings.HasPrefix(entry.Path, root+"/") {
			continue
		}
		// Name the entry at the level asked about: the first segment below the
		// root, as a directory when it has children.
		rest := strings.TrimPrefix(strings.TrimPrefix(entry.Path, root), "/")
		// modelref:allow — this splits a repository path to name the first entry
		// below the requested root, not a routed model name, so modelref.Parse
		// does not apply.
		segment, _, nested := strings.Cut(rest, "/")
		if segment == "" {
			continue
		}
		name := segment
		if nested {
			name += "/"
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		if len(paths) < maxNamedPaths {
			paths = append(paths, name)
		}
	}
	sort.Strings(paths)

	where := "the repository root"
	if root != "" {
		where = fmt.Sprintf("%q", root)
	}
	message := fmt.Sprintf("no SKILL.md was found under %s of %s at %s", where, src.Describe(), commit)
	if len(paths) > 0 {
		message += "; found: " + strings.Join(paths, ", ")
	}
	return &apperror.Error{
		HTTPStatus: http.StatusUnprocessableEntity,
		Code:       CodeSourceNoSkill,
		Message:    message,
		Details:    map[string]any{"root": root, "paths": paths},
	}
}

// maxNamedPaths bounds how many paths a no-skill refusal names: enough to
// recognise the directory, never the whole tree.
const maxNamedPaths = 12
