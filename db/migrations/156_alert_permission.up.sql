-- Permissions for alerts and AlertReceivers. Granted in 155: a new enum value
-- cannot be used in the transaction that adds it.
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'alert:read';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'alert:create';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'alert_receiver:read';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'alert_receiver:create';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'alert_receiver:update';
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'alert_receiver:delete';
