-- Permissions for the workspace-scoped Dataset resource.
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'dataset:read';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'dataset:create';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'dataset:update';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'dataset:delete';
