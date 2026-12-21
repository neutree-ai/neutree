-- Permissions for the workspace-scoped Benchmark resource.
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'benchmark:read';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'benchmark:create';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'benchmark:update';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'benchmark:delete';
