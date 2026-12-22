-- billing:manage gates the metering switches and price versions of a
-- workspace. Granted in 150: a new enum value cannot be used in the
-- transaction that adds it.
ALTER TYPE api.permission_action ADD VALUE IF NOT EXISTS 'billing:manage';
