package sandboximages

import (
	"strings"
	"time"
	"unicode"

	"github.com/emergent-company/emergent.memory/pkg/httputil"
	"github.com/uptrace/bun"
)

// ImageType distinguishes built-in rootfs images from custom Docker images.
type ImageType string

const (
	ImageTypeBuiltIn ImageType = "built_in"
	ImageTypeCustom  ImageType = "custom"
)

// ImageStatus tracks whether an image is ready for use.
type ImageStatus string

const (
	ImageStatusPending ImageStatus = "pending"
	ImageStatusPulling ImageStatus = "pulling"
	ImageStatusReady   ImageStatus = "ready"
	ImageStatusError   ImageStatus = "error"
)

// ProviderName identifies which workspace provider handles this image.
type ProviderName string

const (
	ProviderFirecracker ProviderName = "firecracker"
	ProviderGVisor      ProviderName = "gvisor"
)

// maxDockerRefLen bounds the length of a docker reference accepted from the API.
// A docker reference is name[:tag][@digest]; the longest legal names sit well
// under this, so anything beyond it is not a reference we should hand to the
// daemon.
const maxDockerRefLen = 512

// SandboxImage represents a sandbox image entry in the catalog.
type SandboxImage struct {
	bun.BaseModel `bun:"table:kb.sandbox_images,alias:wi"`

	ID        string       `bun:"id,pk,type:uuid,default:gen_random_uuid()" json:"id"`
	Name      string       `bun:"name,notnull" json:"name"`
	Type      ImageType    `bun:"type,notnull,default:'custom'" json:"type"`
	DockerRef *string      `bun:"docker_ref" json:"docker_ref,omitempty"`
	Provider  ProviderName `bun:"provider,notnull,default:'firecracker'" json:"provider"`
	Status    ImageStatus  `bun:"status,notnull,default:'pending'" json:"status"`
	ErrorMsg  *string      `bun:"error_msg" json:"error_msg,omitempty"`
	ProjectID string       `bun:"project_id,notnull,type:uuid" json:"project_id"`
	CreatedAt time.Time    `bun:"created_at,nullzero,notnull,default:current_timestamp" json:"created_at"`
	UpdatedAt time.Time    `bun:"updated_at,nullzero,notnull,default:current_timestamp" json:"updated_at"`
}

// ToDTO converts the entity to its API representation.
func (w *SandboxImage) ToDTO() SandboxImageDTO {
	dto := SandboxImageDTO{
		ID:        w.ID,
		Name:      w.Name,
		Type:      string(w.Type),
		Provider:  string(w.Provider),
		Status:    string(w.Status),
		ProjectID: w.ProjectID,
		CreatedAt: w.CreatedAt,
		UpdatedAt: w.UpdatedAt,
	}
	if w.DockerRef != nil {
		dto.DockerRef = *w.DockerRef
	}
	if w.ErrorMsg != nil {
		dto.ErrorMsg = *w.ErrorMsg
	}
	return dto
}

// SandboxImageDTO is the API response representation.
type SandboxImageDTO struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	DockerRef string    `json:"docker_ref,omitempty"`
	Provider  string    `json:"provider"`
	Status    string    `json:"status"`
	ErrorMsg  string    `json:"error_msg,omitempty"`
	ProjectID string    `json:"project_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CreateSandboxImageRequest is the API request to register a new image.
type CreateSandboxImageRequest struct {
	Name      string `json:"name" validate:"required"`
	DockerRef string `json:"docker_ref,omitempty"`
	Provider  string `json:"provider,omitempty"` // defaults based on docker_ref presence
}

// Validate checks the create request for basic correctness. A docker_ref, when
// present, is held to exactly the same shape rules as a repin: create must not
// admit a reference that repin would reject, or the stricter of the two paths
// means nothing.
func (r *CreateSandboxImageRequest) Validate() error {
	if r.Name == "" {
		return ErrNameRequired
	}
	if r.DockerRef != "" {
		if _, err := normalizeDockerRef(r.DockerRef); err != nil {
			return err
		}
	}
	return nil
}

// UpdateSandboxImageRequest is the API request to repin a custom image in
// place (issue #1940). Only docker_ref is mutable: name, type and provider
// identify the image and are deliberately not updatable. The immutable fields
// are decoded only so an attempted change is a 400 rather than a silently
// ignored key.
type UpdateSandboxImageRequest struct {
	DockerRef *string `json:"docker_ref"`
	Name      *string `json:"name,omitempty"`
	Type      *string `json:"type,omitempty"`
	Provider  *string `json:"provider,omitempty"`
}

// Validate returns the trimmed docker_ref to apply. It fails closed when the
// body asks to change an immutable field or omits docker_ref.
func (r *UpdateSandboxImageRequest) Validate() (string, error) {
	if r == nil {
		return "", ErrDockerRefRequired
	}
	if r.Name != nil || r.Type != nil || r.Provider != nil {
		return "", ErrImmutableField
	}
	if r.DockerRef == nil {
		return "", ErrDockerRefRequired
	}
	return normalizeDockerRef(*r.DockerRef)
}

// normalizeDockerRef trims and shape-checks a docker reference. It rejects only
// malformed input — whitespace, control characters, a scheme or URL punctuation,
// a leading dash, an over-long value — because this string goes straight to
// cli.ImagePull. Registry host allow-listing is a deployment policy decision
// (which internal registries the daemon may reach) and is deliberately not
// encoded here; both create and repin go through this same check.
func normalizeDockerRef(ref string) (string, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return "", ErrDockerRefRequired
	}
	if len(trimmed) > maxDockerRefLen {
		return "", ErrDockerRefInvalid
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", ErrDockerRefInvalid
	}
	if strings.Contains(trimmed, "://") || strings.ContainsAny(trimmed, "\\?#") {
		return "", ErrDockerRefInvalid
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", ErrDockerRefInvalid
		}
	}
	return trimmed, nil
}

// RepinActor identifies who requested an in-place repin so the audit record
// names the operator. It is zero-valued for a system-originated change.
type RepinActor struct {
	UserID    string
	UserEmail string
}

// APIResponse wraps a response with a standard envelope.
// Alias for httputil.APIResponse — single source of truth in pkg/httputil.
type APIResponse[T any] = httputil.APIResponse[T]

// ListResponse wraps a list of items.
type ListResponse[T any] struct {
	Data []T `json:"data"`
}
