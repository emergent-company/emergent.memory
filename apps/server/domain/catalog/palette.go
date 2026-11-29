package catalog

import "strings"

// TypePalette is the closed set of ui.color values a catalogue type may declare.
//
// A type's ui.color is its identity in lists, graph views and type pickers, not
// decoration: two near-identical purples for two related types read as two
// semantic families, which is a legibility defect. The palette is therefore
// declared here — one reviewed list — and a catalogue test fails when a new
// type ships a hex that is not a member, so a batch cannot invent a shade
// unnoticed. Reusing an entry is the intended path; adding one is a deliberate
// edit to this list.
//
// The values are Tailwind-family hues rather than design-system tokens:
// design-system/tokens/memory.tokens.json holds surface, ink and brass roles,
// not the per-type identity colours. design-system/README.md names the
// catalogue as the intentional exception to the no-raw-hex rule.
var TypePalette = []string{
	// neutral
	"#475569", "#57534E", "#64748B", "#78716C",
	// blue / sky / cyan
	"#0284C7", "#0369A1", "#0891B2", "#0E7490", "#0EA5E9", "#1D4ED8", "#2563EB", "#3B82F6",
	// indigo / violet / purple
	"#4F46E5", "#6366F1", "#6D28D9", "#7C3AED", "#8B5CF6", "#9333EA",
	// teal / emerald / green
	"#059669", "#0D9488", "#0F766E", "#10B981", "#14B8A6", "#15803D", "#16A34A",
	// amber / yellow
	"#A16207", "#B45309", "#CA8A04", "#D97706", "#EAB308", "#F59E0B",
	// orange / red
	"#9A3412", "#B91C1C", "#C2410C", "#EA580C", "#F97316",
	// rose / pink
	"#BE123C", "#BE185D", "#DB2777", "#E11D48", "#EC4899", "#F43F5E",
}

// IsTypePaletteColor reports whether color is a member of TypePalette. The
// comparison folds case because a hex colour's letter case does not change the
// colour, while the palette itself is written uppercase.
func IsTypePaletteColor(color string) bool {
	c := strings.ToUpper(strings.TrimSpace(color))
	for _, p := range TypePalette {
		if p == c {
			return true
		}
	}
	return false
}
