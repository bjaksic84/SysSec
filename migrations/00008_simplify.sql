-- The simplification (D-149, D-152): the tables and columns of the features
-- steps 1 to 3 removed. Q&A, upvotes and display names (D-150), room activity
-- for the idle close (D-151), and disabled users (D-152).
--
-- A contract with no expand before it: spec section 5 drops a column only a
-- release after the code stops reading it, so two versions can share the
-- schema during a rolling update. Nothing is deployed yet, so no older
-- version reads these, and the release that stops reading them can drop them
-- (D-152). From the first deployment on, expand and contract apply again.
--
-- Forward only, like every migration here (D-039): undoing it is a new
-- migration that adds the columns back.

-- +goose Up
DROP TABLE question_votes;
DROP TABLE questions;

ALTER TABLE rooms
    DROP COLUMN qa_enabled,
    DROP COLUMN qa_moderation,
    DROP COLUMN names_allowed,
    DROP COLUMN last_activity_at;

ALTER TABLE participants DROP COLUMN display_name;

ALTER TABLE users DROP COLUMN disabled_at;
