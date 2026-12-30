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

// CreateAttempt stores a login attempt and sweeps long-expired attempts and
// exchange codes.
func (s *OIDCStore) CreateAttempt(ctx context.Context, a oidc.Attempt) error {
	if _, err := s.pool.Exec(ctx, `INSERT INTO oidc_login_attempts
	  (state_sha256, cookie_sha256, nonce, code_verifier, redirect_uri, return_to, exchange_challenge, created_at, expires_at)
	  VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		a.StateHash, a.CookieHash, a.Nonce, a.CodeVerifier, a.RedirectURI, a.ReturnTo, a.ExchangeChallenge, a.CreatedAt, a.ExpiresAt); err != nil {
		return fmt.Errorf("store: oidc attempt: %w", err)
	}
	cut := a.CreatedAt.Add(-sweepAfter)
	if _, err := s.pool.Exec(ctx, `WITH a AS (DELETE FROM oidc_login_attempts WHERE expires_at < $1)
	  DELETE FROM oidc_exchanges WHERE expires_at < $1`, cut); err != nil {
		return fmt.Errorf("store: oidc sweep: %w", err)
	}
	return nil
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
	  (code_sha256, exchange_challenge, client, fail_reason, provider_error, issuer, subject, claims, created_at, expires_at)
	  VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,$10)`,
		o.CodeHash, o.ExchangeChallenge, o.Client, nullText(o.FailReason), nullText(o.ProviderError),
		nullText(o.Issuer), nullText(o.Subject), claims, o.CreatedAt, o.ExpiresAt)
	if err != nil {
		return fmt.Errorf("store: oidc outcome: %w", err)
	}
	return nil
}

// TakeOutcome deletes and returns the outcome under this code hash.
func (s *OIDCStore) TakeOutcome(ctx context.Context, codeHash []byte) (oidc.Outcome, bool, error) {
	var o oidc.Outcome
	var fail, perr, iss, sub, claims *string
	err := s.pool.QueryRow(ctx, `DELETE FROM oidc_exchanges WHERE code_sha256 = $1
	  RETURNING code_sha256, exchange_challenge, client, fail_reason, provider_error, issuer, subject, claims::text, created_at, expires_at`,
		codeHash).Scan(&o.CodeHash, &o.ExchangeChallenge, &o.Client, &fail, &perr, &iss, &sub, &claims, &o.CreatedAt, &o.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return oidc.Outcome{}, false, nil
	}
	if err != nil {
		return oidc.Outcome{}, false, fmt.Errorf("store: oidc take outcome: %w", err)
	}
	o.FailReason, o.ProviderError, o.Issuer, o.Subject = deref(fail), deref(perr), deref(iss), deref(sub)
	if claims != nil {
		if err := json.Unmarshal([]byte(*claims), &o.Claims); err != nil {
			return oidc.Outcome{}, false, fmt.Errorf("store: oidc claims: %w", err)
		}
	}
	return o, true, nil
}

// lockBindings locks the bindings of principal and of (issuer, subject) and
// reports whether they allow this pair: ok = false when the principal is
// bound to another (issuer, sub) or the (issuer, sub) to another principal;
// bound = the pair itself is already bound.
func lockBindings(ctx context.Context, tx pgx.Tx, principal, issuer, subject string) (ok, bound bool, err error) {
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
	rows, err := tx.Query(ctx, `SELECT k.key_id, k.principal, k.author_name, k.author_email, k.paths, k.ops, k.labels::text,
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
	 LIMIT 1`, principal, issuer, subject, now, maxLoginChain)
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

// maxLoginChain is pgcore.MaxKeyChain - 1: a template key with that many
// keys above it can't have a child.
const maxLoginChain = 31

// IssueLoginKey issues the key of a successful login (openapi oidcExchange).
func (s *OIDCStore) IssueLoginKey(ctx context.Context, req oidc.LoginKeyRequest) (oidc.IssuedLogin, error) {
	var res oidc.IssuedLogin
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		ok, bound, err := lockBindings(ctx, tx, req.Principal, req.Issuer, req.Subject)
		if err != nil {
			return err
		}
		if !ok {
			return oidc.Unmapped("subject_mismatch", "", req.Principal,
				"this principal is bound to another account at the issuer, or this account to another principal")
		}
		now := req.Now.UTC().Truncate(time.Microsecond)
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
			if _, err := tx.Exec(ctx, `INSERT INTO oidc_bindings (principal, issuer, subject, key_id, created_at)
			  VALUES ($1,$2,$3,$4,$5)`, req.Principal, req.Issuer, req.Subject, info.KeyID, now); err != nil {
				return fmt.Errorf("store: oidc binding: %w", err)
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
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return appendAuditRow(ctx, tx, auditRow{
			At: a.At.UTC().Truncate(time.Microsecond), Principal: a.Principal, Action: oidc.AuditAction,
			Target: "oidc:" + a.Issuer, Result: core.AuditDenied, ErrorCode: a.ErrorCode, IdemKey: a.IdemKey,
			Detail: loginDetail(a.Issuer, a.Subject, a.Client, ""),
		})
	})
}

// CheckKeyOIDC reports whether a person key for principal may be
// registered with (issuer, subject) (POST /keys with oidc): neither side is
// bound to something else.
func (s *OIDCStore) CheckKeyOIDC(ctx context.Context, principal, issuer, subject string) (bool, error) {
	var conflict bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM oidc_bindings
	  WHERE (principal = $1 AND (issuer <> $2 OR subject <> $3)) OR (issuer = $2 AND subject = $3 AND principal <> $1))`,
		principal, issuer, subject).Scan(&conflict)
	if err != nil {
		return false, fmt.Errorf("store: oidc check binding: %w", err)
	}
	return !conflict, nil
}

// RegisterKeyOIDC sets the OIDC identity of a person key that core has just
// issued (POST /keys with oidc) and binds the principal when it is not yet
// bound. ok = false, and nothing is changed, when a binding of either side
// to something else appeared meanwhile.
func (s *OIDCStore) RegisterKeyOIDC(ctx context.Context, keyID, principal, issuer, subject string, now time.Time) (bool, error) {
	ok := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		free, bound, err := lockBindings(ctx, tx, principal, issuer, subject)
		if err != nil || !free {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE access_keys SET oidc_issuer = $2, oidc_subject = $3
		  WHERE key_id = $1 AND kind = 1 AND principal = $4 AND source IS NULL`, keyID, issuer, subject, principal)
		if err != nil {
			return fmt.Errorf("store: oidc register key: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("store: oidc register key: key %s is not a person key of %s", keyID, principal)
		}
		if !bound {
			if _, err := tx.Exec(ctx, `INSERT INTO oidc_bindings (principal, issuer, subject, key_id, created_at)
			  VALUES ($1,$2,$3,$4,$5)`, principal, issuer, subject, keyID, now); err != nil {
				return fmt.Errorf("store: oidc binding: %w", err)
			}
		}
		ok = true
		return nil
	})
	return ok, err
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
