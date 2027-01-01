-- Gives three errors a code of their own: the function bodies are those of
-- migrations 139, 049 and 120, only the codes differ.

-- 10330 stays with the query guard of the API proxy.
CREATE OR REPLACE FUNCTION api.identity_sources_sync_before_write()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_spec api.identity_source_spec := NEW.spec;
    v_sync api.identity_source_sync_spec;
    v_ldap api.identity_source_ldap_spec;
    v_ldap_sync api.identity_source_ldap_sync_spec;
    v_old_ldap_sync api.identity_source_ldap_sync_spec;
BEGIN
    IF v_spec IS NULL OR v_spec.type IS NULL THEN
        RETURN NEW;
    END IF;

    -- A write without sync keeps the stored one. "IS NULL" is also true for a
    -- composite whose attributes are all NULL, i.e. an empty object.
    IF TG_OP = 'UPDATE' AND v_spec.sync IS NULL THEN
        v_spec.sync := (OLD.spec).sync;
    END IF;

    IF TG_OP = 'UPDATE' AND v_spec.type = 'ldap' AND (OLD.spec).type = 'ldap'
        AND NOT (v_spec.ldap IS NULL) AND (v_spec.ldap).sync IS NULL THEN
        v_ldap := v_spec.ldap;
        v_ldap.sync := ((OLD.spec).ldap).sync;
        v_spec.ldap := v_ldap;
    END IF;

    v_sync := v_spec.sync;

    -- NOT (x IS NULL), not x IS NOT NULL: the latter is false for a composite
    -- with any NULL attribute.
    IF NOT (v_sync IS NULL) THEN
        -- 0 or NULL means the default.
        IF v_sync.interval <> 0 AND v_sync.interval < 60 THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10262","message": "spec.sync.interval must be at least 60 seconds","hint": "Every sync reads the whole directory; leave it empty for one hour"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        v_sync.enabled := COALESCE(v_sync.enabled, FALSE);
        v_sync.interval := COALESCE(NULLIF(v_sync.interval, 0), 3600);
        v_spec.sync := v_sync;
    END IF;

    IF v_spec.type = 'ldap' AND NOT (v_spec.ldap IS NULL) AND NOT ((v_spec.ldap).sync IS NULL) THEN
        v_ldap := v_spec.ldap;
        v_ldap_sync := v_ldap.sync;

        IF v_ldap_sync.page_size < 0 THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10262","message": "spec.ldap.sync.page_size must not be negative","hint": "Leave it empty for the default"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        IF position('{username}' IN COALESCE(v_ldap_sync.user_list_filter, '')) > 0 THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10262","message": "spec.ldap.sync.user_list_filter must not contain {username}","hint": "It selects every user to sync; leave it empty to use user_filter with {username} replaced by *"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        v_ldap_sync.org_unit_base_dn := NULLIF(btrim(v_ldap_sync.org_unit_base_dn), '');
        v_ldap_sync.org_unit_filter := NULLIF(btrim(v_ldap_sync.org_unit_filter), '');
        v_ldap_sync.org_unit_name_attribute := NULLIF(btrim(v_ldap_sync.org_unit_name_attribute), '');
        v_ldap_sync.group_base_dn := NULLIF(btrim(v_ldap_sync.group_base_dn), '');
        v_ldap_sync.group_filter := NULLIF(btrim(v_ldap_sync.group_filter), '');
        v_ldap_sync.group_name_attribute := NULLIF(btrim(v_ldap_sync.group_name_attribute), '');
        v_ldap_sync.group_member_attribute := NULLIF(btrim(v_ldap_sync.group_member_attribute), '');
        v_ldap_sync.user_list_filter := NULLIF(btrim(v_ldap_sync.user_list_filter), '');
        v_ldap_sync.disabled_user_filter := NULLIF(btrim(v_ldap_sync.disabled_user_filter), '');
        v_ldap_sync.page_size := NULLIF(v_ldap_sync.page_size, 0);

        -- Only a write that enables sync or changes its base DNs is checked, so
        -- rows saved before this rule, and status or requested_at writes to them, still work.
        IF COALESCE(v_sync.enabled, FALSE)
            AND v_ldap_sync.org_unit_base_dn IS NULL AND v_ldap_sync.group_base_dn IS NULL THEN
            IF TG_OP = 'UPDATE' AND (OLD.spec).type = 'ldap' AND NOT ((OLD.spec).ldap IS NULL) THEN
                v_old_ldap_sync := ((OLD.spec).ldap).sync;
            END IF;

            IF TG_OP = 'INSERT' OR NOT COALESCE(((OLD.spec).sync).enabled, FALSE)
                OR (NOT (v_old_ldap_sync IS NULL)
                AND (NULLIF(btrim(v_old_ldap_sync.org_unit_base_dn), '') IS NOT NULL
                     OR NULLIF(btrim(v_old_ldap_sync.group_base_dn), '') IS NOT NULL)) THEN
                RAISE sqlstate 'PGRST'
                    USING message = '{"code": "10369","message": "spec.ldap.sync needs org_unit_base_dn or group_base_dn","hint": "With sync enabled, set at least one of the department base DN and the team base DN; otherwise nothing is synced"}',
                    detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
            END IF;
        END IF;

        v_ldap.sync := v_ldap_sync;
        v_spec.ldap := v_ldap;
    END IF;

    NEW.spec := v_spec;

    RETURN NEW;
END;
$$;

-- 10206 stays with "model_caches.name cannot be modified".
CREATE OR REPLACE FUNCTION api.validate_cluster_config()
RETURNS TRIGGER AS $$
BEGIN
    -- Check if cluster type is valid
    IF (New.spec).type is NULL or trim((New.spec).type) = '' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10014","message": "spec.type is required","hint": "Provide cluster type"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    -- Check if image registry is provided
    IF (NEW.spec).image_registry IS NULL OR trim((NEW.spec).image_registry) = '' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10015","message": "spec.image_registry is required","hint": "Provide image registry"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    -- Check if config is provided
    IF (NEW.spec).config IS NULL THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10016","message": "spec.config is required","hint": "Provide cluster configuration"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    -- Validate SSH clusters
    IF (NEW.spec).type = 'ssh' THEN
        -- Check if ssh_config exists
        IF (NEW.spec).config->>'ssh_config' IS NULL THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10389","message": "ssh_config is required for SSH clusters","hint": "Provide ssh_config configuration"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check if provider exists
        IF (NEW.spec).config->'ssh_config'->>'provider' IS NULL THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10017","message": "ssh_config.provider is required for SSH clusters","hint": "Provide provider configuration"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check if head_ip exists in provider and is not empty
        IF (NEW.spec).config->'ssh_config'->'provider'->>'head_ip' IS NULL OR trim((NEW.spec).config->'ssh_config'->'provider'->>'head_ip') = '' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10018","message": "ssh_config.provider.head_ip is required for SSH clusters","hint": "Provide head_ip in provider configuration"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check if auth exists
        IF (NEW.spec).config->'ssh_config'->>'auth' IS NULL THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10019","message": "ssh_config.auth is required for SSH clusters","hint": "Provide auth configuration"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check if ssh_user exists
        IF (NEW.spec).config->'ssh_config'->'auth'->>'ssh_user' IS NULL OR trim((NEW.spec).config->'ssh_config'->'auth'->>'ssh_user') = '' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10020","message": "ssh_config.auth.ssh_user is required for SSH clusters","hint": "Provide ssh_user in auth configuration"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;
    END IF;

    -- Validate Kubernetes clusters
    IF (NEW.spec).type = 'kubernetes' THEN
        -- Check if kubernetes_config exists
        IF (NEW.spec).config->>'kubernetes_config' IS NULL THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10030","message": "kubernetes_config is required for Kubernetes clusters","hint": "Provide kubernetes_config configuration"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check for required kubeconfig fields
        IF (NEW.spec).config->'kubernetes_config'->>'kubeconfig' IS NULL OR trim((NEW.spec).config->'kubernetes_config'->>'kubeconfig') = '' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10021","message": "kubernetes_config.kubeconfig is required for Kubernetes clusters","hint": "Provide kubeconfig in kubernetes_config"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check for required router spec
        IF (NEW.spec).config->'kubernetes_config'->>'router' IS NULL THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10022","message": "kubernetes_config.router is required for Kubernetes clusters","hint": "Provide router in kubernetes_config"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check for required access_mode
        IF (NEW.spec).config->'kubernetes_config'->'router'->>'access_mode' IS NULL OR trim((NEW.spec).config->'kubernetes_config'->'router'->>'access_mode') = '' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10023","message": "kubernetes_config.router.access_mode is required for Kubernetes clusters","hint": "Provide router.access_mode in kubernetes_config"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check for required replicas
        -- Ensure replicas is an integer and >= 1
        -- Read as text, validate format, then cast safely
        DECLARE
            replicas_text TEXT := (NEW.spec).config->'kubernetes_config'->'router'->>'replicas';
            replicas_int  INTEGER;
        BEGIN
            IF replicas_text IS NULL OR trim(replicas_text) = '' THEN
                RAISE sqlstate 'PGRST'
                    USING message = '{"code": "10024","message": "kubernetes_config.router.replicas is required for Kubernetes clusters","hint": "Provide router.replicas in kubernetes_config"}',
                    detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
            END IF;

            -- Ensure the value is integer formatted (allow surrounding spaces)
            IF NOT replicas_text ~ '^\s*[0-9]+\s*$' THEN
                RAISE sqlstate 'PGRST'
                    USING message = '{"code": "10028","message": "kubernetes_config.router.replicas must be an integer","hint": "Provide integer value for router.replicas in kubernetes_config"}',
                    detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
            END IF;

            replicas_int := replicas_text::INTEGER;

            IF replicas_int < 1 THEN
                RAISE sqlstate 'PGRST'
                    USING message = '{"code": "10027","message": "kubernetes_config.router.replicas must be at least 1","hint": "Provide router.replicas >= 1 in kubernetes_config"}',
                    detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
            END IF;
        END;

        -- Check for required resources (router spec)
        IF (NEW.spec).config->'kubernetes_config'->'router'->>'resources' IS NULL THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10029","message": "kubernetes_config.router.resources is required for Kubernetes clusters","hint": "Provide router.resources in kubernetes_config"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check for required cpu fields
        IF (NEW.spec).config->'kubernetes_config'->'router'->'resources'->>'cpu' IS NULL OR trim((NEW.spec).config->'kubernetes_config'->'router'->'resources'->>'cpu') = '' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10025","message": "kubernetes_config.router.resources.cpu is required for Kubernetes clusters","hint": "Provide router.resources.cpu in kubernetes_config"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Validate cpu format follows Kubernetes convention (e.g., "500m", "2")
        IF NOT (NEW.spec).config->'kubernetes_config'->'router'->'resources'->>'cpu' ~ '^[0-9]+m?$' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10115","message": "kubernetes_config.router.resources.cpu must follow Kubernetes format (e.g., 500m, 2)","hint": "Provide cpu in correct format like 500m or 2"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Check for required memory fields (router spec)
        IF (NEW.spec).config->'kubernetes_config'->'router'->'resources'->>'memory' IS NULL OR trim((NEW.spec).config->'kubernetes_config'->'router'->'resources'->>'memory') = '' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10026","message": "kubernetes_config.router.resources.memory is required for Kubernetes clusters","hint": "Provide router.resources.memory in kubernetes_config"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        -- Validate memory format follows Kubernetes convention (e.g., 4Gi, 512Mi)
        IF NOT (NEW.spec).config->'kubernetes_config'->'router'->'resources'->>'memory' ~ '^[0-9]+([.][0-9]+)?(Ki|Mi|Gi|Ti|Pi|Ei|[kKMGTPE]i?)$' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10114","message": "kubernetes_config.router.resources.memory must follow Kubernetes format (e.g., 4Gi, 512Mi)","hint": "Provide memory in correct format like 4Gi, 512Mi, 2Ti"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- 10275 stays with an invalid spec.parent.
CREATE OR REPLACE FUNCTION api.org_units_before_delete()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM api.org_units c WHERE (c.spec).parent = (OLD.metadata).name) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10394","message": "An OrgUnit with children cannot be deleted","hint": "Set status.phase to Inactive instead"}',
            detail = '{"status": 409, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    RETURN OLD;
END;
$$;
