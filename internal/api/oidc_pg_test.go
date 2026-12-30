package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/oidc"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/testserver"
	"github.com/airingursb/hum/tools/oidc-dev-issuer/issuer"
)

// oidcEnv is humd's API with OIDC on, against the dev issuer, on a real
// database (testserver) — the whole login flow of #266.
type oidcEnv struct {
	t      *testing.T
	ctx    context.Context
	srv    *testserver.Server
	hum    *httptest.Server
	idp    *issuer.Issuer
	idpURL string
	skew   atomic.Int64 // added to humd's OIDC clock, ns
	users  map[string]issuer.User
	// failIssue makes the store's IssueLoginKey fail before it starts (the
	// store unreachable); dupKey makes it fail inside its transaction,
	// after it used the code up (the new key's id is taken).
	failIssue atomic.Bool
	dupKey    atomic.Bool
	// regHold, when set, is called by POST /keys with oidc after the store
	// registered the identity and before the handler answers (the request
	// still running with its key a login template already).
	regHold atomic.Pointer[func()]
}

// pausingOrigins is the PG store whose LockedRegisterKeyOIDC can be held
// after it returns (oidcEnv.regHold).
type pausingOrigins struct {
	*store.OIDCStore
	e *oidcEnv
}

func (p pausingOrigins) LockedRegisterKeyOIDC(ctx context.Context, req oidc.RegisterRequest,
	issue func(ctx context.Context) (string, error)) (string, bool, error) {
	id, ok, err := p.OIDCStore.LockedRegisterKeyOIDC(ctx, req, issue)
	if h := p.e.regHold.Load(); h != nil {
		(*h)()
	}
	return id, ok, err
}

// flakyStore is the PG store whose IssueLoginKey can be made to fail.
type flakyStore struct {
	*store.OIDCStore
	e *oidcEnv
}

func (f flakyStore) IssueLoginKey(ctx context.Context, req oidc.LoginKeyRequest) (oidc.IssuedLogin, error) {
	if f.e.failIssue.Load() {
		return oidc.IssuedLogin{}, errors.New("test: the store failed")
	}
	if f.e.dupKey.Load() {
		req.KeyID = f.e.srv.Admin.KeyID
	}
	return f.OIDCStore.IssueLoginKey(ctx, req)
}

func newOIDCEnv(t *testing.T, templates []oidc.Template, opts ...func(*oidc.Config)) *oidcEnv {
	t.Helper()
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn, JobPoll: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	e := &oidcEnv{t: t, ctx: ctx, srv: srv, users: map[string]issuer.User{}}

	idpSrv := httptest.NewUnstartedServer(nil)
	e.idpURL = "http://" + idpSrv.Listener.Addr().String()
	hum := httptest.NewUnstartedServer(nil)
	humURL := "http://" + hum.Listener.Addr().String()
	e.idp, err = issuer.New(issuer.Config{
		Issuer: e.idpURL, ClientID: "hum", ClientSecret: "dev-secret",
		RedirectURIs: []string{humURL + oidc.CallbackPath},
		Users: []issuer.User{
			{Username: "alice", Name: "Alice Liddell", Email: "alice@example.com", EmailVerified: true},
			{Username: "bob", Name: "Bob Builder", Email: "bob@example.com", EmailVerified: true},
			{Username: "carol", Name: "Carol", Email: "carol@example.com", EmailVerified: false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range e.idp.Users() {
		e.users[u.Username] = u
	}
	idpSrv.Config.Handler = e.idp.Handler()
	idpSrv.Start()
	t.Cleanup(idpSrv.Close)

	cfg := &oidc.Config{
		Issuer: e.idpURL, ClientID: "hum", ClientSecret: "dev-secret",
		RedirectURIs: []string{humURL + oidc.CallbackPath},
		Scopes:       strings.Fields(oidc.DefaultScopes), NameClaim: oidc.DefaultNameClaim,
		Templates: templates,
		KeyTTL:    oidc.DefaultKeyTTL, LoginTTL: oidc.DefaultLoginTTL, ExchangeTTL: oidc.DefaultExchangeTTL,
	}
	for _, o := range opts {
		o(cfg)
	}
	st := store.NewOIDCStore(srv.Pool)
	svc := oidc.New(cfg, flakyStore{st, e}, oidc.Options{Now: func() time.Time { return time.Now().Add(time.Duration(e.skew.Load())) }})
	a := api.New(api.Config{Core: srv.Core, Idem: store.NewIdemStore(srv.Pool), OIDC: svc, KeyOrigins: pausingOrigins{st, e}})
	hum.Config.Handler = a.Handler()
	hum.Start()
	t.Cleanup(hum.Close)
	e.hum = hum
	return e
}

// browser is one user agent: a cookie jar, redirects not followed.
func (e *oidcEnv) browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (r resp) obj(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("not JSON (%d): %s", r.status, r.body)
	}
	return m
}

func (r resp) errCode(t *testing.T, status int, code string) map[string]any {
	t.Helper()
	if r.status != status {
		t.Fatalf("status %d, want %d: %s", r.status, status, r.body)
	}
	m := r.obj(t)
	e, _ := m["error"].(map[string]any)
	if e["code"] != code {
		t.Fatalf("code %v, want %s: %s", e["code"], code, r.body)
	}
	d, _ := e["details"].(map[string]any)
	return d
}

func (e *oidcEnv) get(c *http.Client, u string) resp {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(e.ctx, "GET", u, nil)
	res, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, b}
}

func (e *oidcEnv) api(method, path, bearer, idem string, body any) resp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(e.ctx, method, e.hum.URL+"/api/v1"+path, rd)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, b}
}

func newVerifier(t *testing.T) string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// login drives start -> issuer -> callback and returns the exchange code
// from the final redirect, plus the verifier. extra is added to the
// authorize URL (login_hint, prompt).
type loginRun struct {
	code, verifier string
	location       string
}

func (e *oidcEnv) start(c *http.Client, returnTo, verifier string) resp {
	e.t.Helper()
	q := url.Values{"return_to": {returnTo}, "exchange_challenge": {oidc.Challenge(verifier)}}
	return e.get(c, e.hum.URL+"/api/v1/auth/oidc/start?"+q.Encode())
}

// toIssuer follows humd's redirect to the issuer and returns the callback
// URL the issuer sends the browser to.
func (e *oidcEnv) toIssuer(c *http.Client, start resp, extra url.Values) string {
	e.t.Helper()
	if start.status != http.StatusFound {
		e.t.Fatalf("start: %d %s", start.status, start.body)
	}
	loc := start.header.Get("Location")
	if len(extra) > 0 {
		loc += "&" + extra.Encode()
	}
	r := e.get(c, loc)
	if r.status != http.StatusFound {
		e.t.Fatalf("authorize: %d %s", r.status, r.body)
	}
	return r.header.Get("Location")
}

func (e *oidcEnv) login(user, returnTo string, extra url.Values) loginRun {
	e.t.Helper()
	c := e.browser()
	v := newVerifier(e.t)
	if extra == nil {
		extra = url.Values{}
	}
	extra.Set("login_hint", user)
	cb := e.toIssuer(c, e.start(c, returnTo, v), extra)
	r := e.get(c, cb)
	if strings.HasPrefix(returnTo, "http://") {
		// A loopback return_to: the confirmation page, then the click.
		r = e.confirm(c, e.confirmToken(r))
		if r.status != http.StatusSeeOther {
			e.t.Fatalf("confirm: %d %s", r.status, r.body)
		}
	} else if r.status != http.StatusFound {
		e.t.Fatalf("callback: %d %s", r.status, r.body)
	}
	if r.header.Get("Cache-Control") != "no-store" || r.header.Get("Referrer-Policy") != "no-referrer" {
		e.t.Fatalf("callback headers: %v", r.header)
	}
	loc := r.header.Get("Location")
	code := ""
	if i := strings.Index(loc, "#hum_exchange="); i >= 0 {
		code = loc[i+len("#hum_exchange="):]
	} else if u, err := url.Parse(loc); err == nil {
		code = u.Query().Get("hum_exchange")
	}
	if code == "" {
		e.t.Fatalf("callback location has no exchange code: %s", loc)
	}
	return loginRun{code: code, verifier: v, location: loc}
}

var tokenPattern = regexp.MustCompile(`name="token" value="(hc_[A-Za-z0-9_-]{43})"`)

// confirmToken reads the token off a loopback confirmation page.
func (e *oidcEnv) confirmToken(r resp) string {
	e.t.Helper()
	if r.status != http.StatusOK || !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") {
		e.t.Fatalf("callback: %d %v %s, want the confirmation page", r.status, r.header, r.body)
	}
	m := tokenPattern.FindSubmatch(r.body)
	if m == nil {
		e.t.Fatalf("confirmation page without a token: %s", r.body)
	}
	return string(m[1])
}

// confirm posts the confirmation page's form, as the browser does.
func (e *oidcEnv) confirm(c *http.Client, token string) resp {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(e.ctx, "POST", e.hum.URL+"/api/v1/auth/oidc/confirm", strings.NewReader(url.Values{"token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, b}
}

var idemSeq atomic.Int64

func idemKey() string { return fmt.Sprintf("oidc-test-%d", idemSeq.Add(1)) }

func (e *oidcEnv) exchange(l loginRun) resp {
	e.t.Helper()
	return e.api("POST", "/auth/oidc/exchange", "", idemKey(), map[string]string{"code": l.code, "verifier": l.verifier})
}

func (e *oidcEnv) audit(action string) []core.AuditEntry {
	e.t.Helper()
	p, err := e.srv.Core.ListAudit(e.ctx, e.srv.Admin, core.AuditQuery{Action: action, Limit: 100})
	if err != nil {
		e.t.Fatal(err)
	}
	return p.Entries
}

func (e *oidcEnv) verifyAudit() {
	e.t.Helper()
	rep, err := e.srv.Core.VerifyAudit(e.ctx, e.srv.Admin, core.VerifyOptions{AuditOnly: true})
	if err != nil || !rep.OK {
		e.t.Fatalf("audit chain: %+v %v", rep, err)
	}
}

var bobTemplate = []oidc.Template{{Name: "staff", Principals: []string{"user:bob", "user:carol"}, Paths: []string{"/kb/"}, Ops: []string{"read"},
	Labels: map[string]string{"via": "oidc"}, ExpiresIn: time.Hour}}

// The whole flow with a deployment template: start sets the cookie and
// redirects with PKCE, the callback puts the code in the fragment, exchange
// issues the key once, and the key works as a person key.
func TestOIDCLoginDeploymentTemplate(t *testing.T) {
	e := newOIDCEnv(t, bobTemplate)

	cfg := e.api("GET", "/auth/oidc/config", "", "", nil).obj(t)
	if cfg["enabled"] != true || cfg["issuer"] != e.idpURL {
		t.Fatalf("config: %v", cfg)
	}

	c := e.browser()
	v := newVerifier(t)
	st := e.start(c, "/signin/done", v)
	if st.status != http.StatusFound || st.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("start: %d %v", st.status, st.header)
	}
	sc := st.header.Get("Set-Cookie")
	for _, want := range []string{"hum_oidc=", "Path=/", "HttpOnly", "SameSite=Lax"} {
		if !strings.Contains(sc, want) {
			t.Fatalf("cookie %q lacks %s", sc, want)
		}
	}
	az, _ := url.Parse(st.header.Get("Location"))
	q := az.Query()
	for k, want := range map[string]string{"response_type": "code", "response_mode": "query", "client_id": "hum",
		"code_challenge_method": "S256", "scope": "openid profile email", "redirect_uri": e.hum.URL + oidc.CallbackPath} {
		if q.Get(k) != want {
			t.Fatalf("authorize %s = %q, want %q", k, q.Get(k), want)
		}
	}
	for _, k := range []string{"state", "nonce", "code_challenge"} {
		if len(q.Get(k)) < 43 {
			t.Fatalf("authorize %s = %q", k, q.Get(k))
		}
	}

	issuesBefore := len(e.audit("key.issue"))
	l := e.login("bob", "/signin/done?x=1", nil)
	if !strings.HasPrefix(l.location, e.hum.URL+"/signin/done?x=1#hum_exchange=hx_") {
		t.Fatalf("location %s", l.location)
	}
	idem := "oidc-full-1"
	body := map[string]string{"code": l.code, "verifier": l.verifier}
	r := e.api("POST", "/auth/oidc/exchange", "", idem, body)
	if r.status != http.StatusCreated || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("exchange: %d %v %s", r.status, r.header, r.body)
	}
	m := r.obj(t)
	key, _ := m["key"].(map[string]any)
	secret, _ := m["secret"].(string)
	sub := e.users["bob"].Subject
	if key["principal"] != "user:bob" || key["kind"] != "person" || key["source"] != "oidc" || key["issued_by"] != "app:oidc" ||
		key["parent_key_id"] != nil || key["author_name"] != "Bob Builder" || key["author_email"] != "bob@example.com" {
		t.Fatalf("key: %v", key)
	}
	if o, _ := key["oidc"].(map[string]any); o["issuer"] != e.idpURL || o["subject"] != sub {
		t.Fatalf("key oidc: %v", key["oidc"])
	}
	if p, _ := json.Marshal(key["paths"]); string(p) != `["/kb/"]` {
		t.Fatalf("paths %s", p)
	}
	if p, _ := json.Marshal(key["ops"]); string(p) != `["read"]` {
		t.Fatalf("ops %s", p)
	}
	if l, _ := key["labels"].(map[string]any); l["via"] != "oidc" {
		t.Fatalf("labels %v", key["labels"])
	}
	exp, err := time.Parse(time.RFC3339, key["expires_at"].(string))
	if err != nil || exp.After(time.Now().Add(time.Hour+time.Minute)) || exp.Before(time.Now().Add(50*time.Minute)) {
		t.Fatalf("expires_at %v (template expires_in 1h)", key["expires_at"])
	}
	if !strings.HasPrefix(key["name"].(string), "oidc login ") {
		t.Fatalf("name %v", key["name"])
	}

	// The key works, and whoami says how it was obtained.
	w := e.api("GET", "/whoami", secret, "", nil).obj(t)
	if w["auth"] != "oidc" || w["source"] != "oidc" || w["key_id"] != key["key_id"] {
		t.Fatalf("whoami: %v", w)
	}
	if w := e.api("GET", "/whoami", e.srv.AdminKey, "", nil).obj(t); w["auth"] != "key" || w["source"] != "bootstrap" {
		t.Fatalf("admin whoami: %v", w)
	}

	// Same Idempotency-Key and body: the secret is not replayed.
	d := e.api("POST", "/auth/oidc/exchange", "", idem, body).errCode(t, 409, "SECRET_NOT_REPLAYABLE")
	if d["key_id"] != key["key_id"] {
		t.Fatalf("replay details: %v", d)
	}
	// The code is used up: a second exchange is EXPIRED.
	e.api("POST", "/auth/oidc/exchange", "", "oidc-full-2", body).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")

	// One audit entry, chained like core's own.
	es := e.audit(oidc.AuditAction)
	if len(es) != 1 || es[0].Result != core.AuditOK || es[0].KeyID != key["key_id"] || es[0].Principal != "user:bob" ||
		es[0].Target != "key/"+key["key_id"].(string) || es[0].Detail["sub"] != sub || es[0].Detail["client"] != "web" ||
		es[0].Detail["template"] != "config:staff" || es[0].IdemKey != idem {
		t.Fatalf("audit: %+v", es)
	}
	if n := len(e.audit("key.issue")); n != issuesBefore {
		t.Fatalf("key.issue entries: %d, before the login %d", n, issuesBefore)
	}
	e.verifyAudit()

	// A second login of the same person is bound to the same sub: fine.
	if r := e.exchange(e.login("bob", "/", nil)); r.status != http.StatusCreated {
		t.Fatalf("second login: %d %s", r.status, r.body)
	}
	// Someone else calling himself bob (another sub) is refused.
	e.idp.Tamper.Set(func(c map[string]any) { c["sub"] = "someone-else" }, false, 0)
	d = e.exchange(e.login("bob", "/", nil)).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED")
	e.idp.Tamper.Set(nil, false, 0)
	if d["reason"] != "subject_mismatch" || d["principal"] != "user:bob" || d["claim"] != nil {
		t.Fatalf("mismatch details: %v", d)
	}
	es = e.audit(oidc.AuditAction)
	if last := es[len(es)-1]; last.Result != core.AuditDenied || last.ErrorCode != "OIDC_SUBJECT_UNMAPPED" || last.Principal != "user:bob" ||
		last.Target != "oidc:"+e.idpURL {
		t.Fatalf("denied audit: %+v", last)
	}

	// No template for alice; carol's email is not verified.
	if d := e.exchange(e.login("alice", "/", nil)).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED"); d["reason"] != "no_template" || d["principal"] != "user:alice" {
		t.Fatalf("alice: %v", d)
	}
	if d := e.exchange(e.login("carol", "/", nil)).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED"); d["reason"] != "email_unverified" || d["claim"] != "email" {
		t.Fatalf("carol: %v", d)
	}
	// The name claim is missing.
	e.idp.Tamper.Set(func(c map[string]any) { delete(c, "preferred_username") }, false, 0)
	d = e.exchange(e.login("bob", "/", nil)).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED")
	e.idp.Tamper.Set(nil, false, 0)
	if d["reason"] != "missing_claim" || d["claim"] != "preferred_username" {
		t.Fatalf("missing claim: %v", d)
	}
	e.verifyAudit()
}

// A person key an admin pre-registered with the person's sub is the
// template: copied as it is, parent of the login key, and revoking it ends
// both the login key and later logins.
func TestOIDCLoginPersonKeyTemplate(t *testing.T) {
	e := newOIDCEnv(t, bobTemplate)
	sub := e.users["alice"].Subject
	reg := map[string]any{"kind": "person", "principal": "user:alice", "name": "alice laptop",
		"author_name": "Alice L.", "author_email": "a@corp.example", "paths": []string{"/", "/kb/"}, "ops": []string{"read", "write", "merge"},
		"labels": map[string]string{"team": "docs"}, "max_level": 1, "expires_in": 7200,
		"oidc": map[string]string{"issuer": e.idpURL, "subject": sub}}
	r := e.api("POST", "/keys", e.srv.AdminKey, "reg-1", reg)
	if r.status != http.StatusCreated {
		t.Fatalf("POST /keys oidc: %d %s", r.status, r.body)
	}
	tk, _ := r.obj(t)["key"].(map[string]any)
	if o, _ := tk["oidc"].(map[string]any); o["subject"] != sub || tk["source"] != "issued" {
		t.Fatalf("registered key: %v", tk)
	}
	if g := e.api("GET", "/keys/"+tk["key_id"].(string), e.srv.AdminKey, "", nil).obj(t); g["source"] != "issued" || g["oidc"] == nil {
		t.Fatalf("GET /keys/{id}: %v", g)
	}
	// Registering the same sub for another principal, or another sub for
	// alice, is refused.
	bad := map[string]any{"kind": "person", "principal": "user:mallory", "paths": []string{"/"}, "ops": []string{"read"},
		"oidc": map[string]string{"issuer": e.idpURL, "subject": sub}}
	d := e.api("POST", "/keys", e.srv.AdminKey, "reg-2", bad).errCode(t, 400, "INVALID_ARGUMENT")
	if d["field"] != "oidc.subject" {
		t.Fatalf("details %v", d)
	}
	bad["oidc"] = map[string]string{"issuer": "https://other.example", "subject": sub}
	if d := e.api("POST", "/keys", e.srv.AdminKey, "reg-3", bad).errCode(t, 400, "INVALID_ARGUMENT"); d["field"] != "oidc.issuer" {
		t.Fatalf("details %v", d)
	}

	l := e.login("alice", "http://127.0.0.1:53682/callback", nil)
	if !strings.HasPrefix(l.location, "http://127.0.0.1:53682/callback?hum_exchange=hx_") {
		t.Fatalf("loopback location %s", l.location)
	}
	r = e.exchange(l)
	if r.status != http.StatusCreated {
		t.Fatalf("exchange: %d %s", r.status, r.body)
	}
	m := r.obj(t)
	k, _ := m["key"].(map[string]any)
	for _, f := range []string{"paths", "ops", "labels", "max_level", "author_name", "author_email"} {
		a, _ := json.Marshal(k[f])
		b, _ := json.Marshal(tk[f])
		if string(a) != string(b) {
			t.Fatalf("%s = %s, template has %s", f, a, b)
		}
	}
	// issued_by is the template key's principal (openapi oidcExchange).
	if k["parent_key_id"] != tk["key_id"] || k["issued_by"] != "user:alice" || k["principal"] != "user:alice" {
		t.Fatalf("login key: %v", k)
	}
	// Lowered to the template's expiry (2h < 12h).
	if k["expires_at"].(string) > tk["expires_at"].(string) {
		t.Fatalf("expires_at %v after the template's %v", k["expires_at"], tk["expires_at"])
	}
	if es := e.audit(oidc.AuditAction); len(es) != 1 || es[0].Detail["template"] != tk["key_id"] || es[0].Detail["client"] != "cli" {
		t.Fatalf("audit: %+v", es)
	}
	secret := m["secret"].(string)
	if w := e.api("GET", "/whoami", secret, "", nil); w.status != 200 {
		t.Fatalf("whoami: %d %s", w.status, w.body)
	}
	if ks := e.api("GET", "/keys", e.srv.AdminKey, "", nil).obj(t); !strings.Contains(string(mustJSON(ks)), `"source":"oidc"`) {
		t.Fatalf("GET /keys lacks source: %v", ks)
	}

	// GET /keys?source= (v0.5): only that source, paged. A second login
	// makes two oidc keys besides the admin's bootstrap key and tk.
	k2, _ := e.exchange(e.login("alice", "/", nil)).obj(t)["key"].(map[string]any)
	if k2 == nil {
		t.Fatal("second login")
	}
	wantIDs := map[string][]string{
		"oidc":   {k["key_id"].(string), k2["key_id"].(string)},
		"issued": {tk["key_id"].(string)},
	}
	for _, src := range []string{"oidc", "issued", "bootstrap"} {
		var got []string
		cursor := ""
		for pages := 0; pages < 20; pages++ {
			q := url.Values{"source": {src}, "limit": {"1"}}
			if cursor != "" {
				q.Set("cursor", cursor)
			}
			r := e.api("GET", "/keys?"+q.Encode(), e.srv.AdminKey, "", nil)
			if r.status != 200 {
				t.Fatalf("GET /keys?%s: %d %s", q.Encode(), r.status, r.body)
			}
			page := r.obj(t)
			ks, _ := page["keys"].([]any)
			if len(ks) > 1 {
				t.Fatalf("source=%s limit=1: %d keys", src, len(ks))
			}
			for _, x := range ks {
				km := x.(map[string]any)
				if km["source"] != src {
					t.Fatalf("source=%s: key %v has source %v", src, km["key_id"], km["source"])
				}
				got = append(got, km["key_id"].(string))
			}
			c, _ := page["next_cursor"].(string)
			if c == "" {
				break
			}
			cursor = c
		}
		want := append([]string(nil), wantIDs[src]...)
		if src == "bootstrap" {
			want = []string{e.srv.Admin.KeyID}
		}
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("source=%s: %v, want %v", src, got, want)
		}
	}
	// Without limit one page holds both oidc keys.
	if ks := e.api("GET", "/keys?source=oidc", e.srv.AdminKey, "", nil).obj(t); len(ks["keys"].([]any)) != 2 || ks["next_cursor"] != nil {
		t.Fatalf("source=oidc: %v", ks)
	}
	for _, bad := range []string{"bogus", "", "OIDC"} {
		d := e.api("GET", "/keys?source="+url.QueryEscape(bad), e.srv.AdminKey, "", nil).errCode(t, 400, "INVALID_ARGUMENT")
		if d["field"] != "source" {
			t.Fatalf("source=%q: details %v", bad, d)
		}
	}

	// Revoking the template ends the login key and later logins.
	if r := e.api("DELETE", "/keys/"+tk["key_id"].(string), e.srv.AdminKey, "rev-1", nil); r.status != 200 {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	e.api("GET", "/whoami", secret, "", nil).errCode(t, 401, "KEY_EXPIRED")
	// Registered people never fall back to a deployment template (D56).
	if d := e.exchange(e.login("alice", "/", nil)).errCode(t, 403, "OIDC_SUBJECT_UNMAPPED"); d["reason"] != "registered_key_unusable" || d["principal"] != "user:alice" {
		t.Fatalf("after revoke: %v", d)
	}
	e.verifyAudit()
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// Every way a login can go wrong between start and exchange.
func TestOIDCLoginFailures(t *testing.T) {
	e := newOIDCEnv(t, bobTemplate)

	t.Run("return_to", func(t *testing.T) {
		for _, rt := range []string{"//evil.example/x", "/\\evil.example", "https://evil.example/", "http://localhost:5000/cb",
			"http://127.0.0.1/cb", "http://127.0.0.1:5000/cb#x", "/a#b", "http://10.0.0.1:80/", "javascript:alert(1)", "relative"} {
			d := e.start(e.browser(), rt, newVerifier(t)).errCode(t, 400, "INVALID_ARGUMENT")
			if d["field"] != "return_to" {
				t.Fatalf("%q: %v", rt, d)
			}
		}
		q := url.Values{"return_to": {"/"}, "exchange_challenge": {"short"}}
		if d := e.get(e.browser(), e.hum.URL+"/api/v1/auth/oidc/start?"+q.Encode()).errCode(t, 400, "INVALID_ARGUMENT"); d["field"] != "exchange_challenge" {
			t.Fatalf("challenge: %v", d)
		}
	})

	t.Run("state", func(t *testing.T) {
		c := e.browser()
		cb := e.toIssuer(c, e.start(c, "/", newVerifier(t)), url.Values{"login_hint": {"bob"}})
		u, _ := url.Parse(cb)
		q := u.Query()
		good := q.Get("state")
		// Missing, then wrong state: JSON, no redirect, cookie cleared.
		q.Del("state")
		u.RawQuery = q.Encode()
		r := e.get(c, u.String())
		r.errCode(t, 400, "OIDC_STATE_MISMATCH")
		if r.header.Get("Location") != "" || !strings.Contains(r.header.Get("Set-Cookie"), "Max-Age=0") {
			t.Fatalf("headers %v", r.header)
		}
		q.Set("state", "wrong-state")
		u.RawQuery = q.Encode()
		e.get(c, u.String()).errCode(t, 400, "OIDC_STATE_MISMATCH")

		// The right state from another browser (no cookie): refused, and the
		// attempt is used up, so the right browser can't use it either.
		q.Set("state", good)
		u.RawQuery = q.Encode()
		e.get(e.browser(), u.String()).errCode(t, 400, "OIDC_STATE_MISMATCH")
		e.get(c, u.String()).errCode(t, 400, "OIDC_STATE_MISMATCH")
	})

	t.Run("attempt_expired", func(t *testing.T) {
		c := e.browser()
		cb := e.toIssuer(c, e.start(c, "/", newVerifier(t)), url.Values{"login_hint": {"bob"}})
		e.skew.Store(int64(11 * time.Minute))
		defer e.skew.Store(0)
		e.get(c, cb).errCode(t, 400, "OIDC_STATE_MISMATCH")
	})

	// lastDenied checks that n entries were added since before and that the
	// last is denied with code for principal.
	countLogins := func() int { return len(e.audit(oidc.AuditAction)) }
	lastDenied := func(t *testing.T, before, n int, code, principal string) {
		t.Helper()
		es := e.audit(oidc.AuditAction)
		if len(es) != before+n {
			t.Fatalf("audit entries: %d new, want %d: %+v", len(es)-before, n, es[before:])
		}
		if n == 0 {
			return
		}
		a := es[len(es)-1]
		if a.Result != core.AuditDenied || a.ErrorCode != code || a.Principal != principal || a.Target != "oidc:"+e.idpURL ||
			a.Detail["sub"] != e.users["bob"].Subject || a.Detail["issuer"] != e.idpURL || a.Detail["client"] != "web" {
			t.Fatalf("audit %+v, want denied %s for %s", a, code, principal)
		}
	}

	t.Run("exchange_expired", func(t *testing.T) {
		l := e.login("bob", "/", nil)
		before := countLogins()
		e.skew.Store(int64(61 * time.Second))
		defer e.skew.Store(0)
		e.exchange(l).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
		lastDenied(t, before, 1, "OIDC_EXCHANGE_EXPIRED", "user:bob")
		// Asking again writes nothing more.
		e.exchange(l).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
		lastDenied(t, before, 1, "OIDC_EXCHANGE_EXPIRED", "user:bob")
	})

	t.Run("never_exchanged", func(t *testing.T) {
		// A successful callback whose code nobody exchanges: audited once,
		// after it expired, by the next start (or exchange).
		e.login("bob", "/", nil)
		before := countLogins()
		e.start(e.browser(), "/", newVerifier(t))
		lastDenied(t, before, 0, "", "")
		e.skew.Store(int64(61 * time.Second))
		defer e.skew.Store(0)
		e.start(e.browser(), "/", newVerifier(t))
		lastDenied(t, before, 1, "OIDC_EXCHANGE_EXPIRED", "user:bob")
		e.start(e.browser(), "/", newVerifier(t))
		lastDenied(t, before, 1, "OIDC_EXCHANGE_EXPIRED", "user:bob")
	})

	t.Run("issue_fails", func(t *testing.T) {
		// Issuing failed: 503, the code is kept and nothing audited yet;
		// the same request goes through afterwards (D56).
		l := e.login("bob", "/", nil)
		before := countLogins()
		e.failIssue.Store(true)
		idem := idemKey()
		body := map[string]string{"code": l.code, "verifier": l.verifier}
		e.api("POST", "/auth/oidc/exchange", "", idem, body).errCode(t, 503, "UNAVAILABLE")
		e.failIssue.Store(false)
		lastDenied(t, before, 0, "", "")
		if r := e.api("POST", "/auth/oidc/exchange", "", idem, body); r.status != http.StatusCreated {
			t.Fatalf("retry: %d %s", r.status, r.body)
		}
		if es := e.audit(oidc.AuditAction); len(es) != before+1 || es[len(es)-1].Result != core.AuditOK || es[len(es)-1].IdemKey != idem {
			t.Fatalf("audit after the retry: %+v", es[before:])
		}
	})

	t.Run("verifier", func(t *testing.T) {
		l := e.login("bob", "/", nil)
		before := countLogins()
		good := l.verifier
		l.verifier = newVerifier(t)
		e.exchange(l).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
		lastDenied(t, before, 1, "OIDC_EXCHANGE_EXPIRED", "user:bob")
		defer lastDenied(t, before, 1, "OIDC_EXCHANGE_EXPIRED", "user:bob") // the later tries add none
		// Used up by the failed try: the right verifier is too late now.
		l.verifier = good
		e.exchange(l).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
		// Unknown code, same answer.
		l.code = "hx_" + newVerifier(t)
		e.exchange(l).errCode(t, 400, "OIDC_EXCHANGE_EXPIRED")
		// Malformed body: INVALID_ARGUMENT.
		r := e.api("POST", "/auth/oidc/exchange", "", idemKey(), map[string]string{"code": "nope", "verifier": good})
		r.errCode(t, 400, "INVALID_ARGUMENT")
	})

	tokenInvalid := func(t *testing.T, edit func(map[string]any), wrongKey bool) {
		t.Helper()
		e.idp.Tamper.Set(edit, wrongKey, 0)
		defer e.idp.Tamper.Set(nil, false, 0)
		d := e.exchange(e.login("bob", "/", nil)).errCode(t, 401, "OIDC_LOGIN_FAILED")
		if d["reason"] != "token_invalid" || d["provider_error"] != nil {
			t.Fatalf("details %v", d)
		}
	}
	t.Run("nonce", func(t *testing.T) { tokenInvalid(t, func(c map[string]any) { c["nonce"] = "not-the-attempts" }, false) })
	t.Run("no_nonce", func(t *testing.T) { tokenInvalid(t, func(c map[string]any) { delete(c, "nonce") }, false) })
	t.Run("signature", func(t *testing.T) { tokenInvalid(t, nil, true) })
	t.Run("aud", func(t *testing.T) { tokenInvalid(t, func(c map[string]any) { c["aud"] = "another-client" }, false) })
	t.Run("azp", func(t *testing.T) {
		tokenInvalid(t, func(c map[string]any) { c["aud"] = []string{"hum", "other"}; c["azp"] = "other" }, false)
	})
	t.Run("iss", func(t *testing.T) {
		tokenInvalid(t, func(c map[string]any) { c["iss"] = "https://evil.example" }, false)
	})
	t.Run("exp", func(t *testing.T) {
		tokenInvalid(t, func(c map[string]any) { c["exp"] = time.Now().Add(-10 * time.Minute).Unix() }, false)
	})

	t.Run("provider_error", func(t *testing.T) {
		d := e.exchange(e.login("bob", "/", url.Values{"prompt": {"deny"}})).errCode(t, 401, "OIDC_LOGIN_FAILED")
		if d["reason"] != "provider_error" || d["provider_error"] != "access_denied" {
			t.Fatalf("details %v", d)
		}
	})
	t.Run("provider_unreachable", func(t *testing.T) {
		e.idp.Tamper.Set(nil, false, 500)
		defer e.idp.Tamper.Set(nil, false, 0)
		if d := e.exchange(e.login("bob", "/", nil)).errCode(t, 401, "OIDC_LOGIN_FAILED"); d["reason"] != "provider_unreachable" {
			t.Fatalf("details %v", d)
		}
	})

	// Every login after a valid state was audited once: 9 denied at the
	// callback (OIDC_LOGIN_FAILED, app:oidc), exchange_expired,
	// never_exchanged and verifier denied (OIDC_EXCHANGE_EXPIRED) at or
	// after the exchange, and issue_fails ok after its retry. The chain
	// still verifies.
	byCode := map[string]int{}
	ok := 0
	for _, a := range e.audit(oidc.AuditAction) {
		if a.Result == core.AuditOK {
			ok++
			continue
		}
		if a.Result != core.AuditDenied || (a.ErrorCode == "OIDC_LOGIN_FAILED") != (a.Principal == oidc.SystemPrincipal) {
			t.Fatalf("audit %+v", a)
		}
		byCode[a.ErrorCode]++
	}
	if ok != 1 || byCode["OIDC_LOGIN_FAILED"] != 9 || byCode["OIDC_EXCHANGE_EXPIRED"] != 3 || len(byCode) != 2 {
		t.Fatalf("login entries: %d ok, denied by code %v; want 1 ok, 9 OIDC_LOGIN_FAILED, 3 OIDC_EXCHANGE_EXPIRED", ok, byCode)
	}
	e.verifyAudit()
}

// Two first logins of one principal at once (#266 review): with the same
// sub both get a key; with different subs one gets a key and the other 403
// subject_mismatch, audited, never a 500 with the code burnt. Several
// rounds, so the exchanges really overlap in some.
func TestOIDCLoginConcurrentFirstLogins(t *testing.T) {
	e := newOIDCEnv(t, []oidc.Template{{Name: "all", Principals: []string{"user:*"}, Paths: []string{"/kb/"}, Ops: []string{"read"}}})
	loginAs := func(name, sub string) loginRun {
		e.idp.Tamper.Set(func(c map[string]any) { c["preferred_username"] = name; c["sub"] = sub }, false, 0)
		defer e.idp.Tamper.Set(nil, false, 0)
		return e.login("bob", "/", nil)
	}
	const rounds = 6
	for i := 0; i < rounds; i++ {
		for _, sameSub := range []bool{false, true} {
			name := fmt.Sprintf("race%d-%v", i, sameSub)
			subB := "sub-b-" + name
			if sameSub {
				subB = "sub-a-" + name
			}
			ls := []loginRun{loginAs(name, "sub-a-"+name), loginAs(name, subB)}
			var wg sync.WaitGroup
			rs := make([]resp, len(ls))
			for j := range ls {
				wg.Add(1)
				go func(j int) {
					defer wg.Done()
					rs[j] = e.exchange(ls[j])
				}(j)
			}
			wg.Wait()
			created, refused := 0, 0
			for _, r := range rs {
				switch r.status {
				case http.StatusCreated:
					created++
				case http.StatusForbidden:
					if d := r.errCode(t, 403, "OIDC_SUBJECT_UNMAPPED"); d["reason"] != "subject_mismatch" || d["principal"] != "user:"+name {
						t.Fatalf("%s: details %v", name, d)
					}
					refused++
				default:
					t.Fatalf("%s: exchange %d %s", name, r.status, r.body)
				}
			}
			if (sameSub && created != 2) || (!sameSub && (created != 1 || refused != 1)) {
				t.Fatalf("%s: %d created, %d refused", name, created, refused)
			}
		}
	}
	ok, denied := 0, 0
	for _, a := range e.audit(oidc.AuditAction) {
		switch {
		case a.Result == core.AuditOK:
			ok++
		case a.Result == core.AuditDenied && a.ErrorCode == "OIDC_SUBJECT_UNMAPPED":
			denied++
		default:
			t.Fatalf("audit %+v", a)
		}
	}
	if ok != 3*rounds || denied != rounds {
		t.Fatalf("audit: %d ok, %d denied; want %d, %d", ok, denied, 3*rounds, rounds)
	}
	e.verifyAudit()
}
