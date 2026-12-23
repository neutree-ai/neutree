ALTER TYPE api.cluster_spec ADD ATTRIBUTE nodes json;

CREATE FUNCTION api.preserve_cluster_nodes() RETURNS trigger AS $$
DECLARE
    updated api.cluster_spec := NEW.spec;
BEGIN
    IF (NEW.spec).nodes IS NULL OR json_typeof((NEW.spec).nodes) = 'null' THEN
        updated.nodes := (OLD.spec).nodes;
        NEW.spec := updated;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER preserve_cluster_nodes
BEFORE UPDATE OF spec ON api.clusters
FOR EACH ROW EXECUTE FUNCTION api.preserve_cluster_nodes();
