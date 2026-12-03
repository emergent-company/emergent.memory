package mcp

// githubAppToolDefinitions is the static catalog entry for the GitHub review
// tools. They are static (not project-conditional) so the builtin tool pool
// seeded by mcpregistry can resolve them for review agents; execution still
// requires an enabled installation and a same-run diff of the exact SHA.
func githubAppToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:         "github-pr-diff",
			AgentOnly:    true,
			Description:  "Read the changed files of a GitHub pull request at one commit SHA (or, without a pull request number, one commit's own diff for context). Review the exact SHA named by the review subject; do not assume the PR's current head. The result marks itself truncated when a patch or the whole payload was cut; re-fetch the missing files with the path (or files) argument to read them in full before submitting a verdict. A changed file whose patch GitHub withheld (a large added file or generated artifact) is read from the repository contents API when you name it with path; a file larger than one result is returned in byte ranges that you continue with offset. A withheld change that also removes lines cannot be certified from its head body and must be split so its patch is returned. When the payload was cut and you need to know which files are missing, pass list_files=true for a path listing with no patch text (a listing records no review evidence).",
			OutputSchema: objectOutputSchema(),
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"repo":     {Type: "string", Description: "Repository as owner/name"},
					"head_sha": {Type: "string", Description: "Commit SHA to review (the reviewed head)"},
					"number":   {Type: "number", Description: "Pull request number. When omitted, the run's verified review subject supplies it; only a diff with a number is review evidence."},
					"path":     {Type: "string", Description: "Optional changed file path to render on its own, at the whole-result budget. Use it when the previous result marked that file truncated, or when the result said GitHub returned no patch for it: such a file is read from the repository contents API, whole or in the byte range named by offset/limit. A withheld change that also removes lines cannot be read this way; split the change so its patch is returned."},
					"files": {
						Type:        "array",
						Description: "Optional changed file paths to render instead of the whole diff, at the whole-result budget.",
						Items:       &PropertySchema{Type: "string"},
					},
					"list_files": {
						Type:        "boolean",
						Description: "Return only the changed file paths of that SHA, numbered, with status and line counts and no patch text. Use it when the diff payload was truncated and you need the complete list of files to re-fetch. It records no review evidence, so it cannot authorize a verdict on its own. Cannot be combined with path or files. A path too long for its line is marked with … and its exact name is carried in structuredContent.exactPaths.",
					},
					"list_offset": {
						Type:        "number",
						Description: "With list_files: skip this many entries. A listing that was cut ends by naming the list_offset that continues it.",
					},
					"offset": {
						Type:        "number",
						Description: "With path naming a file GitHub returned no patch for whose change only adds lines: the byte offset to continue from. A contents-API read larger than the result budget ends by naming the offset that continues it. The file counts as read only once every byte range has been returned.",
					},
					"limit": {
						Type:        "number",
						Description: "With path naming a file GitHub returned no patch for: the maximum number of bytes to return. Optional; defaults to as much as the result budget allows.",
					},
				},
				Required: []string{"repo", "head_sha"},
			},
		},
		{
			Name:         "github-review-submit",
			AgentOnly:    true,
			Description:  "Submit a review verdict for a GitHub pull request at an exact commit SHA. Posts the review, a head-bound `reviewed` check, and the `Reviewed-SHA` merge-guard marker. Fails closed if the PR head moved or the full diff of every changed file was not read in this run.",
			OutputSchema: objectOutputSchema(),
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"repo":     {Type: "string", Description: "Repository as owner/name"},
					"number":   {Type: "number", Description: "Pull request number"},
					"head_sha": {Type: "string", Description: "Reviewed commit SHA"},
					"verdict":  {Type: "string", Description: "MERGE or CHANGES_REQUESTED", Enum: []string{"MERGE", "CHANGES_REQUESTED"}},
					"summary":  {Type: "string", Description: "Review summary, including blocking findings when rejecting"},
				},
				Required: []string{"repo", "number", "head_sha", "verdict", "summary"},
			},
		},
	}
}
