-- Questions and their upvotes (spec section 5): S4's tables, written from
-- S4a (asking and moderating) and S4b (upvotes). Expand only: S3's code reads
-- neither table. Enum-like columns are text with CHECK constraints (D-042).
--
-- A question and an upvote carry their room, and reference their participant
-- together with it, so Postgres itself refuses another room's participant, as
-- for ballots (D-082). purge-participants (S5) deletes participants: their
-- questions stay, with participant_id cleared by SET NULL (participant_id),
-- which leaves room_id alone (Postgres 15 and later), and their upvotes go
-- with them; questions.upvotes keeps the count.
--
-- ask_key makes asking safe to retry: one question per participant and key.
-- Without a key from the client, Postgres draws one.

-- +goose Up
CREATE TABLE questions (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    room_id        uuid NOT NULL REFERENCES rooms (id),
    participant_id uuid,
    body           text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 280),
    status         text NOT NULL CHECK (status IN ('pending', 'visible', 'answered', 'hidden')),
    upvotes        integer NOT NULL DEFAULT 0 CHECK (upvotes >= 0),
    version        bigint NOT NULL DEFAULT 1,
    ask_key        uuid NOT NULL DEFAULT gen_random_uuid(),
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT questions_id_room UNIQUE (id, room_id),
    CONSTRAINT questions_ask_key UNIQUE (participant_id, ask_key),
    FOREIGN KEY (participant_id, room_id) REFERENCES participants (id, room_id) ON DELETE SET NULL (participant_id)
);

CREATE INDEX questions_room ON questions (room_id, created_at);

CREATE TABLE question_votes (
    question_id    uuid NOT NULL,
    participant_id uuid NOT NULL,
    room_id        uuid NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (question_id, participant_id),
    FOREIGN KEY (question_id, room_id) REFERENCES questions (id, room_id),
    FOREIGN KEY (participant_id, room_id) REFERENCES participants (id, room_id) ON DELETE CASCADE
);

CREATE INDEX question_votes_participant ON question_votes (participant_id);
