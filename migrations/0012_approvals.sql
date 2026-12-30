-- hum migration 0012: review approvals per file (14.3, 6.6, v0.3; #286,
-- DECISIONS D52).
--
-- Numbering: 0010 and 0011 are taken by #283 and #284, still open when
-- this was written. goose refuses a migration whose version is below one
-- already applied, so numbers follow merge order; check again when
-- merging.
--
-- This migration adds:
--   * approvals: one row per review decision (approve or request changes)
--     on files of one draft revision. files maps each decided path to the
--     content hash it had at that revision ("sha256:<hex>", or null for a
--     deletion). A later revision never rewrites a row: whether an approval
--     still holds is decided on read by comparing files with the draft's
--     content now, so a revision that leaves a file alone keeps that file's
--     approvals (14.3).
--   The reviewer's key, session, runtime, model, ticket and labels are kept
--   so the API can show the reviewer like an event actor.

-- +goose Up

CREATE TABLE approvals (
  approval_id   text        PRIMARY KEY,
  draft_id      text        NOT NULL REFERENCES drafts (draft_id),
  rev           int         NOT NULL,
  reviewer      text        NOT NULL,
  key_id        text        NOT NULL,
  reviewer_kind smallint    NOT NULL,
  decision      smallint    NOT NULL,
  files         jsonb       NOT NULL,
  comment       text,
  agent_session text,
  agent_runtime text,
  agent_model   text,
  ticket        text,
  labels        jsonb,
  created_at    timestamptz NOT NULL,
  CHECK (rev >= 1),
  CHECK (reviewer_kind IN (1, 2)),
  CHECK (decision IN (1, 2)),
  CHECK (jsonb_typeof(files) = 'object' AND files <> '{}'::jsonb)
);
CREATE INDEX approvals_draft ON approvals (draft_id, created_at DESC, approval_id DESC);
COMMENT ON TABLE  approvals IS 'Review decisions on files of a draft revision (6.6, 14.3, DECISIONS D52). Rows are never updated or deleted; a new revision keeps them. They record and report; nothing gates a merge until review rules land (14.1).';
COMMENT ON COLUMN approvals.approval_id IS '''ap_'' + ULID.';
COMMENT ON COLUMN approvals.rev IS 'The draft revision the reviewer decided on; it was the current one then.';
COMMENT ON COLUMN approvals.reviewer IS 'Principal of the reviewing key. Never the draft''s owner (D52).';
COMMENT ON COLUMN approvals.reviewer_kind IS '1 person, 2 agent (a session key). human_only rules (14.1) will count only 1.';
COMMENT ON COLUMN approvals.decision IS '1 approve, 2 request changes. A request for changes on a file stays open until the same reviewer approves that file in a later decision.';
COMMENT ON COLUMN approvals.files IS 'JSON object {path: "sha256:<hex>" | null}: each decided file and its content at rev (null: the revision deletes it). An approval holds for a file while the draft''s file has this content.';
COMMENT ON COLUMN approvals.labels IS 'The reviewing key''s labels, as in the event actor; NULL when it had none.';

-- +goose Down
-- Dropping the table loses every review decision. Nothing else refers to
-- it: changesets.approvals is still always NULL.
DROP TABLE IF EXISTS approvals;
