package skills

import (
	"bytes"
	"unicode/utf8"
)

// MaxTextReadBytes is the cap on one text read through the sandbox-less
// surfaces: the skill tool's `path` argument and the MCP `skill-file-get` tool.
// A larger file is truncated and says so. The raw REST download is not capped
// beyond the per-file storage limit.
const MaxTextReadBytes = 64 * 1024

// TextFileRead is the result of reading one stored file as text. It is shared by
// both sandbox-less read paths so they cannot disagree about binary refusal or
// truncation.
type TextFileRead struct {
	Path      string `json:"path"`
	Size      int    `json:"size"`
	Mode      int    `json:"mode"`
	Content   string `json:"content,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Binary    bool   `json:"binary,omitempty"`
	Message   string `json:"message,omitempty"`
}

// ReadTextFile applies the one text-read contract: at most MaxTextReadBytes of
// valid UTF-8 text, and a binary file reported by path and size rather than
// inlined into the transcript.
func ReadTextFile(f *SkillFile) TextFileRead {
	out := TextFileRead{Path: f.Path, Size: len(f.Content), Mode: f.Mode}
	if isBinaryContent(f.Content) {
		out.Binary = true
		out.Message = "binary content is not returned as text; read it from the workspace path or download it"
		return out
	}
	body, truncated := truncateUTF8(f.Content, MaxTextReadBytes)
	out.Content = string(body)
	out.Truncated = truncated
	if truncated {
		out.Message = "content truncated at 64 KiB"
	}
	return out
}

// isBinaryContent reports whether bytes cannot be delivered as text: invalid
// UTF-8, or a NUL byte (which is valid UTF-8 but never text).
func isBinaryContent(b []byte) bool {
	return !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0
}

// truncateUTF8 cuts b to at most max bytes on a rune boundary, reporting whether
// anything was removed. The caller has already established that b is valid
// UTF-8, so only the final rune can be split.
func truncateUTF8(b []byte, max int) ([]byte, bool) {
	if len(b) <= max {
		return b, false
	}
	cut := b[:max]
	for len(cut) > 0 && !utf8.Valid(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut, true
}
