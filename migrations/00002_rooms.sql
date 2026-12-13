-- Rooms (spec section 5). The join code is six characters from the alphabet
-- without look-alikes (no 0, O, 1, I or L), unique among rooms that aren't
-- archived. Room settings have no defaults here: the code that creates a room
-- sets them. closed_at serves the worker jobs that act on rooms some time
-- after they closed (spec section 6).

-- +goose Up
CREATE TABLE rooms (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id         uuid NOT NULL REFERENCES users (id),
    title            text NOT NULL CHECK (char_length(title) BETWEEN 1 AND 120),
    code             text NOT NULL CHECK (code ~ '^[A-HJKMNP-Z2-9]{6}$'),
    status           text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'closed', 'archived')),
    qa_enabled       boolean NOT NULL,
    qa_moderation    text NOT NULL CHECK (qa_moderation IN ('pre', 'post')),
    names_allowed    boolean NOT NULL,
    last_activity_at timestamptz NOT NULL DEFAULT now(),
    closed_at        timestamptz,
    version          bigint NOT NULL DEFAULT 1,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX rooms_code_not_archived ON rooms (code) WHERE status <> 'archived';
CREATE INDEX rooms_owner ON rooms (owner_id, created_at DESC);
