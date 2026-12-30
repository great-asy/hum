package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/oidc"
)

// OIDCStore keeps person login with OIDC on PostgreSQL (migration 0014,
// issue #266): login attempts, exchange codes, subject bindings, and the
// keys logins issue. It implements oidc.Store.
//
// Keys from a login are inserted here, not by core: core.Keys has no
// operation for a key without an issuing caller. The INSERT and the
// auth.oidc_login audit entry mirror pgcore's insertKey and appendAudit
// (the hum-audit-v1 chain, internal/core/admin.go); the tests check the
// chain with core's VerifyAudit. If core grows a login issue, use that.
type OIDCStore struct {
	pool *pgxpool.Pool
}

// NewOIDCStore returns the store on pool.
func NewOIDCStore(pool *pgxpool.Pool) *OIDCStore { return &OIDCStore{pool: pool} }

var _ oidc.Store = (*OIDCStore)(nil)

// sweepAfter keeps expired rows a while (for nothing but debugging) before
// CreateAttempt deletes them.
const sweepAfter = time.Hour

// CreateAttempt stores a login attempt, unless maxPending attempts are
// unexpired already (oidc.ErrTooManyPending), and sweeps long-expired
// attempts. Exchange codes are swept by ExpireOutcomes, which audits the
// unused ones. The count and the insert are one statement; two starts at
// once may both see room for one, which overshoots the cap by a few at
// most.
func (s *OIDCStore) CreateAttempt(ctx context.Context, a oidc.Attempt, maxPending int) error {
	tag, err := s.pool.Exec(ctx, `INSERT INTO oidc_login_attempts
	  (state_sha256, cookie_sha256, nonce, code_verifier, redirect_uri, return_to, exchange_challenge, created_at, expires_at)
	  SELECT $1::bytea, $2::bytea, $3::text, $4::text, $5::text, $6::text, $7::text, $8::timestamptz, $9::timestamptz
	   WHERE $10::int <= 0
	      OR (SELECT count(*) FROM (SELECT 1 FROM oidc_login_attempts WHERE expires_at > $8 LIMIT $10) p) < $10`,
		a.StateHash, a.CookieHash, a.Nonce, a.CodeVerifier, a.RedirectURI, a.ReturnTo, a.ExchangeChallenge, a.CreatedAt, a.ExpiresAt, maxPending)
	if err != nil {
		return fmt.Errorf("store: oidc attempt: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return oidc.ErrTooManyPending
	}
	cut := a.CreatedAt.Add(-sweepAfter)
	if _, err := s.pool.Exec(ctx, `DELETE FROM oidc_login_attempts WHERE expires_at < $1`, cut); err != nil {
		return fmt.Errorf("store: oidc sweep: %w", err)
	}
	return nil
}

// ExpireOutcomes deletes the exchange codes expired at now and, in the same
// transaction, writes audit(o) for each one whose callback succeeded (a
// failed callback was audited then): such a login reached the callback with
// a valid state but was never exchanged.
func (s *OIDCStore) ExpireOutcomes(ctx context.Context, now time.Time, audit func(oidc.Outcome) oidc.LoginAudit) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		n = 0
		rows, err := tx.Query(ctx, `DELETE FROM oidc_exchanges WHERE expires_at <= $1 RETURNING `+outcomeColumns, now)
		if err != nil {
			return fmt.Errorf("store: oidc expire outcomes: %w", err)
		}
		var unused []oidc.Outcome
		for rows.Next() {
			o, err := scanOutcome(rows)
			if err != nil {
				rows.Close()
				return err
			}
			if o.FailReason == "" {
				unused = append(unused, o)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: oidc expire outcomes: %w", err)
		}
		for _, o := range unused {
			if err := appendLoginDenied(ctx, tx, audit(o)); err != nil {
				return err
			}
		}
		n = len(unused)
		return nil
	})
	return n, err
}

// outcomeColumns are the oidc_exchanges columns scanOutcome reads.
const outcomeColumns = `code_sha256, exchange_challenge, client, fail_reason, provider_error, issuer, subject, claims::text,
	  created_at, expires_at, awaiting_confirm, return_to`

func scanOutcome(row pgx.Row) (oidc.Outcome, error) {
	var o oidc.Outcome
	var fail, perr, iss, sub, claims, rt *string
	if err := row.Scan(&o.CodeHash, &o.ExchangeChallenge, &o.Client, &fail, &perr, &iss, &sub, &claims, &o.CreatedAt, &o.ExpiresAt,
		&o.AwaitingConfirm, &rt); err != nil {
		return oidc.Outcome{}, err
	}
	o.FailReason, o.ProviderError, o.Issuer, o.Subject, o.ReturnTo = deref(fail), deref(perr), deref(iss), deref(sub), deref(rt)
	if claims != nil {
		if err := json.Unmarshal([]byte(*claims), &o.Claims); err != nil {
			return oidc.Outcome{}, fmt.Errorf("store: oidc claims: %w", err)
		}
	}
	return o, nil
}

// TakeAttempt deletes and returns the attempt with this state hash.
func (s *OIDCStore) TakeAttempt(ctx context.Context, stateHash []byte) (oidc.Attempt, bool, error) {
	var a oidc.Attempt
	err := s.pool.QueryRow(ctx, `DELETE FROM oidc_login_attempts WHERE state_sha256 = $1
	  RETURNING state_sha256, cookie_sha256, nonce, code_verifier, redirect_uri, return_to, exchange_challenge, created_at, expires_at`,
		stateHash).Scan(&a.StateHash, &a.CookieHash, &a.Nonce, &a.CodeVerifier, &a.RedirectURI, &a.ReturnTo,
		&a.ExchangeChallenge, &a.CreatedAt, &a.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return oidc.Attempt{}, false, nil
	}
	if err != nil {
		return oidc.Attempt{}, false, fmt.Errorf("store: oidc take attempt: %w", err)
	}
	return a, true, nil
}

// SaveOutcome stores a callback's outcome under its exchange code hash.
func (s *OIDCStore) SaveOutcome(ctx context.Context, o oidc.Outcome) error {
	var claims any
	if o.Claims != nil {
		b, err := json.Marshal(o.Claims)
		if err != nil {
			return fmt.Errorf("store: oidc claims: %w", err)
		}
		claims = string(b)
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO oidc_exchanges
	  (code_sha256, exchange_challenge, client, fail_reason, provider_error, issuer, subject, claims, created_at, expires_at,
	   awaiting_confirm, return_to)
	  VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,$10,$11,$12)`,
		o.CodeHash, o.ExchangeChallenge, o.Client, nullText(o.FailReason), nullText(o.ProviderError),
		nullText(o.Issuer), nullText(o.Subject), claims, o.CreatedAt, o.ExpiresAt, o.AwaitingConfirm, nullText(o.ReturnTo))
	if err != nil {
		return fmt.Errorf("store: oidc outcome: %w", err)
	}
	return nil
}

// PeekOutcome returns the outcome under this code hash, leaving it in
// place; one awaiting confirmation is not there for an exchange.
func (s *OIDCStore) PeekOutcome(ctx context.Context, codeHash []byte) (oidc.Outcome, bool, error) {
	o, err := scanOutcome(s.pool.QueryRow(ctx, `SELECT `+outcomeColumns+` FROM oidc_exchanges
	  WHERE code_sha256 = $1 AND NOT awaiting_confirm`, codeHash))
	if errors.Is(err, pgx.ErrNoRows) {
		return oidc.Outcome{}, false, nil
	}
	if err != nil {
		return oidc.Outcome{}, false, fmt.Errorf("store: oidc read outcome: %w", err)
	}
	return o, true, nil
}

// ConsumeOutcome deletes the outcome under this code hash and, when audit
// is not nil, writes its denied entry in the same transaction.
func (s *OIDCStore) ConsumeOutcome(ctx context.Context, codeHash []byte, audit *oidc.LoginAudit) (bool, error) {
	ok := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM oidc_exchanges WHERE code_sha256 = $1 AND NOT awaiting_confirm`, codeHash)
		if err != nil {
			return fmt.Errorf("store: oidc use code: %w", err)
		}
		ok = tag.RowsAffected() == 1
		if !ok || audit == nil {
			return nil
		}
		return appendLoginDenied(ctx, tx, *audit)
	})
	return ok, err
}

// ConfirmOutcome moves an outcome awaiting confirmation from its token to
// a fresh exchange code (the loopback click, POST /auth/oidc/confirm).
func (s *OIDCStore) ConfirmOutcome(ctx context.Context, tokenHash, codeHash []byte, now, expiresAt time.Time) (string, bool, error) {
	var rt string
	err := s.pool.QueryRow(ctx, `UPDATE oidc_exchanges
	    SET code_sha256 = $2, expires_at = $4, awaiting_confirm = false
	  WHERE code_sha256 = $1 AND awaiting_confirm AND expires_at > $3
	  RETURNING return_to`,
		tokenHash, codeHash, now, expiresAt).Scan(&rt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: oidc confirm: %w", err)
	}
	return rt, true, nil
}

// bindingLockClass is the first key of the advisory locks on bindings
// ("hoid"); the second is hashtext of the schema and a principal or an
// (issuer, sub) (bindingLockNames). A login (IssueLoginKey, transaction
// lock) and POST /keys with oidc (LockedRegisterKeyOIDC, session lock from
// its check to its registration) take both locks of the pair, so neither
// decides on a binding another is about to make. A hash collision only
// serialises two unrelated logins.
const bindingLockClass = 0x686f6964

const bindingLockKeys = `SELECT DISTINCT hashtext(current_schema() || ':' || x) AS k FROM unnest($2::text[]) AS x ORDER BY k`

func bindingLockNames(principal, issuer, subject string) []string {
	return []string{"p:" + principal, "s:" + strconv.Itoa(len(issuer)) + ":" + issuer + subject}
}

// lockBindings takes the binding locks of principal and (issuer, subject)
// to commit and reports whether the bindings allow this pair: ok = false
// when the principal is bound to another (issuer, sub) or the (issuer, sub)
// to another principal; bound = the pair itself is already bound.
func lockBindings(ctx context.Context, tx pgx.Tx, principal, issuer, subject string) (ok, bound bool, err error) {
	if _, err := tx.Exec(ctx, `SELECT count(pg_advisory_xact_lock($1, k)) FROM (`+bindingLockKeys+`) s`,
		int32(bindingLockClass), bindingLockNames(principal, issuer, subject)); err != nil {
		return false, false, fmt.Errorf("store: oidc binding lock: %w", err)
	}
	return readBindings(ctx, tx, principal, issuer, subject)
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// readBindings is lockBindings without the lock. Each call reads what is
// committed by then (read committed).
func readBindings(ctx context.Context, tx querier, principal, issuer, subject string) (ok, bound bool, err error) {
	rows, err := tx.Query(ctx, `SELECT principal, issuer, subject FROM oidc_bindings
	  WHERE principal = $1 OR (issuer = $2 AND subject = $3) FOR UPDATE`, principal, issuer, subject)
	if err != nil {
		return false, false, fmt.Errorf("store: oidc bindings: %w", err)
	}
	defer rows.Close()
	ok = true
	for rows.Next() {
		var p, i, sb string
		if err := rows.Scan(&p, &i, &sb); err != nil {
			return false, false, fmt.Errorf("store: oidc bindings: %w", err)
		}
		if p == principal && i == issuer && sb == subject {
			bound = true
		} else {
			ok = false
		}
	}
	return ok, bound, rows.Err()
}

// bindPair makes the binding (principal, issuer, subject) unless it exists
// and reports whether the bindings allow the pair afterwards. Under the
// binding locks nothing else makes one meanwhile; ON CONFLICT and the
// second read keep a binding made without them (by hand, an older humd)
// from ending in a unique violation (500) instead of a refusal.
func bindPair(ctx context.Context, tx pgx.Tx, principal, issuer, subject, keyID string, now time.Time) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO oidc_bindings (principal, issuer, subject, key_id, created_at)
	  VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, principal, issuer, subject, keyID, now)
	if err != nil {
		return false, fmt.Errorf("store: oidc binding: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	ok, bound, err := readBindings(ctx, tx, principal, issuer, subject)
	return ok && bound, err
}

// loginTemplate is the person key a login copies (scope rule 1).
type loginTemplate struct {
	keyID, principal, authorName, authorEmail string
	paths, ops                                []string
	labels                                    *string
	maxLevel                                  int16
	expiresAt                                 *time.Time
}

// personTemplate is the newest usable person key pre-registered for
// (issuer, subject) under principal: not revoked or expired, nor any key
// above it, and not so deep that a child would pass the chain cap.
func personTemplate(ctx context.Context, tx pgx.Tx, principal, issuer, subject string, now time.Time) (*loginTemplate, error) {
	rows, err := tx.Query(ctx, personTemplateSQL, principal, issuer, subject, now, maxLoginChain)
	if err != nil {
		return nil, fmt.Errorf("store: oidc template key: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var t loginTemplate
	if err := rows.Scan(&t.keyID, &t.principal, &t.authorName, &t.authorEmail, &t.paths, &t.ops, &t.labels, &t.maxLevel, &t.expiresAt); err != nil {
		return nil, fmt.Errorf("store: oidc template key: %w", err)
	}
	return &t, nil
}

// personTemplateSQL picks the template key; keys_oidc_template (migration
// 0014) has this query's source predicate, so the planner can use it.
const personTemplateSQL = `SELECT k.key_id, k.principal, k.author_name, k.author_email, k.paths, k.ops, k.labels::text,
	       k.max_level, k.expires_at
	  FROM access_keys k
	 WHERE k.kind = 1 AND k.principal = $1 AND k.oidc_issuer = $2 AND k.oidc_subject = $3
	   AND k.source IS DISTINCT FROM 'oidc' AND k.revoked_at IS NULL AND (k.expires_at IS NULL OR k.expires_at > $4)
	   AND NOT EXISTS (
	     WITH RECURSIVE chain(key_id, parent_key_id, revoked_at, expires_at, depth) AS (
	         SELECT p.key_id, p.parent_key_id, p.revoked_at, p.expires_at, 1 FROM access_keys p WHERE p.key_id = k.parent_key_id
	       UNION ALL
	         SELECT p.key_id, p.parent_key_id, p.revoked_at, p.expires_at, c.depth + 1
	           FROM access_keys p JOIN chain c ON p.key_id = c.parent_key_id WHERE c.depth < 64)
	     SELECT 1 FROM chain WHERE revoked_at IS NOT NULL OR (expires_at IS NOT NULL AND expires_at <= $4) OR depth >= $5)
	 ORDER BY k.created_at DESC, k.key_id DESC
	 LIMIT 1`

// maxLoginChain is pgcore.MaxKeyChain - 1: a template key with that many
// keys above it can't have a child.
const maxLoginChain = 31

// IssueLoginKey issues the key of a successful login (openapi oidcExchange).
func (s *OIDCStore) IssueLoginKey(ctx context.Context, req oidc.LoginKeyRequest) (oidc.IssuedLogin, error) {
	var res oidc.IssuedLogin
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		now := req.Now.UTC().Truncate(time.Microsecond)
		if req.CodeHash != nil {
			// The code goes with the key, or not at all: a failure below
			// rolls this back and the code can be sent again. A second
			// exchange of the code waits on this row and then finds none.
			tag, err := tx.Exec(ctx, `DELETE FROM oidc_exchanges
			  WHERE code_sha256 = $1 AND NOT awaiting_confirm AND fail_reason IS NULL AND expires_at > $2`, req.CodeHash, now)
			if err != nil {
				return fmt.Errorf("store: oidc use code: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return oidc.ExchangeExpired()
			}
		}
		ok, bound, err := lockBindings(ctx, tx, req.Principal, req.Issuer, req.Subject)
		if err != nil {
			return err
		}
		if !ok {
			return subjectMismatch(req.Principal)
		}
		expires := now.Add(req.KeyTTL)
		info := core.KeyInfo{
			KeyID: req.KeyID, Name: "oidc login " + now.Format(time.RFC3339), Kind: core.KeyPerson,
			Principal: req.Principal, CreatedAt: now,
		}
		var labels *string
		template := ""
		t, err := personTemplate(ctx, tx, req.Principal, req.Issuer, req.Subject, now)
		if err != nil {
			return err
		}
		if t != nil {
			template = t.keyID
			info.AuthorName, info.AuthorEmail = t.authorName, t.authorEmail
			info.Paths = t.paths
			for _, o := range t.ops {
				info.Ops = append(info.Ops, core.Op(o))
			}
			labels = t.labels
			info.MaxLevel = core.Level(t.maxLevel)
			info.ParentKeyID, info.IssuedBy = t.keyID, t.principal
			if t.expiresAt != nil && t.expiresAt.Before(expires) {
				expires = t.expiresAt.UTC()
			}
		} else {
			// Scope rule order (openapi oidcExchange): someone registered
			// for this sub never falls back to a deployment template, and
			// a first login never takes over a principal that already has
			// person keys in hum.
			registered, hasPerson, err := personKeysOf(ctx, tx, req.Principal, req.Issuer, req.Subject)
			if err != nil {
				return err
			}
			switch {
			case registered:
				return oidc.Unmapped("registered_key_unusable", "", req.Principal,
					"the person key registered for this account is revoked or expired; ask an admin for a new one (POST /keys with oidc)")
			case !bound && hasPerson:
				return oidc.Unmapped("needs_registration", "", req.Principal,
					req.Principal+" already has a person key in hum but this account at the issuer is not registered for it; ask an admin to register it (POST /keys with oidc)")
			}
			dt, found := oidc.MatchTemplate(req.Templates, req.Principal)
			if !found {
				return oidc.Unmapped("no_template", "", req.Principal,
					"no person key is registered for this account and no deployment template covers "+req.Principal)
			}
			switch {
			case req.Email == "":
				return oidc.Unmapped("missing_claim", "email", "", "the ID token has no email claim, which the key's author_email needs")
			case !req.EmailVerified:
				return oidc.Unmapped("email_unverified", "email", "", "the issuer has not verified this email address")
			}
			template = "config:" + dt.Name
			info.AuthorName = req.Name
			if info.AuthorName == "" {
				info.AuthorName = strings.TrimPrefix(req.Principal, "user:")
			}
			info.AuthorEmail = req.Email
			info.Paths = dt.Paths
			for _, o := range dt.Ops {
				info.Ops = append(info.Ops, core.Op(o))
			}
			if len(dt.Labels) > 0 {
				b, err := json.Marshal(dt.Labels)
				if err != nil {
					return err
				}
				l := string(b)
				labels = &l
			}
			info.MaxLevel = req.DefaultMaxLevel
			if dt.MaxLevel != nil {
				info.MaxLevel = core.Level(*dt.MaxLevel)
			}
			info.IssuedBy = oidc.SystemPrincipal
			if dt.ExpiresIn > 0 && now.Add(dt.ExpiresIn).Before(expires) {
				expires = now.Add(dt.ExpiresIn)
			}
		}
		for _, v := range []string{info.AuthorName, info.AuthorEmail} {
			if strings.ContainsAny(v, "\r\n") {
				return oidc.Unmapped("bad_value", "name", "", "the name or email claim contains a line break")
			}
		}
		if labels != nil {
			_ = json.Unmarshal([]byte(*labels), &info.Labels)
		}
		info.ExpiresAt = &expires
		h := auth.SecretHash(req.Secret)
		if _, err := tx.Exec(ctx, `INSERT INTO access_keys
		  (key_id, secret_sha256, name, principal, author_name, author_email, kind, paths, ops, parent_key_id, issued_by,
		   labels, expires_at, created_at, max_level, source, oidc_issuer, oidc_subject)
		  VALUES ($1,$2,$3,$4,$5,$6,1,$7,$8,$9,$10,$11::jsonb,$12,$13,$14,'oidc',$15,$16)`,
			info.KeyID, h[:], info.Name, info.Principal, info.AuthorName, info.AuthorEmail, info.Paths, opStrings(info.Ops),
			nullText(info.ParentKeyID), info.IssuedBy, labels, info.ExpiresAt, info.CreatedAt, int16(info.MaxLevel),
			req.Issuer, req.Subject); err != nil {
			return fmt.Errorf("store: oidc insert key: %w", err)
		}
		if !bound {
			if ok, err := bindPair(ctx, tx, req.Principal, req.Issuer, req.Subject, info.KeyID, now); err != nil {
				return err
			} else if !ok {
				return subjectMismatch(req.Principal)
			}
		}
		res = oidc.IssuedLogin{IssuedKey: core.IssuedKey{Info: info, Secret: req.Secret}, Issuer: req.Issuer, Subject: req.Subject}
		if status, body, ok, err := idemReply(req.Idem, res); err != nil {
			return err
		} else if ok {
			if err := FinishIdempotency(ctx, tx, req.Idem.ScopeHash, status, body); err != nil {
				return err
			}
		}
		idemKey := ""
		if req.Idem != nil {
			idemKey = req.Idem.Key
		}
		return appendAuditRow(ctx, tx, auditRow{
			At: now, Principal: info.Principal, KeyID: info.KeyID, Action: oidc.AuditAction,
			Target: "key/" + info.KeyID, Result: core.AuditOK, IdemKey: idemKey,
			Detail: loginDetail(req.Issuer, req.Subject, req.Client, template),
		})
	})
	if err != nil {
		return oidc.IssuedLogin{}, err
	}
	return res, nil
}

// personKeysOf reports whether principal has a person key, not from a
// login, registered for (issuer, subject) whatever its state (registered),
// and whether it has any person key not from a login (hasPerson).
func personKeysOf(ctx context.Context, tx pgx.Tx, principal, issuer, subject string) (registered, hasPerson bool, err error) {
	err = tx.QueryRow(ctx, `SELECT
	    EXISTS (SELECT 1 FROM access_keys WHERE kind = 1 AND principal = $1 AND oidc_issuer = $2 AND oidc_subject = $3
	                                      AND source IS DISTINCT FROM 'oidc'),
	    EXISTS (SELECT 1 FROM access_keys WHERE kind = 1 AND principal = $1 AND source IS DISTINCT FROM 'oidc')`,
		principal, issuer, subject).Scan(&registered, &hasPerson)
	if err != nil {
		return false, false, fmt.Errorf("store: oidc person keys: %w", err)
	}
	return registered, hasPerson, nil
}

// activeTemplateSQL is the principal's registered person key that is
// neither revoked nor expired at $2, if any: one login template per
// person (openapi issueKey, oidc).
const activeTemplateSQL = `SELECT key_id FROM access_keys
	 WHERE kind = 1 AND principal = $1 AND oidc_issuer IS NOT NULL AND source IS DISTINCT FROM 'oidc'
	   AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > $2)
	 ORDER BY created_at DESC, key_id DESC LIMIT 1`

func activeTemplate(q pgx.Row) (string, error) {
	var id string
	err := q.Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: oidc template key: %w", err)
	}
	return id, nil
}

func loginDetail(issuer, subject, client, template string) map[string]any {
	d := map[string]any{"issuer": issuer, "client": client}
	if subject != "" {
		d["sub"] = subject
	}
	if template != "" {
		d["template"] = template
	}
	return d
}

// AuditLogin writes the auth.oidc_login entry of a refused login.
func (s *OIDCStore) AuditLogin(ctx context.Context, a oidc.LoginAudit) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return appendLoginDenied(ctx, tx, a) })
}

func appendLoginDenied(ctx context.Context, tx pgx.Tx, a oidc.LoginAudit) error {
	return appendAuditRow(ctx, tx, auditRow{
		At: a.At.UTC().Truncate(time.Microsecond), Principal: a.Principal, Action: oidc.AuditAction,
		Target: "oidc:" + a.Issuer, Result: core.AuditDenied, ErrorCode: a.ErrorCode, IdemKey: a.IdemKey,
		Detail: loginDetail(a.Issuer, a.Subject, a.Client, ""),
	})
}

func subjectMismatch(principal string) error {
	return oidc.Unmapped("subject_mismatch", "", principal,
		"this principal is bound to another account at the issuer, or this account to another principal")
}

// LockedRegisterKeyOIDC is POST /keys with oidc: under the binding locks of
// principal and (issuer, subject), held on one connection from the check
// to the registration, it checks that neither is bound to something else
// (oidc.ErrBindingTaken, and issue is not called), runs issue (core issuing the
// person key, in a transaction of its own), and then sets the key's OIDC
// identity and makes the binding. A login for either side waits meanwhile,
// so it neither binds the principal to another sub between the check and
// the registration nor misses the binding this makes.
//
// registered = false with a nil error only when issue succeeded and the
// registration found the key unfit (not a person key of principal); the
// key then stays without oidc.
func (s *OIDCStore) LockedRegisterKeyOIDC(ctx context.Context, req oidc.RegisterRequest,
	issue func(ctx context.Context) (keyID string, err error)) (keyID string, registered bool, err error) {
	principal, issuer, subject, now := req.Principal, req.Issuer, req.Subject, req.Now
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return "", false, fmt.Errorf("store: oidc binding lock: %w", err)
	}
	defer conn.Release()
	names := bindingLockNames(principal, issuer, subject)
	if _, err := conn.Exec(ctx, `SELECT count(pg_advisory_lock($1, k)) FROM (`+bindingLockKeys+`) s`, int32(bindingLockClass), names); err != nil {
		// The lock may have been granted before the error (a cancelled
		// context): drop the connection so it goes with it.
		_ = conn.Conn().Close(context.Background())
		return "", false, fmt.Errorf("store: oidc binding lock: %w", err)
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, uerr := conn.Exec(uctx, `SELECT count(pg_advisory_unlock($1, k)) FROM (`+bindingLockKeys+`) s`, int32(bindingLockClass), names); uerr != nil {
			_ = conn.Conn().Close(context.Background())
		}
	}()
	ok, _, err := readBindings(ctx, conn, principal, issuer, subject)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, oidc.ErrBindingTaken
	}
	if id, err := activeTemplate(conn.QueryRow(ctx, activeTemplateSQL, principal, now)); err != nil {
		return "", false, err
	} else if id != "" {
		return "", false, &oidc.TemplateExistsError{KeyID: id}
	}
	keyID, err = issue(ctx)
	if err != nil {
		return "", false, err
	}
	// core has committed the key: finish even if the request goes away.
	rctx := context.WithoutCancel(ctx)
	err = pgx.BeginFunc(rctx, conn, func(tx pgx.Tx) error {
		tag, err := tx.Exec(rctx, `UPDATE access_keys SET oidc_issuer = $2, oidc_subject = $3
		  WHERE key_id = $1 AND kind = 1 AND principal = $4 AND source IS NULL`, keyID, issuer, subject, principal)
		if err != nil {
			return fmt.Errorf("store: oidc register key: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return nil
		}
		ok, err := bindPair(rctx, tx, principal, issuer, subject, keyID, now)
		if err != nil {
			return err
		}
		if !ok {
			// Only a binding made without the locks gets here.
			return oidc.ErrBindingTaken
		}
		// The new identity is audited with the registration: core's
		// key.issue entry does not carry it.
		if err := appendAuditRow(rctx, tx, auditRow{
			At: now.UTC().Truncate(time.Microsecond), Principal: req.Caller.Principal, KeyID: req.Caller.KeyID,
			AgentSession: req.Caller.AgentSession, Action: oidc.RegisterAction, Target: "principal/" + principal,
			Result: core.AuditOK, IdemKey: req.IdemKey,
			Detail: map[string]any{"issuer": issuer, "sub": subject, "key_id": keyID},
		}); err != nil {
			return err
		}
		registered = true
		return nil
	})
	if errors.Is(err, oidc.ErrBindingTaken) {
		return keyID, false, nil
	}
	return keyID, registered, err
}

// CheckKeyOIDC reports whether a person key for principal may be
// registered with (issuer, subject) (POST /keys with oidc): neither side is
// bound to something else (else oidc.ErrBindingTaken). It is the early
// check, before the Idempotency-Key is reserved; LockedRegisterKeyOIDC
// checks again. It does not look for a login template already there: a
// retry of a POST /keys that registered one would find its own key and be
// refused instead of replayed, so only LockedRegisterKeyOIDC, which runs
// after the reservation, checks that.
func (s *OIDCStore) CheckKeyOIDC(ctx context.Context, principal, issuer, subject string) error {
	var conflict bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM oidc_bindings
	  WHERE (principal = $1 AND (issuer <> $2 OR subject <> $3)) OR (issuer = $2 AND subject = $3 AND principal <> $1))`,
		principal, issuer, subject).Scan(&conflict)
	if err != nil {
		return fmt.Errorf("store: oidc check binding: %w", err)
	}
	if conflict {
		return oidc.ErrBindingTaken
	}
	return nil
}

// UnbindOIDC removes the principal's subject binding (DELETE
// /auth/oidc/bindings/{principal}), in one transaction under the binding
// locks a login and POST /keys with oidc take: the binding row goes, the
// principal's person keys registered for that (issuer, sub) lose their
// OIDC identity (they stay valid, but no login copies them any more), the
// binding's login keys and every key below them are revoked, and one
// oidc.UnbindAction entry is written. No binding: 404 NOT_FOUND.
func (s *OIDCStore) UnbindOIDC(ctx context.Context, req oidc.UnbindRequest) (oidc.Unbound, error) {
	var res oidc.Unbound
	now := req.Now.UTC().Truncate(time.Microsecond)
	notFound := &core.Error{Code: apierr.NotFound, Message: req.Principal + " has no OIDC binding"}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		res = oidc.Unbound{Principal: req.Principal, Unregistered: []string{}}
		err := tx.QueryRow(ctx, `SELECT issuer, subject FROM oidc_bindings WHERE principal = $1`, req.Principal).Scan(&res.Issuer, &res.Subject)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound
		}
		if err != nil {
			return fmt.Errorf("store: oidc binding: %w", err)
		}
		// Logins of this sub still in flight (an exchange code not yet
		// used, a loopback page not yet clicked) go with the binding:
		// otherwise the first of them used after this would bind the
		// principal again. This runs before the binding locks: an
		// exchange deletes its row first and then waits for those locks,
		// so taking them first and then waiting for its row would
		// deadlock.
		tag, err := tx.Exec(ctx, `DELETE FROM oidc_exchanges WHERE issuer = $1 AND subject = $2 AND fail_reason IS NULL`, res.Issuer, res.Subject)
		if err != nil {
			return fmt.Errorf("store: oidc drop exchanges: %w", err)
		}
		dropped := tag.RowsAffected()
		if _, _, err := lockBindings(ctx, tx, req.Principal, res.Issuer, res.Subject); err != nil {
			return err
		}
		// Under the locks: the binding read above may have gone meanwhile.
		err = tx.QueryRow(ctx, `DELETE FROM oidc_bindings WHERE principal = $1 AND issuer = $2 AND subject = $3 RETURNING created_at`,
			req.Principal, res.Issuer, res.Subject).Scan(&res.BoundAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound
		}
		if err != nil {
			return fmt.Errorf("store: oidc unbind: %w", err)
		}
		rows, err := tx.Query(ctx, `UPDATE access_keys SET oidc_issuer = NULL, oidc_subject = NULL
		  WHERE kind = 1 AND principal = $1 AND oidc_issuer = $2 AND oidc_subject = $3 AND source IS DISTINCT FROM 'oidc'
		  RETURNING key_id`, req.Principal, res.Issuer, res.Subject)
		if err != nil {
			return fmt.Errorf("store: oidc unregister keys: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return fmt.Errorf("store: oidc unregister keys: %w", err)
			}
			res.Unregistered = append(res.Unregistered, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: oidc unregister keys: %w", err)
		}
		sort.Strings(res.Unregistered)
		reason := "OIDC binding removed"
		if req.Reason != "" {
			reason += ": " + req.Reason
		}
		// As pgcore's RevokeKey: the keys and everything they issued.
		tag, err = tx.Exec(ctx, `WITH RECURSIVE sub(key_id, depth) AS (
		    SELECT key_id, 1 FROM access_keys
		     WHERE source = 'oidc' AND principal = $1 AND oidc_issuer = $2 AND oidc_subject = $3
		  UNION ALL
		    SELECT k.key_id, s.depth + 1 FROM access_keys k JOIN sub s ON k.parent_key_id = s.key_id WHERE s.depth < 64)
		  UPDATE access_keys SET revoked_at = $4, revoked_by = $5, revoked_reason = $6
		   WHERE key_id IN (SELECT key_id FROM sub) AND revoked_at IS NULL`,
			req.Principal, res.Issuer, res.Subject, now, req.Caller.Principal, reason)
		if err != nil {
			return fmt.Errorf("store: oidc revoke login keys: %w", err)
		}
		res.Revoked = int(tag.RowsAffected())
		if status, body, ok, err := idemReply(req.Idem, res); err != nil {
			return err
		} else if ok {
			if err := FinishIdempotency(ctx, tx, req.Idem.ScopeHash, status, body); err != nil {
				return err
			}
		}
		idemKey := ""
		if req.Idem != nil {
			idemKey = req.Idem.Key
		}
		detail := map[string]any{"issuer": res.Issuer, "sub": res.Subject, "unregistered": res.Unregistered, "revoked": res.Revoked, "dropped_logins": dropped}
		if req.Reason != "" {
			detail["reason"] = req.Reason
		}
		return appendAuditRow(ctx, tx, auditRow{
			At: now, Principal: req.Caller.Principal, KeyID: req.Caller.KeyID, AgentSession: req.Caller.AgentSession,
			Action: oidc.UnbindAction, Target: "principal/" + req.Principal, Result: core.AuditOK, IdemKey: idemKey,
			Detail: detail,
		})
	})
	if err != nil {
		return oidc.Unbound{}, err
	}
	return res, nil
}

// KeyOrigins returns how each of keyIDs came to exist (openapi Key.source
// and Key.oidc); unknown ids are left out.
func (s *OIDCStore) KeyOrigins(ctx context.Context, keyIDs []string) (map[string]oidc.KeyOrigin, error) {
	out := map[string]oidc.KeyOrigin{}
	if len(keyIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT key_id, source, parent_key_id IS NULL, oidc_issuer, oidc_subject
	  FROM access_keys WHERE key_id = ANY($1)`, keyIDs)
	if err != nil {
		return nil, fmt.Errorf("store: key origins: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var source, iss, sub *string
		var root bool
		if err := rows.Scan(&id, &source, &root, &iss, &sub); err != nil {
			return nil, fmt.Errorf("store: key origins: %w", err)
		}
		o := oidc.KeyOrigin{Source: deref(source), Issuer: deref(iss), Subject: deref(sub)}
		if o.Source == "" {
			o.Source = "issued"
			if root {
				o.Source = "bootstrap"
			}
		}
		out[id] = o
	}
	return out, rows.Err()
}

func opStrings(ops []core.Op) []string {
	out := make([]string, len(ops))
	for i, o := range ops {
		out[i] = string(o)
	}
	return out
}

func nullText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ---------- audit chain ----------

// auditRow is one audit_log entry (pgcore auditRow).
type auditRow struct {
	At                               time.Time
	Principal, KeyID, Action, Target string
	Result                           core.AuditResult
	ErrorCode, IdemKey               string
	Detail                           map[string]any
	OnBehalfOf, AgentSession         string
}

// appendAuditRow appends r to the audit chain inside tx, as pgcore's
// appendAudit does: lock audit_chain_head, hash the hum-audit-v1 text of
// the row onto the previous hash, insert, move the head. Keep it the last
// statement before commit.
func appendAuditRow(ctx context.Context, tx pgx.Tx, r auditRow) error {
	var detail []byte
	detailHash := ""
	if len(r.Detail) > 0 {
		raw, err := json.Marshal(r.Detail)
		if err != nil {
			return fmt.Errorf("store: audit detail: %w", err)
		}
		if detail, err = canonicalAuditJSON(raw); err != nil {
			return fmt.Errorf("store: audit detail: %w", err)
		}
		sum := sha256.Sum256(detail)
		detailHash = hex.EncodeToString(sum[:])
	}
	var lastID int64
	var lastHash []byte
	if err := tx.QueryRow(ctx, `SELECT id, hash FROM audit_chain_head WHERE one FOR UPDATE`).Scan(&lastID, &lastHash); err != nil {
		return fmt.Errorf("store: lock audit chain head: %w", err)
	}
	id := lastID + 1
	var b strings.Builder
	line := func(k, v string) {
		if v == "" {
			v = "-"
		}
		b.WriteString(k)
		b.WriteByte(' ')
		b.WriteString(auditOneLine(v))
		b.WriteByte('\n')
	}
	b.WriteString("hum-audit-v1\n")
	line("id", strconv.FormatInt(id, 10))
	line("at", r.At.UTC().Format("2006-01-02T15:04:05.000000Z"))
	line("principal", r.Principal)
	line("key", r.KeyID)
	line("behalf", r.OnBehalfOf)
	line("session", r.AgentSession)
	line("action", r.Action)
	line("target", r.Target)
	line("result", strconv.Itoa(int(r.Result)))
	line("error", r.ErrorCode)
	line("idem", r.IdemKey)
	line("detail", detailHash)
	h := sha256.New()
	h.Write(lastHash)
	h.Write([]byte(b.String()))
	hash := h.Sum(nil)
	var detailArg any
	if detail != nil {
		detailArg = string(detail)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_log
	  (id, at, principal, key_id, on_behalf_of, agent_session, action, target, result, error_code, idem_key, detail, prev_hash, hash)
	  VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::jsonb,$13,$14)`,
		id, r.At, auditOneLine(r.Principal), nullText(r.KeyID), nullText(r.OnBehalfOf), nullText(r.AgentSession),
		r.Action, auditOneLine(r.Target), int16(r.Result), nullText(r.ErrorCode), nullText(auditOneLine(r.IdemKey)), detailArg,
		lastHash, hash); err != nil {
		return fmt.Errorf("store: insert audit row: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE audit_chain_head SET id = $1, hash = $2 WHERE one`, id, hash); err != nil {
		return fmt.Errorf("store: update audit chain head: %w", err)
	}
	return nil
}

func auditOneLine(s string) string {
	if strings.ContainsAny(s, "\r\n") {
		return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
	}
	return s
}

// canonicalAuditJSON sorts object keys, drops insignificant whitespace and
// keeps number literals (pgcore canonicalJSON).
func canonicalAuditJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var x any
	if err := dec.Decode(&x); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, x); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonicalJSON(buf *bytes.Buffer, x any) error {
	switch v := x.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSONStr(buf, k)
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, v[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case string:
		writeJSONStr(buf, v)
	case json.Number:
		buf.WriteString(v.String())
	case bool:
		buf.WriteString(strconv.FormatBool(v))
	case nil:
		buf.WriteString("null")
	default:
		return fmt.Errorf("unexpected JSON value %T", x)
	}
	return nil
}

func writeJSONStr(buf *bytes.Buffer, s string) {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	buf.Truncate(buf.Len() - 1)
}
