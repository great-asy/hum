package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/oidc"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

const testIssuer = "https://idp.example"

var anyone = []oidc.Template{{Name: "all", Principals: []string{"user:*"}, Paths: []string{"/kb/"}, Ops: []string{"read"}}}

var loginSeq int

func loginReq(principal, subject string, now time.Time) oidc.LoginKeyRequest {
	loginSeq++
	return oidc.LoginKeyRequest{
		Issuer: testIssuer, Subject: subject, Principal: principal,
		Name: "N", Email: "n@example.com", EmailVerified: true, Client: "web",
		Templates: anyone, KeyTTL: time.Hour, DefaultMaxLevel: 1,
		KeyID: fmt.Sprintf("k_login%04d", loginSeq), Secret: fmt.Sprintf("hum_secret%04d", loginSeq), Now: now,
	}
}

func binding(t *testing.T, pool *pgxpool.Pool, principal string) string {
	t.Helper()
	var sub string
	err := pool.QueryRow(context.Background(), `SELECT subject FROM oidc_bindings WHERE principal = $1`, principal).Scan(&sub)
	if err == pgx.ErrNoRows {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

// waitBlocked fails the test if done delivers within d (the call should be
// waiting on a lock).
func waitBlocked[T any](t *testing.T, done <-chan T, d time.Duration, what string) {
	t.Helper()
	select {
	case v := <-done:
		t.Fatalf("%s returned while it should wait: %v", what, v)
	case <-time.After(d):
	}
}

// A binding a concurrent transaction is making, not committed yet when the
// login reads the bindings: the login must not end in a unique violation
// (500, the exchange code already burnt) but in subject_mismatch for
// another sub, and in a normal login for the same sub.
func TestOIDCIssueLoginKeyConcurrentBinding(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	st := store.NewOIDCStore(db.Pool)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name, principal, subject string // the login; the other transaction binds user:p/sub-a
		wantMismatch             bool
	}{
		{"principal bound to another sub", "user:p1", "sub-b", true},
		{"sub bound to another principal", "user:q1", "sub-a", true},
		{"same pair", "user:p1", "sub-a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sfx := strings.ReplaceAll(tc.name, " ", "_")
			p := tc.principal + "_" + sfx
			holder := "user:p1_" + sfx
			subA := "sub-a_" + sfx
			sub := tc.subject + "_" + sfx
			tx, err := db.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, `INSERT INTO oidc_bindings (principal, issuer, subject, key_id, created_at)
			  VALUES ($1, $2, $3, 'k_other', $4)`, holder, testIssuer, subA, now); err != nil {
				t.Fatal(err)
			}
			type res struct {
				k   oidc.IssuedLogin
				err error
			}
			done := make(chan res, 1)
			go func() {
				k, err := st.IssueLoginKey(ctx, loginReq(p, sub, now))
				done <- res{k, err}
			}()
			waitBlocked(t, done, 300*time.Millisecond, "IssueLoginKey")
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			r := <-done
			if tc.wantMismatch {
				var ce *core.Error
				if !isCode(r.err, apierr.OIDCSubjectUnmapped) || !asCoreError(r.err, &ce) ||
					ce.Details.(*oidc.SubjectUnmappedDetails).Reason != "subject_mismatch" {
					t.Fatalf("login: %v, want OIDC_SUBJECT_UNMAPPED subject_mismatch", r.err)
				}
				var n int
				if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM access_keys WHERE principal = $1`, p).Scan(&n); err != nil || n != 0 {
					t.Fatalf("keys of %s after a refused login: %d %v", p, n, err)
				}
				return
			}
			if r.err != nil || r.k.Info.Principal != p {
				t.Fatalf("login: %+v %v", r.k, r.err)
			}
			if b := binding(t, db.Pool, p); b != subA {
				t.Fatalf("binding %q", b)
			}
		})
	}
}

// POST /keys with oidc holds the binding locks from its check, over core's
// issue, to its registration: a login for the same principal with another
// sub waits, then finds the binding the registration made. Without the
// locks the login bound the other sub first and the registration answered
// 201 without oidc.
func TestOIDCRegisterKeyHoldsOffLogins(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	st := store.NewOIDCStore(db.Pool)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	inIssue := make(chan struct{})
	release := make(chan struct{})
	type regRes struct {
		keyID      string
		registered bool
		err        error
	}
	regDone := make(chan regRes, 1)
	go func() {
		id, ok, err := st.LockedRegisterKeyOIDC(ctx, "user:alice", testIssuer, "sub-alice", now, func(ctx context.Context) (string, error) {
			close(inIssue)
			<-release
			// What core's IssueKey commits: a person key without source.
			_, err := db.Pool.Exec(ctx, `INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email,
			  kind, paths, ops, issued_by, created_at) VALUES ('k_reg', sha256('x'), 'user:alice', 'A', 'a@example.com', 1, '{/}', '{read}', 'user:admin', $1)`, now)
			return "k_reg", err
		})
		regDone <- regRes{id, ok, err}
	}()
	<-inIssue

	loginDone := make(chan error, 1)
	go func() {
		_, err := st.IssueLoginKey(ctx, loginReq("user:alice", "sub-mallory", now))
		loginDone <- err
	}()
	waitBlocked(t, loginDone, 300*time.Millisecond, "a login during POST /keys")
	close(release)
	r := <-regDone
	if r.err != nil || !r.registered || r.keyID != "k_reg" {
		t.Fatalf("register: %+v", r)
	}
	if err := <-loginDone; !isCode(err, apierr.OIDCSubjectUnmapped) {
		t.Fatalf("login after the registration: %v, want OIDC_SUBJECT_UNMAPPED", err)
	}
	if b := binding(t, db.Pool, "user:alice"); b != "sub-alice" {
		t.Fatalf("binding %q, want sub-alice", b)
	}
	var iss, sub *string
	if err := db.Pool.QueryRow(ctx, `SELECT oidc_issuer, oidc_subject FROM access_keys WHERE key_id = 'k_reg'`).Scan(&iss, &sub); err != nil ||
		iss == nil || *iss != testIssuer || sub == nil || *sub != "sub-alice" {
		t.Fatalf("k_reg oidc: %v %v %v", iss, sub, err)
	}

	// With the binding in place a second registration for another sub is
	// refused before issue runs.
	called := false
	_, _, err := st.LockedRegisterKeyOIDC(ctx, "user:alice", testIssuer, "sub-other", now, func(context.Context) (string, error) {
		called = true
		return "", nil
	})
	if err != oidc.ErrBindingTaken || called {
		t.Fatalf("second registration: %v, issue called %v", err, called)
	}

	// The locks are released: a login for the registered sub goes through
	// at once and copies k_reg.
	k, err := st.IssueLoginKey(ctx, loginReq("user:alice", "sub-alice", now))
	if err != nil || k.Info.ParentKeyID != "k_reg" {
		t.Fatalf("login with the registered sub: %+v %v", k.Info, err)
	}
}

// Unused successful exchange codes are audited once when they expire;
// failed ones (audited at the callback) are only deleted.
func TestOIDCExpireOutcomes(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	st := store.NewOIDCStore(db.Pool)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	save := func(code string, fail string, expires time.Time) {
		t.Helper()
		o := oidc.Outcome{CodeHash: oidc.Hash(code), ExchangeChallenge: "c", Client: "cli", CreatedAt: now.Add(-time.Minute), ExpiresAt: expires,
			FailReason: fail}
		if fail == "" {
			o.Issuer, o.Subject, o.Claims = testIssuer, "sub-"+code, map[string]any{"preferred_username": code}
		}
		if err := st.SaveOutcome(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	save("ok1", "", now)                  // expires right now
	save("ok2", "", now.Add(time.Second)) // not yet
	save("bad", "token_invalid", now.Add(-time.Second))
	var seen []string
	audit := func(o oidc.Outcome) oidc.LoginAudit {
		seen = append(seen, o.Subject)
		return oidc.LoginAudit{At: now, Principal: "user:" + o.Claims["preferred_username"].(string), ErrorCode: string(apierr.OIDCExchangeExpired),
			Issuer: o.Issuer, Subject: o.Subject, Client: o.Client}
	}
	n, err := st.ExpireOutcomes(ctx, now, audit)
	if err != nil || n != 1 || len(seen) != 1 || seen[0] != "sub-ok1" {
		t.Fatalf("expire: %d %v %v", n, seen, err)
	}
	if n, err := st.ExpireOutcomes(ctx, now, audit); err != nil || n != 0 {
		t.Fatalf("second sweep: %d %v", n, err)
	}
	var left []string
	rows, _ := db.Pool.Query(ctx, `SELECT subject FROM oidc_exchanges`)
	for rows.Next() {
		var s *string
		_ = rows.Scan(&s)
		if s != nil {
			left = append(left, *s)
		}
	}
	rows.Close()
	if len(left) != 1 || left[0] != "sub-ok2" {
		t.Fatalf("left %v", left)
	}
	var cnt int
	var principal, code string
	if err := db.Pool.QueryRow(ctx, `SELECT count(*), min(principal), min(error_code) FROM audit_log WHERE action = $1`, oidc.AuditAction).
		Scan(&cnt, &principal, &code); err != nil || cnt != 1 || principal != "user:ok1" || code != "OIDC_EXCHANGE_EXPIRED" {
		t.Fatalf("audit: %d %s %s %v", cnt, principal, code, err)
	}
}

// The template lookup can use keys_oidc_template: its predicate is the
// query's. The index of the first 0014 draft (source IS NULL) could not
// be used, since the query says source IS DISTINCT FROM 'oidc'.
func TestOIDCTemplateIndexUsed(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	// Many keys of one principal (keys_principal is no help) and a few with
	// an OIDC identity.
	if _, err := db.Pool.Exec(ctx, `INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email,
	    kind, paths, ops, issued_by, created_at, oidc_issuer, oidc_subject)
	  SELECT 'k_' || i, sha256(convert_to(i::text, 'UTF8')), 'user:alice', 'A', 'a@example.com', 1, '{/}', '{read}', 'user:admin', $1,
	         CASE WHEN i % 500 = 0 THEN $2 END, CASE WHEN i % 500 = 0 THEN 'sub-' || i END
	    FROM generate_series(1, 5000) AS i`, now, testIssuer); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `ANALYZE access_keys`); err != nil {
		t.Fatal(err)
	}
	plan := func() string {
		t.Helper()
		rows, err := db.Pool.Query(ctx, "EXPLAIN "+store.PersonTemplateSQL, "user:alice", testIssuer, "sub-500", now, 31)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var l string
			if err := rows.Scan(&l); err != nil {
				t.Fatal(err)
			}
			b.WriteString(l + "\n")
		}
		return b.String()
	}
	if p := plan(); !strings.Contains(p, "keys_oidc_template") {
		t.Fatalf("plan does not use keys_oidc_template:\n%s", p)
	}
	// The old predicate: not usable for this query.
	if _, err := db.Pool.Exec(ctx, `DROP INDEX keys_oidc_template;
	  CREATE INDEX keys_oidc_template_old ON access_keys (oidc_issuer, oidc_subject, created_at DESC)
	    WHERE oidc_issuer IS NOT NULL AND source IS NULL`); err != nil {
		t.Fatal(err)
	}
	if p := plan(); strings.Contains(p, "keys_oidc_template_old") {
		t.Fatalf("the source IS NULL index is used after all:\n%s", p)
	}
}

func asCoreError(err error, ce **core.Error) bool {
	e, ok := err.(*core.Error)
	if ok {
		*ce = e
	}
	return ok
}
