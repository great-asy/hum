package api_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/oidc"
)

// Follow-up of the #266 review (D56): first logins, one template per
// person, unbinding, the exchange code and the issued key in one
// transaction, the loopback confirmation page, groups, and the cap on
// logins in flight.

var everyone = []oidc.Template{{Name: "all", Principals: []string{"user:*"}, Paths: []string{"/kb/"}, Ops: []string{"read"}}}

// register issues a person key for principal with an OIDC identity (POST
// /keys with oidc) and returns the reply.
func (e *oidcEnv) register(principal, sub string, extra map[string]any) resp {
	e.t.Helper()
	body := map[string]any{"kind": "person", "principal": principal, "name": "laptop", "author_name": "P", "author_email": "p@example.com",
		"paths": []string{"/"}, "ops": []string{"read", "write"}, "oidc": map[string]string{"issuer": e.idpURL, "subject": sub}}
	for k, v := range extra {
		body[k] = v
	}
	return e.api("POST", "/keys", e.srv.AdminKey, idemKey(), body)
}

func keyOf(t *testing.T, r resp) (map[string]any, string) {
	t.Helper()
	if r.status != http.StatusCreated {
		t.Fatalf("want 201: %d %s", r.status, r.body)
	}
	m := r.obj(t)
	k, _ := m["key"].(map[string]any)
	s, _ := m["secret"].(string)
	return k, s
}

func (e *oidcEnv) bindingOf(principal string) string {
	e.t.Helper()
	var sub string
	err := e.srv.Pool.QueryRow(e.ctx, `SELECT subject FROM oidc_bindings WHERE principal = $1`, principal).Scan(&sub)
	if err != nil {
		return ""
	}
	return sub
}

// loginAs logs in as the issuer's bob under another name and sub.
func (e *oidcEnv) loginAs(name, sub, returnTo string) loginRun {
	e.t.Helper()
	e.idp.Tamper.Set(func(c map[string]any) { c["preferred_username"] = name; c["sub"] = sub }, false, 0)
	defer e.idp.Tamper.Set(nil, false, 0)
	return e.login("bob", returnTo, nil)
}

// 1. A first login never takes over a principal that already has a person
// key in hum: needs_registration, audited, no binding made. Once an admin
// registers the account the login works. A principal first bound by a
// login keeps working after it is given a plain person key.
func TestOIDCFirstLoginNeedsRegistration(t *testing.T) {
	e := newOIDCEnv(t, everyone)
	// dave has a plain person key (no oidc), revoked even: still his name.
	plain := map[string]any{"kind": "person", "principal": "user:dave", "author_name": "Dave", "author_email": "d@example.com",
		"paths": []string{"/"}, "ops": []string{"read", "write", "merge"}}
	pk, _ := keyOf(t, e.api("POST", "/keys", e.srv.AdminKey, idemKey(), plain))
	if r := e.api("DELETE", "/keys/"+pk["key_id"].(string), e.srv.AdminKey, idemKey(), nil); r.status != 200 {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	before := len(e.audit(oidc.AuditAction))
	d := e.exchange(e.loginAs("dave", "sub-dave", "/")).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED")
	if d["reason"] != "needs_registration" || d["principal"] != "user:dave" {
		t.Fatalf("details %v", d)
	}
	es := e.audit(oidc.AuditAction)
	if len(es) != before+1 || es[len(es)-1].Result != core.AuditDenied || es[len(es)-1].ErrorCode != "OIDC_SUBJECT_UNMAPPED" ||
		es[len(es)-1].Principal != "user:dave" {
		t.Fatalf("audit %+v", es[before:])
	}
	if b := e.bindingOf("user:dave"); b != "" {
		t.Fatalf("a refused first login bound dave to %q", b)
	}
	// The admin registers the account: the login copies that key.
	tk, _ := keyOf(t, e.register("user:dave", "sub-dave", nil))
	k, _ := keyOf(t, e.exchange(e.loginAs("dave", "sub-dave", "/")))
	if k["parent_key_id"] != tk["key_id"] {
		t.Fatalf("login key %v, want a child of %v", k, tk["key_id"])
	}

	// erin's first login binds her (deployment template); a plain person
	// key issued afterwards does not lock her out.
	keyOf(t, e.exchange(e.loginAs("erin", "sub-erin", "/")))
	plain["principal"] = "user:erin"
	keyOf(t, e.api("POST", "/keys", e.srv.AdminKey, idemKey(), plain))
	if k, _ := keyOf(t, e.exchange(e.loginAs("erin", "sub-erin", "/"))); k["issued_by"] != oidc.SystemPrincipal {
		t.Fatalf("erin's second login: %v", k)
	}
	e.verifyAudit()
}

// a. A registered person never falls back to the deployment template: with
// the registered key revoked or expired the login is refused, although
// user:* matches.
func TestOIDCRegisteredNoFallback(t *testing.T) {
	e := newOIDCEnv(t, everyone)
	tk, _ := keyOf(t, e.register("user:fred", "sub-fred", nil))
	keyOf(t, e.exchange(e.loginAs("fred", "sub-fred", "/")))
	if r := e.api("DELETE", "/keys/"+tk["key_id"].(string), e.srv.AdminKey, idemKey(), nil); r.status != 200 {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	d := e.exchange(e.loginAs("fred", "sub-fred", "/")).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED")
	if d["reason"] != "registered_key_unusable" || d["principal"] != "user:fred" {
		t.Fatalf("revoked: %v", d)
	}

	// Expired: the template key lives 60 s; the login comes 2 min later.
	keyOf(t, e.register("user:gina", "sub-gina", map[string]any{"expires_in": 60}))
	e.skew.Store(int64(2 * time.Minute))
	defer e.skew.Store(0)
	d = e.exchange(e.loginAs("gina", "sub-gina", "/")).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED")
	if d["reason"] != "registered_key_unusable" {
		t.Fatalf("expired: %v", d)
	}
	var n int
	if err := e.srv.Pool.QueryRow(e.ctx, `SELECT count(*) FROM access_keys WHERE principal = 'user:gina' AND source = 'oidc'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("gina's login keys: %d %v", n, err)
	}
}

// a. One login template per person: registering a second person key with
// oidc while the first is neither revoked nor expired is 409
// ALREADY_EXISTS naming it; after revoking it a new one may be registered.
func TestOIDCOneTemplatePerPerson(t *testing.T) {
	e := newOIDCEnv(t, nil)
	first, _ := keyOf(t, e.register("user:hal", "sub-hal", nil))
	d := e.register("user:hal", "sub-hal", nil).errCode(t, 409, "ALREADY_EXISTS")
	if d["kind"] != "oidc_template" || d["id"] != first["key_id"] {
		t.Fatalf("details %v", d)
	}
	// A plain person key for hal is still fine.
	keyOf(t, e.api("POST", "/keys", e.srv.AdminKey, idemKey(), map[string]any{"kind": "person", "principal": "user:hal",
		"author_name": "H", "author_email": "h@example.com", "paths": []string{"/"}, "ops": []string{"read"}}))
	if r := e.api("DELETE", "/keys/"+first["key_id"].(string), e.srv.AdminKey, idemKey(), nil); r.status != 200 {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	second, _ := keyOf(t, e.register("user:hal", "sub-hal", nil))
	k, _ := keyOf(t, e.exchange(e.loginAs("hal", "sub-hal", "/")))
	if k["parent_key_id"] != second["key_id"] {
		t.Fatalf("login key %v, want a child of %v", k, second["key_id"])
	}
}

// 2. Unbinding (admin only): the binding goes, registered keys lose their
// identity but keep working, the binding's login keys (and their children)
// are revoked, one auth.oidc_unbind entry is written. Rebinding to the
// person's new account is a registration afterwards.
func TestOIDCUnbind(t *testing.T) {
	e := newOIDCEnv(t, everyone)
	tk, tSecret := keyOf(t, e.register("user:ivy", "sub-ivy-old", map[string]any{"ops": []string{"read", "write", "issue"}}))
	lk, lSecret := keyOf(t, e.exchange(e.loginAs("ivy", "sub-ivy-old", "/")))
	// A session key under the login key goes with it.
	_, sSecret := keyOf(t, e.api("POST", "/keys", lSecret, idemKey(), map[string]any{"kind": "session", "agent_session": "s-ivy-1",
		"paths": []string{"/"}, "ops": []string{"read"}, "expires_in": 3600}))
	_, bobSecret := keyOf(t, e.exchange(e.loginAs("bob2", "sub-bob2", "/")))

	path := "/auth/oidc/bindings/" + url.PathEscape("user:ivy")
	// Not admin: refused, and audited as denied.
	e.api("DELETE", path, bobSecret, idemKey(), nil).errCode(t, 403, "OP_FORBIDDEN")
	e.api("DELETE", path, e.srv.AdminKey, "", nil).errCode(t, 400, "IDEM_KEY_REQUIRED")
	if d := e.api("DELETE", "/auth/oidc/bindings/app:x", e.srv.AdminKey, idemKey(), nil).errCode(t, 400, "INVALID_ARGUMENT"); d["field"] != "principal" {
		t.Fatalf("details %v", d)
	}
	e.api("DELETE", "/auth/oidc/bindings/user:nobody", e.srv.AdminKey, idemKey(), nil).errCode(t, 404, "NOT_FOUND")

	idem := idemKey()
	r := e.api("DELETE", path+"?reason=moved", e.srv.AdminKey, idem, nil)
	if r.status != 200 {
		t.Fatalf("unbind: %d %s", r.status, r.body)
	}
	m := r.obj(t)
	if m["principal"] != "user:ivy" || m["issuer"] != e.idpURL || m["subject"] != "sub-ivy-old" || m["revoked"] != float64(2) ||
		fmt.Sprint(m["unregistered_key_ids"]) != fmt.Sprint([]any{tk["key_id"]}) || m["bound_at"] == nil {
		t.Fatalf("unbind reply %v", m)
	}
	// Replay: the same answer.
	if r2 := e.api("DELETE", path+"?reason=moved", e.srv.AdminKey, idem, nil); r2.status != 200 || r2.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %v %s", r2.status, r2.header, r2.body)
	}
	e.api("DELETE", path, e.srv.AdminKey, idemKey(), nil).errCode(t, 404, "NOT_FOUND")
	if b := e.bindingOf("user:ivy"); b != "" {
		t.Fatalf("binding left: %q", b)
	}
	e.api("GET", "/whoami", lSecret, "", nil).errCode(t, 401, "KEY_EXPIRED")
	e.api("GET", "/whoami", sSecret, "", nil).errCode(t, 401, "KEY_EXPIRED")
	if w := e.api("GET", "/whoami", tSecret, "", nil).obj(t); w["key_id"] != tk["key_id"] || w["oidc"] != nil {
		t.Fatalf("registered key after unbind: %v", w)
	}
	if g := e.api("GET", "/keys/"+lk["key_id"].(string), e.srv.AdminKey, "", nil).obj(t); g["revoked_at"] == nil {
		t.Fatalf("login key not revoked: %v", g)
	}
	es := e.audit(oidc.UnbindAction)
	var ok []core.AuditEntry
	denied := 0
	for _, a := range es {
		switch a.Result {
		case core.AuditOK:
			ok = append(ok, a)
		case core.AuditDenied:
			denied++
		}
	}
	if len(ok) != 1 || ok[0].Principal != e.srv.Admin.Principal || ok[0].KeyID != e.srv.Admin.KeyID || ok[0].Target != "principal/user:ivy" ||
		ok[0].Detail["sub"] != "sub-ivy-old" || ok[0].Detail["reason"] != "moved" || ok[0].IdemKey != idem || denied != 1 {
		t.Fatalf("unbind audit: %+v", es)
	}

	// Rebind: the person's new account. A first login can't take it (ivy
	// still has person keys), the admin registers the new sub.
	d := e.exchange(e.loginAs("ivy", "sub-ivy-new", "/")).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED")
	if d["reason"] != "needs_registration" {
		t.Fatalf("new account before registration: %v", d)
	}
	nk, _ := keyOf(t, e.register("user:ivy", "sub-ivy-new", nil))
	if k, _ := keyOf(t, e.exchange(e.loginAs("ivy", "sub-ivy-new", "/"))); k["parent_key_id"] != nk["key_id"] {
		t.Fatalf("login with the new account: %v", k)
	}
	if d := e.exchange(e.loginAs("ivy", "sub-ivy-old", "/")).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED"); d["reason"] != "subject_mismatch" {
		t.Fatalf("old account: %v", d)
	}
	e.verifyAudit()
}

// 3. The exchange code goes with the key in one transaction: a failure
// inside the issuing transaction (after the code was deleted) rolls the
// deletion back, so the same request succeeds afterwards.
func TestOIDCExchangeRetryAfterFailedIssue(t *testing.T) {
	e := newOIDCEnv(t, everyone)
	l := e.loginAs("jo", "sub-jo", "/")
	before := len(e.audit(oidc.AuditAction))
	idem := idemKey()
	body := map[string]string{"code": l.code, "verifier": l.verifier}
	e.dupKey.Store(true)
	e.api("POST", "/auth/oidc/exchange", "", idem, body).errCode(t, 503, "UNAVAILABLE")
	e.api("POST", "/auth/oidc/exchange", "", idem, body).errCode(t, 503, "UNAVAILABLE")
	e.dupKey.Store(false)
	var left int
	if err := e.srv.Pool.QueryRow(e.ctx, `SELECT count(*) FROM oidc_exchanges WHERE code_sha256 = $1`, oidc.Hash(l.code)).Scan(&left); err != nil || left != 1 {
		t.Fatalf("code rows after the failures: %d %v", left, err)
	}
	if n := len(e.audit(oidc.AuditAction)); n != before {
		t.Fatalf("a retryable failure was audited: %d new", n-before)
	}
	k, secret := keyOf(t, e.api("POST", "/auth/oidc/exchange", "", idem, body))
	if k["principal"] != "user:jo" {
		t.Fatalf("key %v", k)
	}
	if w := e.api("GET", "/whoami", secret, "", nil); w.status != 200 {
		t.Fatalf("whoami %d", w.status)
	}
	// Used up now.
	e.exchange(l).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
	if es := e.audit(oidc.AuditAction); len(es) != before+1 || es[before].Result != core.AuditOK {
		t.Fatalf("audit: %+v", es[before:])
	}
	e.verifyAudit()
}

// 3. Many exchanges of one code at once (each with its own
// Idempotency-Key): exactly one key, the rest OIDC_EXCHANGE_EXPIRED, and
// one ok entry per login.
func TestOIDCExchangeConcurrentOnce(t *testing.T) {
	e := newOIDCEnv(t, everyone)
	const rounds, racers = 5, 6
	for i := 0; i < rounds; i++ {
		l := e.loginAs(fmt.Sprintf("kim%d", i), fmt.Sprintf("sub-kim%d", i), "/")
		rs := make([]resp, racers)
		var wg sync.WaitGroup
		for j := range rs {
			wg.Add(1)
			go func(j int) {
				defer wg.Done()
				rs[j] = e.exchange(l)
			}(j)
		}
		wg.Wait()
		created := 0
		for _, r := range rs {
			switch r.status {
			case http.StatusCreated:
				created++
			case http.StatusBadRequest:
				r.errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
			default:
				t.Fatalf("round %d: %d %s", i, r.status, r.body)
			}
		}
		if created != 1 {
			t.Fatalf("round %d: %d keys from one code", i, created)
		}
	}
	var keys int
	if err := e.srv.Pool.QueryRow(e.ctx, `SELECT count(*) FROM access_keys WHERE source = 'oidc'`).Scan(&keys); err != nil || keys != rounds {
		t.Fatalf("login keys %d %v", keys, err)
	}
	for _, a := range e.audit(oidc.AuditAction) {
		if a.Result != core.AuditOK {
			t.Fatalf("audit %+v", a)
		}
	}
	if n := len(e.audit(oidc.AuditAction)); n != rounds {
		t.Fatalf("%d entries, want %d", n, rounds)
	}
	e.verifyAudit()
}

// 4. A loopback return_to gets a confirmation page instead of a redirect;
// only the click (POST /auth/oidc/confirm with the page's one-time token)
// sends the browser to the port, with the exchange code. A site path is
// redirected at once as before.
func TestOIDCLoopbackConfirm(t *testing.T) {
	e := newOIDCEnv(t, everyone)
	c := e.browser()
	v := newVerifier(t)
	cb := e.toIssuer(c, e.start(c, "http://127.0.0.1:53682/callback?x=1", v), url.Values{"login_hint": {"bob"}})
	page := e.get(c, cb)
	tok := e.confirmToken(page)
	if page.header.Get("Location") != "" || strings.Contains(string(page.body), "hum_exchange") || strings.Contains(string(page.body), "hx_") {
		t.Fatalf("the page gives the code away: %v %s", page.header, page.body)
	}
	body := string(page.body)
	for _, want := range []string{"53682", "http://127.0.0.1:53682/callback?x=1", `method="post"`, `action="confirm"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("page lacks %q: %s", want, body)
		}
	}
	h := page.header
	if h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Frame-Options") != "DENY" ||
		!strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") || !strings.Contains(h.Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("page headers %v", h)
	}
	// The token is not an exchange code.
	e.api("POST", "/auth/oidc/exchange", "", idemKey(), map[string]string{"code": tok, "verifier": v}).errCode(t, 400, "INVALID_ARGUMENT")
	// A wrong or missing token: nothing happens.
	e.confirm(c, "hc_"+newVerifier(t)).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
	e.confirm(c, "").errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")

	r := e.confirm(e.browser(), tok) // the token alone is the confirmation
	if r.status != http.StatusSeeOther || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("confirm: %d %v %s", r.status, r.header, r.body)
	}
	loc := r.header.Get("Location")
	if !strings.HasPrefix(loc, "http://127.0.0.1:53682/callback?x=1&hum_exchange=hx_") {
		t.Fatalf("location %s", loc)
	}
	// Once only.
	e.confirm(c, tok).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
	u, _ := url.Parse(loc)
	k, _ := keyOf(t, e.exchange(loginRun{code: u.Query().Get("hum_exchange"), verifier: v}))
	if k["principal"] != "user:bob" {
		t.Fatalf("key %v", k)
	}
	if es := e.audit(oidc.AuditAction); len(es) != 1 || es[0].Detail["client"] != "cli" {
		t.Fatalf("audit %+v", es)
	}

	// A page left unclicked past HUM_OIDC_LOGIN_TTL: the token is dead,
	// and the sweep audits the login as expired.
	c = e.browser()
	cb = e.toIssuer(c, e.start(c, "http://[::1]:8000/cb", newVerifier(t)), url.Values{"login_hint": {"bob"}})
	tok = e.confirmToken(e.get(c, cb))
	e.skew.Store(int64(11 * time.Minute))
	defer e.skew.Store(0)
	e.confirm(c, tok).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
	e.start(e.browser(), "/", newVerifier(t))
	if es := e.audit(oidc.AuditAction); len(es) != 2 || es[1].Result != core.AuditDenied || es[1].ErrorCode != "OIDC_EXCHANGE_EXPIRED" {
		t.Fatalf("audit %+v", es)
	}
	e.skew.Store(0)

	// A site path: straight to it, the code in the fragment.
	c = e.browser()
	cb = e.toIssuer(c, e.start(c, "/signin/done", newVerifier(t)), url.Values{"login_hint": {"bob"}})
	if r := e.get(c, cb); r.status != http.StatusFound || !strings.Contains(r.header.Get("Location"), "/signin/done#hum_exchange=hx_") {
		t.Fatalf("web callback: %d %v", r.status, r.header)
	}
}

// b. Groups (HUM_OIDC_GROUPS_CLAIM): read from the login's ID token; an
// omitted claim (_claim_names, too many groups) or a missing one is a
// refusal, never "no groups".
func TestOIDCGroupsClaim(t *testing.T) {
	e := newOIDCEnv(t, everyone, func(c *oidc.Config) { c.GroupsClaim = "groups" })
	with := func(edit func(map[string]any)) resp {
		e.idp.Tamper.Set(edit, false, 0)
		defer e.idp.Tamper.Set(nil, false, 0)
		return e.exchange(e.login("bob", "/", nil))
	}
	d := with(func(c map[string]any) {
		c["_claim_names"] = map[string]any{"groups": "src1"}
		c["_claim_sources"] = map[string]any{"src1": map[string]any{"endpoint": "https://graph.example/groups"}}
	}).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED")
	if d["reason"] != "groups_omitted" || d["claim"] != "groups" || d["principal"] != "user:bob" {
		t.Fatalf("omitted: %v", d)
	}
	if d := with(nil).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED"); d["reason"] != "missing_claim" || d["claim"] != "groups" {
		t.Fatalf("missing: %v", d)
	}
	if d := with(func(c map[string]any) { c["groups"] = "g1" }).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED"); d["reason"] != "bad_value" || d["claim"] != "groups" {
		t.Fatalf("not a list: %v", d)
	}
	if r := with(func(c map[string]any) { c["groups"] = []string{"0f6b-group-id"} }); r.status != http.StatusCreated {
		t.Fatalf("with groups: %d %s", r.status, r.body)
	}
	// Without HUM_OIDC_GROUPS_CLAIM nothing about groups is checked.
	e2 := newOIDCEnv(t, everyone)
	e2.idp.Tamper.Set(func(c map[string]any) { c["_claim_names"] = map[string]any{"groups": "src1"} }, false, 0)
	if r := e2.exchange(e2.login("bob", "/", nil)); r.status != http.StatusCreated {
		t.Fatalf("groups off: %d %s", r.status, r.body)
	}
}

// c. Logins in flight are capped (HUM_OIDC_MAX_PENDING_LOGINS): past the
// cap start answers 429 RATE_LIMITED and records nothing; expired
// attempts don't count. Attempts and codes are kept only hashed.
func TestOIDCPendingLoginCap(t *testing.T) {
	e := newOIDCEnv(t, everyone, func(c *oidc.Config) { c.MaxPendingLogins = 3 })
	for i := 0; i < 3; i++ {
		if r := e.start(e.browser(), "/", newVerifier(t)); r.status != http.StatusFound {
			t.Fatalf("start %d: %d %s", i, r.status, r.body)
		}
	}
	r := e.start(e.browser(), "/", newVerifier(t))
	r.errCode(t, 429, "RATE_LIMITED")
	if r.header.Get("Retry-After") == "" || r.header.Get("Set-Cookie") != "" {
		t.Fatalf("429 headers %v", r.header)
	}
	var n int
	if err := e.srv.Pool.QueryRow(e.ctx, `SELECT count(*) FROM oidc_login_attempts`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("attempts %d %v", n, err)
	}
	e.skew.Store(int64(11 * time.Minute))
	defer e.skew.Store(0)
	if r := e.start(e.browser(), "/", newVerifier(t)); r.status != http.StatusFound {
		t.Fatalf("after expiry: %d %s", r.status, r.body)
	}
	// The state is kept as its sha256 only.
	az, _ := url.Parse(e.start(e.browser(), "/", newVerifier(t)).header.Get("Location"))
	state := az.Query().Get("state")
	var hit bool
	if err := e.srv.Pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM oidc_login_attempts WHERE state_sha256 = $1)`, oidc.Hash(state)).Scan(&hit); err != nil || !hit {
		t.Fatalf("state hash not found: %v %v", hit, err)
	}
}
