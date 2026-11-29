package graph

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Property names that carry a source-synced object's provider identity. A
// source record (a GitHub issue, pull request or review lane) used to encode
// this identity into the internal `key` column, e.g.
// `github:<source-uuid>:owner/repo#123`. The key is plumbing, not something a
// user should ever set or read, so the identity now lives where every other
// object keeps its metadata — in typed properties — and `name` carries the
// title like any other object.
const (
	ExternalRefSourceIDProperty   = "source_id"
	ExternalRefExternalIDProperty = "external_id"
	ExternalRefLaneProperty       = "lane"
)

// ExternalRefIdentity names one provider-side record: the source registration
// that owns it, the provider coordinate inside that source (`owner/repo#123`),
// and — for work lanes — the lane name. It replaces the encoded `key` for
// source-synced objects and is the identity every upsert and lookup uses.
type ExternalRefIdentity struct {
	SourceID   string
	ExternalID string
	Lane       string
}

// NewExternalRef builds an identity from a source registration UUID.
func NewExternalRef(sourceID uuid.UUID, externalID, lane string) ExternalRefIdentity {
	return ExternalRefIdentity{
		SourceID:   sourceID.String(),
		ExternalID: externalID,
		Lane:       lane,
	}
}

func (r ExternalRefIdentity) normalized() ExternalRefIdentity {
	r.SourceID = strings.TrimSpace(r.SourceID)
	r.ExternalID = strings.TrimSpace(r.ExternalID)
	r.Lane = strings.TrimSpace(r.Lane)
	return r
}

// Valid reports whether the identity can address a row.
func (r ExternalRefIdentity) Valid() bool {
	n := r.normalized()
	return n.SourceID != "" && n.ExternalID != ""
}

// Properties returns the identity as the properties it is stored under. Lane is
// omitted when empty so a plain issue/PR matches only rows that never carried a
// lane.
func (r ExternalRefIdentity) Properties() map[string]any {
	n := r.normalized()
	props := map[string]any{
		ExternalRefSourceIDProperty:   n.SourceID,
		ExternalRefExternalIDProperty: n.ExternalID,
	}
	if n.Lane != "" {
		props[ExternalRefLaneProperty] = n.Lane
	}
	return props
}

// LockKey is the stable advisory-lock identity for an upsert by external ref.
// It is deliberately distinct from a key so the two identities can never collide.
func (r ExternalRefIdentity) LockKey() string {
	n := r.normalized()
	return fmt.Sprintf("ext|%s|%s|%s", n.SourceID, n.ExternalID, n.Lane)
}

// String is for logs and error messages.
func (r ExternalRefIdentity) String() string {
	n := r.normalized()
	if n.Lane == "" {
		return fmt.Sprintf("%s:%s", n.SourceID, n.ExternalID)
	}
	return fmt.Sprintf("%s:%s:%s", n.SourceID, n.ExternalID, n.Lane)
}

// ExternalRefFromProperties reconstructs an identity from an object's
// properties. It reports false when the object carries no external reference.
func ExternalRefFromProperties(props map[string]any) (ExternalRefIdentity, bool) {
	ref := ExternalRefIdentity{
		SourceID:   propertyString(props, ExternalRefSourceIDProperty),
		ExternalID: propertyString(props, ExternalRefExternalIDProperty),
		Lane:       propertyString(props, ExternalRefLaneProperty),
	}
	return ref, ref.Valid()
}

// propertyString reads a property that is expected to be a string.
func propertyString(props map[string]any, name string) string {
	if props == nil {
		return ""
	}
	s, _ := props[name].(string)
	return strings.TrimSpace(s)
}
