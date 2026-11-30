package schemas

import (
	"encoding/json"
	"fmt"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// EffectiveTypeResolver implements graph.EffectiveTypeResolver over
// ResolveTypeSet, so the object write path validates against the effective
// property set through the same walk the compiled and extraction reads use
// (design D9, D10). It adds no rule of its own: the ancestors, the child-first
// property merge and the required union are ResolveTypeSet's.
//
// The dependency is inverted because domain/schemas imports domain/graph (its
// service holds a *graph.Service), so graph cannot call this package. graph
// declares the interface, this type implements it, and schemas.Module installs
// it in the fx graph.
type EffectiveTypeResolver struct{}

// NewEffectiveTypeResolver returns the resolver schemas.Module installs. The
// type is stateless: the declared set comes from the caller, which owns the
// project's pack read and its precedence order.
func NewEffectiveTypeResolver() EffectiveTypeResolver { return EffectiveTypeResolver{} }

// ResolveEffectiveTypes resolves each declared type over the whole declared set:
// a type's ancestors, the union of its own and its ancestors' required names,
// and its properties merged child-first (own declaration wins on a collision).
//
// The declarations are the pack's own bytes — the write path passes the same
// JSON it would otherwise validate against alone — so a definition this walk
// cannot read is reported rather than silently treated as declaring nothing.
func (EffectiveTypeResolver) ResolveEffectiveTypes(declared map[string]json.RawMessage) (map[string]graph.EffectiveObjectType, error) {
	types := make([]ObjectTypeSchema, 0, len(declared))
	for typeName, raw := range declared {
		var def struct {
			Parent     string          `json:"parent"`
			Properties json.RawMessage `json:"properties"`
			Required   []string        `json:"required"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &def); err != nil {
				return nil, fmt.Errorf("decode declared object type %q: %w", typeName, err)
			}
		}
		types = append(types, ObjectTypeSchema{
			Name:       typeName,
			Parent:     def.Parent,
			Properties: def.Properties,
			Required:   def.Required,
		})
	}

	resolved, err := ResolveTypeSet(types)
	if err != nil {
		return nil, err
	}

	out := make(map[string]graph.EffectiveObjectType, len(resolved))
	for typeName, eff := range resolved {
		var props json.RawMessage
		if len(eff.Properties) > 0 {
			raw, err := json.Marshal(eff.Properties)
			if err != nil {
				return nil, fmt.Errorf("encode effective properties of %q: %w", typeName, err)
			}
			props = raw
		}
		out[typeName] = graph.EffectiveObjectType{
			Ancestors:  eff.Ancestors,
			Properties: props,
			Required:   eff.Required,
		}
	}
	return out, nil
}
