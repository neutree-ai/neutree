-- finish_dataset copies the result of a succeeded build job into
-- dataset_contents and returns what the controller writes into status. It can
-- be repeated. result is 'ok', 'conflict' (the dataset was cancelled or
-- deleted, or has another job) or 'missing' (the job uploaded no content or no
-- dataset.json).
CREATE OR REPLACE FUNCTION api.finish_dataset(p_dataset_id INTEGER, p_job_id INTEGER)
RETURNS JSONB
LANGUAGE plpgsql
AS $$
DECLARE
    v_dataset api.datasets;
    v_content api.dataset_contents;
    v_info BYTEA;
BEGIN
    -- The lock makes a cancel or delete wait, or win and be seen here.
    SELECT * INTO v_dataset FROM api.datasets WHERE id = p_dataset_id FOR UPDATE;

    IF NOT FOUND
        OR (v_dataset.metadata).deletion_timestamp IS NOT NULL
        OR (v_dataset.spec).cancel
        OR (v_dataset.status).phase IS DISTINCT FROM 'Building'
        OR (v_dataset.status).job_id IS DISTINCT FROM p_job_id
        OR NOT EXISTS (SELECT 1 FROM api.jobs WHERE id = p_job_id AND (status).phase = 'Succeeded') THEN
        RETURN jsonb_build_object('result', 'conflict');
    END IF;

    SELECT data INTO v_info FROM api.job_artifacts WHERE job_id = p_job_id AND name = 'dataset.json';

    IF v_info IS NOT NULL THEN
        INSERT INTO api.dataset_contents (dataset_id, size, sha256, data)
        SELECT p_dataset_id, size, sha256, data
        FROM api.job_artifacts
        WHERE job_id = p_job_id AND name = 'content'
        ON CONFLICT (dataset_id) DO NOTHING;
    END IF;

    SELECT * INTO v_content FROM api.dataset_contents WHERE dataset_id = p_dataset_id;

    IF v_info IS NULL OR v_content.dataset_id IS NULL THEN
        RETURN jsonb_build_object('result', 'missing');
    END IF;

    RETURN jsonb_build_object(
        'result', 'ok',
        'content_sha256', v_content.sha256,
        'content_size', v_content.size,
        -- base64: the file comes from the job and may not be valid text.
        'info', encode(v_info, 'base64')
    );
END;
$$;

REVOKE ALL ON FUNCTION api.finish_dataset(INTEGER, INTEGER) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION api.finish_dataset(INTEGER, INTEGER) TO service_role;
