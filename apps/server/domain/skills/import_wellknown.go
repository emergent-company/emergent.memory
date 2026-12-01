package skills

// The well-known form of an import source: a discovery index served from
// <allowed-host>/.well-known/agent-skills/index.json, with the entry to install
// named in the fragment. import_source.go parses the form and enforces host class
// 2 (the index host is on SKILL_IMPORT_ALLOWED_HOSTS); this file is the fetch.
//
// The index format is the agent-skills discovery index v0.2.0:
//
//	{
//	  "$schema": "https://schemas.agentskills.io/discovery/0.2.0/schema.json",
//	  "skills": [
//	    { "name": "pdf", "description": "…", "type": "skill-md",
//	      "url": "/artifacts/pdf/SKILL.md", "digest": "sha256:<64 lowercase hex>" }
//	  ]
//	}
//
// The id in the source fragment is the entry's `name`; there is no field called
// `id`. `type` is exactly `skill-md` (one SKILL.md file, which task 3.5 stores
// with an empty origin_commit) or `archive` (a .zip/.tar.gz bundle the install
// fetches with pkg/githubfetch.ArchiveFetcher). `url` may be relative and is
// resolved against the index URL. `digest` is carried here and verified by
// VerifyArtifactDigest when the bytes arrive, because the bytes do not exist at
// plan time and fetching them twice would pay the price twice.
//
// Two rules are structural rather than comments:
//
//   - ResolveWellKnown takes no token argument at all. A caller-supplied token is
//     a GitHub credential, and there is no parameter to pass one through, which
//     is the strongest form of "a token SHALL NOT leave the GitHub hosts".
//   - Class 3 — the location an index advertises — is chosen by the index rather
//     than the caller, so it is re-checked against the same allowlist before
//     anything is fetched from it, and an off-allowlist host is refused 422. The
//     redirects of this hop are held to the same bound by
//     outbound.NewAllowlistedClient, which the class-2 archive hop shares: an
//     index may not bounce the import to a host (or a scheme) the operator did
//     not allow.
//
// One unusable entry does not make an index unusable. Each entry is validated on
// its own: a bad digest, an unknown `type` or a missing `url` is recorded and the
// entry skipped, so the rest stays installable, and asking for that id by name
// answers a 422 with its own defect rather than a 404 claiming the index never
// listed it. Duplicate usable names and an index with nothing usable left are
// still refused whole — the first cannot be selected from, the second has
// nothing to select.
//
// The legacy v0.1.0 index ({skills:[{name,description,files:[…]}]}, served from
// /.well-known/skills/index.json) is refused rather than supported: it is a
// different document, and probing a second path after a failed read would mean
// two requests and a fallback ladder for a format this server does not read.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/internal/outbound"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// wellKnownIndexSchema is the only discovery iteration this server reads. The
// value is the document's own $schema, so an index that advertises another
// version is refused by version rather than by a shape guess.
const wellKnownIndexSchema = "https://schemas.agentskills.io/discovery/0.2.0/schema.json"

// The caps below bound one index read. They exist so a hostile (or merely
// broken) index cannot decide how much memory or message this server spends:
// 1 MiB is two orders of magnitude more than a real index of a few hundred
// entries, and 2000 entries is more than any index a person browses.
const (
	// maxWellKnownIndexBytes caps the index body, enforced while streaming.
	maxWellKnownIndexBytes = 1 << 20
	// maxWellKnownEntries caps the number of entries parsed and later named.
	maxWellKnownEntries = 2000
	// wellKnownIndexTimeout bounds the index hop. The index is a small document;
	// the import's remaining budget belongs to the artifact fetch.
	wellKnownIndexTimeout = 20 * time.Second
	// maxNamedIndexIDs caps how many ids an unknown-id refusal names, so one
	// hostile index cannot turn a 404 into a megabyte.
	maxNamedIndexIDs = 20
	// maxIndexEntryURLBytes bounds one advertised location; the body cap already
	// bounds the document, this keeps a single field from becoming the whole of it.
	maxIndexEntryURLBytes = 2048
	// maxIndexEntryNameBytes bounds an entry name. A name is a lookup key and a
	// display label, not a document.
	maxIndexEntryNameBytes = 200
)

// WellKnownArtifactKind is an index entry's `type`: how the advertised location
// is fetched.
type WellKnownArtifactKind string

const (
	// WellKnownSkillMD is one SKILL.md file at the advertised location. It is the
	// only kind with no revision: the install stores the advertised location and
	// an empty origin_commit.
	WellKnownSkillMD WellKnownArtifactKind = "skill-md"
	// WellKnownArchive is a .zip or .tar.gz bundle at the advertised location,
	// fetched by the install path's existing archive fetcher.
	WellKnownArchive WellKnownArtifactKind = "archive"
)

// WellKnownArtifact is the one index entry a source selected, with its
// advertised location resolved to an absolute URL and its host already checked
// against the operator allowlist. Nothing has been fetched from URL.
type WellKnownArtifact struct {
	// Source is the parsed source this artifact came from, so the caller can
	// carry Identity() and Describe() without re-parsing.
	Source Source
	// Name is the entry's name — the id the fragment selected.
	Name string
	// Description is the entry's own description, as the index advertises it. The
	// SKILL.md frontmatter stays authoritative once the bundle is read; this is
	// what a plan can show first.
	Description string
	// Kind is the advertised type.
	Kind WellKnownArtifactKind
	// URL is the advertised location, resolved against the index URL, with the
	// fragment dropped.
	URL string
	// Digest is the advertised `sha256:<64 lowercase hex>` over the bytes URL
	// serves. VerifyArtifactDigest checks it when they arrive.
	Digest string
}

// ResolveWellKnown fetches one well-known discovery index and selects the entry
// the source names.
//
// It takes no token: see the file comment. The index hop is guarded by
// internal/outbound — ValidateURL before the request, and a client whose dial and
// redirect policy are the shared ones — so the injected
// SourceResolverConfig.HTTPClient, which is the GitHub API transport, is
// deliberately not used here.
//
// Classifications:
//
//	400 source_invalid             the source names no entry, or is not a
//	                               well-known source; nothing is fetched
//	404 source_not_found           the index does not list the entry, naming the
//	                               ids it does list
//	422 source_entry_invalid       the index lists the named entry, but that entry
//	                               is not a 0.2.0 entry this server can use; the
//	                               message names the entry's defect
//	422 source_host_not_allowed    the entry advertises a host outside the
//	                               operator allowlist; nothing is fetched from it
//	502 source_upstream_error      the index could not be read: unreachable, a
//	                               non-2xx, a refused redirect, oversized, not
//	                               JSON, the legacy (or another) discovery
//	                               version, duplicate usable names, or an index
//	                               with no entry this server can read at all.
//	                               One unusable entry among usable ones is
//	                               skipped, not fatal.
func (r *SourceResolver) ResolveWellKnown(ctx context.Context, src Source) (WellKnownArtifact, error) {
	if src.Form != FormWellKnown {
		return WellKnownArtifact{}, sourceInvalid(fmt.Sprintf(
			"only a well-known source is resolved against a discovery index; %q is a %s source", src.Raw, src.Form))
	}
	if src.IndexID == "" {
		return WellKnownArtifact{}, sourceInvalid(fmt.Sprintf(
			"a well-known source must name an index entry in the fragment, e.g. %s#pdf; nothing was fetched",
			src.IndexURL))
	}
	// ParseSource already refused this, so reaching it means the caller built a
	// Source by hand; refuse before the request for the same reason parse does.
	if len(r.cfg.Policy.AllowedHosts) == 0 {
		return WellKnownArtifact{}, sourceInvalid(
			"archive and well-known sources are disabled: SKILL_IMPORT_ALLOWED_HOSTS is empty")
	}
	if err := r.validateWellKnownIndexURL(src.IndexURL); err != nil {
		return WellKnownArtifact{}, err
	}

	index, err := r.fetchWellKnownIndex(ctx, src)
	if err != nil {
		return WellKnownArtifact{}, err
	}
	entry, err := selectWellKnownEntry(index, src)
	if err != nil {
		return WellKnownArtifact{}, err
	}
	artifactURL, err := resolveIndexEntryURL(src.IndexURL, entry.URL)
	if err != nil {
		return WellKnownArtifact{}, sourceUpstream(fmt.Sprintf(
			"entry %q in the index at %s %s", entry.Name, src.IndexURL, err.Error()))
	}
	// Class 3: the host is the index's choice, not the caller's, so it gets the
	// same allowlist as class 2 and nothing weaker. This runs before any request,
	// and the install hop re-applies the full outbound guard to the URL it
	// actually fetches.
	if host := strings.ToLower(artifactURL.Hostname()); !outbound.HostAllowed(host, r.cfg.Policy.AllowedHosts) {
		return WellKnownArtifact{}, &apperror.Error{
			HTTPStatus: http.StatusUnprocessableEntity,
			Code:       CodeSourceHostNotAllowed,
			Message: fmt.Sprintf(
				"entry %q in the index at %s advertises host %q, which is not in SKILL_IMPORT_ALLOWED_HOSTS; "+
					"nothing was fetched from it",
				entry.Name, src.IndexURL, host),
			Details: map[string]any{"host": host, "url": artifactURL.String()},
		}
	}

	return WellKnownArtifact{
		Source:      src,
		Name:        entry.Name,
		Description: entry.Description,
		Kind:        WellKnownArtifactKind(entry.Type),
		URL:         artifactURL.String(),
		Digest:      entry.Digest,
	}, nil
}

// validateWellKnownIndexURL re-checks the location this hop is about to fetch.
// ParseSource already refused everything this rejects, so it is defence in depth
// for a hand-built Source: the class-2 decision is re-made here rather than
// trusted, and it costs no request.
func (r *SourceResolver) validateWellKnownIndexURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return sourceInvalid(fmt.Sprintf("%q is not a valid discovery index URL", raw))
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return sourceInvalid(fmt.Sprintf(
			"a discovery index URL must be https, not %q", u.Scheme))
	}
	if u.User != nil {
		return sourceInvalid("a discovery index URL must not contain credentials")
	}
	if host := strings.ToLower(u.Hostname()); !outbound.HostAllowed(host, r.cfg.Policy.AllowedHosts) {
		return sourceInvalid(fmt.Sprintf(
			"source host %q is not in SKILL_IMPORT_ALLOWED_HOSTS", host))
	}
	return nil
}

// wellKnownIndex is the document as this server reads it. Unknown fields are
// accepted on purpose (forward compatibility); a missing `skills` key is not.
type wellKnownIndex struct {
	// Schema is the document's $schema. Empty is tolerated when the entries are
	// already in the 0.2.0 shape, because $schema is advisory metadata; a value
	// that names another discovery version is refused by name.
	Schema string `json:"$schema"`
	// Skills is a pointer so "absent" and "an empty array" stay distinguishable:
	// an index with no `skills` key is not an index, while one with an empty
	// array is an index that lists nothing. After parsing it holds only the
	// entries this server can use (see skipped).
	Skills *[]wellKnownEntry `json:"skills"`
	// Skipped is what parseWellKnownIndex refused, entry by entry. It is not
	// decoded: it records why an id the caller asks for might be listed and
	// still unusable, so that answer names the defect instead of claiming the
	// index never carried the id.
	skipped []skippedIndexEntry
}

// skippedIndexEntry is one entry parseWellKnownIndex refused: its position in
// the document, the name it advertised (empty when that is the defect), and the
// reason. Skipping keeps the rest of the index installable — one typo in a
// third-party index must not make every other entry a 502 — while an id that
// names a skipped entry still gets a specific answer.
type skippedIndexEntry struct {
	index  int
	name   string
	reason error
}

// wellKnownEntry is one index entry.
type wellKnownEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Type        string `json:"type"`
	URL         string `json:"url"`
	Digest      string `json:"digest"`
	// Files is the v0.1.0 entry's file list. It is decoded only so a legacy
	// document can be refused by name instead of reported as a malformed 0.2.0
	// one; nothing reads it.
	Files json.RawMessage `json:"files"`
}

// fetchWellKnownIndex performs the one request the well-known form costs and
// decodes the bounded, validated document.
func (r *SourceResolver) fetchWellKnownIndex(ctx context.Context, src Source) (wellKnownIndex, error) {
	ctx, cancel := context.WithTimeout(ctx, wellKnownIndexTimeout)
	defer cancel()

	// The pre-flight half of the shared guard. The index host was on the
	// allowlist at parse, so a refusal here is an address-level one (an
	// allowlisted name resolving into blocked space, or a literal blocked IP a
	// permissive allowlist entry named): the caller's URL, with no request made.
	if err := outbound.ValidateURL(ctx, src.IndexURL, r.cfg.Policy); err != nil {
		return wellKnownIndex{}, sourceInvalid(fmt.Sprintf(
			"the index URL %s cannot be fetched: %v", src.IndexURL, err))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.IndexURL, nil)
	if err != nil {
		return wellKnownIndex{}, sourceInvalid(fmt.Sprintf("the index URL %s is not a valid request URL", src.IndexURL))
	}
	req.Header.Set("Accept", "application/json")
	// No Authorization header, ever: this method holds no credential to send.

	client := r.wellKnownClient(src.IndexURL)
	resp, err := client.Do(req)
	if err != nil {
		// A refused redirect arrives here as the redirect policy's error, which
		// names the address it refused — the body was never read.
		return wellKnownIndex{}, &apperror.Error{
			HTTPStatus: http.StatusBadGateway,
			Code:       CodeSourceUpstream,
			Message: fmt.Sprintf("could not read the discovery index at %s: %v",
				src.IndexURL, outboundReason(err)),
			Internal: err,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return wellKnownIndex{}, sourceUpstream(fmt.Sprintf(
			"the discovery index at %s answered %d", src.IndexURL, resp.StatusCode))
	}
	if resp.ContentLength > maxWellKnownIndexBytes {
		return wellKnownIndex{}, sourceUpstream(fmt.Sprintf(
			"the discovery index at %s declares %d bytes, over this server's %d-byte limit",
			src.IndexURL, resp.ContentLength, maxWellKnownIndexBytes))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxWellKnownIndexBytes+1))
	if err != nil {
		return wellKnownIndex{}, &apperror.Error{
			HTTPStatus: http.StatusBadGateway,
			Code:       CodeSourceUpstream,
			Message:    fmt.Sprintf("could not read the discovery index at %s", src.IndexURL),
			Internal:   err,
		}
	}
	if len(body) > maxWellKnownIndexBytes {
		return wellKnownIndex{}, sourceUpstream(fmt.Sprintf(
			"the discovery index at %s is larger than this server's %d-byte limit",
			src.IndexURL, maxWellKnownIndexBytes))
	}

	return parseWellKnownIndex(body, src.IndexURL)
}

// wellKnownClient builds the guarded client for the index hop. Production has no
// IndexTransport, so this is outbound's default transport exactly; a test
// supplies one so its httptest TLS certificate is trusted while the same guard
// still wraps the dialer and owns the redirect policy. The allowlist condition
// on a redirect comes from outbound.NewAllowlistedClient — the same helper the
// archive hop uses — because an index that could bounce the importer to any
// public host over http would be weaker than the class-2 archive hop it is
// supposed to match. It is never the GitHub hop's client.
func (r *SourceResolver) wellKnownClient(rawURL string) *http.Client {
	return outbound.NewAllowlistedClient(rawURL, r.cfg.Policy, r.cfg.IndexTransport, wellKnownIndexTimeout)
}

// parseWellKnownIndex decodes and validates one index document. A refusal of the
// document itself is a 502 — it is the upstream's, not the caller's — but a
// single unusable entry is not a refusal of the document: it is recorded and
// skipped, so one typo in a third-party index does not make every other entry
// uninstallable. Only an index with nothing usable left is a 502.
func parseWellKnownIndex(body []byte, indexURL string) (wellKnownIndex, error) {
	var index wellKnownIndex
	if err := json.Unmarshal(body, &index); err != nil {
		return wellKnownIndex{}, sourceUpstream(fmt.Sprintf(
			"the discovery index at %s is not a JSON document this server can read (%v); "+
				"this server reads the agent-skills discovery index 0.2.0, whose $schema is %s",
			indexURL, err, wellKnownIndexSchema))
	}
	if schema := strings.TrimSpace(index.Schema); schema != "" && schema != wellKnownIndexSchema {
		return wellKnownIndex{}, unsupportedIndexVersion(indexURL, schema)
	}
	if index.Skills == nil {
		return wellKnownIndex{}, sourceUpstream(fmt.Sprintf(
			"the discovery index at %s has no \"skills\" array; this server reads the agent-skills discovery index 0.2.0 "+
				"($schema %s)", indexURL, wellKnownIndexSchema))
	}
	entries := *index.Skills
	// The legacy v0.1.0 document carries `files` per entry instead of
	// `type`/`url`/`digest`, sometimes without a $schema at all.
	if index.Schema == "" && looksLikeLegacyIndex(entries) {
		return wellKnownIndex{}, unsupportedIndexVersion(indexURL, "https://schemas.agentskills.io/discovery/0.1.0/schema.json")
	}
	if len(entries) > maxWellKnownEntries {
		return wellKnownIndex{}, sourceUpstream(fmt.Sprintf(
			"the discovery index at %s lists %d entries, over this server's %d-entry limit",
			indexURL, len(entries), maxWellKnownEntries))
	}

	seen := make(map[string]struct{}, len(entries))
	valid := make([]wellKnownEntry, 0, len(entries))
	skipped := make([]skippedIndexEntry, 0)
	for i, entry := range entries {
		if err := validateIndexEntry(entry); err != nil {
			// One unusable entry does not make the whole index unusable. It is
			// recorded and skipped: the other entries stay selectable, and a
			// caller that asks for this id by name gets its own reason
			// (invalidIndexEntry) rather than a 404 saying the index never
			// listed it.
			skipped = append(skipped, skippedIndexEntry{index: i, name: entry.Name, reason: err})
			continue
		}
		if _, dup := seen[entry.Name]; dup {
			// An index with two usable entries of one name cannot be selected
			// from deterministically, so the whole index is refused rather than
			// one of them being picked silently. Duplicates are judged among the
			// usable entries only: a skipped entry is never selected at all.
			return wellKnownIndex{}, sourceUpstream(fmt.Sprintf(
				"the discovery index at %s lists entry %q more than once, so the id is ambiguous",
				indexURL, entry.Name))
		}
		seen[entry.Name] = struct{}{}
		valid = append(valid, entry)
	}
	if len(entries) > 0 && len(valid) == 0 {
		// Every entry is unusable, so the index offers nothing to select. That
		// is the index's own defect, not a missing id: an index that merely
		// lists nothing keeps the 404 below.
		return wellKnownIndex{}, sourceUpstream(fmt.Sprintf(
			"the discovery index at %s lists %d entries and none of them is a 0.2.0 entry this server can read: %s",
			indexURL, len(entries), skippedReasons(skipped)))
	}
	index.Skills = &valid
	index.skipped = skipped
	return index, nil
}

// skippedReasons renders why entries were skipped, bounded by the same cap that
// bounds a 404's id list: an index cannot turn a refusal into a copy of itself.
// Each reason names the entry's position (and name, when it has one) so an
// operator can find the offending entry in the document.
func skippedReasons(skipped []skippedIndexEntry) string {
	named := min(len(skipped), maxNamedIndexIDs)
	parts := make([]string, 0, named)
	for _, s := range skipped[:named] {
		label := fmt.Sprintf("entry %d", s.index)
		if s.name != "" {
			label = fmt.Sprintf("entry %d (%q)", s.index, s.name)
		}
		parts = append(parts, fmt.Sprintf("%s is unusable: %v", label, s.reason))
	}
	reasons := strings.Join(parts, "; ")
	if len(skipped) > named {
		reasons += fmt.Sprintf("; and %d more (%d in total)", len(skipped)-named, len(skipped))
	}
	return reasons
}

// looksLikeLegacyIndex reports whether the documented entries are the v0.1.0
// shape: a `files` list and no advertised location.
func looksLikeLegacyIndex(entries []wellKnownEntry) bool {
	for _, entry := range entries {
		if len(entry.Files) > 0 && entry.URL == "" {
			return true
		}
	}
	return false
}

// unsupportedIndexVersion is the refusal for an index this server does not read.
// It names the version the index advertises and the one this server reads, and
// it is a 502 because the index — not the caller's source string — is what
// cannot be served.
func unsupportedIndexVersion(indexURL, schema string) *apperror.Error {
	if strings.Contains(schema, "/discovery/0.1") {
		return sourceUpstream(fmt.Sprintf(
			"the discovery index at %s is the legacy 0.1.0 format, whose entries advertise a `files` list; "+
				"this server reads only the 0.2.0 index ($schema %s)", indexURL, wellKnownIndexSchema))
	}
	return sourceUpstream(fmt.Sprintf(
		"the discovery index at %s advertises discovery version %q; this server reads only 0.2.0 ($schema %s)",
		indexURL, schema, wellKnownIndexSchema))
}

// validateIndexEntry checks one entry's shape. The values are carried to the
// caller as advertised; only their form is checked here.
func validateIndexEntry(entry wellKnownEntry) error {
	switch {
	case entry.Name == "":
		return errors.New("it has no name")
	case len(entry.Name) > maxIndexEntryNameBytes:
		return fmt.Errorf("its name is longer than %d bytes", maxIndexEntryNameBytes)
	case strings.ContainsAny(entry.Name, "\x00\n\r\t "):
		return fmt.Errorf("its name %q contains whitespace or a control character", entry.Name)
	}
	switch WellKnownArtifactKind(entry.Type) {
	case WellKnownSkillMD, WellKnownArchive:
	case "":
		return fmt.Errorf("entry %q has no type (want %q or %q)", entry.Name, WellKnownSkillMD, WellKnownArchive)
	default:
		return fmt.Errorf("entry %q has type %q (want %q or %q)", entry.Name, entry.Type, WellKnownSkillMD, WellKnownArchive)
	}
	switch {
	case entry.URL == "":
		return fmt.Errorf("entry %q has no url", entry.Name)
	case len(entry.URL) > maxIndexEntryURLBytes:
		return fmt.Errorf("entry %q has a url longer than %d bytes", entry.Name, maxIndexEntryURLBytes)
	}
	if err := validateArtifactDigest(entry.Digest); err != nil {
		return fmt.Errorf("entry %q has a malformed digest: %v", entry.Name, err)
	}
	return nil
}

// validateArtifactDigest checks the advertised digest is the only form
// VerifyArtifactDigest can check: sha256: followed by 64 lowercase hex.
func validateArtifactDigest(digest string) error {
	const prefix = "sha256:"
	if !strings.HasPrefix(digest, prefix) {
		return errors.New("it must be written sha256:<64 lowercase hex>")
	}
	sum := digest[len(prefix):]
	if len(sum) != 64 {
		return fmt.Errorf("%d hex digits after %q, want 64", len(sum), prefix)
	}
	for i := 0; i < len(sum); i++ {
		c := sum[i]
		if ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') {
			continue
		}
		return errors.New("it must be written sha256:<64 lowercase hex>")
	}
	return nil
}

// selectWellKnownEntry returns the entry whose name is the source's id. An id
// the index does not list is a 404 that names the ids it does list, because the
// caller's next move is to pick one. An id the index does list but this server
// cannot use is a 422 carrying that entry's own defect: the id is not missing,
// so a 404 would be wrong and would hide the fix.
func selectWellKnownEntry(index wellKnownIndex, src Source) (wellKnownEntry, error) {
	entries := *index.Skills
	for _, entry := range entries {
		if entry.Name == src.IndexID {
			return entry, nil
		}
	}
	for _, skip := range index.skipped {
		if skip.name != "" && skip.name == src.IndexID {
			return wellKnownEntry{}, invalidIndexEntry(src, skip)
		}
	}
	names := make([]string, 0, min(len(entries), maxNamedIndexIDs))
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	sort.Strings(names)
	return wellKnownEntry{}, unknownIndexEntry(src, names, len(index.skipped))
}

// invalidIndexEntry is the 422 for an id the index lists but this server cannot
// use. It names the id and the entry's specific defect — a bad digest, an
// unknown type, a missing url — so the caller can report it to the index's
// owner instead of hunting for a typo in their own source string.
func invalidIndexEntry(src Source, skip skippedIndexEntry) *apperror.Error {
	return &apperror.Error{
		HTTPStatus: http.StatusUnprocessableEntity,
		Code:       CodeSourceEntryInvalid,
		Message: fmt.Sprintf(
			"the discovery index at %s lists entry %q, but that entry is not one this server can read: %v",
			src.IndexURL, src.IndexID, skip.reason),
		Details: map[string]any{"id": src.IndexID},
	}
}

// unknownIndexEntry is the 404 for an id the index does not carry. It names at
// most maxNamedIndexIDs ids and says how many there are in total, so the message
// stays bounded whatever the index holds. Entries that were skipped are counted,
// not named — asking for one by id names it (invalidIndexEntry) — so the caller
// can tell "not listed" from "listed but unusable".
func unknownIndexEntry(src Source, names []string, skipped int) *apperror.Error {
	message := fmt.Sprintf("the discovery index at %s has no entry %q", src.IndexURL, src.IndexID)
	switch {
	case len(names) == 0:
		message += "; it lists no entries this server can read"
	case len(names) > maxNamedIndexIDs:
		message += "; it lists: " + strings.Join(names[:maxNamedIndexIDs], ", ") +
			fmt.Sprintf(" … and %d more (%d in total)", len(names)-maxNamedIndexIDs, len(names))
	default:
		message += "; it lists: " + strings.Join(names, ", ")
	}
	if skipped > 0 {
		message += fmt.Sprintf("; %d entries were skipped as unreadable", skipped)
	}
	return apperror.New(http.StatusNotFound, CodeSourceNotFound, message)
}

// resolveIndexEntryURL resolves an entry's advertised location against the index
// URL and requires the result to be an https URL with no credentials. A relative
// url (the reference implementation serves "/artifact") stays on the index host,
// which is what makes it acceptable without naming a host of its own.
func resolveIndexEntryURL(indexURL, advertised string) (*url.URL, error) {
	base, err := url.Parse(indexURL)
	if err != nil || base.Host == "" {
		return nil, errors.New("cannot be resolved against an unparseable index URL")
	}
	ref, err := url.Parse(advertised)
	if err != nil {
		return nil, fmt.Errorf("advertises %q, which is not a URL", advertised)
	}
	resolved := base.ResolveReference(ref)
	if !strings.EqualFold(resolved.Scheme, "https") {
		return nil, fmt.Errorf("advertises %q, which is not an https URL", advertised)
	}
	if resolved.User != nil {
		return nil, fmt.Errorf("advertises %q, which contains credentials", advertised)
	}
	resolved.Fragment = ""
	return resolved, nil
}

// outboundReason renders a transport or redirect refusal for a message. The
// shared guard wraps its refusals ("redirect blocked: …"), and the caller needs
// the underlying sentence rather than Go's url.Error prefix.
func outboundReason(err error) string {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err.Error()
	}
	return err.Error()
}

// ErrDigestMismatch marks bytes that do not hash to the digest the index
// advertised. VerifyArtifactDigest returns it wrapped in a 422 so the install
// path can tell a corrupt download from an index that is simply wrong.
var ErrDigestMismatch = errors.New("artifact digest does not match the index")

// VerifyArtifactDigest checks a fetched artifact against the digest its index
// entry advertised. It streams: the body is hashed as it is read, so a 200 MiB
// archive is never buffered and never read twice. Task 3.3/3.5 call it when the
// bytes arrive — the bytes do not exist at plan time, and fetching them for the
// plan would pay for the download twice.
//
// A mismatch is a 422 (source_digest_mismatch) carrying ErrDigestMismatch: the
// location resolved and answered, but what it served is not what was advertised.
// A digest that cannot be parsed is a 502 — it is an index defect that parse
// already refuses, so reaching it means the caller built the value by hand.
func VerifyArtifactDigest(digest string, r io.Reader) error {
	advertised, err := advertisedDigestValue(digest)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return &apperror.Error{
			HTTPStatus: http.StatusBadGateway,
			Code:       CodeSourceUpstream,
			Message:    "could not read the artifact to verify its digest",
			Internal:   err,
		}
	}
	return verifyDigestSum(advertised, h.Sum(nil))
}

// advertisedDigestValue parses the advertised digest and returns the 64 hex
// digits a computed sum must equal. A malformed value is a 502 — an index defect
// that parse already refuses, so reaching it means a caller built the value by
// hand. It is the parsing half of VerifyArtifactDigest, split out for the caller
// that hashes bytes as it writes them (an archive streams to a temporary file)
// and so can never hand the whole body to an io.Reader.
func advertisedDigestValue(digest string) (string, error) {
	if err := validateArtifactDigest(digest); err != nil {
		return "", sourceUpstream(fmt.Sprintf(
			"cannot verify the artifact against the advertised digest: %v", err))
	}
	return digest[len("sha256:"):], nil
}

// verifyDigestSum is the comparison half of VerifyArtifactDigest, over a sum the
// caller already computed. advertised is the value advertisedDigestValue
// returned, so the format has been checked once and this cannot panic on a
// short string.
func verifyDigestSum(advertised string, sum []byte) error {
	got := hex.EncodeToString(sum)
	if got != advertised {
		return &apperror.Error{
			HTTPStatus: http.StatusUnprocessableEntity,
			Code:       CodeSourceDigestMismatch,
			Message: fmt.Sprintf(
				"the artifact does not match the digest its index advertised (advertised sha256:%s, received sha256:%s); "+
					"the file changed after the index was read, or the index is wrong",
				advertised, got),
			Internal: ErrDigestMismatch,
		}
	}
	return nil
}
