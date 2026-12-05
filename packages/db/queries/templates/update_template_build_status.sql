-- name: UpdateEnvBuildStatus :exec
UPDATE "public"."env_builds"
SET status = @status,
    finished_at = @finished_at,
    reason = sqlc.narg(reason),
    version = @version
WHERE id = @build_id;

-- name: FailTemplateBuild :one
-- Several pollers watch the same build, and it keeps the first terminal outcome
-- recorded: a build that already ended is left as it is, and the result tells
-- the caller whether this write ended the build.
WITH failed AS (
    UPDATE "public"."env_builds"
    SET status = @status,
        finished_at = @finished_at,
        reason = sqlc.narg(reason),
        version = @version
    WHERE id = @build_id
      AND status_group NOT IN ('ready', 'failed')
    RETURNING id
)
SELECT EXISTS (SELECT 1 FROM failed) AS recorded;
