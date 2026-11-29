package catalog

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCatalogTypeColorsUseDeclaredPalette is the gate #1396 asks for: a new
// type may reuse a colour already in TypePalette, but it may not invent a
// shade. Before this, three catalogue batches needed a human to diff colours
// by hand and a green suite said nothing about whether the next type added a
// twelfth purple.
func TestCatalogTypeColorsUseDeclaredPalette(t *testing.T) {
	cat := loadCat(t)
	for _, ty := range cat.Types {
		raw, ok := ty.UI["color"].(string)
		require.True(t, ok && strings.TrimSpace(raw) != "",
			"%s must declare a ui.color", ty.Name)
		require.True(t, IsTypePaletteColor(raw),
			"%s declares ui.color %q, which is not in the declared type palette — reuse an existing colour, or add a new one to TypePalette in palette.go deliberately", ty.Name, raw)
	}
}

// TestTypePaletteIsWellFormed keeps the declared set itself honest: every entry
// is an uppercase #RRGGBB hex and no entry is repeated. Without this, a
// lower-case or duplicated palette entry would pass membership while making the
// palette (and the UI's identity colours) ambiguous.
func TestTypePaletteIsWellFormed(t *testing.T) {
	hex := regexp.MustCompile(`^#[0-9A-F]{6}$`)
	seen := make(map[string]bool, len(TypePalette))
	for _, color := range TypePalette {
		require.Regexp(t, hex, color, "palette entry %q must be an uppercase #RRGGBB hex", color)
		require.False(t, seen[color], "palette colour %q is declared twice", color)
		seen[color] = true
	}
}

// TestTypePaletteIgnoresCase pins the comparison rule the gate promises: hex
// letter case does not change a colour, so a lower-case declaration is the same
// palette member rather than a new shade.
func TestTypePaletteIgnoresCase(t *testing.T) {
	require.True(t, IsTypePaletteColor("#8b5cf6"))
	require.True(t, IsTypePaletteColor(" #8B5CF6 "))
	require.False(t, IsTypePaletteColor("#8B5CF7"))
	require.False(t, IsTypePaletteColor(""))
}
