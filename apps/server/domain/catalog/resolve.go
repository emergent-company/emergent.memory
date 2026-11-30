package catalog

import (
	"sort"
	"strings"
	"unicode"
)

// TypeMatch is one ranked result of resolving a free-text query. Score is
// 0..1 (exact name/label at the top); Matched names the fields that
// contributed.
type TypeMatch struct {
	Name     string   `json:"name"`
	Label    string   `json:"label,omitempty"`
	Category string   `json:"category,omitempty"`
	Parent   string   `json:"parent,omitempty"`
	Score    float64  `json:"score"`
	Matched  []string `json:"matched,omitempty"`
}

const (
	defaultResolveLimit = 10
	maxResolveLimit     = 50
)

// Match tiers. An exact match of a field always outranks a merely similar type,
// because the additive score below saturates at 1.0: a narrower subtype with
// enough partial signal (name + label + alias + category + parent + description)
// reaches the same capped 1.0 as an exact name or label match. Without a tier the
// tie-break is alphabetical, so BusinessEvent would beat Event for the query
// "Event". Higher wins.
const (
	tierPartial = 0
	tierAlias   = 1
	tierLabel   = 2
	tierName    = 3
)

// scoredMatch carries the rank tier alongside the public match so the sort can
// compare exactness before the capped score. TypeMatch itself stays unchanged:
// callers outside this package see no new API.
type scoredMatch struct {
	match TypeMatch
	tier  int
}

// ResolveTypes ranks catalog types against a free-text query using
// deterministic lexical signals: exact name, label, alias, normalized token
// overlap across searchable fields, and a whole-string substring bonus. An exact
// name, label or alias match ranks above any partial match, whatever the partial
// score; see ResolveTypesAgainst.
func ResolveTypes(cat *Catalog, query string, limit int) []TypeMatch {
	if cat == nil || len(cat.Types) == 0 {
		return nil
	}
	return ResolveTypesAgainst(cat.Types, query, limit)
}

// ResolveTypesAgainst ranks an arbitrary type list against a free-text query
// with the same deterministic lexical signals as ResolveTypes. It exists so a
// caller can resolve against a merged vocabulary — the catalog plus the
// remaining domain taxonomy packs — instead of a *Catalog alone. Discovery uses
// it to narrow its candidate set before the classifier.
func ResolveTypesAgainst(types []Type, query string, limit int) []TypeMatch {
	if len(types) == 0 {
		return nil
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	if limit <= 0 {
		limit = defaultResolveLimit
	}
	if limit > maxResolveLimit {
		limit = maxResolveLimit
	}

	qTokens := tokenize(q)
	if len(qTokens) == 0 {
		return nil
	}
	qJoined := strings.Join(qTokens, " ")
	qLower := strings.ToLower(q)

	scored := make([]scoredMatch, 0, len(types))
	for _, t := range types {
		score, tier, matched := scoreType(t, qLower, qJoined, qTokens)
		if score <= 0 {
			continue
		}
		scored = append(scored, scoredMatch{
			match: TypeMatch{
				Name:     t.Name,
				Label:    t.Label,
				Category: t.Category,
				Parent:   t.Parent,
				Score:    round3(score),
				Matched:  matched,
			},
			tier: tier,
		})
	}
	// Exactness first, then the weighted score, then name for determinism. The
	// tier is what makes an exact type name win over a subtype whose partial
	// signals saturate the 1.0 score cap; the score order below it is unchanged.
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].tier != scored[j].tier {
			return scored[i].tier > scored[j].tier
		}
		if scored[i].match.Score != scored[j].match.Score {
			return scored[i].match.Score > scored[j].match.Score
		}
		return scored[i].match.Name < scored[j].match.Name
	})
	matches := make([]TypeMatch, len(scored))
	for i, s := range scored {
		matches[i] = s.match
	}
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches
}

// exactTier reports how exactly a type's name, label or alias matches the
// normalized query: tierName, tierLabel, tierAlias, or tierPartial when no field
// is an exact match. Semantic uses it so the pure-embedding path keeps the same
// ordering policy as the lexical one.
func exactTier(t Type, qJoined string) int {
	if qJoined == "" {
		return tierPartial
	}
	if nameJoined := strings.Join(tokenize(t.Name), " "); nameJoined != "" && nameJoined == qJoined {
		return tierName
	}
	if labelJoined := strings.Join(tokenize(t.Label), " "); labelJoined != "" && labelJoined == qJoined {
		return tierLabel
	}
	for _, l := range t.Labels {
		if aliasJoined := strings.Join(tokenize(l), " "); aliasJoined != "" && aliasJoined == qJoined {
			return tierAlias
		}
	}
	return tierPartial
}

func scoreType(t Type, qLower, qJoined string, qTokens []string) (float64, int, []string) {
	nameTokens := tokenize(t.Name)
	labelTokens := tokenize(t.Label)

	var aliasTokens [][]string
	for _, l := range t.Labels {
		aliasTokens = append(aliasTokens, tokenize(l))
	}

	var score float64
	tier := tierPartial
	var matched []string
	add := func(field string, v float64) {
		if v <= 0 {
			return
		}
		score += v
		if !containsString(matched, field) {
			matched = append(matched, field)
		}
	}

	switch exactTier(t, qJoined) {
	case tierName:
		add("name", 1.0)
		tier = tierName
	case tierLabel:
		add("label", 0.85)
		tier = tierLabel
	case tierAlias:
		add("alias", 0.8)
		tier = tierAlias
	}

	add("name", 0.45*overlapRatio(qTokens, nameTokens))
	add("label", 0.2*overlapRatio(qTokens, labelTokens))
	for _, at := range aliasTokens {
		if at != nil {
			add("alias", 0.25*overlapRatio(qTokens, at))
			break
		}
	}
	add("category", 0.1*equalTokenRatio(qTokens, tokenize(t.Category)))
	add("parent", 0.1*equalTokenRatio(qTokens, tokenize(t.Parent)))
	add("description", 0.1*overlapRatio(qTokens, tokenize(t.Description)))

	if !strings.Contains(qJoined, " ") && strings.Contains(strings.ToLower(strings.Join(nameTokens, " ")), qLower) {
		add("name", 0.15)
	}
	if score > 1 {
		score = 1
	}
	return score, tier, matched
}

func tokenize(s string) []string {
	if s == "" {
		return nil
	}
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		switch {
		case unicode.IsUpper(r) && i > 0:
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			prevLowerOrDigit := unicode.IsLower(prev) || unicode.IsDigit(prev)
			prevUpper := unicode.IsUpper(prev)
			if prevLowerOrDigit || (prevUpper && nextLower) {
				b.WriteByte(' ')
			}
			b.WriteRune(unicode.ToLower(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteByte(' ')
		}
	}
	seen := make(map[string]bool)
	out := make([]string, 0, 8)
	for _, tok := range strings.Fields(b.String()) {
		if len(tok) < 2 || seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
	}
	return out
}

func overlapRatio(query, target []string) float64 {
	if len(query) == 0 || len(target) == 0 {
		return 0
	}
	set := make(map[string]bool, len(target))
	for _, t := range target {
		set[t] = true
	}
	hits := 0
	for _, q := range query {
		if set[q] {
			hits++
		}
	}
	return float64(hits) / float64(len(query))
}

func equalTokenRatio(query, target []string) float64 {
	if len(query) == 0 || len(target) == 0 {
		return 0
	}
	set := make(map[string]bool, len(target))
	for _, t := range target {
		set[t] = true
	}
	hits := 0
	for _, q := range query {
		if set[q] {
			hits++
		}
	}
	return float64(hits) / float64(len(target))
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func round3(v float64) float64 {
	return float64(int(v*1000+0.5)) / 1000
}
