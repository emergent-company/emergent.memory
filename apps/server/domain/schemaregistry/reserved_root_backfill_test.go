package schemaregistry

// Unit tests for withoutReservedRootDeclaration, the payload rewrite the
// backfill's pack refresh applies. The DB test covers the array shape a pack
// install writes; the map shape (what the MCP and discovery writers store) and
// the refusal paths are only reachable here.

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

func declarationArray(entries ...string) json.RawMessage {
	out := "["
	for i, entry := range entries {
		if i > 0 {
			out += ","
		}
		out += entry
	}
	return json.RawMessage(out + "]")
}

func TestWithoutReservedRootDeclarationArrayForm(t *testing.T) {
	root := catalog.RootTypeName

	t.Run("removes the declaration and keeps the others in order", func(t *testing.T) {
		data := declarationArray(
			`{"name":"`+root+`","properties":{"name":{"type":"string"}}}`,
			`{"name":"Movie","parent":"`+root+`","properties":{}}`,
			`{"name":"Person","properties":{}}`,
		)

		out, changed, err := withoutReservedRootDeclaration(data)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, declarationArray(
			`{"name":"Movie","parent":"`+root+`","properties":{}}`,
			`{"name":"Person","properties":{}}`,
		), out, "the surviving declarations keep their order and their content")
	})

	t.Run("removes every occurrence", func(t *testing.T) {
		data := declarationArray(
			`{"name":"`+root+`","version":1}`,
			`{"name":"Movie"}`,
			`{"name":"`+root+`","version":2}`,
		)

		out, changed, err := withoutReservedRootDeclaration(data)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, declarationArray(`{"name":"Movie"}`), out)
	})

	t.Run("leaves a payload that does not declare it alone", func(t *testing.T) {
		data := declarationArray(`{"name":"Movie"}`, `{"name":"Person"}`)

		out, changed, err := withoutReservedRootDeclaration(data)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, data, out, "nothing is re-encoded when nothing is removed")
	})

	t.Run("keeps a case variant of the reserved spelling", func(t *testing.T) {
		data := declarationArray(`{"name":"movie"}`, `{"name":"`+strings.ToLower(root)+`"}`)

		out, changed, err := withoutReservedRootDeclaration(data)
		require.NoError(t, err)
		require.False(t, changed, "a case variant is a project type (D8), not the reserved root")
		require.Equal(t, data, out)
	})
}

func TestWithoutReservedRootDeclarationMapForm(t *testing.T) {
	root := catalog.RootTypeName

	t.Run("removes the key and keeps the others", func(t *testing.T) {
		data := json.RawMessage(fmt.Sprintf(
			`{"%s":{"properties":{}},"Movie":{"parent":"%s"},"Person":{}}`, root, root))

		out, changed, err := withoutReservedRootDeclaration(data)
		require.NoError(t, err)
		require.True(t, changed)

		var decoded map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(out, &decoded))
		require.Equal(t, map[string]json.RawMessage{
			"Movie":  json.RawMessage(fmt.Sprintf(`{"parent":"%s"}`, root)),
			"Person": json.RawMessage(`{}`),
		}, decoded)
	})

	t.Run("leaves a payload that does not declare it alone", func(t *testing.T) {
		data := json.RawMessage(`{"Movie":{},"Person":{}}`)

		out, changed, err := withoutReservedRootDeclaration(data)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, data, out)
	})

	t.Run("keeps a case variant of the reserved spelling", func(t *testing.T) {
		data := json.RawMessage(fmt.Sprintf(`{"%s":{},"Movie":{}}`, strings.ToLower(root)))

		out, changed, err := withoutReservedRootDeclaration(data)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, data, out)
	})
}

func TestWithoutReservedRootDeclarationRefusals(t *testing.T) {
	t.Run("an empty or null payload is left alone", func(t *testing.T) {
		for _, data := range []json.RawMessage{
			nil,
			json.RawMessage(``),
			json.RawMessage("  "),
			json.RawMessage("null"),
		} {
			out, changed, err := withoutReservedRootDeclaration(data)
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, data, out)
		}
	})

	t.Run("a payload in neither storage shape is refused", func(t *testing.T) {
		for _, data := range []json.RawMessage{
			json.RawMessage(`"Movie"`),
			json.RawMessage(`42`),
			json.RawMessage(`true`),
		} {
			_, _, err := withoutReservedRootDeclaration(data)
			require.Error(t, err, "a payload the writers cannot produce is a refusal, not a silent rewrite: %s", data)
		}
	})

	t.Run("undecodable JSON is refused", func(t *testing.T) {
		for _, data := range []json.RawMessage{
			json.RawMessage(`[{`),
			json.RawMessage(`{"Movie":`),
		} {
			_, _, err := withoutReservedRootDeclaration(data)
			require.Error(t, err)
		}
	})
}
