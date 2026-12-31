package api

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
)

// A deployment without OIDC (Config.OIDC nil, HUM_OIDC_ISSUER unset): the
// routes take no key, config says OIDC is off, the rest answer 404
// OIDC_NOT_CONFIGURED, and exchange is a write. The flow with OIDC on is in
// oidc_pg_test.go.
func TestOIDCOff(t *testing.T) {
	h := newHarness(t)

	r := h.do("GET", "/api/v1/auth/oidc/config", "", "", nil)
	if m := r.json(t); r.status != 200 || len(m) != 2 || m["enabled"] != false || m["issuer"] != nil {
		t.Fatalf("config: %d %s", r.status, r.body)
	}
	if _, ok := r.json(t)["issuer"]; !ok {
		t.Fatalf("config: issuer is required (null): %s", r.body)
	}

	for _, p := range []string{"/api/v1/auth/oidc/start?return_to=/", "/api/v1/auth/oidc/callback?state=s&code=c"} {
		e := h.do("GET", p, "", "", nil).errObj(t, 404, apierr.OIDCNotConfigured)
		if d, _ := e["details"].(map[string]any); len(d) != 0 {
			t.Fatalf("%s: details should be {}: %v", p, e)
		}
	}

	body := `{"code":"hx_x","verifier":"v"}`
	h.do("POST", "/api/v1/auth/oidc/exchange", "", "", body).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", "/api/v1/auth/oidc/exchange", "", "oidc-1", body).errObj(t, 404, apierr.OIDCNotConfigured)
	// Not stored as an idempotent result: the same key answers the same way.
	h.do("POST", "/api/v1/auth/oidc/exchange", "", "oidc-1", body).errObj(t, 404, apierr.OIDCNotConfigured)

	// A bad key does not matter on a route without security.
	if r := h.do("GET", "/api/v1/auth/oidc/config", "hum_bad", "", nil); r.status != 200 {
		t.Fatalf("config with a bad key: %d %s", r.status, r.body)
	}

	// Routes with security still need a key.
	h.do("GET", "/api/v1/whoami", "", "", nil).errObj(t, 401, apierr.Unauthenticated)
}
