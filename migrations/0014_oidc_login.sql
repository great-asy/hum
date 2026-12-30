-- hum migration 0014: person login with OIDC (13.1, v0.5, issue #266;
-- api/openapi.yaml /auth/oidc/*).
--
-- A person signs in at the deployment's OIDC issuer and gets a person key
-- (source oidc). This migration adds:
--   * access_keys.source: 'oidc' for keys from POST /auth/oidc/exchange.
--     NULL for every other key; the API reads NULL as 'bootstrap' (no
--     parent) or 'issued' (openapi KeySource), so existing rows need no
--     backfill and core's INSERT is unchanged.
--   * access_keys.oidc_issuer, oidc_subject: the login's (iss, sub) on an
--     oidc key; on a person key, the identity an admin pre-registered
--     (POST /keys with oidc) so logins may use it as their template.
--   * oidc_bindings: at most one (issuer, sub) per principal and one
--     principal per (issuer, sub), made by the first registration or
--     login (openapi oidcExchange, subject binding).
--   * oidc_login_attempts: one row per GET /auth/oidc/start until the
--     callback uses it (deleted) or it expires (HUM_OIDC_LOGIN_TTL).
--   * oidc_exchanges: one row per callback until POST /auth/oidc/exchange
--     uses it (deleted) or it expires (HUM_OIDC_EXCHANGE_TTL).
-- Secrets are stored hashed: state, the attempt cookie and the exchange
-- code only as sha256. The PKCE code_verifier and the nonce are kept as
-- they are for the attempt's few minutes, since the token call and the ID
-- token check need them.

-- +goose Up
ALTER TABLE access_keys ADD COLUMN source text;
ALTER TABLE access_keys ADD COLUMN oidc_issuer text;
ALTER TABLE access_keys ADD COLUMN oidc_subject text;
ALTER TABLE access_keys ADD CONSTRAINT access_keys_source
  CHECK (source IS NULL OR source IN ('bootstrap', 'issued', 'oidc'));
ALTER TABLE access_keys ADD CONSTRAINT access_keys_oidc
  CHECK ((oidc_issuer IS NULL) = (oidc_subject IS NULL)
     AND (source IS DISTINCT FROM 'oidc' OR oidc_issuer IS NOT NULL)
     AND (oidc_issuer IS NULL OR kind = 1));
COMMENT ON COLUMN access_keys.source IS 'How the key came to exist (openapi KeySource): oidc for POST /auth/oidc/exchange; NULL = bootstrap (no parent) or issued.';
COMMENT ON COLUMN access_keys.oidc_issuer IS 'OIDC issuer (iss) of the login (source oidc), or pre-registered on a person key so logins may use it as template. NULL otherwise.';
COMMENT ON COLUMN access_keys.oidc_subject IS 'OIDC subject (sub) paired with oidc_issuer.';
-- The predicate is written as the template lookup (internal/store/oidc.go
-- personTemplate) writes it, so the planner can prove the query implies it.
CREATE INDEX keys_oidc_template ON access_keys (oidc_issuer, oidc_subject, created_at DESC)
  WHERE oidc_issuer IS NOT NULL AND source IS DISTINCT FROM 'oidc';

CREATE TABLE oidc_bindings (
  principal   text        PRIMARY KEY,
  issuer      text        NOT NULL,
  subject     text        NOT NULL,
  key_id      text        NOT NULL,
  created_at  timestamptz NOT NULL,
  UNIQUE (issuer, subject)
);
COMMENT ON TABLE  oidc_bindings IS 'Principal <-> (issuer, sub) of person login with OIDC (#266): one each way. Made by POST /keys with oidc or the first successful login; a login never changes it.';
COMMENT ON COLUMN oidc_bindings.key_id IS 'The key whose registration or login made the binding.';

CREATE TABLE oidc_login_attempts (
  state_sha256       bytea       PRIMARY KEY,
  cookie_sha256      bytea       NOT NULL,
  nonce              text        NOT NULL,
  code_verifier      text        NOT NULL,
  redirect_uri       text        NOT NULL,
  return_to          text        NOT NULL,
  exchange_challenge text        NOT NULL,
  created_at         timestamptz NOT NULL,
  expires_at         timestamptz NOT NULL
);
COMMENT ON TABLE oidc_login_attempts IS 'GET /auth/oidc/start until its callback: deleted when the callback uses it, ignored and swept after expires_at.';
CREATE INDEX oidc_attempts_expiry ON oidc_login_attempts (expires_at);

CREATE TABLE oidc_exchanges (
  code_sha256        bytea       PRIMARY KEY,
  exchange_challenge text        NOT NULL,
  client             text        NOT NULL,
  fail_reason        text,
  provider_error     text,
  issuer             text,
  subject            text,
  claims             jsonb,
  created_at         timestamptz NOT NULL,
  expires_at         timestamptz NOT NULL,
  CHECK (client IN ('web', 'cli')),
  CHECK (fail_reason IS NOT NULL OR (issuer IS NOT NULL AND subject IS NOT NULL))
);
COMMENT ON TABLE oidc_exchanges IS 'Outcome of a callback under a one-time exchange code (only its sha256): deleted by the first POST /auth/oidc/exchange, ignored and swept after expires_at.';
COMMENT ON COLUMN oidc_exchanges.claims IS 'ID token claims the key needs: the name claim, name, email, email_verified.';
CREATE INDEX oidc_exchanges_expiry ON oidc_exchanges (expires_at);

-- +goose Down
DROP TABLE oidc_exchanges;
DROP TABLE oidc_login_attempts;
DROP TABLE oidc_bindings;
DROP INDEX keys_oidc_template;
ALTER TABLE access_keys DROP CONSTRAINT access_keys_oidc;
ALTER TABLE access_keys DROP CONSTRAINT access_keys_source;
ALTER TABLE access_keys DROP COLUMN oidc_subject;
ALTER TABLE access_keys DROP COLUMN oidc_issuer;
ALTER TABLE access_keys DROP COLUMN source;
