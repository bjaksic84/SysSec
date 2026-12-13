-- Polls, their options, participants and ballots (spec section 5): S2a's
-- lecturer side, and the tables S2b's participants and ballots write. Expand
-- only: S1d's code reads none of these tables. Enum-like columns are text with
-- CHECK constraints (D-042).
--
-- At most one open poll per room: a partial unique index. A ballot carries
-- its room, and references its poll and its participant together with that
-- room, so Postgres itself refuses a participant voting in another room's
-- poll. A ballot choice references its option together with the option's
-- poll, so Postgres refuses an option of another poll too. A participant's
-- ballots go with the participant (ON DELETE CASCADE) for purge-participants,
-- and poll_results, written on close, keeps the counts.

-- +goose Up
CREATE TABLE polls (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    room_id            uuid NOT NULL REFERENCES rooms (id),
    question           text NOT NULL CHECK (char_length(question) BETWEEN 1 AND 200),
    kind               text NOT NULL CHECK (kind IN ('single', 'multi')),
    max_choices        integer NOT NULL CHECK (max_choices BETWEEN 1 AND 10),
    status             text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'open', 'closed')),
    results_visibility text NOT NULL CHECK (results_visibility IN ('live', 'after_close', 'hidden')),
    position           integer NOT NULL,
    opened_at          timestamptz,
    closed_at          timestamptz,
    version            bigint NOT NULL DEFAULT 1,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT polls_single_one_choice CHECK (kind = 'multi' OR max_choices = 1),
    CONSTRAINT polls_id_room UNIQUE (id, room_id)
);

CREATE UNIQUE INDEX polls_one_open ON polls (room_id) WHERE status = 'open';
CREATE INDEX polls_room ON polls (room_id, position);

CREATE TABLE poll_options (
    id       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    poll_id  uuid NOT NULL REFERENCES polls (id),
    label    text NOT NULL CHECK (char_length(label) BETWEEN 1 AND 80),
    position integer NOT NULL,
    CONSTRAINT poll_options_id_poll UNIQUE (id, poll_id)
);

CREATE INDEX poll_options_poll ON poll_options (poll_id, position);

CREATE TABLE participants (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    room_id      uuid NOT NULL REFERENCES rooms (id),
    display_name text CHECK (char_length(display_name) BETWEEN 1 AND 40),
    created_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT participants_id_room UNIQUE (id, room_id)
);

CREATE INDEX participants_room ON participants (room_id);

CREATE TABLE ballots (
    poll_id        uuid NOT NULL,
    participant_id uuid NOT NULL,
    room_id        uuid NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (poll_id, participant_id),
    FOREIGN KEY (poll_id, room_id) REFERENCES polls (id, room_id),
    FOREIGN KEY (participant_id, room_id) REFERENCES participants (id, room_id) ON DELETE CASCADE
);

CREATE INDEX ballots_participant ON ballots (participant_id);

CREATE TABLE ballot_choices (
    poll_id        uuid NOT NULL,
    participant_id uuid NOT NULL,
    option_id      uuid NOT NULL,
    PRIMARY KEY (poll_id, participant_id, option_id),
    FOREIGN KEY (poll_id, participant_id) REFERENCES ballots (poll_id, participant_id) ON DELETE CASCADE,
    FOREIGN KEY (option_id, poll_id) REFERENCES poll_options (id, poll_id)
);

CREATE INDEX ballot_choices_option ON ballot_choices (option_id);

CREATE TABLE poll_results (
    poll_id     uuid PRIMARY KEY REFERENCES polls (id),
    counts      jsonb NOT NULL,
    voters      integer NOT NULL CHECK (voters >= 0),
    computed_at timestamptz NOT NULL DEFAULT now()
);
