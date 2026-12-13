-- Revoking sessions and device cookies from Postgres (D-060), and the audit
-- action for glas admin reset-password. Expand only: S1b's code names the
-- columns it reads, so it keeps working against this schema.
--
-- sessions_valid_after moves forward on every password reset and disable. A
-- session is valid only while it carries the value its sign-in read; a device
-- cookie only if it was issued at or after it.
--
-- 00003 left the action check unnamed. On Postgres 16 its generated name is
-- audit_events_action_check (read from pg_constraint); the new check keeps
-- that name, now given explicitly.

-- +goose Up
ALTER TABLE users ADD COLUMN sessions_valid_after timestamptz;

ALTER TABLE audit_events DROP CONSTRAINT audit_events_action_check;
ALTER TABLE audit_events ADD CONSTRAINT audit_events_action_check CHECK (action IN (
    'login.success', 'login.failure', 'user.create', 'user.disable', 'user.role_change',
    'user.password_reset', 'room.archive', 'question.hide'));
