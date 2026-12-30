-- hum migration 0015: person login with OIDC, follow-up of #266 review
-- (api/openapi.yaml GET /auth/oidc/callback, POST /auth/oidc/confirm; D56).
--
-- A callback whose return_to is a loopback URL (hum login) no longer
-- redirects at once: humd answers a confirmation page, and only the
-- person's click (POST /auth/oidc/confirm) sends the exchange code to the
-- program on that port. Until then the outcome row is keyed by the sha256
-- of a one-time confirmation token instead of an exchange code:
--   * oidc_exchanges.awaiting_confirm: true while the row waits for the
--     click; such a row is never exchanged. The click swaps code_sha256 to
--     the sha256 of a fresh exchange code and clears it.
--   * oidc_exchanges.return_to: the loopback URL to send the browser to
--     after the click. NULL for rows that do not wait.
-- No new table; like the rest of oidc_exchanges, nothing here is backed up.

-- +goose Up
ALTER TABLE oidc_exchanges ADD COLUMN awaiting_confirm boolean NOT NULL DEFAULT false;
ALTER TABLE oidc_exchanges ADD COLUMN return_to text;
ALTER TABLE oidc_exchanges ADD CONSTRAINT oidc_exchanges_confirm
  CHECK (NOT awaiting_confirm OR return_to IS NOT NULL);
COMMENT ON COLUMN oidc_exchanges.awaiting_confirm IS 'Loopback login waiting for the person to confirm the hand-off (POST /auth/oidc/confirm); code_sha256 is then the confirmation token''s.';
COMMENT ON COLUMN oidc_exchanges.return_to IS 'Loopback return_to of a row awaiting confirmation; NULL otherwise.';

-- +goose Down
ALTER TABLE oidc_exchanges DROP CONSTRAINT oidc_exchanges_confirm;
ALTER TABLE oidc_exchanges DROP COLUMN return_to;
ALTER TABLE oidc_exchanges DROP COLUMN awaiting_confirm;
