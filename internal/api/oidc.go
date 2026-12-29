package api

// Person login with OIDC (13.1, #266): #266 实现前的桩. Stubs until #266 is
// implemented, so the routes match api/openapi.yaml (routes_test). None of
// them takes a key (route.public).

// wireOIDCConfig is OidcConfig of api/openapi.yaml.
type wireOIDCConfig struct {
	Enabled bool    `json:"enabled"`
	Issuer  *string `json:"issuer"`
}

// oidcConfigOff answers GET /auth/oidc/config as a deployment without OIDC
// does: enabled false, issuer null. Stub until #266 is implemented.
func (rc *reqCtx) oidcConfigOff() (int, any, error) {
	return 200, wireOIDCConfig{}, nil
}

// oidcOff answers GET /auth/oidc/start and /auth/oidc/callback with 503
// UNAVAILABLE. Stub until #266 is implemented.
func (rc *reqCtx) oidcOff() (int, any, error) { return 0, nil, featureOff("OIDC login") }

// oidcWriteOff answers POST /auth/oidc/exchange with 503 UNAVAILABLE, after
// serveWrite has required the Idempotency-Key and before anything is
// reserved. Stub until #266 is implemented.
func (rc *reqCtx) oidcWriteOff() (writeOp, error) { return writeOp{}, featureOff("OIDC login") }
