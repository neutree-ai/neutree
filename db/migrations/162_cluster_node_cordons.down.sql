DROP TRIGGER IF EXISTS preserve_cluster_nodes ON api.clusters;
DROP FUNCTION IF EXISTS api.preserve_cluster_nodes();
ALTER TYPE api.cluster_spec DROP ATTRIBUTE IF EXISTS nodes;
