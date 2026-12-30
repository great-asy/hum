-- hum migration 0011: discussion threads, comments and version notes
-- (v0.3, DECISIONS D51; #197, #277).
--
-- Numbering: main has 0001 to 0009; 0010 belongs to the sessions and
-- activity work (#276), which only adds indexes and goes in first. goose
-- refuses a migration whose version is below one already applied, so
-- numbers follow merge order.
--
-- This migration adds:
--   * threads: one row per thread with its anchor (pinned when it was
--     created, never rewritten), the paths its visibility is decided on,
--     its state and who started it.
--   * comments: the comments of a thread; a deleted comment stays as a
--     tombstone with an empty body.
--   * version_notes: notes on main@N about a prefix. A deleted note is
--     removed; the audit log keeps who deleted which note.
-- The outbox keep time for the activity feed (D51) is not part of this
-- migration (#276).

-- +goose Up

CREATE TABLE threads (
  thread_id         text        PRIMARY KEY,
  anchor_kind       smallint    NOT NULL,
  draft_id          text        REFERENCES drafts (draft_id),
  draft_rev         integer,
  ref_id            smallint    REFERENCES refs (ref_id),
  seq               bigint,
  path              text,
  blob              bytea,
  line_from         integer,
  line_to           integer,
  paths             text[]      NOT NULL,
  state             smallint    NOT NULL DEFAULT 1,
  principal         text        NOT NULL,
  key_id            text,
  agent_session     text,
  actor             jsonb       NOT NULL,
  resolved_actor    jsonb,
  resolved_at       timestamptz,
  created_at        timestamptz NOT NULL,
  last_activity_at  timestamptz NOT NULL,
  CHECK (thread_id LIKE 'th\_%'),
  CHECK (anchor_kind BETWEEN 1 AND 4),
  CHECK (state IN (1, 2)),
  CHECK (anchor_kind <> 1 OR (draft_id IS NOT NULL AND path IS NULL)),
  CHECK (anchor_kind <> 2 OR (path IS NOT NULL AND blob IS NOT NULL AND line_from >= 1 AND line_to >= line_from
                              AND ((draft_id IS NULL AND seq IS NOT NULL) OR (draft_id IS NOT NULL AND draft_rev IS NOT NULL)))),
  CHECK (anchor_kind <> 3 OR (path IS NOT NULL AND seq IS NOT NULL AND draft_id IS NULL)),
  CHECK (anchor_kind <> 4 OR (path IS NOT NULL AND draft_id IS NULL)),
  CHECK ((state = 2) = (resolved_at IS NOT NULL))
);
COMMENT ON TABLE  threads IS 'Discussion threads (D51). The anchor columns are pinned at creation and never change; line positions at later versions are computed on read.';
COMMENT ON COLUMN threads.anchor_kind IS '1 draft (draft_id, draft_rev NULL = the whole draft), 2 line (path, blob, line_from-line_to at main@seq or at draft_id@r draft_rev), 3 version (main@seq, path = prefix), 4 path (file or directory, path).';
COMMENT ON COLUMN threads.ref_id IS 'Line the anchor version belongs to (1 = main) for line and version anchors; NULL otherwise.';
COMMENT ON COLUMN threads.paths IS 'What visibility is decided on, under the current policy: the anchor path or prefix; for draft anchors the declared paths of the draft when the thread was created. A key sees the thread only while it may read every entry (and, with draft_id set, the draft).';
COMMENT ON COLUMN threads.state IS '1 open, 2 resolved.';
COMMENT ON COLUMN threads.actor IS 'EventActor of the key that started the thread, with actor_kind.';
COMMENT ON COLUMN threads.agent_session IS 'agent_session of the starting key; with principal it decides who is the starter (D51).';
COMMENT ON COLUMN threads.last_activity_at IS 'Last comment or state change; GET /threads?updated_after filters on it.';
CREATE INDEX threads_draft ON threads (draft_id, thread_id) WHERE draft_id IS NOT NULL;
CREATE INDEX threads_path ON threads (path text_pattern_ops) WHERE path IS NOT NULL;
CREATE INDEX threads_activity ON threads (last_activity_at);

CREATE TABLE comments (
  comment_id     text        PRIMARY KEY,
  thread_id      text        NOT NULL REFERENCES threads (thread_id),
  principal      text        NOT NULL,
  key_id         text,
  agent_session  text,
  actor          jsonb       NOT NULL,
  body           text        NOT NULL,
  posted_on      text,
  edited_at      timestamptz,
  deleted_at     timestamptz,
  deleted_by     text,
  created_at     timestamptz NOT NULL,
  CHECK (comment_id LIKE 'cm\_%'),
  CHECK (deleted_at IS NULL OR body = ''),
  CHECK ((deleted_at IS NULL) = (deleted_by IS NULL))
);
COMMENT ON TABLE  comments IS 'Comments of a thread (D51), oldest first by comment_id (a ULID). A deleted comment keeps its row with an empty body (tombstone).';
COMMENT ON COLUMN comments.posted_on IS 'draft/d_...@rN for draft and draft-line anchors (the draft revision when posted), else main@<head> when posted.';
COMMENT ON COLUMN comments.deleted_by IS 'Principal of the key that deleted the comment.';
CREATE INDEX comments_thread ON comments (thread_id, comment_id);

CREATE TABLE version_notes (
  note_id        text        PRIMARY KEY,
  seq            bigint      NOT NULL,
  prefix         text        NOT NULL,
  body           text        NOT NULL,
  principal      text        NOT NULL,
  key_id         text,
  agent_session  text,
  actor          jsonb       NOT NULL,
  created_at     timestamptz NOT NULL,
  CHECK (note_id LIKE 'vn\_%'),
  CHECK (body <> '')
);
COMMENT ON TABLE  version_notes IS 'Notes on main@seq about prefix (D51). Immutable; DELETE /notes removes the row and the audit log keeps who deleted it.';
COMMENT ON COLUMN version_notes.prefix IS 'A file or a directory ending in "/" that existed at main@seq. Visibility: the key may read it now, as a file at that path.';
CREATE INDEX version_notes_seq ON version_notes (seq DESC, note_id DESC);
CREATE INDEX version_notes_prefix ON version_notes (prefix text_pattern_ops);

-- +goose Down
-- Dropping the tables loses every thread, comment and note; nothing else
-- references them. Their audit entries stay.
DROP TABLE IF EXISTS version_notes;
DROP TABLE IF EXISTS comments;
DROP TABLE IF EXISTS threads;
