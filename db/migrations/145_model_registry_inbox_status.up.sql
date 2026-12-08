-- NEU-964: whether the registry's inbox/ could be prepared on its NFS store.
-- JSONB like stats, so the shape can grow without another migration. Every
-- writer of this composite must carry it forward (see model_registry.NextStatus).
ALTER TYPE api.model_registry_status ADD ATTRIBUTE inbox JSONB;
