-- The security audit log (spec section 5). Never secrets, question text or
-- IP addresses. The purge-audit job deletes events older than 365 days, by
-- the index on at.

-- +goose Up
CREATE TABLE audit_events (
    id            bigserial PRIMARY KEY,
    at            timestamptz NOT NULL DEFAULT now(),
    actor_user_id uuid REFERENCES users (id),
    action        text NOT NULL CHECK (action IN (
                      'login.success', 'login.failure', 'user.create', 'user.disable',
                      'user.role_change', 'room.archive', 'question.hide')),
    target        text,
    meta          jsonb NOT NULL DEFAULT '{}'
);

CREATE INDEX audit_events_at ON audit_events (at);
