-- +goose Up
-- +goose StatementBegin

-- A new object may not be created under a type spelling the project has retired.
--
-- The object-type merge (POST /api/schema-registry/.../merge) and a plain
-- retirement both archive the registry row to `<name>~superseded-<id>` in the
-- merge's transaction. The merge retypes every row of the source type, but its
-- final count only closes the window up to the moment that count runs: an object
-- created after the count and committed before the merge commits is not seen,
-- and the merge then retires the spelling. The new object is stranded under a
-- type nothing offers, and no ledger records it, so an unmerge can never find it.
-- A retirement has the same window without even a pass to close it. (issue #2086)
--
-- Closing it needs the create and the retirement to serialise on the same thing,
-- so a create either commits before the retirement reads its registry row (and
-- the merge retypes it) or waits for the retirement to commit and then sees the
-- archived spelling. This trigger is that serialisation, at row granularity:
--
--   * The create takes FOR SHARE on the registry row(s) that could be its
--     spelling, live or archived, and holds it until its transaction ends.
--   * MergeType and RetireType take FOR UPDATE on the source registry row before
--     they retype or archive anything (lockRegistryRowForUpdate in
--     domain/schemaregistry). A create that starts first therefore blocks the
--     merge from reading its rows, and the merge's retype pass sees it; a create
--     that starts second blocks on the retirement and, when the retirement
--     commits, the locking read follows the row's update chain to the archived
--     spelling even though the insert statement's snapshot predates it.
--
-- The check is on a new *object* only: a later version of an object that already
-- exists under a retired spelling continues that object (retirement has never
-- retyped its objects), so it is not a creation and version > 1 is left alone.
--
-- A spelling with no registry row at all is still writable: types are not an
-- allowlist in this system (validation is advisory), and the guard only knows
-- about retirements. A spelling re-declared after its retirement has a live row
-- again and is writable too, exactly as `pkg/typeretirement` treats it.

CREATE OR REPLACE FUNCTION kb.guard_graph_object_type_not_retired() RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    -- pkg/typeretirement.Infix: the segment a retirement writes between the
    -- declared spelling and the row id. Kept literal here because SQL cannot
    -- import the Go constant; both are driven by migration 00330's archive shape.
    infix CONSTANT text := '~superseded-';
    spelling RECORD;
    matched_stored boolean := false;
    live boolean := false;
BEGIN
    IF NEW.version <> 1 THEN
        RETURN NEW;
    END IF;

    -- Both branches matter. lower(type_name) = lower(NEW.type) is the live row
    -- (or a row retired without being renamed); starts_with(...) is the archived
    -- spelling a retirement stores. The predicate must keep matching the row
    -- *after* the archive UPDATE so the locking read returns the new version;
    -- that is why the two spellings are one query and not a "live first, retired
    -- second" pair.
    FOR spelling IN
        SELECT type_name, superseded_at
        FROM kb.project_object_schema_registry
        WHERE project_id = NEW.project_id
          AND (
              lower(type_name) = lower(NEW.type)
              OR starts_with(lower(type_name), lower(NEW.type) || infix)
          )
        FOR SHARE
    LOOP
        matched_stored := true;
        IF spelling.superseded_at IS NULL AND lower(spelling.type_name) = lower(NEW.type) THEN
            live := true;
        END IF;
    END LOOP;

    IF matched_stored AND NOT live THEN
        -- The marker prefix is what domain/graph maps to a 409 instead of a 500.
        RAISE EXCEPTION
            'graph_object_type_retired: type "%" is retired in this project; a new object cannot be created under it',
            NEW.type
            USING ERRCODE = 'check_violation',
                  HINT = 'the type was merged or retired; create the object under the live type that replaced it';
    END IF;

    RETURN NEW;
END;
$$;

-- +goose StatementEnd
-- +goose StatementBegin

DROP TRIGGER IF EXISTS trg_graph_objects_type_not_retired ON kb.graph_objects;
CREATE TRIGGER trg_graph_objects_type_not_retired
    BEFORE INSERT ON kb.graph_objects
    FOR EACH ROW
    EXECUTE FUNCTION kb.guard_graph_object_type_not_retired();

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TRIGGER IF EXISTS trg_graph_objects_type_not_retired ON kb.graph_objects;
DROP FUNCTION IF EXISTS kb.guard_graph_object_type_not_retired();

-- +goose StatementEnd
