package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
)

const (
	// acceptSHA asks the API to answer a commit lookup with the bare 40-hex
	// object id instead of the commit document.
	acceptSHA = "application/vnd.github.sha"

	// maxSHABytes bounds the bare-SHA response body. A commit id is 40 bytes;
	// anything materially larger is not that media type.
	maxSHABytes int64 = 256
)

// ResolveRef resolves owner/repo/ref to the 40-hex commit id the ref names.
//
// ref may be a branch, a tag, a fully qualified ref (refs/tags/v1.0.0,
// refs/heads/feat/x) or a commit id. A commit id resolves without a request, so
// a caller that already holds one pays neither a round trip nor a rate-limit
// unit; it is returned in canonical lowercase form, the same form the API
// answers and the same form a stored origin_commit holds, so two resolutions of
// one commit never differ by case.
//
// Errors follow the package convention rather than inventing a taxonomy here: a
// non-2xx response is the package's *HTTPError carrying the status and GitHub's
// own text, so a caller distinguishes an unknown repository or ref (404) from a
// rate limit (403/429) and from every other failure by errors.AsType, never by
// matching a string. The skills layer maps those to the API's own statuses. An
// invalid argument and a malformed upstream body are plain errors, as elsewhere
// in this package.
//
// owner and repo are validated before the ref is inspected, so a commit id as
// the ref short-circuits the request, never the argument checks.
//
// The configured token is attached when there is one — a rate limit is per
// token, and an unauthenticated resolution is bounded to 60 requests/hour/IP.
func (c *Client) ResolveRef(ctx context.Context, owner, repo, ref string) (string, error) {
	if !validRepoSegment(owner) {
		return "", fmt.Errorf("github: owner %q is invalid", owner)
	}
	if !validRepoSegment(repo) {
		return "", fmt.Errorf("github: repository %q is invalid", repo)
	}
	trimmedRef := strings.TrimSpace(ref)
	if trimmedRef == "" {
		return "", errors.New("github: ref is required")
	}
	if isHexSHA(trimmedRef) {
		return strings.ToLower(trimmedRef), nil
	}
	refPath, err := escapeRefPath(trimmedRef)
	if err != nil {
		return "", err
	}

	resp, cancel, err := c.openAccept(ctx, "/repos/"+owner+"/"+repo+"/commits/"+refPath, acceptSHA)
	if err != nil {
		return "", err
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSHABytes+1))
	if err != nil {
		return "", fmt.Errorf("github: read commit response: %w", err)
	}
	if int64(len(body)) > maxSHABytes {
		return "", errors.New("github: commit response exceeds the expected size")
	}
	// The sha media type answers the bare id, so a JSON document here means the
	// request did not negotiate what it asked for, not that the ref is bad.
	sha := strings.TrimSpace(string(body))
	if !validCanonicalSHA(sha) {
		return "", fmt.Errorf("github: commit lookup for ref %q returned a malformed commit id", trimmedRef)
	}
	return sha, nil
}

// HeadCommit returns the commit the repository's default branch points at.
//
// It is one request, not two: the commit list endpoint answers the default
// branch's newest commit, so a source that names no ref costs exactly what a
// source that names one costs (a resolution and a tree read) instead of reading
// repository metadata first. An empty repository answers 409, which surfaces as
// the package's *HTTPError like any other non-2xx response.
func (c *Client) HeadCommit(ctx context.Context, repo string) (string, error) {
	repoPath, err := repoAPIPath(repo)
	if err != nil {
		return "", err
	}
	var commits []struct {
		SHA string `json:"sha"`
	}
	if err := c.getJSON(ctx, repoPath+"/commits?per_page=1", &commits); err != nil {
		return "", err
	}
	if len(commits) == 0 {
		return "", fmt.Errorf("github: repository %s has no commits", repo)
	}
	sha := strings.TrimSpace(commits[0].SHA)
	if !validCanonicalSHA(sha) {
		return "", fmt.Errorf("github: commit list for %s returned a malformed commit id", repo)
	}
	return sha, nil
}

// escapeRefPath validates a ref and returns it as a request path. Validation is
// the guard: validRepoSegment admits only [A-Za-z0-9._-], every one of which
// url.PathEscape leaves alone, so escaping cannot change a segment that passed
// and is kept as defence in depth for the day the character rule is widened.
// It runs per segment rather than over the whole ref so the separators of a
// slash-bearing ref (release/1.x, refs/tags/v1.0.0) stay real path separators
// instead of becoming %2F, which the API does not read as one.
func escapeRefPath(ref string) (string, error) {
	// modelref:allow — this splits a git ref path (release/1.x,
	// refs/tags/v1.0.0) into segments so each can be validated, not a routed
	// model name, so modelref.Parse does not apply.
	segments := strings.Split(ref, "/")
	escaped := make([]string, len(segments))
	for i, segment := range segments {
		if !validRepoSegment(segment) {
			return "", fmt.Errorf("github: ref %q is invalid", ref)
		}
		escaped[i] = url.PathEscape(segment)
	}
	return strings.Join(escaped, "/"), nil
}

// isHexSHA reports whether s is a 40-character hex git object id. Object ids are
// case-insensitive hex in git, so an uppercase id is a commit id too.
func isHexSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// validCanonicalSHA reports whether s is the canonical form of a commit id —
// 40 lowercase hex characters — which is what the API returns and what a stored
// origin_commit holds.
func validCanonicalSHA(s string) bool {
	return isHexSHA(s) && s == strings.ToLower(s)
}
