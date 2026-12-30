package api_test

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/oidc"
)

// Review of the D56 follow-up (L99r): POST /keys with oidc retried with
// the same Idempotency-Key, the auth.oidc_register entry, logins in
// flight dropped by an unbind, and Sec-Fetch-Site on the confirmation post.

// A retry of POST /keys with oidc under the same Idempotency-Key is a
// replay (409 SECRET_NOT_REPLAYABLE with the key's id), never 409
// ALREADY_EXISTS for the template its first try registered: after the
// first try and while it is still running. The registration is audited
// once, as auth.oidc_register.
func TestOIDCRegisterRetryReplays(t *testing.T) {
	e := newOIDCEnv(t, nil)
	body := func(principal, sub string) map[string]any {
		return map[string]any{"kind": "person", "principal": principal, "name": "laptop", "author_name": "P", "author_email": "p@example.com",
			"paths": []string{"/"}, "ops": []string{"read"}, "oidc": map[string]string{"issuer": e.idpURL, "subject": sub}}
	}
	replayed := func(r resp, keyID string) {
		t.Helper()
		d := r.errCode(t, 409, "SECRET_NOT_REPLAYABLE")
		if d["key_id"] != keyID || r.header.Get("Idempotent-Replayed") != "true" {
			t.Fatalf("replay: %v %v, want key %s", d, r.header, keyID)
		}
	}

	// After the first try.
	idem := idemKey()
	k, _ := keyOf(t, e.api("POST", "/keys", e.srv.AdminKey, idem, body("user:lee", "sub-lee")))
	replayed(e.api("POST", "/keys", e.srv.AdminKey, idem, body("user:lee", "sub-lee")), k["key_id"].(string))
	replayed(e.api("POST", "/keys", e.srv.AdminKey, idem, body("user:lee", "sub-lee")), k["key_id"].(string))
	// Another Idempotency-Key is another registration: refused.
	if d := e.api("POST", "/keys", e.srv.AdminKey, idemKey(), body("user:lee", "sub-lee")).errCode(t, 409, "ALREADY_EXISTS"); d["kind"] != "oidc_template" || d["id"] != k["key_id"] {
		t.Fatalf("second registration: %v", d)
	}

	// While the first try is still running: its key is registered (a
	// login template) and its Idempotency-Key settled, but it has not
	// answered yet.
	held, release := make(chan struct{}), make(chan struct{})
	hold := func() { close(held); <-release }
	e.regHold.Store(&hold)
	idem2 := idemKey()
	first := make(chan resp, 1)
	go func() { first <- e.api("POST", "/keys", e.srv.AdminKey, idem2, body("user:max", "sub-max")) }()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("POST /keys never reached the registration")
	}
	e.regHold.Store(nil)
	var maxKey string
	if err := e.srv.Pool.QueryRow(e.ctx, `SELECT key_id FROM access_keys WHERE principal = 'user:max' AND oidc_subject = 'sub-max'`).Scan(&maxKey); err != nil {
		t.Fatalf("the first try's key is not registered yet: %v", err)
	}
	retry := e.api("POST", "/keys", e.srv.AdminKey, idem2, body("user:max", "sub-max"))
	close(release)
	if r := <-first; r.status != http.StatusCreated {
		t.Fatalf("first try: %d %s", r.status, r.body)
	}
	if retry.status == http.StatusConflict && strings.Contains(string(retry.body), "ALREADY_EXISTS") {
		t.Fatalf("retry while the first try runs: %s", retry.body)
	}
	replayed(retry, maxKey)

	// One auth.oidc_register entry per registration, the caller's, with
	// the identity and the key.
	es := e.audit(oidc.RegisterAction)
	if len(es) != 2 {
		t.Fatalf("register entries %+v", es)
	}
	byTarget := map[string]core.AuditEntry{}
	for _, a := range es {
		byTarget[a.Target] = a
	}
	for _, w := range []struct{ target, sub, key, idem string }{
		{"principal/user:lee", "sub-lee", k["key_id"].(string), idem},
		{"principal/user:max", "sub-max", maxKey, idem2},
	} {
		a, ok := byTarget[w.target]
		if !ok || a.Result != core.AuditOK || a.Principal != e.srv.Admin.Principal || a.KeyID != e.srv.Admin.KeyID ||
			a.Detail["issuer"] != e.idpURL || a.Detail["sub"] != w.sub || a.Detail["key_id"] != w.key || a.IdemKey != w.idem {
			t.Fatalf("register entry for %s: %+v", w.target, a)
		}
	}
	e.verifyAudit()
}

// Unbinding drops the sub's logins in flight: an exchange code not yet
// used and a confirmation page not yet clicked answer
// OIDC_EXCHANGE_EXPIRED afterwards, and bind nothing. (A login started
// after the unbind binds again: the principal has no person key besides
// its login keys, D56.)
func TestOIDCUnbindDropsLoginsInFlight(t *testing.T) {
	e := newOIDCEnv(t, everyone)
	keyOf(t, e.exchange(e.loginAs("mia", "sub-mia", "/")))
	if b := e.bindingOf("user:mia"); b != "sub-mia" {
		t.Fatalf("binding %q", b)
	}
	// In flight: a web login's code, and a hum login's unclicked page.
	code := e.loginAs("mia", "sub-mia", "/")
	e.idp.Tamper.Set(func(c map[string]any) { c["preferred_username"] = "mia"; c["sub"] = "sub-mia" }, false, 0)
	c := e.browser()
	v := newVerifier(t)
	tok := e.confirmToken(e.get(c, e.toIssuer(c, e.start(c, "http://127.0.0.1:53682/cb", v), url.Values{"login_hint": {"bob"}})))
	e.idp.Tamper.Set(nil, false, 0)
	// Someone else's login in flight is left alone.
	other := e.loginAs("ned", "sub-ned", "/")

	r := e.api("DELETE", "/auth/oidc/bindings/"+url.PathEscape("user:mia"), e.srv.AdminKey, idemKey(), nil)
	if r.status != http.StatusOK {
		t.Fatalf("unbind: %d %s", r.status, r.body)
	}
	e.exchange(code).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
	e.confirm(c, tok).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
	if b := e.bindingOf("user:mia"); b != "" {
		t.Fatalf("a login from before the unbind bound mia again to %q", b)
	}
	if k, _ := keyOf(t, e.exchange(other)); k["principal"] != "user:ned" {
		t.Fatalf("ned's login: %v", k)
	}
	es := e.audit(oidc.UnbindAction)
	if len(es) != 1 || fmt.Sprint(es[0].Detail["dropped_logins"]) != "2" {
		t.Fatalf("unbind audit %+v", es)
	}

	// As the contract says: a new first login of the account binds again.
	keyOf(t, e.exchange(e.loginAs("mia", "sub-mia", "/")))
	if b := e.bindingOf("user:mia"); b != "sub-mia" {
		t.Fatalf("binding after a new login %q", b)
	}
	e.verifyAudit()
}

// POST /auth/oidc/confirm refuses a post whose Sec-Fetch-Site is present
// and not same-origin, without using the token; no header (older
// browsers) is let through, and Origin: null (the page is no-referrer)
// is fine.
func TestOIDCConfirmSecFetchSite(t *testing.T) {
	e := newOIDCEnv(t, everyone)
	post := func(c *http.Client, token string, h map[string]string) resp {
		t.Helper()
		req, _ := http.NewRequestWithContext(e.ctx, "POST", e.hum.URL+"/api/v1/auth/oidc/confirm", strings.NewReader(url.Values{"token": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return resp{res.StatusCode, res.Header, b}
	}
	page := func() (*http.Client, string) {
		c := e.browser()
		return c, e.confirmToken(e.get(c, e.toIssuer(c, e.start(c, "http://127.0.0.1:53682/cb", newVerifier(t)), url.Values{"login_hint": {"bob"}})))
	}

	c, tok := page()
	for _, site := range []string{"cross-site", "same-site", "none", "bogus"} {
		d := post(c, tok, map[string]string{"Sec-Fetch-Site": site, "Origin": "https://evil.example"}).errCode(t, 400, "INVALID_ARGUMENT")
		if d["field"] != "Sec-Fetch-Site" {
			t.Fatalf("%s: %v", site, d)
		}
	}
	// The refusals left the token usable: the page's own post goes through.
	r := post(c, tok, map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "null"})
	if r.status != http.StatusSeeOther || !strings.Contains(r.header.Get("Location"), "hum_exchange=hx_") {
		t.Fatalf("same-origin: %d %v %s", r.status, r.header, r.body)
	}
	// No Sec-Fetch-Site at all: let through.
	c, tok = page()
	if r := post(c, tok, nil); r.status != http.StatusSeeOther {
		t.Fatalf("no header: %d %s", r.status, r.body)
	}
}
