-- Permissions for the workspace-scoped Job resource.
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'job:read';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'job:create';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'job:update';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'job:delete';
