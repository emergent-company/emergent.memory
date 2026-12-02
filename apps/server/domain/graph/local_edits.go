package graph

import (
	"sort"
	"strings"
)

// localEditsKey is the reserved properties key that records which fields of a
// source-mirrored object a person edited locally (#1750).
//
// The mirror's own properties belong to the source: the next sync replaces
// them. Without a record of what a person wrote, that overwrite is silent and
// the edit is gone. The upsert and changeset paths therefore carry this key
// forward and skip the fields it names, so a local edit survives the next push
// instead of being lost without a trace.
//
// The payload is an object: {"properties": ["body", ...], "title": true}. Only
// user-writable content is pinnable — work state (`status`) is platform-local
// and never gated, and internal keys (leading underscore) are never pinned.
const localEditsKey = "_local_edits"

// localEditsTitleKey is the payload member that marks the object's title
// (`name` column) as locally edited. The title is not a property, so it cannot
// live in the property list.
const localEditsTitleKey = "title"

// localEditsPropertiesKey is the payload member holding the pinned property
// names.
const localEditsPropertiesKey = "properties"

// localEdits is the parsed form of properties[localEditsKey].
type localEdits struct {
	Properties []string
	Title      bool
}

func (e localEdits) empty() bool { return len(e.Properties) == 0 && !e.Title }

// parseLocalEdits reads the local-edit record from a property map. It tolerates
// both the in-memory shape ([]string) and the JSONB-decoded shape ([]any), and
// a malformed or absent record reads as "nothing pinned" rather than an error:
// provenance metadata must never fail a read or a write.
func parseLocalEdits(props map[string]any) localEdits {
	var e localEdits
	if props == nil {
		return e
	}
	raw, ok := props[localEditsKey]
	if !ok || raw == nil {
		return e
	}
	payload, ok := raw.(map[string]any)
	if !ok {
		return e
	}
	if title, ok := payload[localEditsTitleKey].(bool); ok {
		e.Title = title
	}
	e.Properties = normalizeLocalEditKeys(localEditStrings(payload[localEditsPropertiesKey]))
	return e
}

// localEditStrings coerces the stored property list, which may be []string
// before a round-trip or []any after one.
func localEditStrings(v any) []string {
	switch list := v.(type) {
	case []string:
		return append([]string(nil), list...)
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// normalizeLocalEditKeys drops keys that must never be pinned, dedupes, and
// sorts so the stored record is stable (a re-record of the same edits must not
// churn the content hash).
func normalizeLocalEditKeys(keys []string) []string {
	out := make([]string, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if !pinnableLocalKey(k) || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// pinnableLocalKey reports whether a property may be pinned as a local edit.
// Internal keys (leading underscore) are provenance, not content, and `status`
// is platform-local work state that no source gates — neither is ever pinned.
func pinnableLocalKey(key string) bool {
	if key == "" || strings.HasPrefix(key, "_") {
		return false
	}
	return key != "status"
}

// withLocalEdits writes the record onto props, deleting it when nothing is
// pinned. The caller must own props (pass a copy): the function mutates it.
func withLocalEdits(props map[string]any, e localEdits) map[string]any {
	if props == nil {
		props = make(map[string]any)
	}
	e.Properties = normalizeLocalEditKeys(e.Properties)
	if e.empty() {
		delete(props, localEditsKey)
		return props
	}
	payload := make(map[string]any, 2)
	if len(e.Properties) > 0 {
		payload[localEditsPropertiesKey] = e.Properties
	}
	if e.Title {
		payload[localEditsTitleKey] = true
	}
	props[localEditsKey] = payload
	return props
}

// carryLocalEdits re-attaches the head's local-edit record to a replacement
// property map. Upsert semantics replace the map, so without this every
// unrelated write (and the source push itself) would drop the pins.
func carryLocalEdits(headProps, props map[string]any) map[string]any {
	e := parseLocalEdits(headProps)
	if e.empty() {
		return props
	}
	return withLocalEdits(copyProperties(props), e)
}

// preserveLocalEdits overlays the head's pinned values onto an incoming source
// push: a pinned property keeps the value the person wrote, and a pinned key
// the head no longer has stays deleted. The record itself is carried forward.
func preserveLocalEdits(headProps, incoming map[string]any) map[string]any {
	e := parseLocalEdits(headProps)
	if e.empty() {
		return incoming
	}
	out := copyProperties(incoming)
	for _, key := range e.Properties {
		if value, ok := headProps[key]; ok {
			out[key] = value
		} else {
			delete(out, key)
		}
	}
	return withLocalEdits(out, e)
}

// recordLocalPropertyEdits pins the property names this write actually changed.
// It returns props unchanged when none of keys is pinnable or new, so an
// unrelated write does not rewrite the record.
func recordLocalPropertyEdits(props map[string]any, keys []string) map[string]any {
	e := parseLocalEdits(props)
	seen := make(map[string]bool, len(e.Properties))
	for _, k := range e.Properties {
		seen[k] = true
	}
	added := false
	for _, k := range keys {
		if !pinnableLocalKey(k) || seen[k] {
			continue
		}
		seen[k] = true
		e.Properties = append(e.Properties, k)
		added = true
	}
	if !added {
		return props
	}
	return withLocalEdits(copyProperties(props), e)
}

// recordLocalTitleEdit pins the title as locally edited.
func recordLocalTitleEdit(props map[string]any) map[string]any {
	e := parseLocalEdits(props)
	if e.Title {
		return props
	}
	e.Title = true
	return withLocalEdits(copyProperties(props), e)
}

// titleIsLocallyEdited reports whether the object's title is pinned.
func titleIsLocallyEdited(props map[string]any) bool {
	return parseLocalEdits(props).Title
}

// changedPropertyKeys returns the pinnable property names whose value differs
// between the two maps, including a key that disappeared (a person can remove a
// field, and the next sync must not bring it back).
func changedPropertyKeys(oldProps, newProps map[string]any) []string {
	var keys []string
	for key, value := range newProps {
		if !pinnableLocalKey(key) {
			continue
		}
		if !jsonEqual(oldProps[key], value) {
			keys = append(keys, key)
		}
	}
	for key := range oldProps {
		if !pinnableLocalKey(key) {
			continue
		}
		if _, present := newProps[key]; !present {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// sourceMirrored reports whether an object's content is mirrored from a
// registered source and can therefore be overwritten by a sync: either it is
// source-owned (data_class source|adopted with an owner), or it carries the
// external-reference identity a source-synced record is stamped with. The
// ordinary GitHub mirror is the second case — its rows are written by
// CreateOrUpdateByExternalRef, which keeps them synthesized while the source
// still owns the content.
func sourceMirrored(obj *GraphObject) bool {
	if obj == nil {
		return false
	}
	if obj.OwnerSourceID != nil &&
		(obj.DataClass == DataClassSource || obj.DataClass == DataClassAdopted) {
		return true
	}
	_, ok := ExternalRefFromProperties(obj.Properties)
	return ok
}
