-- +goose Up
-- +goose StatementBegin
-- Supporting files of a skill bundle (issue #215 / openspec change
-- skill-bundles).
--
-- A skill is a directory: SKILL.md plus optional scripts/, references/ and
-- assets/. kb.skills.content holds the SKILL.md body; this table holds only the
-- siblings, keyed by their path relative to the skill directory, so a single
-- file read is one indexed lookup and a skill delete cascades.
--
-- Stored in Postgres rather than object storage because object storage is
-- optional per install (internal/storage Config.Enabled()) and a skill must
-- load on an install that has it disabled. Sizes are bounded by the caps below
-- and by the server's configurable bundle limits.
--
-- mode is normalised by ingestion to 0644 (data) or 0755 (executable); no
-- other permission bit is representable, so a bundle cannot ship setuid/setgid
-- or a group-writable executable.
CREATE TABLE kb.skill_files (
    skill_id   UUID        NOT NULL REFERENCES kb.skills(id) ON DELETE CASCADE,
    path       TEXT        NOT NULL,
    content    BYTEA       NOT NULL,
    size       INTEGER     NOT NULL,
    mode       INTEGER     NOT NULL DEFAULT 420,
    sha256     TEXT        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT skill_files_pkey PRIMARY KEY (skill_id, path),
    -- Contained relative POSIX path. Full validation lives in Go
    -- (domain/skills/validation.go); these are the defence-in-depth checks that
    -- must hold whatever writes the row.
    CONSTRAINT skill_files_path_relative CHECK (path <> '' AND left(path, 1) <> '/'),
    CONSTRAINT skill_files_path_no_dot_segments CHECK (path !~ '(^|/)\.\.?(/|$)'),
    CONSTRAINT skill_files_path_no_backslash CHECK (strpos(path, '\') = 0),
    CONSTRAINT skill_files_path_no_control CHECK (path !~ '[[:cntrl:]]'),
    -- 16 MiB is the ceiling domain/skills.MaxFileBytesCeiling mirrors. The
    -- deployment cap (SKILL_MAX_FILE_SIZE_BYTES, 1 MiB by default) is enforced in
    -- Go; this is the largest row the table will ever hold.
    CONSTRAINT skill_files_size_check CHECK (size >= 0 AND size <= 16777216),
    CONSTRAINT skill_files_mode_check CHECK (mode IN (420, 493))
);

COMMENT ON TABLE kb.skill_files IS
    'Supporting files of a skill bundle; the SKILL.md body stays in kb.skills.content.';
COMMENT ON COLUMN kb.skill_files.path IS
    'Path relative to the skill directory (e.g. scripts/run.sh); never SKILL.md.';
COMMENT ON COLUMN kb.skill_files.mode IS
    'Normalised POSIX mode: 420 (0644) or 493 (0755).';
COMMENT ON COLUMN kb.skill_files.sha256 IS
    'Lowercase hex SHA-256 of content, computed server-side.';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS kb.skill_files;
-- +goose StatementEnd
