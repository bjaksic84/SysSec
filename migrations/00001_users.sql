-- Lecturers and admins (spec section 5). citext makes the email unique
-- regardless of case; it is a trusted extension, so the database owner can
-- create it without superuser rights.

-- +goose Up
CREATE EXTENSION IF NOT EXISTS citext;

CREATE TABLE users (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email         citext NOT NULL UNIQUE CHECK (char_length(email) BETWEEN 3 AND 254),
    password_hash text NOT NULL,
    role          text NOT NULL CHECK (role IN ('admin', 'lecturer')),
    display_name  text NOT NULL CHECK (char_length(display_name) BETWEEN 1 AND 80),
    disabled_at   timestamptz,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);
