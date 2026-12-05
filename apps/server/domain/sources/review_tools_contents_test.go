package sources

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/mcp"
)

// TestWithheldLargeFileIsReadInByteRanges pins the #1821 fix end to end: a file
// GitHub returns without a patch (a large generated artifact) is readable through
// the repository contents API, in byte ranges that fit the result budget, and the
// verdict stays refused until every range has been returned.
func TestWithheldLargeFileIsReadInByteRanges(t *testing.T) {
	head := truncationHead
	body := strings.Repeat("0123456789", 10000) + "CATALOG-TAIL"
	api := newDiffReviewAPI(t, head, []map[string]any{
		// GitHub omits `patch` for an added file over its patch-size limit.
		{"filename": "catalog.json", "status": "added", "additions": 1, "deletions": 0},
	})
	api.contents["catalog.json"] = body
	client := api.client()
	h := &ReviewToolHandler{maxResultBytes: 60000}
	ctx := mcp.ContextWithNewToolResultCache(context.Background())

	first, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, prDiffArgs(head, map[string]any{"path": "catalog.json"}))
	require.NoError(t, err)
	require.Equal(t, true, first.StructuredContent["contentRead"])
	require.Equal(t, false, first.StructuredContent["fileComplete"], "one byte range is not the whole file")
	require.Equal(t, true, first.StructuredContent["truncated"])
	end, ok := first.StructuredContent["end"].(int)
	require.True(t, ok)
	require.Greater(t, end, 0)
	require.Less(t, end, len(body))
	require.Contains(t, first.Content[0].Text, "offset="+strconv.Itoa(end))
	require.NotContains(t, first.Content[0].Text, "CATALOG-TAIL")
	require.False(t, mcp.RunHasEvidence(ctx, diffFileEvidenceKey("owner/repo", 7, head, "catalog.json")),
		"a partial contents read must not certify the file as read")

	// The verdict is still refused: the body has not been read in full.
	_, err = h.executeReviewSubmit(ctx, client, "project-1", "owner/repo", nil, reviewSubmitArgs(head, "MERGE", "half read"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "catalog.json")
	reviews, _, _ := api.posted()
	require.Equal(t, 0, reviews)

	second, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		prDiffArgs(head, map[string]any{"path": "catalog.json", "offset": float64(end)}))
	require.NoError(t, err)
	require.Equal(t, 1, api.contentReads, "the next byte range must reuse this run's cached body instead of re-downloading it")
	require.Equal(t, true, second.StructuredContent["fileComplete"])
	require.Equal(t, false, second.StructuredContent["truncated"])
	require.Contains(t, second.Content[0].Text, "CATALOG-TAIL", "the continued read must reach the end of the file")
	require.True(t, mcp.RunHasEvidence(ctx, diffFileEvidenceKey("owner/repo", 7, head, "catalog.json")))

	_, err = h.executeReviewSubmit(ctx, client, "project-1", "owner/repo", nil, reviewSubmitArgs(head, "MERGE", "read in full"))
	require.NoError(t, err)
	reviews, _, _ = api.posted()
	require.Equal(t, 1, reviews)
}

// TestContentsReadNeedsEveryByteRange pins the union rule for a contents read:
// the range that starts in the middle of the file is not enough even when it
// reaches the end, because the earlier bytes were never observed.
func TestContentsReadNeedsEveryByteRange(t *testing.T) {
	head := truncationHead
	body := strings.Repeat("abcdefghij", 200) // 2000 bytes
	api := newDiffReviewAPI(t, head, []map[string]any{
		{"filename": "catalog.json", "status": "added", "additions": 1, "deletions": 0},
	})
	api.contents["catalog.json"] = body
	client := api.client()
	h := &ReviewToolHandler{}
	ctx := mcp.ContextWithNewToolResultCache(context.Background())
	key := diffFileEvidenceKey("owner/repo", 7, head, "catalog.json")

	tail, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		prDiffArgs(head, map[string]any{"path": "catalog.json", "offset": float64(1000), "limit": float64(1000)}))
	require.NoError(t, err)
	require.Equal(t, false, tail.StructuredContent["fileComplete"], "a middle range is not the whole file")
	require.False(t, mcp.RunHasEvidence(ctx, key))

	headRead, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		prDiffArgs(head, map[string]any{"path": "catalog.json", "offset": float64(0), "limit": float64(1000)}))
	require.NoError(t, err)
	require.Equal(t, true, headRead.StructuredContent["fileComplete"], "the two ranges together cover the file")
	require.True(t, mcp.RunHasEvidence(ctx, key))
}

// TestContentsReadRefusesNonTextBody pins the fail-closed half: a file GitHub
// withheld whose bytes are binary cannot be reviewed as text, so the read is a
// validation error and records no evidence.
func TestContentsReadRefusesNonTextBody(t *testing.T) {
	head := truncationHead
	api := newDiffReviewAPI(t, head, []map[string]any{
		{"filename": "asset.dat", "status": "modified", "additions": 3, "deletions": 0},
	})
	api.contents["asset.dat"] = "\x00\x01\x02binary"
	client := api.client()
	h := &ReviewToolHandler{}
	ctx := mcp.ContextWithNewToolResultCache(context.Background())

	_, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, prDiffArgs(head, map[string]any{"path": "asset.dat"}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "not text")
	require.False(t, mcp.RunHasEvidence(ctx, diffFileEvidenceKey("owner/repo", 7, head, "asset.dat")))
}

// TestContentRangeArgumentsAreValidated refuses range arguments that cannot mean
// anything instead of silently ignoring them (which would make a partial read
// look like a complete one).
func TestContentRangeArgumentsAreValidated(t *testing.T) {
	head := truncationHead
	api := newDiffReviewAPI(t, head, []map[string]any{
		{"filename": "catalog.json", "status": "added", "additions": 1, "deletions": 0},
		{"filename": "small.go", "status": "modified", "additions": 1, "deletions": 0, "patch": "@@ -1 +1 @@\n-a\n+b"},
	})
	api.contents["catalog.json"] = "tiny body"
	client := api.client()
	h := &ReviewToolHandler{}
	ctx := mcp.ContextWithNewToolResultCache(context.Background())

	// A range without a selected file.
	_, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, prDiffArgs(head, map[string]any{"offset": float64(1)}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "require path=<file>")

	// A range for a file whose patch renders normally.
	_, err = h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		prDiffArgs(head, map[string]any{"path": "small.go", "offset": float64(1)}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "apply only to a file GitHub returned no renderable patch")

	// A zero-byte limit.
	_, err = h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		prDiffArgs(head, map[string]any{"path": "catalog.json", "limit": float64(0)}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be a positive byte count")

	// A negative offset.
	_, err = h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		prDiffArgs(head, map[string]any{"path": "catalog.json", "offset": float64(-1)}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "offset -1 is negative")

	// An offset past the end of the file.
	_, err = h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		prDiffArgs(head, map[string]any{"path": "catalog.json", "offset": float64(9999)}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "at or past the end")

	// A range needs the pull request number to select the pull request diff.
	_, err = h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		map[string]any{"repo": "owner/repo", "head_sha": head, "path": "catalog.json", "offset": float64(1)})
	require.Error(t, err)
	require.Contains(t, err.Error(), "pass the pull request number")
}

// TestContentsReadBacksOffToUTF8Boundary pins the #1891 display fix: a byte-range
// read whose budget lands in the middle of a multibyte rune backs the emitted end
// off to the rune start instead of stranding a continuation byte. Coverage stays
// exact: the next offset continues from the backed-off byte and the two ranges
// still cover the file.
func TestContentsReadBacksOffToUTF8Boundary(t *testing.T) {
	head := truncationHead
	// The first read's chunk is the whole diff budget less the header reserve; the
	// rune below straddles that boundary.
	boundary := maxDiffBytes - contentReadHeaderReserve
	body := strings.Repeat("a", boundary-1) + "\u00e9" + strings.Repeat("z", 1000)
	api := newDiffReviewAPI(t, head, []map[string]any{
		{"filename": "catalog.json", "status": "added", "additions": 1, "deletions": 0},
	})
	api.contents["catalog.json"] = body
	client := api.client()
	h := &ReviewToolHandler{}
	ctx := mcp.ContextWithNewToolResultCache(context.Background())
	key := diffFileEvidenceKey("owner/repo", 7, head, "catalog.json")

	first, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, prDiffArgs(head, map[string]any{"path": "catalog.json"}))
	require.NoError(t, err)
	end, ok := first.StructuredContent["end"].(int)
	require.True(t, ok)
	require.Equal(t, boundary-1, end, "the emitted end must back off to the start of the multibyte rune")
	require.True(t, utf8.ValidString(first.Content[0].Text), "a byte-range read must never emit a partial rune")
	require.NotContains(t, first.Content[0].Text, "\u00e9", "the split rune belongs to the next range")
	require.Contains(t, first.Content[0].Text, "offset="+strconv.Itoa(end))
	require.Equal(t, false, first.StructuredContent["fileComplete"])
	require.False(t, mcp.RunHasEvidence(ctx, key))

	second, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		prDiffArgs(head, map[string]any{"path": "catalog.json", "offset": float64(end)}))
	require.NoError(t, err)
	require.True(t, utf8.ValidString(second.Content[0].Text))
	require.Contains(t, second.Content[0].Text, "\u00e9", "the continued read starts at the rune the first range backed off from")
	require.Equal(t, true, second.StructuredContent["fileComplete"], "the backed-off range and its continuation must cover the file")
	require.True(t, mcp.RunHasEvidence(ctx, key))
}

// TestMultiFileSelectionWithAWithheldFileMustReadItAlone pins that a contents
// fallback is never mixed into a multi-file payload: the caller is told to read
// the withheld file on its own so every byte of it is accounted for.
func TestMultiFileSelectionWithAWithheldFileMustReadItAlone(t *testing.T) {
	head := truncationHead
	api := newDiffReviewAPI(t, head, []map[string]any{
		{"filename": "catalog.json", "status": "added", "additions": 1, "deletions": 0},
		{"filename": "small.go", "status": "modified", "additions": 1, "deletions": 0, "patch": "@@ -1 +1 @@\n-a\n+b"},
	})
	api.contents["catalog.json"] = "tiny body"
	client := api.client()
	h := &ReviewToolHandler{}
	ctx := mcp.ContextWithNewToolResultCache(context.Background())

	_, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil,
		prDiffArgs(head, map[string]any{"files": []any{"catalog.json", "small.go"}}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "catalog.json")
	require.Contains(t, err.Error(), "on its own")
	require.Contains(t, err.Error(), fmt.Sprintf(`path=%q`, "catalog.json"))
}
