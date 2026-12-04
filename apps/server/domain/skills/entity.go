package skills

import (
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// NamePattern is the validation regex for skill names: lowercase alphanumeric
// segments separated by a single hyphen or dot. Dots are allowed because
// AutoLoadSkills matches learned skills by the "{agentSlug}." prefix (see
// AgentSkillPrefix); the loader and the writer must agree on the shape.
const NamePattern = `^[a-z0-9]+([-.][a-z0-9]+)*$`

// Provenance source values for SkillMetadata.Source.
const (
	SourceManual      = "manual"
	SourceCLI         = "cli"
	SourceBlueprint   = "blueprint"
	SourceAgent       = "agent"
	SourceMarketplace = "marketplace"
	// SourceInstall marks a skill an agent proposed and a human approved. It is
	// agent-initiated (CreatedBy is "agent") but not a capture-lesson.
	SourceInstall = "install"

	// The three values an install from a source records (design D2). They name
	// the *kind* of origin; the identity, revision and location live in
	// OriginID, OriginCommit and SourceURL. Nothing switches on these values, so
	// adding them is inert for existing readers.
	SourceGitHub    = "github"
	SourceArchive   = "archive"
	SourceWellKnown = "well-known"
)

// Skill represents a row in kb.skills.
type Skill struct {
	bun.BaseModel `bun:"table:kb.skills,alias:s"`

	ID                   uuid.UUID      `bun:"id,pk,type:uuid,default:gen_random_uuid()" json:"id"`
	Name                 string         `bun:"name,notnull"                              json:"name"`
	Description          string         `bun:"description,notnull"                       json:"description"`
	Content              string         `bun:"content,notnull"                           json:"content"`
	Metadata             *SkillMetadata `bun:"metadata,type:jsonb"                       json:"metadata,omitempty"`
	DescriptionEmbedding []byte         `bun:"description_embedding,type:vector(768),nullzero" json:"-"`
	ProjectID            *string        `bun:"project_id,type:uuid"                      json:"projectId,omitempty"`
	OrgID                *string        `bun:"org_id,type:uuid"                          json:"orgId,omitempty"`
	CreatedAt            time.Time      `bun:"created_at,notnull,default:now()"          json:"createdAt"`
	UpdatedAt            time.Time      `bun:"updated_at,notnull,default:now()"          json:"updatedAt"`
}

// SkillMetadata holds optional metadata fields stored as JSONB.
type SkillMetadata struct {
	Location string `json:"location,omitempty"` // source file path (e.g. from import)

	// Provenance fields. These are preserved verbatim by the server on update and
	// never inferred or overwritten, with the exception of ContentHash which is
	// always computed server-side from the skill content at write time.
	Source  string `json:"source,omitempty"`  // manual | cli | blueprint | agent | marketplace | install | github | archive | well-known
	License string `json:"license,omitempty"` // SPDX identifier or free text
	// Compatibility and AllowedTools are the agentskills.io optional fields, kept
	// so an import is queryable and an export can reconstruct the frontmatter.
	Compatibility string   `json:"compatibility,omitempty"`
	AllowedTools  []string `json:"allowed_tools,omitempty"`
	// FrontmatterMetadata is the agentskills.io `metadata:` extension map exactly
	// as the SKILL.md declared it, so an export can reproduce a frontmatter this
	// record would otherwise drop. The map is opaque third-party content: no
	// reader interprets its keys.
	//
	// It is stored under its own key rather than merged into this record's top
	// level, because those keys are the server's own provenance and lifecycle
	// state (source, origin_id, pinned, lifecycle_state, …); merging would let an
	// imported skill overwrite them by declaring the same key in its frontmatter.
	FrontmatterMetadata map[string]any `json:"frontmatter_metadata,omitempty"`
	Version             string         `json:"version,omitempty"`      // skill version string
	SourceURL           string         `json:"source_url,omitempty"`   // URL the skill was imported from
	OriginID            string         `json:"origin_id,omitempty"`    // external identifier of the source skill
	ContentHash         string         `json:"content_hash,omitempty"` // SHA-256 of content, computed server-side
	FilesHash           string         `json:"files_hash,omitempty"`   // SHA-256 over the bundle's sorted (path, mode, sha256) triples, computed server-side

	// OriginCommit is the immutable revision of the source the skill was
	// installed from: a 40-hex commit when the source has one (a GitHub
	// repository, or a well-known entry that points at one), empty for an
	// archive or an entry that advertises a raw file. It is deliberately
	// separate from OriginID, which names *what* the skill is rather than
	// *which version* of it (design D2): an identity that embedded the SHA would
	// describe a different skill every time upstream moved, and no row could
	// ever be found again for a re-install.
	//
	// It is declared here because bun marshals this struct for the jsonb column:
	// a field the struct does not carry is silently dropped on write.
	OriginCommit string `json:"origin_commit,omitempty"`

	// Capture provenance. Populated when an agent-created skill is applied from
	// a proposal; empty for user-authored skills.
	Author    string `json:"author,omitempty"`     // display name of the creating agent
	RunID     string `json:"run_id,omitempty"`     // source agent run
	CreatedBy string `json:"created_by,omitempty"` // "agent" | "user" | "cli" | "blueprint"

	// Lifecycle guards. Pinned skills are never aged by the curator; locked
	// skills refuse agent-initiated writes and deletes (human REST writes still
	// work). Both default to false.
	Pinned bool `json:"pinned,omitempty"`
	Locked bool `json:"locked,omitempty"`

	// LifecycleState is maintained by the deterministic curator for
	// agent-created skills: active | stale | archived. Archived skills are not
	// auto-loaded or semantically retrieved; they remain readable by name.
	LifecycleState string `json:"lifecycle_state,omitempty"`
}

// Lifecycle states for agent-created skills.
const (
	SkillLifecycleActive   = "active"
	SkillLifecycleStale    = "stale"
	SkillLifecycleArchived = "archived"
)

// LifecycleStateOrDefault returns the stored state, defaulting to active.
func (s *Skill) LifecycleStateOrDefault() string {
	if s == nil || s.Metadata == nil || s.Metadata.LifecycleState == "" {
		return SkillLifecycleActive
	}
	return s.Metadata.LifecycleState
}

// IsAgentCreated reports whether the skill was written by the skill-capture
// loop. Only these skills are eligible for curator ageing and auto-patches.
func (s *Skill) IsAgentCreated() bool {
	return s != nil && s.Metadata != nil && (s.Metadata.CreatedBy == "agent" || s.Metadata.Source == SourceAgent)
}

// IsPinned reports the pin guard (nil-safe).
func (s *Skill) IsPinned() bool {
	return s != nil && s.Metadata != nil && s.Metadata.Pinned
}

// IsLocked reports the lock guard (nil-safe).
func (s *Skill) IsLocked() bool {
	return s != nil && s.Metadata != nil && s.Metadata.Locked
}

// ContentHashOf returns the stored content hash, or "" when absent.
func (s *Skill) ContentHashOf() string {
	if s == nil || s.Metadata == nil {
		return ""
	}
	return s.Metadata.ContentHash
}

// Scan implements sql.Scanner for SkillMetadata.
func (m *SkillMetadata) Scan(src interface{}) error {
	if src == nil {
		return nil
	}
	switch v := src.(type) {
	case []byte:
		return json.Unmarshal(v, m)
	case string:
		return json.Unmarshal([]byte(v), m)
	}
	return nil
}

// Scope returns the scope label for this skill.
func (s *Skill) Scope() string {
	if s.ProjectID != nil {
		return "project"
	}
	if s.OrgID != nil {
		return "org"
	}
	return "global"
}

// SkillDTO is the API response representation of a skill.
type SkillDTO struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Content      string          `json:"content"`
	Metadata     *SkillMetadata  `json:"metadata,omitempty"`
	Files        []SkillFileMeta `json:"files,omitempty"`
	HasEmbedding bool            `json:"hasEmbedding"`
	ProjectID    *string         `json:"projectId,omitempty"`
	OrgID        *string         `json:"orgId,omitempty"`
	Scope        string          `json:"scope"` // "global", "org", or "project"
	CreatedAt    string          `json:"createdAt"`
	UpdatedAt    string          `json:"updatedAt"`
}

// ToDTO converts a Skill to a SkillDTO.
func (s *Skill) ToDTO() *SkillDTO {
	return &SkillDTO{
		ID:           s.ID.String(),
		Name:         s.Name,
		Description:  s.Description,
		Content:      s.Content,
		Metadata:     s.Metadata,
		HasEmbedding: len(s.DescriptionEmbedding) > 0,
		ProjectID:    s.ProjectID,
		OrgID:        s.OrgID,
		Scope:        s.Scope(),
		CreatedAt:    s.CreatedAt.Format(time.RFC3339),
		UpdatedAt:    s.UpdatedAt.Format(time.RFC3339),
	}
}

// WithFiles returns a copy of the DTO carrying the skill's file metadata. The
// file contents are never part of a DTO: a list response would otherwise carry
// every bundle's bytes. An empty bundle leaves the field nil so the JSON key is
// omitted entirely; a skill with no supporting files and one whose bundle is
// empty read the same, which is what every consumer does with the value.
func (d *SkillDTO) WithFiles(files []SkillFileMeta) *SkillDTO {
	if len(files) > 0 {
		d.Files = files
	}
	return d
}

// ListSkillsResponse is the paginated list response.
type ListSkillsResponse struct {
	Data []*SkillDTO `json:"skills"`
}

// ListSkillFilesResponse is the response of a bundle file listing: metadata
// only, never bytes.
type ListSkillFilesResponse struct {
	Files []SkillFileMeta `json:"files"`
}

// PutSkillFilesDTO is the request body of PUT …/files. It is the complete new
// file set: a file absent from it is deleted. Send an empty array to clear the
// bundle.
type PutSkillFilesDTO struct {
	Files []PutSkillFileDTO `json:"files"`
}

// PutSkillFileDTO is one file in an authoring request: a bundle replacement, a
// create, or an update. Content is either plain text (`content`) or
// base64-encoded bytes (`content_base64`) when the file is not valid UTF-8;
// supplying both is rejected.
type PutSkillFileDTO struct {
	Path string `json:"path"`
	// Content is the file's plain-text content. It is an alternative to
	// ContentBase64, convenient for the cases (MCP, a script, a reference
	// document) where the caller already holds text.
	Content       string `json:"content,omitempty"`
	ContentBase64 string `json:"content_base64,omitempty"`
	// Mode is the stored permission: 0644 (420, the default when omitted) or
	// 0755 (493). Any other value is rejected.
	Mode int `json:"mode,omitempty"`
}

// FilesFromDTO converts request file entries into stored rows. A nil slice
// yields nil — no bundle described — which is how create and update tell "no
// files in this request" from "replace the bundle with this (possibly empty)
// set". Bytes are decoded here; path safety, the caps and the file modes are
// checked by the repository on write, so every authoring path shares the
// bundle rules of PUT …/files.
func FilesFromDTO(files []PutSkillFileDTO) ([]SkillFile, error) {
	if files == nil {
		return nil, nil
	}
	out := make([]SkillFile, 0, len(files))
	for _, f := range files {
		if f.Content != "" && f.ContentBase64 != "" {
			return nil, apperror.NewValidationf("file %q: provide content or content_base64, not both", f.Path)
		}
		content := []byte(f.Content)
		if f.ContentBase64 != "" {
			decoded, err := base64.StdEncoding.DecodeString(f.ContentBase64)
			if err != nil {
				return nil, apperror.NewValidationf("file %q: invalid base64 content", f.Path)
			}
			content = decoded
		}
		mode := f.Mode
		if mode == 0 {
			mode = FileModeData
		}
		out = append(out, SkillFile{Path: f.Path, Content: content, Mode: mode})
	}
	return out, nil
}

// CreateSkillDTO is the request body for creating a skill. Files is optional:
// when present (including an empty array) the skill and its bundle are written
// in one transaction, so a rejected file fails the whole create; when absent
// the skill is body-only.
type CreateSkillDTO struct {
	Name        string            `json:"name"        validate:"required"`
	Description string            `json:"description"`
	Content     string            `json:"content"`
	Metadata    *SkillMetadata    `json:"metadata,omitempty"`
	Files       []PutSkillFileDTO `json:"files,omitempty"`
}

// UpdateSkillDTO is the request body for partially updating a skill.
// Only non-nil fields are applied. Files is the bundle's replacement set: a
// present array (including an empty one) replaces the stored files in the same
// transaction as the body update, while an absent field leaves the bundle
// untouched.
type UpdateSkillDTO struct {
	Description *string           `json:"description,omitempty"`
	Content     *string           `json:"content,omitempty"`
	Metadata    *SkillMetadata    `json:"metadata,omitempty"`
	Files       []PutSkillFileDTO `json:"files,omitempty"`
}

// RestoreSkillDTO is the optional body for restoring an archived skill.
// Pin additionally pins the skill, the durable form that stops the curator from
// archiving it again.
type RestoreSkillDTO struct {
	Pin bool `json:"pin,omitempty"`
}

// Bundle file modes. Ingestion normalises every source mode to one of these two
// values: the repository does not represent setuid/setgid, a sticky bit, or a
// group-writable executable.
const (
	FileModeData = skillbundle.FileModeData // 420
	FileModeExec = skillbundle.FileModeExec // 493
)

// SkillFile is a supporting file of a skill bundle (a row in kb.skill_files).
// The SKILL.md body is NOT stored here: it is kb.skills.content.
type SkillFile struct {
	bun.BaseModel `bun:"table:kb.skill_files,alias:sf"`

	SkillID   uuid.UUID `bun:"skill_id,pk,type:uuid"          json:"-"`
	Path      string    `bun:"path,pk"                        json:"path"`
	Content   []byte    `bun:"content,type:bytea"             json:"-"`
	Size      int       `bun:"size"                           json:"size"`
	Mode      int       `bun:"mode"                           json:"mode"`
	SHA256    string    `bun:"sha256"                         json:"sha256"`
	CreatedAt time.Time `bun:"created_at,notnull,default:now()" json:"createdAt"`
}

// SkillFileMeta is the metadata-only view of a stored file: what a list
// response and a directory listing carry, never the bytes.
type SkillFileMeta struct {
	Path   string `json:"path"`
	Size   int    `json:"size"`
	Mode   int    `json:"mode"`
	SHA256 string `json:"sha256"`
}

// Meta returns the metadata-only view of the file.
func (f *SkillFile) Meta() SkillFileMeta {
	return SkillFileMeta{Path: f.Path, Size: f.Size, Mode: f.Mode, SHA256: f.SHA256}
}

// Executable reports whether the file's stored mode marks it executable.
func (f *SkillFile) Executable() bool {
	return f.Mode&0o111 != 0
}
