-- hum migration 0010: indexes for agent sessions and the activity feed
-- (v0.3, #197, DECISIONS D51; issue #276).
--
-- Numbering: follows 0009 (#211). goose refuses a migration whose version
-- is below one already applied, so the number may move up when another
-- migration merges first.
--
-- No table changes: a session is every key carrying the same agent_session
-- (access_keys, keys_session), and GET /activity reads the outbox. Keys
-- issued before v0.3 keep their agent_session even when it is outside the
-- v0.3 pattern or shared across principals; POST /keys checks new ones.
-- Outbox retention (D51: at least HUM_ACTIVITY_DAYS) needs no column either:
-- nothing deletes outbox rows yet.
--
-- This migration adds:
--   * audit_session: GET /sessions/{id}/timeline and the session's counts
--     read audit_log by (principal, agent_session), newest id first.
--   * revisions_session: the session's revision count and the drafts it
--     wrote read draft_revisions by (author, agent_session).
--   * outbox_draft: the session's conflict count and GET /activity?draft_id=
--     read the outbox by draft_id.

-- +goose Up

CREATE INDEX audit_session ON audit_log (agent_session, principal, id) WHERE agent_session IS NOT NULL;
CREATE INDEX revisions_session ON draft_revisions (agent_session, author) WHERE agent_session IS NOT NULL;
CREATE INDEX outbox_draft ON outbox (draft_id, event_id) WHERE draft_id IS NOT NULL;

-- +goose Down
-- Only indexes: dropping them loses no data.
DROP INDEX IF EXISTS outbox_draft;
DROP INDEX IF EXISTS revisions_session;
DROP INDEX IF EXISTS audit_session;
