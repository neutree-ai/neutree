-- The new values must commit before update_admin_permissions reads them.
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'gateway_policy:read';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'gateway_policy:write';
