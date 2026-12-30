-- hum migration 0013: revert a changeset as a draft (POST /revert, v0.3;
-- #302, DECISIONS D54).
--
-- Numbering: main has 0001 to 0011; 0012 belongs to #293, which merges
-- first. goose refuses a migration whose version is below one already
-- applied, so numbers follow merge order.
--
-- POST /revert opens an ordinary draft (kind 1) that takes back main@N.
-- This migration adds:
--   * drafts.reverts_seq: N, for a draft opened by POST /revert; NULL for
--     every other draft. The draft merges like any other; the merge reads
--     the column to write its changeset as kind 2 (revert).
--   * changesets.reverts_seq: N, for a changeset of kind 2 (revert) on
--     main; NULL otherwise. Not part of the canonical changeset text
--     (hum-changeset-v1, 6.3): kind already is, and the hash of existing
--     changesets must not change.
-- Both are versions of main (ref_id 1), the only line POST /revert takes.

-- +goose Up
ALTER TABLE drafts ADD COLUMN reverts_seq bigint;
ALTER TABLE drafts ADD CONSTRAINT drafts_reverts_seq
  CHECK (reverts_seq IS NULL OR (reverts_seq >= 1 AND kind = 1));
COMMENT ON COLUMN drafts.reverts_seq IS 'main@reverts_seq this draft takes back (POST /revert, D54); NULL for other drafts.';

ALTER TABLE changesets ADD COLUMN reverts_seq bigint;
ALTER TABLE changesets ADD CONSTRAINT changesets_reverts_seq
  CHECK ((reverts_seq IS NULL OR (reverts_seq >= 1 AND reverts_seq < seq AND ref_id = 1)) AND (kind <> 2 OR reverts_seq IS NOT NULL));
COMMENT ON COLUMN changesets.reverts_seq IS 'For kind 2 (revert): the version of main it takes back (D54). NULL otherwise.';
COMMENT ON COLUMN changesets.kind IS '1 normal, 2 revert (D54, reverts_seq set), 3 import, 4 cherry-pick (reserved), 5 purge placeholder (reserved).';

-- +goose Down
COMMENT ON COLUMN changesets.kind IS '1 normal, 2 revert (reserved), 3 import, 4 cherry-pick (reserved), 5 purge placeholder (reserved).';
ALTER TABLE changesets DROP CONSTRAINT changesets_reverts_seq;
ALTER TABLE changesets DROP COLUMN reverts_seq;
ALTER TABLE drafts DROP CONSTRAINT drafts_reverts_seq;
ALTER TABLE drafts DROP COLUMN reverts_seq;
