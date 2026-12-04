package sandboximages

import "errors"

var (
	// ErrNameRequired is returned when the image name is empty.
	ErrNameRequired = errors.New("image name is required")

	// ErrNameConflict is returned when an image with the same name already exists in the project.
	ErrNameConflict = errors.New("an image with this name already exists in the project")

	// ErrNotFound is returned when the requested image does not exist.
	ErrNotFound = errors.New("workspace image not found")

	// ErrBuiltInImmutable is returned when attempting to modify or delete a built-in image.
	ErrBuiltInImmutable = errors.New("built-in images cannot be modified or deleted")

	// ErrDockerRefRequired is returned when a repin request omits docker_ref.
	ErrDockerRefRequired = errors.New("docker_ref is required")

	// ErrDockerRefInvalid is returned when docker_ref is not a usable image
	// reference: whitespace, control characters, a URL scheme, a leading dash
	// or an over-long value. Applied identically on create and repin.
	ErrDockerRefInvalid = errors.New("docker_ref is not a valid image reference")

	// ErrImmutableField is returned when a repin request tries to change an
	// image's identity (name, type or provider) instead of only its docker_ref.
	ErrImmutableField = errors.New("only docker_ref can be changed; name, type and provider are immutable")
)
