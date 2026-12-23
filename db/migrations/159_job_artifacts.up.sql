-- ----------------------
-- Job artifacts
-- ----------------------
-- Result files a job uploads through neutree-api. Rows go with their job.

CREATE TABLE api.job_artifacts (
    id BIGSERIAL PRIMARY KEY,
    job_id INTEGER NOT NULL REFERENCES api.jobs(id) ON DELETE CASCADE,
    workspace TEXT NOT NULL,
    name TEXT NOT NULL,
    content_type TEXT NOT NULL,
    size BIGINT NOT NULL,
    sha256 TEXT NOT NULL,
    data BYTEA NOT NULL,
    -- Set only for JSON files that parse, so results can be queried in SQL.
    data_json JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (job_id, name)
);

ALTER TABLE api.job_artifacts ENABLE ROW LEVEL SECURITY;

-- Writes have no policy: only neutree-api writes, as service_role.
CREATE POLICY "job artifact read policy" ON api.job_artifacts
    FOR SELECT
    USING (
        api.has_permission(auth.uid(), 'job:read', workspace)
    );

-- put_job_artifact writes one artifact in one transaction. The job row is
-- locked so concurrent uploads of the same job see each other's quota use.
-- It returns 'ok', 'not_found', 'conflict' (the job ended or is being
-- deleted), 'too_many_files' or 'quota_exceeded'.
CREATE OR REPLACE FUNCTION api.put_job_artifact(
    p_job_id INTEGER,
    p_name TEXT,
    p_content_type TEXT,
    p_data TEXT,
    p_sha256 TEXT,
    p_parse_json BOOLEAN,
    p_max_files INTEGER,
    p_max_total_bytes BIGINT
)
RETURNS TEXT
LANGUAGE plpgsql
AS $$
DECLARE
    v_job api.jobs;
    v_data BYTEA;
    v_json JSONB;
    v_count INTEGER;
    v_total BIGINT;
BEGIN
    SELECT * INTO v_job FROM api.jobs WHERE id = p_job_id FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'not_found';
    END IF;

    IF (v_job.metadata).deletion_timestamp IS NOT NULL
        OR (v_job.status).phase IN ('Succeeded', 'Failed', 'Cancelled', 'Deleted') THEN
        RETURN 'conflict';
    END IF;

    v_data := decode(p_data, 'base64');

    -- An upload with the same name replaces the old one, so it is not counted.
    SELECT COUNT(*), COALESCE(SUM(size), 0) INTO v_count, v_total
    FROM api.job_artifacts
    WHERE job_id = p_job_id AND name <> p_name;

    IF v_count + 1 > p_max_files THEN
        RETURN 'too_many_files';
    END IF;

    IF v_total + length(v_data) > p_max_total_bytes THEN
        RETURN 'quota_exceeded';
    END IF;

    IF p_parse_json THEN
        BEGIN
            v_json := convert_from(v_data, 'UTF8')::JSONB;
        EXCEPTION WHEN OTHERS THEN
            v_json := NULL;
        END;
    END IF;

    INSERT INTO api.job_artifacts (job_id, workspace, name, content_type, size, sha256, data, data_json)
    VALUES (p_job_id, (v_job.metadata).workspace, p_name, p_content_type, length(v_data), p_sha256, v_data, v_json)
    ON CONFLICT (job_id, name) DO UPDATE SET
        content_type = EXCLUDED.content_type,
        size = EXCLUDED.size,
        sha256 = EXCLUDED.sha256,
        data = EXCLUDED.data,
        data_json = EXCLUDED.data_json,
        updated_at = now();

    RETURN 'ok';
END;
$$;

REVOKE ALL ON FUNCTION api.put_job_artifact(INTEGER, TEXT, TEXT, TEXT, TEXT, BOOLEAN, INTEGER, BIGINT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION api.put_job_artifact(INTEGER, TEXT, TEXT, TEXT, TEXT, BOOLEAN, INTEGER, BIGINT) TO service_role;
