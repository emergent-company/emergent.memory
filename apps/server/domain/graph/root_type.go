package graph

import (
	"fmt"
	"strings"
	"sync"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// IsRootType reports whether name resolves to the reserved root type.
func IsRootType(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), catalog.RootTypeName)
}

// canonicalTypeName normalises a caller-supplied root spelling to the canonical
// reserved root name. Every other type name is returned unchanged.
func canonicalTypeName(name string) string {
	if IsRootType(name) {
		return catalog.RootTypeName
	}
	return name
}

var rootSchemaOnce = sync.OnceValues(func() (agents.ObjectSchema, error) {
	cat, err := catalog.Load()
	if err != nil {
		return agents.ObjectSchema{}, fmt.Errorf("load catalogue: %w", err)
	}
	for _, t := range cat.Types {
		if t.Name != catalog.RootTypeName {
			continue
		}
		schema := agents.ObjectSchema{
			Name:        t.Name,
			Description: t.Description,
			Required:    append([]string(nil), t.Required...),
		}
		if len(t.Properties) > 0 {
			schema.Properties = make(map[string]agents.PropertyDef, len(t.Properties))
			for name, raw := range t.Properties {
				def, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				schema.Properties[name] = agents.PropertyDefFromMap(def)
			}
		}
		return schema, nil
	}
	return agents.ObjectSchema{}, fmt.Errorf("catalogue declares no %q root type", catalog.RootTypeName)
})

// RootObjectSchema resolves the catalogue's reserved root definition as the
// object schema every explicit or fallback Thing write validates against. The
// root has no registry row and is never part of a project's effective schema
// set, so this always reads the shipped catalogue definition, independent of
// the project schema provider.
func RootObjectSchema() (agents.ObjectSchema, error) {
	return rootSchemaOnce()
}

// rootObjectSchemaOrError is the service-facing resolver: a broken or missing
// catalogue root definition is an internal error, never a silent skip.
func rootObjectSchemaOrError() (agents.ObjectSchema, error) {
	resolved, err := RootObjectSchema()
	if err != nil {
		return agents.ObjectSchema{}, apperror.NewInternal("failed to resolve the reserved root schema", err)
	}
	return resolved, nil
}
