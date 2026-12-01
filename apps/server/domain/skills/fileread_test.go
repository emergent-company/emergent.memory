package skills

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadTextFile(t *testing.T) {
	t.Run("text is returned whole", func(t *testing.T) {
		got := ReadTextFile(&SkillFile{Path: "references/api.md", Content: []byte("# API\n"), Mode: FileModeData})
		assert.Equal(t, "references/api.md", got.Path)
		assert.Equal(t, 6, got.Size)
		assert.Equal(t, "# API\n", got.Content)
		assert.False(t, got.Binary)
		assert.False(t, got.Truncated)
		assert.Empty(t, got.Message)
	})

	t.Run("invalid UTF-8 is reported as binary, not inlined", func(t *testing.T) {
		got := ReadTextFile(&SkillFile{Path: "assets/blob.bin", Content: []byte{0xff, 0xfe, 0x00}})
		assert.True(t, got.Binary)
		assert.Empty(t, got.Content)
		assert.Equal(t, 3, got.Size)
		assert.NotEmpty(t, got.Message)
	})

	t.Run("a NUL byte is binary even though it is valid UTF-8", func(t *testing.T) {
		got := ReadTextFile(&SkillFile{Path: "assets/blob.bin", Content: []byte("abc\x00def")})
		assert.True(t, got.Binary)
		assert.Empty(t, got.Content)
	})

	t.Run("a file exactly at the cap is not truncated", func(t *testing.T) {
		body := strings.Repeat("a", MaxTextReadBytes)
		got := ReadTextFile(&SkillFile{Path: "big.txt", Content: []byte(body)})
		assert.False(t, got.Truncated)
		assert.Len(t, got.Content, MaxTextReadBytes)
	})

	t.Run("a larger file is truncated on a rune boundary", func(t *testing.T) {
		// Fill the cap minus one byte with ASCII, then a three-byte rune that
		// straddles the boundary.
		body := strings.Repeat("a", MaxTextReadBytes-1) + "☃" + strings.Repeat("b", 100)
		got := ReadTextFile(&SkillFile{Path: "big.txt", Content: []byte(body)})
		require.True(t, got.Truncated)
		assert.LessOrEqual(t, len(got.Content), MaxTextReadBytes)
		assert.True(t, utf8.ValidString(got.Content), "truncation must not split a rune")
		assert.Contains(t, got.Message, "truncated")
	})
}
