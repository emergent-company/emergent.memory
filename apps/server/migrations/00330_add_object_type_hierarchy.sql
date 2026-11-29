-- +goose Up
-- Object-type hierarchy, step 1 of 2: the structural half.
--
-- This migration adds the parent edge and the retirement bookkeeping, collapses
-- exact duplicate names so the per-project uniqueness rule can be enforced, and
-- finally creates the unique index. It deliberately asserts nothing about the
-- *shape* of the tree: immediately after `parent_type` is added every row has a
-- NULL parent, so any project holding two or more types would fail an assertion
-- evaluated here. Parents are backfilled by the Go reconciliation that follows,
-- and write enforcement ships only after that has run.
--
-- Two distinct name collisions are treated differently, and the difference is
-- the whole point:
--
--   * Two rows with the SAME `type_name` are a duplicate, not a tree question.
--     The row the user most likely meant (highest schema_version, then latest
--     updated_at, then highest id) keeps the name; every other row is RETIRED IN
--     PLACE -- renamed to `<name>~superseded-<id>`, pointed at the winner,
--     stamped with `superseded_at`, and disabled. It is never deleted:
--     `project_object_schema_registry_versions.registry_id` is ON DELETE CASCADE
--     (00149), so deleting a loser would cascade-delete exactly the definitions
--     the uniqueness rule promises to preserve.
--
--   * Two LIVE rows whose names differ only in case (`Person` beside `person`)
--     BLOCK this migration. The unique index below cannot be created over that
--     pair, and neither picking a winner nor renaming a row is a safe automatic
--     answer: nothing in this change rewrites `kb.graph_objects.type`, so either
--     would strand one set of objects under a spelling the registry no longer
--     holds. Resolution is an explicit operator action run against this
--     pre-migration schema -- `emergent-schemaregistry` -- which reports what it
--     will do and changes nothing without `-confirm`. The failure below names the
--     project, both spellings and that command, and rolls back every step above
--     it, so a blocked upgrade leaves the schema untouched.
--
-- A single row that merely case-matches a catalogue name (`person` when the
-- catalogue spells it `Person`) is NOT a failure: the index is satisfied and
-- nothing is broken yet. Reporting it needs the embedded catalogue, which SQL
-- cannot read, so the Go reconciliation reports it instead of this migration
-- guessing.
--
-- `~` is reserved from declared type names (the CHECK below) because it is how a
-- retirement marks a spelling as archived. The reservation is forward-only: rows
-- already archived by this migration carry the marker by construction.

-- ---- 1. the parent edge and the retirement bookkeeping ---------------------

ALTER TABLE kb.project_object_schema_registry
    ADD COLUMN parent_type TEXT NULL,
    ADD COLUMN projected BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN superseded_by UUID NULL
        CONSTRAINT project_object_schema_registry_superseded_by_fkey
        REFERENCES kb.project_object_schema_registry (id) ON DELETE SET NULL,
    ADD COLUMN superseded_at TIMESTAMPTZ NULL;

COMMENT ON COLUMN kb.project_object_schema_registry.parent_type IS
    'Immediate parent type name, resolving within the project''s live types and terminating at the reserved root Thing. Backfilled by the hierarchy reconciliation, not by this migration.';
COMMENT ON COLUMN kb.project_object_schema_registry.projected IS
    'True when this row exists only to make a descendant''s ancestor chain resolvable (an ancestor projected from the catalogue rather than requested or installed). Projected rows are not offered to extraction.';
COMMENT ON COLUMN kb.project_object_schema_registry.superseded_at IS
    'When set, this row is retired: it is never listed, counted or resolved as a live type. Retired rows are kept so their definition history survives. `superseded_at IS NULL` is the definition of a live row.';
COMMENT ON COLUMN kb.project_object_schema_registry.superseded_by IS
    'The live row that replaced this one, when a duplicate spelling or name collision was resolved in its favour.';

ALTER TABLE kb.project_object_schema_registry_versions
    ADD COLUMN parent_type TEXT NULL;

-- ---- 2. the version trigger learns about the parent edge -------------------
--
-- `type_name` stays out of the snapshot condition on purpose: retiring a
-- duplicate renames its row, and a rename is not a new definition -- manufacturing
-- a version row for it would double the history the retirement exists to preserve.
-- `parent_type` IS in the condition: re-parenting changes the type's effective
-- property set, so it is a new version of the type.

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION kb.snapshot_object_type_version() RETURNS trigger AS $$
BEGIN
    IF (TG_OP = 'INSERT')
       OR (NEW.schema_version IS DISTINCT FROM OLD.schema_version)
       OR (NEW.json_schema IS DISTINCT FROM OLD.json_schema)
       OR (NEW.ui_config IS DISTINCT FROM OLD.ui_config)
       OR (NEW.extraction_config IS DISTINCT FROM OLD.extraction_config)
       OR (NEW.parent_type IS DISTINCT FROM OLD.parent_type) THEN
        INSERT INTO kb.project_object_schema_registry_versions
            (registry_id, project_id, type_name, schema_version, source, schema_id,
             json_schema, ui_config, extraction_config, enabled, discovery_confidence,
             description, namespace, created_by, created_at, parent_type)
        VALUES
            (NEW.id, NEW.project_id, NEW.type_name, NEW.schema_version, NEW.source, NEW.schema_id,
             NEW.json_schema, NEW.ui_config, NEW.extraction_config, NEW.enabled, NEW.discovery_confidence,
             NEW.description, NEW.namespace, NEW.created_by,
             COALESCE(NEW.updated_at, NEW.created_at, now()), NEW.parent_type)
        ON CONFLICT (registry_id, schema_version) DO UPDATE SET
            json_schema = EXCLUDED.json_schema,
            ui_config = EXCLUDED.ui_config,
            extraction_config = EXCLUDED.extraction_config,
            enabled = EXCLUDED.enabled,
            description = EXCLUDED.description,
            namespace = EXCLUDED.namespace,
            created_at = EXCLUDED.created_at,
            parent_type = EXCLUDED.parent_type;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- ---- 3. retire exact duplicates in place -----------------------------------
--
-- Grouping is on the EXACT name: two spellings that differ only in case are not
-- a duplicate to collapse and are refused by step 4 instead. Within a group the
-- winner is the row a reader would most plausibly mean; ties are broken by `id`
-- so the result is deterministic and does not depend on physical row order.
--
-- The archived spelling has to be free, and "free" means no row in the project
-- folds to the same name under lower() -- including a row this same pass archived
-- a moment ago, because two losers of one name differ only by their id suffix.
-- The loop probes and lengthens the id suffix until the candidate collides with
-- nothing, so the unique index created in step 5 is guaranteed to have been
-- satisfiable before it is attempted.

-- +goose StatementBegin
DO $$
DECLARE
    loser        RECORD;
    winner_id    UUID;
    candidate    TEXT;
    suffix_len   INT;
    nonce        INT;
    retired      INT := 0;
BEGIN
    FOR loser IN
        SELECT id, project_id, type_name
        FROM (
            SELECT id, project_id, type_name, updated_at,
                   ROW_NUMBER() OVER (
                       PARTITION BY project_id, type_name
                       ORDER BY schema_version DESC, updated_at DESC, id DESC
                   ) AS rn
            FROM kb.project_object_schema_registry
            WHERE superseded_at IS NULL
        ) ranked
        WHERE rn > 1
        ORDER BY project_id, type_name, id
    LOOP
        SELECT id INTO winner_id
        FROM (
            SELECT id, schema_version, updated_at,
                   ROW_NUMBER() OVER (
                       ORDER BY schema_version DESC, updated_at DESC, id DESC
                   ) AS rn
            FROM kb.project_object_schema_registry
            WHERE superseded_at IS NULL
              AND project_id = loser.project_id
              AND type_name = loser.type_name
        ) w
        WHERE rn = 1;

        suffix_len := 8;
        nonce := 0;
        LOOP
            candidate := loser.type_name || '~superseded-' ||
                         left(replace(loser.id::text, '-', ''), suffix_len);
            IF nonce > 0 THEN
                candidate := candidate || '-' || nonce;
            END IF;
            EXIT WHEN NOT EXISTS (
                SELECT 1
                FROM kb.project_object_schema_registry
                WHERE project_id = loser.project_id
                  AND lower(type_name) = lower(candidate)
            );
            IF suffix_len < 32 THEN
                suffix_len := suffix_len + 4;
            ELSE
                nonce := nonce + 1;
                IF nonce > 1000 THEN
                    RAISE EXCEPTION
                        '00330: cannot find a free archived spelling for type % (id %) in project %; rename the duplicate by hand, then re-run',
                        loser.type_name, loser.id, loser.project_id;
                END IF;
            END IF;
        END LOOP;

        UPDATE kb.project_object_schema_registry
        SET type_name     = candidate,
            superseded_by = winner_id,
            superseded_at = now(),
            enabled       = false
        WHERE id = loser.id;

        retired := retired + 1;
        RAISE NOTICE '00330: retired duplicate type % as % in project %',
            loser.type_name, candidate, loser.project_id;
    END LOOP;

    IF retired = 0 THEN
        RAISE INFO '00330: no exact duplicate type names found; nothing retired';
        RETURN;
    END IF;

    -- Every retired row must still be able to explain the definition it held:
    -- if its current schema_version has no snapshot, the retirement moved a
    -- definition that no longer exists anywhere. Fail rather than retire it,
    -- because the whole point of renaming instead of deleting is the history.
    IF EXISTS (
        SELECT 1
        FROM kb.project_object_schema_registry p
        WHERE p.superseded_at IS NOT NULL
          AND NOT EXISTS (
              SELECT 1
              FROM kb.project_object_schema_registry_versions v
              WHERE v.registry_id = p.id
                AND v.schema_version = p.schema_version
          )
    ) THEN
        RAISE EXCEPTION
            '00330: a retired duplicate type has no version snapshot for its current schema_version, so retiring it would lose a definition; the rows are listed by: SELECT id, project_id, type_name, schema_version FROM kb.project_object_schema_registry p WHERE p.superseded_at IS NOT NULL AND NOT EXISTS (SELECT 1 FROM kb.project_object_schema_registry_versions v WHERE v.registry_id = p.id AND v.schema_version = p.schema_version)';
    END IF;

    RAISE INFO '00330: retired % duplicate type row(s)', retired;
END
$$;
-- +goose StatementEnd

-- ---- 4. a case collision between two live rows blocks the migration --------
--
-- Runs AFTER the retirement, so only genuine case variants remain. Every
-- offending project is named in one failure rather than one project per attempt:
-- an operator with three blocked projects should not have to run the upgrade
-- three times to learn that.

-- +goose StatementBegin
DO $$
DECLARE
    offenders TEXT;
BEGIN
    SELECT string_agg(format('project %s: %s', project_id, names), E'\n  ' ORDER BY project_id)
    INTO offenders
    FROM (
        SELECT project_id, string_agg(pair, '; ' ORDER BY folded) AS names
        FROM (
            SELECT project_id,
                   lower(type_name) AS folded,
                   string_agg(type_name, ' and ' ORDER BY type_name) AS pair
            FROM kb.project_object_schema_registry
            WHERE superseded_at IS NULL
            GROUP BY project_id, lower(type_name)
            HAVING count(*) > 1
        ) pairs
        GROUP BY project_id
    ) blocked;

    IF offenders IS NOT NULL THEN
        RAISE EXCEPTION
            E'00330: these projects hold live object types whose names differ only in case, and the hierarchy migration cannot make type names unique over them:\n  %\nResolve each pair against this pre-migration schema with the operator command (report first, then apply):\n  emergent-schemaregistry -project <project-id>            -- report only\n  emergent-schemaregistry -project <project-id> -confirm   -- fold the pair\nand re-run this migration. The command refuses when a pack still offers the spelling it would retire, so fix that first if it says so. Nothing has been changed by this attempt.',
            offenders;
    END IF;
END
$$;
-- +goose StatementEnd

-- ---- 5. uniqueness, and the lookups the tree needs -------------------------

-- Case-insensitive uniqueness per project. `lower()` is the database's own
-- fold, so the index and any later `ON CONFLICT` agree with the check above;
-- Go folds catalogue names with strings.ToLower, which matches because every
-- catalogue name is ASCII.
CREATE UNIQUE INDEX IF NOT EXISTS uq_object_schema_registry_project_type_lower
    ON kb.project_object_schema_registry (project_id, lower(type_name));

-- Children of a type: the resolver's downward walk and the delete guard.
CREATE INDEX IF NOT EXISTS idx_object_schema_registry_project_parent
    ON kb.project_object_schema_registry (project_id, parent_type);

-- Live rows of a project: the predicate every live read carries.
CREATE INDEX IF NOT EXISTS idx_object_schema_registry_live_project
    ON kb.project_object_schema_registry (project_id)
    WHERE superseded_at IS NULL;

-- ---- 6. reserve `~` for retirement ----------------------------------------
--
-- A declared name may not contain `~`, so a retired spelling cannot be produced
-- by a user and the archive marker stays unambiguous. Existing retired rows are
-- allowed to carry it: the constraint is satisfied by `superseded_at IS NOT NULL`
-- alone, which is also what lets a future retirement archive any name.
--
-- NOT VALID on purpose, and deliberately never validated: the reservation is
-- forward-only. A row can already exist whose spelling collides with the archive
-- format (nothing forbade `~` before this migration), and validating the
-- constraint would fail the whole upgrade on it -- or, worse, invite this
-- migration to rename a live type, which is exactly the case canonicalisation
-- this change refuses to do. NOT VALID enforces the rule on every new insert and
-- every updated row while leaving such a legacy row alone.

ALTER TABLE kb.project_object_schema_registry
    ADD CONSTRAINT project_object_schema_registry_type_name_reserved_char
    CHECK (superseded_at IS NOT NULL OR strpos(type_name, '~') = 0) NOT VALID;

-- +goose Down
-- Rolls the structural half back completely. It DELETES the retired duplicate
-- rows, and their version history cascades with them (00149): that is the one
-- piece of this migration that cannot be undone, and it is why this down path is
-- for a failed rollout of the hierarchy, not for routine rollback. Rows retired
-- by the operator command are not restored either.

-- Restore the 00149 body first, so nothing references the column while it goes.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION kb.snapshot_object_type_version() RETURNS trigger AS $$
BEGIN
    IF (TG_OP = 'INSERT')
       OR (NEW.schema_version IS DISTINCT FROM OLD.schema_version)
       OR (NEW.json_schema IS DISTINCT FROM OLD.json_schema)
       OR (NEW.ui_config IS DISTINCT FROM OLD.ui_config)
       OR (NEW.extraction_config IS DISTINCT FROM OLD.extraction_config) THEN
        INSERT INTO kb.project_object_schema_registry_versions
            (registry_id, project_id, type_name, schema_version, source, schema_id,
             json_schema, ui_config, extraction_config, enabled, discovery_confidence,
             description, namespace, created_by, created_at)
        VALUES
            (NEW.id, NEW.project_id, NEW.type_name, NEW.schema_version, NEW.source, NEW.schema_id,
             NEW.json_schema, NEW.ui_config, NEW.extraction_config, NEW.enabled, NEW.discovery_confidence,
             NEW.description, NEW.namespace, NEW.created_by, COALESCE(NEW.updated_at, NEW.created_at, now()))
        ON CONFLICT (registry_id, schema_version) DO UPDATE SET
            json_schema = EXCLUDED.json_schema,
            ui_config = EXCLUDED.ui_config,
            extraction_config = EXCLUDED.extraction_config,
            enabled = EXCLUDED.enabled,
            description = EXCLUDED.description,
            namespace = EXCLUDED.namespace,
            created_at = EXCLUDED.created_at;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

ALTER TABLE kb.project_object_schema_registry
    DROP CONSTRAINT IF EXISTS project_object_schema_registry_type_name_reserved_char;

DROP INDEX IF EXISTS kb.uq_object_schema_registry_project_type_lower;
DROP INDEX IF EXISTS kb.idx_object_schema_registry_project_parent;
DROP INDEX IF EXISTS kb.idx_object_schema_registry_live_project;

DELETE FROM kb.project_object_schema_registry
WHERE superseded_at IS NOT NULL;

ALTER TABLE kb.project_object_schema_registry_versions
    DROP COLUMN IF EXISTS parent_type;

ALTER TABLE kb.project_object_schema_registry
    DROP COLUMN IF EXISTS superseded_at,
    DROP COLUMN IF EXISTS superseded_by,
    DROP COLUMN IF EXISTS projected,
    DROP COLUMN IF EXISTS parent_type;
