package api

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
)

// The OIDC routes are stubs until #266 is implemented: they take no key,
// config says OIDC is off, the rest answer 503, and exchange is a write.
func TestOIDCStubs(t *testing.T) {
	h := newHarness(t)

	r := h.do("GET", "/api/v1/auth/oidc/config", "", "", nil)
	if m := r.json(t); r.status != 200 || len(m) != 2 || m["enabled"] != false || m["issuer"] != nil {
		t.Fatalf("config: %d %s", r.status, r.body)
	}
	if _, ok := r.json(t)["issuer"]; !ok {
		t.Fatalf("config: issuer is required (null): %s", r.body)
	}

	for _, p := range []string{"/api/v1/auth/oidc/start?return_to=/", "/api/v1/auth/oidc/callback?state=s&code=c"} {
		h.do("GET", p, "", "", nil).errObj(t, 503, apierr.Unavailable)
	}

	body := `{"code":"hx_x","verifier":"v"}`
	h.do("POST", "/api/v1/auth/oidc/exchange", "", "", body).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", "/api/v1/auth/oidc/exchange", "", "oidc-1", body).errObj(t, 503, apierr.Unavailable)

	// A bad key does not matter on a route without security.
	if r := h.do("GET", "/api/v1/auth/oidc/config", "hum_bad", "", nil); r.status != 200 {
		t.Fatalf("config with a bad key: %d %s", r.status, r.body)
	}

	// Routes with security still need a key.
	h.do("GET", "/api/v1/whoami", "", "", nil).errObj(t, 401, apierr.Unauthenticated)
}
