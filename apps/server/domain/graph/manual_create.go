package graph

import (
	"net/http"
	"strings"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// ErrManualCreateKeyNotAccepted is returned when a caller supplies a key on a
// surface where a person creates one object by hand. The key is an internal
// dedup identity assigned by the server (or required by a batch/import
// contract); it is never something a human is asked to invent.
var ErrManualCreateKeyNotAccepted = apperror.New(http.StatusBadRequest,
	"object_key_not_accepted",
	"key is assigned by the server and is not accepted here; pass a name instead")

// ErrManualCreateNameRequired is returned when a hand-created object has no
// title. A nameless object displays as `type · #ref`, or worse, leaks an
// internal encoded key into the label — the case #1337 removed from the
// source-synced paths.
var ErrManualCreateNameRequired = apperror.New(http.StatusBadRequest,
	"object_name_required", "name is required")

// ValidateManualCreateFields enforces the contract shared by every human create
// surface (REST single create, MCP single-entity create, CLI `objects create`):
// the object must carry a display name, and identity is assigned by the server
// so a caller-supplied key is rejected rather than stored.
//
// Batch and import surfaces (the atomic subgraph/bulk endpoints, `objects
// create-batch`, and MCP's entities array) deliberately do not use this helper:
// they keep the keyed upsert contract because a re-run needs a stable identity.
func ValidateManualCreateFields(name, key *string) error {
	if key != nil && strings.TrimSpace(*key) != "" {
		return ErrManualCreateKeyNotAccepted
	}
	if resolveObjectName(name) == nil {
		return ErrManualCreateNameRequired
	}
	return nil
}

// ValidateManualCreateRequest is ValidateManualCreateFields for a REST/MCP
// single-object create request.
func ValidateManualCreateRequest(req *CreateGraphObjectRequest) error {
	if req == nil {
		return ErrManualCreateNameRequired
	}
	return ValidateManualCreateFields(req.Name, req.Key)
}
