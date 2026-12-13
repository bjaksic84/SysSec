-- The audit action for re-enabling a disabled user on /admin/users (D-066).
-- A new migration rather than an edit of 00004, which make run databases have
-- applied already. Expand only: the previous version never writes it.
--
-- One statement swaps the check, and NOT VALID skips checking the existing
-- rows, so the table isn't scanned while it's locked against every insert
-- (D-067). Those rows passed the old check, whose actions this one keeps;
-- new rows are checked as usual.

-- +goose Up
ALTER TABLE audit_events
    DROP CONSTRAINT audit_events_action_check,
    ADD CONSTRAINT audit_events_action_check CHECK (action IN (
        'login.success', 'login.failure', 'user.create', 'user.disable', 'user.enable', 'user.role_change',
        'user.password_reset', 'room.archive', 'question.hide')) NOT VALID;
