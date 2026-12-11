package skills

import (
	"context"
	"errors"
	"fmt"
	"net"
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
//     (default api.github.com) and the tarball hop to the deployment's
//     GITHUB_CODELOAD_BASE_URL (default codeload.github.com). No part of the
//     caller's string can choose either host: it chooses owner/repo/ref/path,
//     validated below.
//  2. Generic archive and well-known index (operator allowlist).
//     SKILL_IMPORT_ALLOWED_HOSTS, empty by default, so both forms are refused
//     until an operator names a host and no request is made for a refused one.
//  3. An index's advertised location. It is chosen by the index rather than the
//     caller, so it is checked against the same allowlist before it is fetched.
//
// A caller-supplied token is a GitHub credential. It reaches the API hop (this
// file) and the codeload tarball hop, and it never reaches a class-2/3 host.

// Error codes a source refusal or resolution failure carries. The status is the
// classification's whole point, so it is stated here rather than inferred:
//
//	400 source_invalid       the caller's own source string (form, host, path,
//	                         owner/repo, ref), or a local path (ErrNotASource)
//	404 source_not_found     GitHub's indistinguishable 404
//	422 source_no_skill      the subtree resolved but holds no SKILL.md
//	422 source_invalid_tree  the tree holds a path that cannot be imported (a
//	                         git submodule, or a symlinked SKILL.md), or it
//	                         resolves two directories to one skill name
//	422 source_host_not_allowed a discovery index advertises a host outside the
//	                         operator allowlist (host class 3)
//	422 source_entry_invalid a discovery index lists the id the caller asked for,
//	                         but its entry is not one this server can read (a bad
//	                         digest, an unknown type, a missing url)
//	422 source_digest_mismatch  an artifact's bytes do not hash to the digest
//	                         its index entry advertised
//	502 source_upstream_error any other GitHub failure, including a rate limit,
//	                         and a discovery index that cannot be read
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
	// directory whose SKILL.md is a symbolic link, a path that is a git
	// submodule (whose content lives in another repository), or two directories
	// that resolve to one skill name — the store holds one row per name in a
	// scope, so a tree naming one skill twice cannot be installed.
	CodeSourceInvalidTree = "source_invalid_tree"
	// CodeSourceHostNotAllowed is an index entry that advertises a host outside
	// SKILL_IMPORT_ALLOWED_HOSTS (host class 3: a location the index chooses
	// rather than the caller). It is not source_invalid_tree, which is about what
	// a resolved tree *contains*; this is about where the index wants the fetch to
	// go, and it is a 422 because the index, not the caller's string, is wrong.
	CodeSourceHostNotAllowed = "source_host_not_allowed"
	// CodeSourceEntryInvalid is a discovery index entry that the caller named and
	// this server cannot use — a malformed digest, an unknown type, a missing
	// url, a name that is not a lookup key. It is a 422, like
	// source_host_not_allowed: the index, not the caller's string, is wrong, and
	// the id is not missing, so a 404 would mislead. The message carries the
	// entry's own defect.
	CodeSourceEntryInvalid = "source_entry_invalid"
	// CodeSourceDigestMismatch is an artifact whose bytes do not hash to the
	// digest its index entry advertised — a 422: the location resolved and
	// answered, but it served something other than what was advertised.
	CodeSourceDigestMismatch = "source_digest_mismatch"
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
	// HostClassGitHub is the deployment's GitHub API origin plus its codeload
	// origin (api.github.com and codeload.github.com unless the deployment
	// overrides them). No caller string widens either.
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

// Identity is the stable identity of one source: the `metadata.origin_id` D2
// stores and the idempotency check compares. It names *what* the skill is, not
// *which version* of it, so a ref never appears: `@v1.2.0` and `@v1.3.0` of the
// same subtree are one identity, and the resolved revision lives in
// `metadata.origin_commit` instead (3.5/3.6). Otherwise a version bump would
// mint a new row and the replace-on-different-`files_hash` path could never
// fire.
//
// The spellings are D2's:
//
//	github:<owner>/<repo>[:<path>]   — path is repository-relative, omitting it
//	                                  names the repository root (no trailing ":")
//	archive:<url>
//	well-known:<index-url>[#<id>]
//
// The GitHub owner and repository are lowercased (GitHub is case-insensitive)
// while the path keeps its case, because the path is case-sensitive in git. The
// URLs are canonicalised for the parts that are case-insensitive — scheme, host
// and the scheme's default port — and carry no fragment, while the path and the
// query keep their case and order.
func (s Source) Identity() string {
	switch {
	case s.IsGitHub():
		identity := "github:" + s.Owner + "/" + s.Repo
		if s.Path != "" {
			identity += ":" + s.Path
		}
		return identity
	case s.Form == FormWellKnown:
		identity := "well-known:" + canonicalURLString(s.IndexURL)
		if s.IndexID != "" {
			identity += "#" + s.IndexID
		}
		return identity
	case s.Form == FormArchiveURL:
		return "archive:" + canonicalURLString(s.ArchiveURL)
	}
	return s.Raw
}

// canonicalURLString renders a URL with the parts that are case-insensitive
// normalised and the scheme's default port dropped, so one location written two
// ways is one identity. The path is kept exactly (a path is case-sensitive) and
// the query is left alone including its parameter order (reordering a query can
// change what a server answers). A fragment is dropped: the well-known entry id
// is a field, and an archive URL may not carry one.
func canonicalURLString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		// ParseSource only produces a URL that parsed, so this is unreachable; a
		// byte-for-byte fallback is still better than an empty identity.
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if isDefaultPort(u.Scheme, port) {
		port = ""
	}
	switch {
	case port != "":
		u.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		// An IPv6 literal is bracketed again; Hostname() strips the brackets.
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	u.Fragment = ""
	// Normalise a percent-escape of an RFC 3986 unreserved byte to the literal
	// byte, so x%7Ez.zip and x~z.zip are one identity. Every other escape is kept
	// byte for byte: a reserved byte can be load-bearing (%2F is not a path
	// separator), the path is case-sensitive, and the caller's hex case is not
	// ours to re-spell.
	if escaped := normalizeUnreservedEscapes(u.EscapedPath()); escaped != "" {
		u.RawPath = escaped
	}
	u.RawQuery = normalizeUnreservedEscapes(u.RawQuery)
	return u.String()
}

// normalizeUnreservedEscapes rewrites %XX for an unreserved byte (A-Z a-z 0-9
// - . _ ~) as that literal byte and leaves every other byte alone.
func normalizeUnreservedEscapes(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, okHi := unhex(s[i+1])
			lo, okLo := unhex(s[i+2])
			if okHi && okLo {
				if c := hi<<4 | lo; isUnreserved(c) {
					b.WriteByte(c)
					i += 2
					continue
				}
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func isUnreserved(c byte) bool {
	switch {
	case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9':
		return true
	case c == '-', c == '.', c == '_', c == '~':
		return true
	}
	return false
}

// isDefaultPort reports whether port is the scheme's default, which is the one
// spelling that adds nothing to an identity.
func isDefaultPort(scheme, port string) bool {
	switch scheme {
	case "https":
		return port == "443"
	case "http":
		return port == "80"
	}
	return false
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

// maxRefSegmentBytes bounds one ref component. This is per segment, not per
// ref: a ref is stored as path components on whatever host checks the repository
// out, and common filesystems refuse a name longer than 255 bytes, while a
// slash-bearing ref (release/2024/01/…) may legitimately exceed 255 bytes in
// total. A component past the limit is a mistake or a probe, not a branch.
const maxRefSegmentBytes = 255

// validateRef accepts a ref git itself can hold and that the request path can
// carry: per segment, no empty segment (so no leading, trailing or doubled "/"),
// no component beginning with "." (which covers "." and ".."), no component
// ending in "." or ".lock", at most 255 bytes per component, and only the
// characters githubfetch.RefRe admits.
//
// RefRe is the codeload path's own rule and is inherited deliberately, even
// though git permits a few characters it excludes ("%", "!", "@"): a ref that
// the later tarball hop would refuse must be refused here, at parse, rather than
// becoming a 502 after a commit was already resolved.
//
// It runs at parse time on purpose. A ref like "a/./b" used to pass the old
// checks and then fail inside the request path with a plain error, which the
// resolver classified as a 502 "could not reach GitHub"; a malformed ref is the
// caller's 400 and costs no request.
func validateRef(ref string) error {
	if ref == "" {
		return errors.New("a source names an empty ref; drop the @ or name a branch, tag or commit")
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
		case len(segment) > maxRefSegmentBytes:
			return fmt.Errorf("ref %q has a segment longer than %d bytes", ref, maxRefSegmentBytes)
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
	// Warnings are caveats a plan built from this resolution must show beside
	// its candidates. Today there is exactly one: the compressed archive size is
	// the only extraction cap this resolution cannot predict (see
	// InstallCapsCaveat), so a confirm can still answer 413 after a clean plan.
	Warnings []string
}

// InstallCapsCaveat is the one extraction cap a resolution cannot predict. The
// entry count and the total uncompressed bytes are computed from the tree the
// resolution already reads, but the compressed tarball size is only known once
// the install downloads it. A plan that lists a skill without this caveat
// promises an install that can still be refused with 413 archive_too_large.
const InstallCapsCaveat = "the compressed archive size is not known until the install downloads it, " +
	"so an install can still be refused with 413 archive_too_large even when this plan lists the skill"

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
	// MaxArchiveFiles caps the archive entry count a resolved source may have
	// before the resolution refuses it. pkg/githubfetch would refuse the install's
	// tarball at the same count, so the prediction uses its limit by default.
	// Zero means githubfetch.MaxArchiveFiles; a test tightens it.
	MaxArchiveFiles int
	// MaxExtractedBytes caps the total uncompressed bytes a resolved source may
	// have before the resolution refuses it. Zero means
	// githubfetch.MaxExtractedBytes; a test tightens it.
	MaxExtractedBytes int64
	// IndexTransport is the base transport the shared guard wraps for the
	// well-known index hop (outbound.NewAllowlistedClient), and it is not
	// HTTPClient: that client is the GitHub API transport and the index hop is
	// guarded, so using it would let an injected permissive client dial past the
	// guard. It exists only because a test has to trust an httptest TLS
	// certificate. Production leaves it nil, which is the shared default
	// transport exactly; it cannot widen the address or redirect rule.
	IndexTransport *http.Transport
}

// SourceResolver parses sources and resolves the GitHub form. It holds no
// credential: the caller's token travels per call and is never stored.
type SourceResolver struct {
	cfg      SourceResolverConfig
	maxFiles int
	maxBytes int64
}

// NewSourceResolver builds a resolver. There is nothing to validate: an empty
// API base URL means the public GitHub API and an empty policy means no
// non-GitHub host is allowed. An empty cap means the production fetch cap, so
// the prediction matches what the install enforces unless a test tightens it.
func NewSourceResolver(cfg SourceResolverConfig) *SourceResolver {
	if cfg.MaxArchiveFiles == 0 {
		cfg.MaxArchiveFiles = githubfetch.MaxArchiveFiles
	}
	if cfg.MaxExtractedBytes == 0 {
		cfg.MaxExtractedBytes = githubfetch.MaxExtractedBytes
	}
	return &SourceResolver{cfg: cfg, maxFiles: cfg.MaxArchiveFiles, maxBytes: cfg.MaxExtractedBytes}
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
	if err := r.predictExtractionCaps(src, commit, entries, candidates); err != nil {
		return ResolvedSource{}, err
	}
	return ResolvedSource{
		Source:     src,
		Commit:     commit,
		Candidates: candidates,
		// The compressed size is the one cap the tree cannot answer.
		Warnings: []string{InstallCapsCaveat},
	}, nil
}

// predictExtractionCaps refuses a resolved source that the install's extraction
// would refuse, so a plan cannot report a skill as installable and then fail at
// confirm with 413. Two of the three caps in pkg/githubfetch are computable from
// the tree the resolution already holds — the entry count and the total
// uncompressed bytes — and this refuses on exactly those two, using the same 413
// archive_too_large classification the fetch answers with. The third, the
// compressed tarball size, is not knowable until the archive is downloaded and is
// reported as InstallCapsCaveat instead.
//
// The classification is 413, not 422: these are the transport/extraction caps,
// not a bundle rule from pkg/skillbundle (which is 422). An install that hits one
// answers 413, so a plan that used 422 would tell a caller to fix a bundle that is
// not the problem.
//
// One total is checked per candidate: the install extracts only the subtree it
// was asked for (Fetcher.Fetch's repoPath), so entries outside the candidate do
// not count against its caps. The refusal names the skill, because that is the
// one thing the caller can change.
func (r *SourceResolver) predictExtractionCaps(src Source, commit string, entries []github.TreeEntry, candidates []SourceCandidate) error {
	for _, candidate := range candidates {
		var count int
		var bytes int64
		for _, entry := range entries {
			if !inSubtree(entry.Path, candidate.Path) {
				continue
			}
			count++
			if entry.Type == "blob" && entry.Size > 0 {
				bytes += entry.Size
			}
		}
		if count > r.maxFiles {
			return githubfetch.ArchiveTooLargef(
				"skill %q in %s at %s has %d entries, over the %d-entry extraction cap; "+
					"the install would be refused, so a smaller skill directory must be named",
				candidate.Name, src.Describe(), commit, count, r.maxFiles)
		}
		if bytes > r.maxBytes {
			return githubfetch.ArchiveTooLargef(
				"skill %q in %s at %s is %d bytes uncompressed, over the %d-byte extraction cap; "+
					"the install would be refused, so a smaller skill directory must be named",
				candidate.Name, src.Describe(), commit, bytes, r.maxBytes)
		}
	}
	return nil
}

// inSubtree reports whether path is dir itself or lies below it; the empty dir is
// the whole tree.
func inSubtree(path, dir string) bool {
	return dir == "" || path == dir || strings.HasPrefix(path, dir+"/")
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

	// The 3.3 GitHub install fetches the whole-repository codeload tarball and
	// extracts it with pkg/githubfetch, which refuses every link it meets
	// (tar.TypeSymlink/TypeLink, zip ModeSymlink) — not only the links under the
	// requested path. So one symlink anywhere in the repository makes the whole
	// repository unimportable today, and the plan says so rather than offering a
	// candidate the fetch would answer 422 for. A subtree-scoped extraction is
	// the intended fix (tracked as its own product gap); until it lands, this
	// reports today's truth.
	if entry, ok := firstEntry(entries, github.TreeEntry.IsSymlink); ok {
		return nil, invalidTree(fmt.Sprintf(
			"%s in %s at %s is a symbolic link; the GitHub install downloads the whole-repository tarball and refuses every link, "+
				"so this repository cannot be imported until it is replaced with a regular file",
			entry.Path, src.Describe(), commit))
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
		if entry, ok := submoduleUnder(entries, root); ok {
			return nil, incompleteSubmodule(entry.Path, src, commit, candidate(root).Name)
		}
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
	// A gitlink inside a candidate's subtree is not part of the repository
	// tarball — its content lives in another repository — so that candidate would
	// install silently incomplete. A submodule outside every candidate is
	// harmless, which is why this check is per candidate.
	for _, dir := range paths {
		if entry, ok := submoduleUnder(entries, dir); ok {
			return nil, incompleteSubmodule(entry.Path, src, commit, candidate(dir).Name)
		}
	}
	out := make([]SourceCandidate, len(paths))
	for i, dir := range paths {
		out[i] = candidate(dir)
	}
	return out, nil
}

// firstEntry returns the lexicographically first entry matching pred, so a
// refusal names the same path on every run whatever order the tree call used.
func firstEntry(entries []github.TreeEntry, pred func(github.TreeEntry) bool) (github.TreeEntry, bool) {
	var found github.TreeEntry
	ok := false
	for _, entry := range entries {
		if pred(entry) && (!ok || entry.Path < found.Path) {
			found, ok = entry, true
		}
	}
	return found, ok
}

// submoduleUnder reports the first gitlink at or below dir ("." and the empty
// dir both mean the whole tree).
func submoduleUnder(entries []github.TreeEntry, dir string) (github.TreeEntry, bool) {
	return firstEntry(entries, func(entry github.TreeEntry) bool {
		return entry.IsSubmodule() && (dir == "" || entry.Path == dir || strings.HasPrefix(entry.Path, dir+"/"))
	})
}

// incompleteSubmodule is the 422 for a gitlink a candidate's bundle would miss:
// the tarball carries no submodule content, so installing the candidate would
// produce a silently incomplete skill.
func incompleteSubmodule(path string, src Source, commit, candidateName string) *apperror.Error {
	return invalidTree(fmt.Sprintf(
		"%s in %s at %s is a git submodule; its content is not in the repository tarball, "+
			"so skill %q would be installed incomplete — vendor the content or import it from the submodule's own repository",
		path, src.Describe(), commit, candidateName))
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
		// A directory is named by its children (below), so naming the directory
		// entry itself too would report "docs, docs/" for one directory.
		if entry.Type != "blob" {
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
