package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
)

// --- Install a skill from a source (web UI) ---
//
// The flow is two requests and one writer:
//
//	POST /skills/install          plan it  — memory resolves, fetches, writes nothing
//	POST /skills/install/confirm  install  — the only call that writes
//
// The plan is a POST rather than a GET for one reason: it carries a GitHub
// token, and a GET would put that token in the URL, the access log and the
// Referer. It writes nothing, so it is not a mutation and does not take the PRG
// contract; the confirm does, and answers post → redirect → flagged GET.
//
// The plan reaches the confirm through the review form's hidden fields — the
// source and the commit memory reported, both of which the person already sees
// on screen — while the token rides a short-lived signed, HttpOnly cookie. The
// token is therefore in no markup and in no URL, which also means an error
// redirect (?err=) can never leak it.

// skillImportReviewRegionID is both the review region's element id and the
// HX-Target the plan request answers to (see targetsResultsRegion), so the page
// and the fragment cannot disagree about which element a plan replaces.
const skillImportReviewRegionID = "skill-import-review"

const (
	// skillImportTokenCookieName carries a GitHub token from the plan to the
	// confirm. It is signed with SessionSecret, HttpOnly and short-lived: the
	// token is never rendered, stored in the URL, or logged.
	skillImportTokenCookieName = "memory_skill_import"
	// skillImportTokenTTL bounds how long a review may sit before the held
	// token is gone and the confirm has to be given it again.
	skillImportTokenTTL = 15 * time.Minute
)

// skillImportReason is a person-facing sentence carried as an error. It is not
// an errors.New literal because these are copy: they are capitalised and end
// with a full stop, which is right for a sentence rendered in an alert and
// wrong for a Go error string (staticcheck ST1005). The carrier is the type, so
// the copy does not have to be abbreviated to please the linter.
type skillImportReason string

func (r skillImportReason) Error() string { return string(r) }

// Source machine codes this surface has its own copy for. The server's message
// is already actionable, but a code is the stable thing to branch on — the
// message text is not a contract — and these are the refusals a person can act
// on by editing the source string or the operator's allowlist.
var skillImportErrorCopy = map[string]string{
	"source_invalid":          "That is not a source this install accepts. Use github:owner/repo[@ref][#path], a GitHub tree URL, or an HTTPS .zip or .tar.gz URL on an allowed host.",
	"source_not_found":        "The source was not found. For a private repository, add a GitHub token — GitHub reports a private repository and a missing one the same way.",
	"source_no_skill":         "The source holds no SKILL.md, so there is no skill to install.",
	"source_invalid_tree":     "The source's tree is not a skill layout this install accepts. Check the path, or point at the directory that holds the SKILL.md.",
	"source_host_not_allowed": "That host is not allowed to serve skill archives. An operator has to add it to SKILL_IMPORT_ALLOWED_HOSTS before this source can be installed.",
	"source_entry_invalid":    "The discovery index entry is unusable — the location it advertises cannot be fetched.",
	"source_digest_mismatch":  "The downloaded archive did not match the digest the index advertised, so nothing was installed.",
	"source_upstream_error":   "The source's host failed to answer. Nothing was installed — try again.",
}

// skillImportErrorMessage resolves the one sentence a person can act on for a
// refused plan or install.
//
// A source refusal gets this surface's copy (stable per code). Any other 4xx
// is echoed from memory, because those messages name the offending value — the
// 409 that says which commit the ref moved to is the case that matters. A 5xx
// or a transport failure goes through userFacingMemoryError so an internal
// address never reaches the page.
func skillImportErrorMessage(err error) string {
	var he *memoryHTTPError
	if errors.As(err, &he) {
		if msg, ok := skillImportErrorCopy[he.Code]; ok {
			return msg
		}
		if he.Status < http.StatusInternalServerError && he.Message != "" {
			return he.Message
		}
	}
	return userFacingMemoryError(err)
}

// composeSkillImportSource folds the optional ref field into the source string,
// because memory's contract is one source string with the ref inside it.
//
// Two spellings leave a slot for it: the github:owner/repo[@ref][#path]
// shorthand's @ref, and a bare https://github.com/owner/repo URL's
// /tree/<ref>. Nothing else does — a tree URL that already carries /tree/<ref>
// names its ref, and an archive or index URL has no revision at all — so a
// source that already names a ref wins; the field is a fallback, never an
// override.
//
// A ref that is not one path segment (a release branch, say) cannot go in a
// tree URL: memory splits that path into ref then path, so the ref would end at
// its first slash. Those fold into the shorthand instead, which carries the
// whole ref.
func composeSkillImportSource(source, ref string) string {
	source = strings.TrimSpace(source)
	ref = strings.TrimSpace(ref)
	if source == "" || ref == "" {
		return source
	}
	if owner, repo, ok := bareGitHubRepo(source); ok {
		if !strings.Contains(ref, "/") {
			return "https://github.com/" + owner + "/" + repo + "/tree/" + url.PathEscape(ref)
		}
		return "github:" + owner + "/" + repo + "@" + ref
	}
	body, pathPart, hasPath := source, "", false
	if before, after, ok := strings.Cut(source, "#"); ok {
		body, pathPart, hasPath = before, after, true
	}
	prefix := ""
	if rest, ok := strings.CutPrefix(body, "github:"); ok {
		prefix, body = "github:", rest
	}
	// A source that names its own ref wins, and an archive or index URL has no
	// revision at all.
	if strings.Contains(body, "@") || strings.Contains(body, "://") {
		return source
	}
	out := prefix + body + "@" + ref
	if hasPath {
		out += "#" + pathPart
	}
	return out
}

// skillImportRefAfterPlan is the ref field's value once a plan request has run.
//
// A ref that reached a plan was folded into the source by
// composeSkillImportSource, so the source now names it — and compose never lets
// the field override a source that already names a ref. Re-rendering the typed
// ref beside that source would hand the person a field whose next edit is
// silently ignored (the field exists to name a ref the source does not), so it
// re-renders empty: the source field is what now edits the ref. The typed value
// survives only when there was no source to fold it into, so an empty submit
// does not throw away what was typed.
func skillImportRefAfterPlan(source, ref string) string {
	if strings.TrimSpace(source) == "" {
		return strings.TrimSpace(ref)
	}
	return ""
}

// bareGitHubRepo reports whether source is the GitHub tree form naming only
// owner/repo — the one URL shape that leaves the ref unset, and so the one the
// ref field can fill. The test mirrors memory's parseSourceURL: https, the
// github.com host (no port), no credentials, no query or fragment, and exactly
// two non-empty path segments.
func bareGitHubRepo(source string) (owner, repo string, ok bool) {
	u, err := url.Parse(source)
	if err != nil || !strings.EqualFold(u.Scheme, "https") ||
		!strings.EqualFold(u.Host, "github.com") || u.User != nil {
		return "", "", false
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// --- held token ---

// skillImportSubject is the account a held token is bound to. The auth
// middleware puts the signed-in session's claims in the request context; a
// request that reached the handler without it still carries the same signed
// session cookie, so that is verified instead. "" means there is no account,
// and a token is then not parked at all: a credential nobody is bound to could
// be picked up by whoever loads the page next.
func (s *Server) skillImportSubject(c echo.Context) string {
	if sc, ok := sessionContextFrom(c.Request().Context()); ok && sc.Sub != "" {
		return sc.Sub
	}
	if sc, err := s.currentSession(c); err == nil {
		return sc.Sub
	}
	return ""
}

// skillImportToken returns the token a review is holding, or "" when there is
// none, when it does not verify, or when it was signed for another account.
//
// The value is the account subject plus the token, HMAC'd with SessionSecret.
// Binding the subject is what stops user A's GitHub token from being used by
// user B's plan on a shared browser profile: the signature alone proves the
// cookie is ours, not whose it is.
func (s *Server) skillImportToken(c echo.Context) string {
	if s.cfg.SessionSecret == "" {
		return ""
	}
	ck, err := c.Cookie(skillImportTokenCookieName)
	if err != nil || ck.Value == "" {
		return ""
	}
	payload, err := verifyCookieValue(s.cfg.SessionSecret, ck.Value)
	if err != nil {
		return ""
	}
	boundSubject, token, ok := strings.Cut(string(payload), "\x00")
	if !ok || token == "" || boundSubject != s.skillImportSubject(c) {
		// Signed for another account (or for none, when this request has one):
		// treat it as absent and drop it, so a stale credential cannot be reused
		// by the next person.
		s.clearSkillImportToken(c)
		return ""
	}
	return token
}

// setSkillImportToken parks a token for the confirm step. The cookie is signed
// (not encrypted), which is the same carrier the session cookie already uses
// for a refresh token: it is unreadable from page scripts (HttpOnly), bound to
// this browser and this account, and short-lived. With no SessionSecret (an
// API-key deployment with no browser session) there is nothing to sign with, so
// no cookie is set and the confirm simply carries no token.
//
// The bound subject is the request's, and is empty in an API-key deployment —
// where there is no per-user identity to cross, so an empty binding is the
// correct one rather than a way round the check.
func (s *Server) setSkillImportToken(c echo.Context, token string) {
	if token == "" || s.cfg.SessionSecret == "" {
		return
	}
	subject := s.skillImportSubject(c)
	writeSessionCookieHeader(c, &http.Cookie{
		Name:  skillImportTokenCookieName,
		Value: signCookieValue(s.cfg.SessionSecret, []byte(subject+"\x00"+token)),
		// Path "/" rather than "/skills/install": the app may be mounted under a
		// project or org scope base, and a cookie path the browser does not
		// match would silently drop the token at the confirm.
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cookieSecure(c),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(skillImportTokenTTL.Seconds()),
	})
}

// clearSkillImportToken drops the held token once a review is finished, so a
// credential does not outlive the install it was given for.
func (s *Server) clearSkillImportToken(c echo.Context) {
	writeSessionCookieHeader(c, &http.Cookie{
		Name:     skillImportTokenCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cookieSecure(c),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(1, 0),
	})
}

// --- handlers ---

// uiInstallSkill renders the install page. ?source= (and ?ref=) pre-fill the
// form, which is the deep link a document or a colleague can share; ?err=
// surfaces the reason a confirm failed.
func (s *Server) uiInstallSkill(c echo.Context) error {
	d := skillInstallPageData{
		Source:    strings.TrimSpace(c.QueryParam("source")),
		Ref:       strings.TrimSpace(c.QueryParam("ref")),
		HeldToken: s.skillImportToken(c) != "",
		FlashErr:  flashError(c),
	}
	return s.page(c, pageTitle("Install skill"), SkillInstallPage(d))
}

// uiPlanSkillImport resolves a source and renders what an install would do. It
// writes nothing, so its refusal is not a redirect: the reason renders in the
// review region, next to the form the person edits to fix it.
//
// The request answers a region when htmx asks for one and a whole page
// otherwise, so the same form works without JavaScript
// (ui-rule-htmx-fragment-scope).
func (s *Server) uiPlanSkillImport(c echo.Context) error {
	ctx := c.Request().Context()
	source := strings.TrimSpace(c.FormValue("source"))
	ref := strings.TrimSpace(c.FormValue("ref"))
	token := strings.TrimSpace(c.FormValue("token"))
	if token == "" {
		token = s.skillImportToken(c)
	}
	composed := composeSkillImportSource(source, ref)
	d := skillInstallPageData{
		Source: composed,
		Ref:    skillImportRefAfterPlan(source, ref),
	}
	switch source {
	case "":
		d.PlanErr = skillImportReason("Enter a source: github:owner/repo[@ref][#path], a GitHub tree URL, or an HTTPS archive URL on an allowed host.")
	default:
		plan, err := s.memory.PlanSkillImport(ctx, SkillImportRequest{Source: composed, Token: token})
		if err != nil {
			// A refusal is a normal outcome here (a bad source, a moved ref, a
			// private repo without a token), and memory.go already logs and
			// reports the transport/5xx failures that are real defects — so the
			// reason goes to the person, not to Sentry.
			d.PlanErr = errors.New(skillImportErrorMessage(err))
			break
		}
		d.Plan = plan
		// Park the token only once the plan was accepted. Setting the cookie
		// before the attempt would let a page that keeps submitting a refused
		// plan (a scripted one, or a person retrying a bad source) refresh a
		// 15-minute TTL indefinitely, keeping a credential alive past the point
		// the user walked away from the review.
		if token != "" {
			s.setSkillImportToken(c, token)
			d.HeldToken = true
		}
	}
	if !d.HeldToken {
		d.HeldToken = s.skillImportToken(c) != ""
	}
	if targetsResultsRegion(c.Request(), skillImportReviewRegionID) {
		renderPartial(c.Response().Writer, c.Request(), skillImportReviewRegion(d))
		return nil
	}
	return s.page(c, pageTitle("Install skill"), SkillInstallPage(d))
}

// uiInstallSkillConfirm installs the reviewed plan and redirects to the result
// (PRG). The commit the plan reported goes back with the request, so a ref that
// moved in between is refused 409 by memory rather than installing content
// nobody reviewed; that refusal, like every other, redirects to the page it
// came from with the reason as ?err=.
//
// The select list names exactly the candidates that were reviewed: a source
// that grew another skill between the plan and the confirm must not install
// something the person never saw.
func (s *Server) uiInstallSkillConfirm(c echo.Context) error {
	ctx := c.Request().Context()
	if err := c.Request().ParseForm(); err != nil {
		return redirectWithError(c, "/skills/install", err)
	}
	source := strings.TrimSpace(c.FormValue("source"))
	commit := strings.TrimSpace(c.FormValue("commit"))
	if source == "" {
		return redirectWithError(c, "/skills/install", skillImportReason("Choose a source to install."))
	}
	selectNames := c.Request().PostForm["select"]
	token := s.skillImportToken(c)
	res, err := s.memory.InstallSkillSource(ctx, SkillImportRequest{
		Source: source,
		Commit: commit,
		Select: selectNames,
		Token:  token,
	})
	if err != nil {
		// The token stays held: the person is sent back to the review to fix the
		// source, and re-planning a private repository needs it again.
		return redirectWithError(c, "/skills/install?source="+url.QueryEscape(source), errors.New(skillImportErrorMessage(err)))
	}
	s.clearSkillImportToken(c)
	if len(res.Installed) == 1 {
		redirectAfterMutation(c, "/skills/"+url.PathEscape(res.Installed[0].ID)+"?installed=1")
		return nil
	}
	redirectAfterMutation(c, "/skills?installed=1")
	return nil
}

// --- labels ---

// skillImportSourceLabel names the source form the plan resolved.
func skillImportSourceLabel(kind string) string {
	switch kind {
	case "github":
		return "GitHub"
	case "archive":
		return "Archive"
	case "well-known":
		return "Well-known index"
	case "":
		return "Source"
	default:
		return kind
	}
}

// skillImportCommitLabel renders the resolved commit, or says why there is
// none: an archive and a raw file have no revision identity.
func skillImportCommitLabel(commit string) string {
	if commit == "" {
		return "None — this source form has no commit (an archive or a raw file)."
	}
	return commit
}

// skillImportMetadataLicense renders a stored licence, never inventing one.
func skillImportMetadataLicense(license string) string {
	if strings.TrimSpace(license) == "" {
		return "Unknown — the source declared none."
	}
	return license
}

// skillImportLicenseLabel lists the licences the plan's candidates declare, so
// the review states them before anything is installed.
func skillImportLicenseLabel(plan *SkillImportPlan) string {
	seen := make([]string, 0, len(plan.Candidates))
	have := map[string]struct{}{}
	for _, cand := range plan.Candidates {
		lic := strings.TrimSpace(cand.License)
		if lic == "" {
			continue
		}
		if _, ok := have[lic]; ok {
			continue
		}
		have[lic] = struct{}{}
		seen = append(seen, lic)
	}
	if len(seen) == 0 {
		return "Unknown — the source declared none."
	}
	return strings.Join(seen, ", ")
}

// skillImportScopeLabel names the tier the install targets, and says when the
// scope was derived rather than chosen — a person should know an install landed
// in their whole organisation.
func skillImportScopeLabel(scope SkillImportScope) string {
	kind := scope.Kind
	if kind == "" {
		return "installs into the default scope"
	}
	switch {
	case scope.Derived:
		return "installs into this project's " + kind
	case scope.ID != "":
		return "installs into " + kind + " " + scope.ID
	default:
		return "installs into " + kind
	}
}

// skillImportBundleSummary is the file count and total size as one badge.
func skillImportBundleSummary(c SkillImportCandidate) string {
	count := c.FileCount
	if count == 0 {
		count = len(c.Files)
	}
	if count == 1 {
		return "1 file · " + formatFileSize(c.TotalBytes)
	}
	return fmt.Sprintf("%d files · %s", count, formatFileSize(c.TotalBytes))
}

// skillImportFileMode renders a stored mode the way git does, so 0755 reads as
// executable and 0644 does not.
func skillImportFileMode(mode int) string {
	return fmt.Sprintf("%04o", mode)
}

// skillImportHasConflict reports whether any candidate would be refused on
// confirm. A plan with one conflict is refused as a whole, so nothing on it is
// installed and the install control is withheld.
func skillImportHasConflict(plan *SkillImportPlan) bool {
	for _, cand := range plan.Candidates {
		if cand.Conflict {
			return true
		}
	}
	return false
}

// skillImportConflictNames names the candidates whose skill name the target
// scope already holds from another source.
func skillImportConflictNames(plan *SkillImportPlan) []string {
	names := make([]string, 0, len(plan.Candidates))
	for _, cand := range plan.Candidates {
		if !cand.Conflict {
			continue
		}
		if cand.Name != "" {
			names = append(names, cand.Name)
			continue
		}
		names = append(names, cand.Path)
	}
	return names
}

// skillImportInstallLabel is the install control's accessible name, so the
// button says how many skills it would install.
func skillImportInstallLabel(plan *SkillImportPlan) string {
	switch len(plan.Candidates) {
	case 0:
		return "Install"
	case 1:
		return "Install skill"
	default:
		return fmt.Sprintf("Install %d skills", len(plan.Candidates))
	}
}

// skillProvenanceSandbox states whether the installed bundle carries
// executables, and where they run. It reads the stored file modes rather than a
// recorded flag, so it stays true after a re-import.
//
// A failed file read is its own state and must never fall through to the
// "nothing runs code" sentence: that is a false assurance about executable
// content, produced by the very signal that was missing. Say the read failed
// and that the executable status is unknown.
func skillProvenanceSandbox(files []SkillFileMeta, filesErr error) string {
	if filesErr != nil {
		return "The file list could not be read, so whether this skill runs code is unknown. Reload the page to check again."
	}
	count := 0
	for _, f := range files {
		if f.Executable() {
			count++
		}
	}
	switch count {
	case 0:
		return "No executable files — nothing in this skill runs code."
	case 1:
		return "1 executable file. It runs only inside the agent sandbox, never on the host."
	default:
		return fmt.Sprintf("%d executable files. They run only inside the agent sandbox, never on the host.", count)
	}
}
