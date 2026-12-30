-- Support unsettled and partial provider usage accounting for interrupted streams.

ALTER TABLE api.api_usage_records ALTER COLUMN usage_amount DROP NOT NULL;
ALTER TABLE api.api_usage_records ADD COLUMN usage_source TEXT NOT NULL DEFAULT 'provider_final';
ALTER TABLE api.api_usage_records ADD COLUMN stream_state TEXT;
ALTER TABLE api.api_usage_records ADD COLUMN provider_request_id TEXT;
ALTER TABLE api.api_usage_records ADD CONSTRAINT api_usage_records_settlement_check CHECK (
    (usage_source = 'unsettled' AND usage_amount IS NULL)
    OR (usage_source IN ('provider_final', 'provider_partial') AND usage_amount IS NOT NULL)
);

DROP FUNCTION IF EXISTS api.record_api_usage(
    UUID, TEXT, INTEGER, TEXT, TEXT, TEXT,
    INTEGER, INTEGER, INTEGER, INTEGER, INTEGER, DOUBLE PRECISION, TEXT
);

CREATE FUNCTION api.record_api_usage(
    p_api_key_id UUID,
    p_request_id TEXT,
    p_usage_amount INTEGER,
    p_endpoint_name TEXT DEFAULT NULL,
    p_endpoint_type TEXT DEFAULT NULL,
    p_model_name TEXT DEFAULT NULL,
    p_prompt_tokens INTEGER DEFAULT NULL,
    p_completion_tokens INTEGER DEFAULT NULL,
    p_cache_read_tokens INTEGER DEFAULT NULL,
    p_cache_creation_tokens INTEGER DEFAULT NULL,
    p_reasoning_tokens INTEGER DEFAULT NULL,
    p_cost_usd DOUBLE PRECISION DEFAULT NULL,
    p_message_id TEXT DEFAULT NULL,
    p_usage_source TEXT DEFAULT 'provider_final',
    p_stream_state TEXT DEFAULT NULL,
    p_provider_request_id TEXT DEFAULT NULL
) RETURNS JSONB
LANGUAGE plpgsql
SECURITY DEFINER
AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM api.api_keys WHERE id = p_api_key_id) THEN
        RETURN jsonb_build_object(
            'success', false,
            'error', format('Invalid API key: %s', p_api_key_id),
            'request_id', p_request_id
        );
    END IF;

    INSERT INTO api.api_usage_records (
        api_key_id, request_id, usage_amount, endpoint_name, endpoint_type, model_name,
        prompt_tokens, completion_tokens, cache_read_tokens, cache_creation_tokens,
        reasoning_tokens, cost_usd, message_id, usage_source, stream_state, provider_request_id,
        created_at
    ) VALUES (
        p_api_key_id, p_request_id, p_usage_amount, p_endpoint_name, p_endpoint_type, p_model_name,
        p_prompt_tokens, p_completion_tokens, p_cache_read_tokens, p_cache_creation_tokens,
        p_reasoning_tokens, p_cost_usd, NULLIF(p_message_id, ''),
        COALESCE(NULLIF(p_usage_source, ''), 'provider_final'),
        NULLIF(p_stream_state, ''), NULLIF(p_provider_request_id, ''), now()
    );

    RETURN jsonb_build_object(
        'success', true,
        'api_key_id', p_api_key_id,
        'request_id', p_request_id,
        'usage_source', COALESCE(NULLIF(p_usage_source, ''), 'provider_final'),
        'usage_recorded', p_usage_amount
    );

EXCEPTION
    WHEN unique_violation THEN
        RETURN jsonb_build_object(
            'success', true, 'duplicate', true,
            'api_key_id', p_api_key_id, 'request_id', p_request_id, 'usage_recorded', 0
        );
    WHEN foreign_key_violation OR integrity_constraint_violation OR data_exception THEN
        RETURN jsonb_build_object(
            'success', false, 'error', SQLERRM,
            'api_key_id', p_api_key_id, 'request_id', p_request_id
        );
    WHEN OTHERS THEN
        RAISE EXCEPTION USING
            ERRCODE = 'PT503',
            MESSAGE = format('usage not recorded: %s', SQLERRM),
            DETAIL = SQLSTATE;
END;
$$;

REVOKE ALL ON FUNCTION api.record_api_usage(
    UUID, TEXT, INTEGER, TEXT, TEXT, TEXT,
    INTEGER, INTEGER, INTEGER, INTEGER, INTEGER, DOUBLE PRECISION, TEXT,
    TEXT, TEXT, TEXT
) FROM PUBLIC, anonymous, api_user;
GRANT EXECUTE ON FUNCTION api.record_api_usage(
    UUID, TEXT, INTEGER, TEXT, TEXT, TEXT,
    INTEGER, INTEGER, INTEGER, INTEGER, INTEGER, DOUBLE PRECISION, TEXT,
    TEXT, TEXT, TEXT
) TO service_role;


CREATE OR REPLACE FUNCTION api.aggregate_usage_records(
    p_older_than TIMESTAMP WITH TIME ZONE DEFAULT NULL
)
RETURNS INTEGER
LANGUAGE plpgsql
SECURITY DEFINER
AS $$
DECLARE
    v_count INTEGER := 0;
    v_record RECORD;
    v_daily_record RECORD;
    v_daily_found BOOLEAN;
    v_date DATE;
    v_dimension_key TEXT;
    v_detail_key TEXT;
    v_metadata api.metadata;
    v_workspace TEXT;
    v_entry JSONB;
    v_new_detail JSONB;
BEGIN
    IF p_older_than IS NULL THEN
        p_older_than := now();
    END IF;

    PERFORM pg_advisory_xact_lock(hashtext('api.aggregate_usage_records'));

    FOR v_record IN
        SELECT
            id,
            api_key_id,
            date_trunc('day', created_at)::date AS usage_date,
            COALESCE(endpoint_name, 'unknown') AS endpoint_name,
            endpoint_type,
            model_name,
            usage_amount,
            prompt_tokens,
            completion_tokens,
            cache_read_tokens,
            cache_creation_tokens,
            reasoning_tokens,
            cost_usd
        FROM api.api_usage_records
        WHERE
            is_aggregated = false AND
            usage_amount IS NOT NULL AND
            created_at < p_older_than
        ORDER BY created_at
    LOOP
        v_date := v_record.usage_date;
        v_dimension_key := v_record.endpoint_name;

        v_detail_key := NULL;
        IF v_record.endpoint_type IS NOT NULL THEN
            v_detail_key := v_record.endpoint_type || '|' || v_record.endpoint_name || '|' || COALESCE(v_record.model_name, '');
        END IF;

        SELECT (ak.metadata).workspace INTO v_workspace
        FROM api.api_keys ak
        WHERE ak.id = v_record.api_key_id;

        SELECT
            id,
            ((spec).detailed_dimensional_usage) AS detailed_dimensional_usage
        INTO v_daily_record
        FROM api.api_daily_usage
        WHERE
            ((spec).api_key_id) = v_record.api_key_id AND
            ((spec).usage_date) = v_date;
        v_daily_found := FOUND;

        v_new_detail := NULL;
        IF v_daily_found THEN
            v_new_detail := v_daily_record.detailed_dimensional_usage;
        END IF;

        IF v_detail_key IS NOT NULL THEN
            v_entry := COALESCE(v_new_detail->v_detail_key, '{}'::jsonb);
            v_entry := v_entry || jsonb_build_object(
                'total', COALESCE((v_entry->>'total')::bigint, 0) + v_record.usage_amount,
                'prompt', COALESCE((v_entry->>'prompt')::bigint, 0) + COALESCE(v_record.prompt_tokens, 0),
                'completion', COALESCE((v_entry->>'completion')::bigint, 0) + COALESCE(v_record.completion_tokens, 0)
            ) || jsonb_strip_nulls(jsonb_build_object(
                'cache_read', COALESCE((v_entry->>'cache_read')::bigint, 0) + v_record.cache_read_tokens,
                'cache_creation', COALESCE((v_entry->>'cache_creation')::bigint, 0) + v_record.cache_creation_tokens,
                'reasoning', COALESCE((v_entry->>'reasoning')::bigint, 0) + v_record.reasoning_tokens,
                'cost_usd', COALESCE((v_entry->>'cost_usd')::numeric, 0) + v_record.cost_usd::numeric
            ));
            v_new_detail := jsonb_set(COALESCE(v_new_detail, '{}'::jsonb), ARRAY[v_detail_key], v_entry, true);
        END IF;

        IF NOT v_daily_found THEN
            v_metadata := ROW(
                'daily-usage-' || nextval('api.api_daily_usage_id_seq'::regclass),
                NULL,
                v_workspace,
                NULL,
                CURRENT_TIMESTAMP,
                CURRENT_TIMESTAMP,
                '{}'::json,
                '{}'::json
            )::api.metadata;

            INSERT INTO api.api_daily_usage (
                api_version, kind, metadata, spec, status
            ) VALUES (
                'v1',
                'ApiDailyUsage',
                v_metadata,
                ROW(
                    v_record.api_key_id,
                    v_date,
                    v_record.usage_amount,
                    jsonb_build_object(v_dimension_key, v_record.usage_amount),
                    v_new_detail
                )::api.api_daily_usage_spec,
                ROW(CURRENT_TIMESTAMP)::api.api_daily_usage_status
            );
        ELSE
            UPDATE api.api_daily_usage
            SET
                spec = ROW(
                    (spec).api_key_id,
                    (spec).usage_date,
                    ((spec).total_usage) + v_record.usage_amount,
                    jsonb_set(
                        (spec).dimensional_usage,
                        ARRAY[v_dimension_key],
                        to_jsonb(
                            COALESCE(((spec).dimensional_usage->>v_dimension_key)::bigint, 0) + v_record.usage_amount
                        ),
                        true
                    ),
                    v_new_detail
                )::api.api_daily_usage_spec,
                status = ROW(CURRENT_TIMESTAMP)::api.api_daily_usage_status
            WHERE id = v_daily_record.id;
        END IF;

        UPDATE api.api_usage_records
        SET is_aggregated = true
        WHERE id = v_record.id;

        v_count := v_count + 1;
    END LOOP;

    RETURN v_count;
END;
$$;

REVOKE ALL ON FUNCTION api.aggregate_usage_records(TIMESTAMP WITH TIME ZONE) FROM PUBLIC, anonymous, api_user;
GRANT EXECUTE ON FUNCTION api.aggregate_usage_records(TIMESTAMP WITH TIME ZONE) TO service_role;
