package oidc

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"
)

func enc(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

func b64u(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

var now = time.Unix(1_800_000_000, 0).UTC()

func claims() map[string]any {
	return map[string]any{"iss": "https://idp.example", "sub": "s1", "aud": "hum", "nonce": "n1",
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "preferred_username": "alice"}
}

func req() VerifyRequest {
	return VerifyRequest{Issuer: "https://idp.example", ClientID: "hum", Nonce: "n1", Now: now,
		Algs: []string{"RS256", "PS256", "ES256", "ES384", "EdDSA"}}
}

type signer struct {
	alg  string
	jwk  JWK
	sign func(in []byte) []byte
}

func rsaSigner(t *testing.T, alg string) signer {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwk := JWK{Kty: "RSA", Kid: "r1", Alg: alg, N: b64u(k.N.Bytes()), E: b64u(big.NewInt(int64(k.E)).Bytes())}
	return signer{alg, jwk, func(in []byte) []byte {
		d := sha256.Sum256(in)
		var sig []byte
		if strings.HasPrefix(alg, "PS") {
			sig, err = rsa.SignPSS(rand.Reader, k, crypto.SHA256, d[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		} else {
			sig, err = rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, d[:])
		}
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}}
}

func ecSigner(t *testing.T) signer {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pad := func(b []byte) []byte { return append(make([]byte, 32-len(b)), b...) }
	jwk := JWK{Kty: "EC", Kid: "e1", Crv: "P-256", X: b64u(pad(k.X.Bytes())), Y: b64u(pad(k.Y.Bytes()))}
	return signer{"ES256", jwk, func(in []byte) []byte {
		d := sha256.Sum256(in)
		r, s, err := ecdsa.Sign(rand.Reader, k, d[:])
		if err != nil {
			t.Fatal(err)
		}
		return append(pad(r.Bytes()), pad(s.Bytes())...)
	}}
}

func edSigner(t *testing.T) signer {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signer{"EdDSA", JWK{Kty: "OKP", Kid: "d1", Crv: "Ed25519", X: b64u(pub)}, func(in []byte) []byte { return ed25519.Sign(priv, in) }}
}

func token(s signer, hdr map[string]any, c map[string]any) string {
	if hdr == nil {
		hdr = map[string]any{"alg": s.alg, "kid": s.jwk.Kid}
	}
	in := enc(hdr) + "." + enc(c)
	return in + "." + b64u(s.sign([]byte(in)))
}

func TestVerifyIDTokenAlgs(t *testing.T) {
	for _, s := range []signer{rsaSigner(t, "RS256"), rsaSigner(t, "PS256"), ecSigner(t), edSigner(t)} {
		keys := JWKS{Keys: []JWK{s.jwk}}
		c, err := VerifyIDToken(token(s, nil, claims()), keys, req())
		if err != nil || c.Subject != "s1" || c.Raw["preferred_username"] != "alice" {
			t.Fatalf("%s: %v %+v", s.alg, err, c)
		}
		// Without a kid the only fitting key is used.
		if _, err := VerifyIDToken(token(s, map[string]any{"alg": s.alg}, claims()), keys, req()); err != nil {
			t.Fatalf("%s without kid: %v", s.alg, err)
		}
		// A changed payload breaks the signature.
		tk := token(s, nil, claims())
		parts := strings.Split(tk, ".")
		c2 := claims()
		c2["sub"] = "s2"
		parts[1] = enc(c2)
		if _, err := VerifyIDToken(strings.Join(parts, "."), keys, req()); !IsTokenInvalid(err) {
			t.Fatalf("%s tampered: %v", s.alg, err)
		}
	}
}

func TestVerifyIDTokenRefusals(t *testing.T) {
	rs := rsaSigner(t, "RS256")
	keys := JWKS{Keys: []JWK{rs.jwk}}
	ok := func(c map[string]any) string { return token(rs, nil, c) }
	cases := map[string]string{
		"alg none":    enc(map[string]any{"alg": "none"}) + "." + enc(claims()) + ".",
		"alg HS256":   token(signer{"HS256", rs.jwk, rs.sign}, map[string]any{"alg": "HS256", "kid": "r1"}, claims()),
		"unknown kid": token(rs, map[string]any{"alg": "RS256", "kid": "other"}, claims()),
		"alg not listed": func() string {
			p := rsaSigner(t, "PS384")
			return token(p, map[string]any{"alg": "PS384", "kid": "r1"}, claims())
		}(),
		"key alg differs": token(signer{"PS256", rs.jwk, rs.sign}, map[string]any{"alg": "PS256", "kid": "r1"}, claims()),
		"not three parts": "a.b",
	}
	mod := func(f func(map[string]any)) string { c := claims(); f(c); return ok(c) }
	cases["iss"] = mod(func(c map[string]any) { c["iss"] = "https://idp.example/" })
	cases["aud"] = mod(func(c map[string]any) { c["aud"] = "other" })
	cases["azp missing with two auds"] = mod(func(c map[string]any) { c["aud"] = []string{"hum", "x"} })
	cases["azp other"] = mod(func(c map[string]any) { c["azp"] = "x" })
	cases["exp past"] = mod(func(c map[string]any) { c["exp"] = now.Add(-2 * time.Minute).Unix() })
	cases["exp missing"] = mod(func(c map[string]any) { delete(c, "exp") })
	cases["iat missing"] = mod(func(c map[string]any) { delete(c, "iat") })
	cases["iat future"] = mod(func(c map[string]any) { c["iat"] = now.Add(10 * time.Minute).Unix() })
	cases["nonce"] = mod(func(c map[string]any) { c["nonce"] = "n2" })
	cases["sub missing"] = mod(func(c map[string]any) { delete(c, "sub") })
	for name, tk := range cases {
		if _, err := VerifyIDToken(tk, keys, req()); !IsTokenInvalid(err) {
			t.Errorf("%s: err = %v, want token invalid", name, err)
		}
	}
	// Two audiences with azp = client: fine. RS256 is the default list.
	c := claims()
	c["aud"], c["azp"] = []string{"hum", "x"}, "hum"
	r := req()
	r.Algs = nil
	if _, err := VerifyIDToken(ok(c), keys, r); err != nil {
		t.Fatalf("aud list with azp: %v", err)
	}
	// An EC key for an RS256 token does not fit.
	ec := ecSigner(t)
	ec.jwk.Kid = "r1"
	if _, err := VerifyIDToken(ok(claims()), JWKS{Keys: []JWK{ec.jwk}}, req()); !IsTokenInvalid(err) {
		t.Fatalf("EC key for RS256: %v", err)
	}
}

func TestCheckReturnTo(t *testing.T) {
	good := map[string]string{
		"/":                             ClientWeb,
		"/signin/done?x=1":              ClientWeb,
		"http://127.0.0.1:53682/cb":     ClientCLI,
		"http://[::1]:8080/callback?a=": ClientCLI,
	}
	for s, want := range good {
		if c, ok := CheckReturnTo(s); !ok || c != want {
			t.Errorf("%q: %q %v, want %q", s, c, ok, want)
		}
	}
	for _, s := range []string{"", "//evil.example", "/\\evil", "/a#b", "https://evil.example/", "http://localhost:1/",
		"http://127.0.0.1/cb", "http://127.0.0.1:0/", "http://127.0.0.1:99999/", "http://127.0.0.1:01/", "http://u@127.0.0.1:1/",
		"http://127.0.0.2:1/", "http://127.0.0.1:1", "x", "/a b", "/" + strings.Repeat("a", 2048)} {
		if _, ok := CheckReturnTo(s); ok {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestPickRedirectURI(t *testing.T) {
	one := []string{"https://hum.example/api/v1/auth/oidc/callback"}
	if r, ok := PickRedirectURI(one, "evil.example"); !ok || r != one[0] {
		t.Fatalf("one entry: %q %v", r, ok)
	}
	two := []string{"https://hum.example/cb", "http://10.0.0.5:8080/cb"}
	for host, want := range map[string]string{"HUM.example": two[0], "hum.example:443": two[0], "10.0.0.5:8080": two[1]} {
		if r, ok := PickRedirectURI(two, host); !ok || r != want {
			t.Errorf("%s: %q %v", host, r, ok)
		}
	}
	if _, ok := PickRedirectURI(two, "evil.example"); ok {
		t.Fatal("unmatched host accepted")
	}
	if l := ReturnLocation("/done", two[1], "hx_c"); l != "http://10.0.0.5:8080/done#hum_exchange=hx_c" {
		t.Fatal(l)
	}
	if l := ReturnLocation("http://127.0.0.1:5/cb?a=1", two[1], "hx_c"); l != "http://127.0.0.1:5/cb?a=1&hum_exchange=hx_c" {
		t.Fatal(l)
	}
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func files(m map[string]string) func(string) ([]byte, error) {
	return func(n string) ([]byte, error) {
		v, ok := m[n]
		if !ok {
			return nil, errors.New("no such file")
		}
		return []byte(v), nil
	}
}

func TestLoadEnv(t *testing.T) {
	c, err := LoadEnv(env(nil), files(nil), "http://127.0.0.1:8080")
	if c != nil || err != nil {
		t.Fatalf("unset: %v %v", c, err)
	}
	if _, err := LoadEnv(env(map[string]string{"HUM_OIDC_CLIENT_ID": "x"}), files(nil), ""); err == nil {
		t.Fatal("client id without issuer accepted")
	}
	c, err = LoadEnv(env(map[string]string{
		"HUM_OIDC_ISSUER": "https://idp.example", "HUM_OIDC_CLIENT_ID": "hum",
		"HUM_OIDC_CLIENT_SECRET_FILE": "/s", "HUM_OIDC_TEMPLATES_FILE": "/t", "HUM_OIDC_KEY_TTL": "8h",
	}), files(map[string]string{"/s": "sekret\n", "/t": "templates:\n  - {name: all, principals: ['user:*'], paths: [/], ops: [read], expires_in: 2h}\n"}), "https://hum.example")
	if err != nil {
		t.Fatal(err)
	}
	if c.ClientSecret != "sekret" || c.RedirectURIs[0] != "https://hum.example"+CallbackPath || !c.SecureCookie ||
		c.KeyTTL != 8*time.Hour || c.LoginTTL != DefaultLoginTTL || c.ExchangeTTL != DefaultExchangeTTL || c.NameClaim != "preferred_username" ||
		len(c.Templates) != 1 || c.Templates[0].ExpiresIn != 2*time.Hour || strings.Join(c.Scopes, " ") != DefaultScopes {
		t.Fatalf("config %+v", c)
	}
	_, err = LoadEnv(env(map[string]string{
		"HUM_OIDC_ISSUER": "http://idp.example", "HUM_OIDC_SCOPES": "profile", "HUM_OIDC_REDIRECT_URIS": "ftp://x",
		"HUM_OIDC_LOGIN_TTL": "soon", "HUM_OIDC_TEMPLATES_FILE": "/missing",
	}), files(nil), "")
	for _, want := range []string{"HUM_OIDC_ISSUER", "HUM_OIDC_CLIENT_ID", "HUM_OIDC_SCOPES", "HUM_OIDC_REDIRECT_URIS", "HUM_OIDC_LOGIN_TTL", "HUM_OIDC_TEMPLATES_FILE"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v does not name %s", err, want)
		}
	}
	// A loopback http issuer is allowed for development.
	if _, err := LoadEnv(env(map[string]string{"HUM_OIDC_ISSUER": "http://127.0.0.1:9400", "HUM_OIDC_CLIENT_ID": "hum"}), files(nil), "http://127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
}

func TestParseTemplates(t *testing.T) {
	ts, err := ParseTemplates([]byte(`
templates:
  - name: docs
    principals: [user:alice, "user:*"]
    paths: [/kb/, /docs/readme.md]
    ops: [read, write]
    labels: {team: docs}
    max_level: 2
`))
	if err != nil || len(ts) != 1 || *ts[0].MaxLevel != 2 || ts[0].Labels["team"] != "docs" {
		t.Fatalf("%+v %v", ts, err)
	}
	if tp, ok := MatchTemplate(ts, "user:zed"); !ok || tp.Name != "docs" {
		t.Fatal("user:* does not match")
	}
	if _, ok := MatchTemplate(ts, "app:x"); ok {
		t.Fatal("user:* matched an app")
	}
	for name, y := range map[string]string{
		"unknown field": "templates: [{name: a, principals: [user:a], paths: [/], ops: [read], color: red}]",
		"no name":       "templates: [{principals: [user:a], paths: [/], ops: [read]}]",
		"dup name":      "templates: [{name: a, principals: [user:a], paths: [/], ops: [read]}, {name: a, principals: [user:a], paths: [/], ops: [read]}]",
		"app principal": "templates: [{name: a, principals: [app:a], paths: [/], ops: [read]}]",
		"bad path":      "templates: [{name: a, principals: [user:a], paths: [kb/], ops: [read]}]",
		"bad op":        "templates: [{name: a, principals: [user:a], paths: [/], ops: [fly]}]",
		"no ops":        "templates: [{name: a, principals: [user:a], paths: [/]}]",
		"bad expiry":    "templates: [{name: a, principals: [user:a], paths: [/], ops: [read], expires_in: 5s}]",
		"bad level":     "templates: [{name: a, principals: [user:a], paths: [/], ops: [read], max_level: -1}]",
	} {
		if _, err := ParseTemplates([]byte(y)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestValidPrincipal(t *testing.T) {
	for p, want := range map[string]bool{"user:alice": true, "user:a.b-c@x": true, "user:": false, "app:x": false,
		"user:a b": false, "user:a\tb": false, "user:*": false, "user:" + strings.Repeat("a", 196): false} {
		if ValidPrincipal(p) != want {
			t.Errorf("%q: %v", p, !want)
		}
	}
}

func TestChallengeShapes(t *testing.T) {
	v := strings.Repeat("a", 43)
	if !ValidVerifier(v) || ValidVerifier(v[:42]) || !ValidChallenge(Challenge(v)) || ValidExchangeCode("hx_x") {
		t.Fatal("shapes")
	}
	// RFC 7636 appendix B.
	if Challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk") != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatal("S256 differs from RFC 7636")
	}
}

// HUM_OIDC_GROUPS_CLAIM and HUM_OIDC_MAX_PENDING_LOGINS (D56).
func TestLoadEnvGroupsAndPending(t *testing.T) {
	base := map[string]string{"HUM_OIDC_ISSUER": "https://idp.example", "HUM_OIDC_CLIENT_ID": "hum"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	c, err := LoadEnv(env(base), files(nil), "https://hum.example")
	if err != nil || c.GroupsClaim != "" || c.MaxPendingLogins != DefaultMaxPendingLogins {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = LoadEnv(env(with("HUM_OIDC_GROUPS_CLAIM", "groups", "HUM_OIDC_MAX_PENDING_LOGINS", "50")), files(nil), "https://hum.example")
	if err != nil || c.GroupsClaim != "groups" || c.MaxPendingLogins != 50 {
		t.Fatalf("set: %+v %v", c, err)
	}
	for _, kv := range [][]string{
		{"HUM_OIDC_MAX_PENDING_LOGINS", "0"}, {"HUM_OIDC_MAX_PENDING_LOGINS", "many"},
		{"HUM_OIDC_GROUPS_CLAIM", "preferred_username"}, {"HUM_OIDC_GROUPS_CLAIM", "a b"},
	} {
		if _, err := LoadEnv(env(with(kv...)), files(nil), "https://hum.example"); err == nil || !strings.Contains(err.Error(), kv[0]) {
			t.Errorf("%s=%q: %v", kv[0], kv[1], err)
		}
	}
}

// A confirmation token is never taken for an exchange code, nor the
// other way round.
func TestConfirmTokenShape(t *testing.T) {
	tok := "hc_" + strings.Repeat("A", 43)
	if !ValidConfirmToken(tok) || ValidConfirmToken("hx_"+strings.Repeat("A", 43)) || ValidExchangeCode(tok) {
		t.Fatal("token and code shapes overlap")
	}
	if p := LoopbackPort("http://127.0.0.1:53682/callback"); p != "53682" {
		t.Fatalf("port %q", p)
	}
	if p := LoopbackPort("http://[::1]:8000/cb?x=1"); p != "8000" {
		t.Fatalf("port %q", p)
	}
}
