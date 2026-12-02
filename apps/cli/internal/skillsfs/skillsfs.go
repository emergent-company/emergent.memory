// Package skillsfs exposes the built-in Agent Skills catalog to the CLI.
//
// The catalog itself lives in the shared skillbundle module
// (apps/server/pkg/skillbundle/catalog/builtin) so the server and the CLI read
// one embedded copy; this package is the CLI's local import path and nothing
// more. The .agents/skills/ directory at the repository root is a symlink to
// that location.
package skillsfs

import (
	"io/fs"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle/catalog"
)

// Catalog returns an fs.FS rooted at the embedded skills directory.
// Each sub-entry is a skill directory named by the skill's `name` field.
func Catalog() fs.FS {
	return catalog.Builtin()
}
