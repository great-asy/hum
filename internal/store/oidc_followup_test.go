package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/oidc"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// Follow-up of the #266 review (D56), at the store.

func saveOK(t *testing.T, st *store.OIDCStore, code string, now time.Time, awaiting bool) {
	t.Helper()
	o := oidc.Outcome{CodeHash: oidc.Hash(code), ExchangeChallenge: "c", Client: "web", CreatedAt: now, ExpiresAt: now.Add(time.Minute),
		Issuer: testIssuer, Subject: "sub-" + code, Claims: map[string]any{"preferred_username": code}}
	if awaiting {
		o.Client, o.AwaitingConfirm, o.ReturnTo = "cli", true, "http://127.0.0.1:5000/cb"
	}
	if err := st.SaveOutcome(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func codeRows(t *testing.T, db *pgtest.DB, code string) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM oidc_exchanges WHERE code_sha256 = $1`, oidc.Hash(code)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// IssueLoginKey deletes the code in its own transaction: a failure after
// the delete keeps the code, a success removes it, a second use finds
// none (OIDC_EXCHANGE_EXPIRED). A refusal keeps it too; ConsumeOutcome
// then removes it with its audit entry.
func TestOIDCIssueLoginKeyUsesCodeInTx(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	st := store.NewOIDCStore(db.Pool)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	saveOK(t, st, "c1", now, false)

	first := loginReq("user:c1", "sub-c1", now)
	first.CodeHash = oidc.Hash("c1")
	if _, err := st.IssueLoginKey(ctx, first); err != nil {
		t.Fatal(err)
	}
	if codeRows(t, db, "c1") != 0 {
		t.Fatal("code left after the key was issued")
	}
	again := loginReq("user:c1", "sub-c1", now)
	again.CodeHash = oidc.Hash("c1")
	if _, err := st.IssueLoginKey(ctx, again); !isCode(err, apierr.OIDCExchangeExpired) {
		t.Fatalf("second use: %v", err)
	}

	// The insert fails (the key id is taken) after the code was deleted.
	saveOK(t, st, "c2", now, false)
	dup := loginReq("user:c2", "sub-c2", now)
	dup.CodeHash, dup.KeyID = oidc.Hash("c2"), first.KeyID
	if _, err := st.IssueLoginKey(ctx, dup); err == nil {
		t.Fatal("duplicate key id accepted")
	}
	if codeRows(t, db, "c2") != 1 {
		t.Fatal("a failed issue used the code up")
	}
	retry := loginReq("user:c2", "sub-c2", now)
	retry.CodeHash = oidc.Hash("c2")
	if _, err := st.IssueLoginKey(ctx, retry); err != nil {
		t.Fatalf("retry: %v", err)
	}

	// An expired code is not taken.
	saveOK(t, st, "c3", now.Add(-2*time.Minute), false)
	late := loginReq("user:c3", "sub-c3", now)
	late.CodeHash = oidc.Hash("c3")
	if _, err := st.IssueLoginKey(ctx, late); !isCode(err, apierr.OIDCExchangeExpired) {
		t.Fatalf("expired code: %v", err)
	}

	// A refusal (no template) writes nothing and keeps the code.
	saveOK(t, st, "c4", now, false)
	refused := loginReq("user:c4", "sub-c4", now)
	refused.CodeHash, refused.Templates = oidc.Hash("c4"), nil
	if _, err := st.IssueLoginKey(ctx, refused); !isCode(err, apierr.OIDCSubjectUnmapped) {
		t.Fatalf("refusal: %v", err)
	}
	if codeRows(t, db, "c4") != 1 {
		t.Fatal("a refusal used the code up inside IssueLoginKey")
	}
	a := &oidc.LoginAudit{At: now, Principal: "user:c4", ErrorCode: string(apierr.OIDCSubjectUnmapped), Issuer: testIssuer, Subject: "sub-c4", Client: "web"}
	if ok, err := st.ConsumeOutcome(ctx, oidc.Hash("c4"), a); err != nil || !ok {
		t.Fatalf("consume: %v %v", ok, err)
	}
	if ok, err := st.ConsumeOutcome(ctx, oidc.Hash("c4"), a); err != nil || ok {
		t.Fatalf("second consume: %v %v", ok, err)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = $1 AND result = $2`, oidc.AuditAction, int16(core.AuditDenied)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("denied entries %d %v", n, err)
	}
}

// An outcome awaiting the loopback click is neither peeked, consumed nor
// issued; ConfirmOutcome moves it to a fresh code once, before it expires.
func TestOIDCConfirmOutcome(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	st := store.NewOIDCStore(db.Pool)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	saveOK(t, st, "tok", now, true)
	if _, ok, err := st.PeekOutcome(ctx, oidc.Hash("tok")); err != nil || ok {
		t.Fatalf("peek of a waiting outcome: %v %v", ok, err)
	}
	if ok, err := st.ConsumeOutcome(ctx, oidc.Hash("tok"), nil); err != nil || ok {
		t.Fatalf("consume of a waiting outcome: %v %v", ok, err)
	}
	r := loginReq("user:tok", "sub-tok", now)
	r.CodeHash = oidc.Hash("tok")
	if _, err := st.IssueLoginKey(ctx, r); !isCode(err, apierr.OIDCExchangeExpired) {
		t.Fatalf("issue with a waiting outcome: %v", err)
	}
	if _, ok, err := st.ConfirmOutcome(ctx, oidc.Hash("tok"), oidc.Hash("code"), now.Add(2*time.Minute), now.Add(3*time.Minute)); err != nil || ok {
		t.Fatalf("confirm after expiry: %v %v", ok, err)
	}
	rt, ok, err := st.ConfirmOutcome(ctx, oidc.Hash("tok"), oidc.Hash("code"), now, now.Add(time.Minute))
	if err != nil || !ok || rt != "http://127.0.0.1:5000/cb" {
		t.Fatalf("confirm: %q %v %v", rt, ok, err)
	}
	if _, ok, _ := st.ConfirmOutcome(ctx, oidc.Hash("tok"), oidc.Hash("code2"), now, now.Add(time.Minute)); ok {
		t.Fatal("confirmed twice")
	}
	o, ok, err := st.PeekOutcome(ctx, oidc.Hash("code"))
	if err != nil || !ok || o.AwaitingConfirm || o.Subject != "sub-tok" {
		t.Fatalf("outcome after the click: %+v %v %v", o, ok, err)
	}
}

// CreateAttempt refuses past maxPending unexpired attempts.
func TestOIDCCreateAttemptCap(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	st := store.NewOIDCStore(db.Pool)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	att := func(i int, at time.Time) oidc.Attempt {
		return oidc.Attempt{StateHash: oidc.Hash("s" + string(rune('a'+i))), CookieHash: oidc.Hash("c"), Nonce: "n", CodeVerifier: "v",
			RedirectURI: "https://hum.example/cb", ReturnTo: "/", ExchangeChallenge: "x", CreatedAt: at, ExpiresAt: at.Add(10 * time.Minute)}
	}
	for i := 0; i < 2; i++ {
		if err := st.CreateAttempt(ctx, att(i, now), 2); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateAttempt(ctx, att(2, now), 2); !errors.Is(err, oidc.ErrTooManyPending) {
		t.Fatalf("third: %v", err)
	}
	if err := st.CreateAttempt(ctx, att(3, now), 0); err != nil {
		t.Fatalf("no cap: %v", err)
	}
	if err := st.CreateAttempt(ctx, att(4, now.Add(11*time.Minute)), 2); err != nil {
		t.Fatalf("after the others expired: %v", err)
	}
}

// One login template per person, and unbinding, at the store: the second
// registration is refused before issue runs; unbinding clears the
// registration, revokes the login keys and is audited.
func TestOIDCTemplateExistsAndUnbind(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	st := store.NewOIDCStore(db.Pool)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	issue := func(id string) func(context.Context) (string, error) {
		return func(ctx context.Context) (string, error) {
			_, err := db.Pool.Exec(ctx, `INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email,
			  kind, paths, ops, issued_by, created_at) VALUES ($1, sha256(convert_to($1, 'UTF8')), 'user:lou', 'L', 'l@example.com', 1, '{/}', '{read}', 'user:admin', $2)`, id, now)
			return id, err
		}
	}
	if _, ok, err := st.LockedRegisterKeyOIDC(ctx, regReq("user:lou", "sub-lou", now), issue("k_t1")); err != nil || !ok {
		t.Fatalf("register: %v %v", ok, err)
	}
	called := false
	_, _, err := st.LockedRegisterKeyOIDC(ctx, regReq("user:lou", "sub-lou", now), func(context.Context) (string, error) {
		called = true
		return "", nil
	})
	var te *oidc.TemplateExistsError
	if !errors.As(err, &te) || te.KeyID != "k_t1" || called {
		t.Fatalf("second registration: %v, issue called %v", err, called)
	}
	// The early check leaves the template to the locked one: a retry of
	// the request that registered k_t1 must get as far as its replay.
	if err := st.CheckKeyOIDC(ctx, "user:lou", testIssuer, "sub-lou"); err != nil {
		t.Fatalf("early check: %v", err)
	}
	if err := st.CheckKeyOIDC(ctx, "user:lou", testIssuer, "sub-other"); err != oidc.ErrBindingTaken {
		t.Fatalf("early check, another sub: %v", err)
	}
	k, err := st.IssueLoginKey(ctx, loginReq("user:lou", "sub-lou", now))
	if err != nil || k.Info.ParentKeyID != "k_t1" {
		t.Fatalf("login: %+v %v", k.Info, err)
	}

	admin := core.Caller{KeyID: "k_admin", Principal: "user:admin"}
	if _, err := st.UnbindOIDC(ctx, oidc.UnbindRequest{Principal: "user:nobody", Caller: admin, Now: now}); !isCode(err, apierr.NotFound) {
		t.Fatalf("unbind nobody: %v", err)
	}
	u, err := st.UnbindOIDC(ctx, oidc.UnbindRequest{Principal: "user:lou", Caller: admin, Reason: "test", Now: now})
	if err != nil || u.Subject != "sub-lou" || len(u.Unregistered) != 1 || u.Unregistered[0] != "k_t1" || u.Revoked != 1 {
		t.Fatalf("unbind: %+v %v", u, err)
	}
	var revoked, cleared bool
	if err := db.Pool.QueryRow(ctx, `SELECT (SELECT revoked_at IS NOT NULL FROM access_keys WHERE key_id = $1),
	    (SELECT oidc_issuer IS NULL AND revoked_at IS NULL FROM access_keys WHERE key_id = 'k_t1')`, k.Info.KeyID).Scan(&revoked, &cleared); err != nil || !revoked || !cleared {
		t.Fatalf("after unbind: login key revoked %v, template cleared and valid %v, %v", revoked, cleared, err)
	}
	if b := binding(t, db.Pool, "user:lou"); b != "" {
		t.Fatalf("binding %q left", b)
	}
	// With no binding and no registration a new registration goes through.
	if err := st.CheckKeyOIDC(ctx, "user:lou", testIssuer, "sub-lou-new"); err != nil {
		t.Fatalf("check after unbind: %v", err)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = $1 AND principal = 'user:admin' AND target = 'principal/user:lou'`,
		oidc.UnbindAction).Scan(&n); err != nil || n != 1 {
		t.Fatalf("unbind audit %d %v", n, err)
	}
}

func regReq(principal, sub string, now time.Time) oidc.RegisterRequest {
	return oidc.RegisterRequest{Principal: principal, Issuer: testIssuer, Subject: sub,
		Caller: core.Caller{KeyID: "k_admin", Principal: "user:admin"}, IdemKey: "idem-" + principal, Now: now}
}

// A registration writes one auth.oidc_register entry in its own
// transaction: none when the registration does not happen (the binding
// is taken, or the key is not fit), and none left behind when that
// transaction fails.
func TestOIDCRegisterAudit(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	st := store.NewOIDCStore(db.Pool)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	issue := func(id, principal string, kind int) func(context.Context) (string, error) {
		return func(ctx context.Context) (string, error) {
			_, err := db.Pool.Exec(ctx, `INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email,
			  kind, paths, ops, issued_by, created_at) VALUES ($1, sha256(convert_to($1, 'UTF8')), $2, 'N', 'n@example.com', $3, '{/}', '{read}', 'user:admin', $4)`,
				id, principal, kind, now)
			return id, err
		}
	}
	count := func() int {
		t.Helper()
		var n int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = $1`, oidc.RegisterAction).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, ok, err := st.LockedRegisterKeyOIDC(ctx, regReq("user:nia", "sub-nia", now), issue("k_nia", "user:nia", 1)); err != nil || !ok {
		t.Fatalf("register: %v %v", ok, err)
	}
	var principal, keyID, target, idem, dIss, dSub, dKey string
	var result int
	if err := db.Pool.QueryRow(ctx, `SELECT principal, coalesce(key_id, ''), target, result, coalesce(idem_key, ''),
	    detail->>'issuer', detail->>'sub', detail->>'key_id'
	  FROM audit_log WHERE action = $1`, oidc.RegisterAction).Scan(&principal, &keyID, &target, &result, &idem, &dIss, &dSub, &dKey); err != nil {
		t.Fatal(err)
	}
	if principal != "user:admin" || keyID != "k_admin" || target != "principal/user:nia" || result != int(core.AuditOK) || idem != "idem-user:nia" ||
		dIss != testIssuer || dSub != "sub-nia" || dKey != "k_nia" {
		t.Fatalf("entry %s %s %s %d %s %s %s %s", principal, keyID, target, result, idem, dIss, dSub, dKey)
	}
	// Refused before issue: nothing written.
	if _, _, err := st.LockedRegisterKeyOIDC(ctx, regReq("user:nia", "sub-other", now), issue("k_x", "user:nia", 1)); err != oidc.ErrBindingTaken {
		t.Fatalf("taken: %v", err)
	}
	// Issued, but not a person key: left without oidc, nothing written.
	if _, ok, err := st.LockedRegisterKeyOIDC(ctx, regReq("user:oz", "sub-oz", now), issue("k_oz", "user:oz", 2)); err != nil || ok {
		t.Fatalf("service key: %v %v", ok, err)
	}
	if n := count(); n != 1 {
		t.Fatalf("%d entries, want 1", n)
	}
	// The audit row fails (a constraint refuses it): the identity and the
	// binding roll back with it.
	if _, err := db.Pool.Exec(ctx, `ALTER TABLE audit_log ADD CONSTRAINT no_register CHECK (action <> 'auth.oidc_register' OR target <> 'principal/user:pia')`); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.LockedRegisterKeyOIDC(ctx, regReq("user:pia", "sub-pia", now), issue("k_pia", "user:pia", 1)); err == nil || ok {
		t.Fatalf("failing audit: %v %v", ok, err)
	}
	var iss *string
	if err := db.Pool.QueryRow(ctx, `SELECT oidc_issuer FROM access_keys WHERE key_id = 'k_pia'`).Scan(&iss); err != nil || iss != nil {
		t.Fatalf("k_pia oidc %v %v", iss, err)
	}
	if b := binding(t, db.Pool, "user:pia"); b != "" {
		t.Fatalf("binding %q without its audit entry", b)
	}
}

// Unbinding drops the sub's outcomes in flight (codes not used, pages not
// clicked) and leaves failed outcomes and other subs' alone; the dropped
// ones can no longer be confirmed or exchanged.
func TestOIDCUnbindDropsOutcomes(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	st := store.NewOIDCStore(db.Pool)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	if _, err := st.IssueLoginKey(ctx, loginReq("user:quinn", "sub-quinn", now)); err != nil {
		t.Fatal(err)
	}
	put := func(code, sub, fail string, awaiting bool) {
		t.Helper()
		o := oidc.Outcome{CodeHash: oidc.Hash(code), ExchangeChallenge: "c", Client: "cli", Issuer: testIssuer, Subject: sub,
			FailReason: fail, CreatedAt: now, ExpiresAt: now.Add(time.Hour), AwaitingConfirm: awaiting}
		if awaiting {
			o.ReturnTo = "http://127.0.0.1:1/cb"
		}
		if err := st.SaveOutcome(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	put("hx_code", "sub-quinn", "", false)
	put("hc_page", "sub-quinn", "", true)
	put("hx_failed", "sub-quinn", "provider_error", false)
	put("hx_other", "sub-ruth", "", false)

	u, err := st.UnbindOIDC(ctx, oidc.UnbindRequest{Principal: "user:quinn", Caller: core.Caller{KeyID: "k_admin", Principal: "user:admin"}, Now: now})
	if err != nil {
		t.Fatalf("unbind: %+v %v", u, err)
	}
	left := map[string]bool{}
	for _, c := range []string{"hx_code", "hc_page", "hx_failed", "hx_other"} {
		var n int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM oidc_exchanges WHERE code_sha256 = $1`, oidc.Hash(c)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		left[c] = n == 1
	}
	if left["hx_code"] || left["hc_page"] || !left["hx_failed"] || !left["hx_other"] {
		t.Fatalf("rows left %v", left)
	}
	if _, ok, err := st.ConfirmOutcome(ctx, oidc.Hash("hc_page"), oidc.Hash("hx_new"), now, now.Add(time.Minute)); err != nil || ok {
		t.Fatalf("confirm a dropped page: %v %v", ok, err)
	}
	req := loginReq("user:quinn", "sub-quinn", now)
	req.CodeHash = oidc.Hash("hx_code")
	if _, err := st.IssueLoginKey(ctx, req); !isCode(err, apierr.OIDCExchangeExpired) {
		t.Fatalf("exchange a dropped code: %v", err)
	}
	if b := binding(t, db.Pool, "user:quinn"); b != "" {
		t.Fatalf("bound again to %q", b)
	}
	var dropped string
	if err := db.Pool.QueryRow(ctx, `SELECT detail->>'dropped_logins' FROM audit_log WHERE action = $1`, oidc.UnbindAction).Scan(&dropped); err != nil || dropped != "2" {
		t.Fatalf("dropped_logins %q %v", dropped, err)
	}
}
