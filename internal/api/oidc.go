package api

import (
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Person login with OIDC (13.1, #266): #266 实现前的桩. Stubs until #266 is
// implemented, so the routes match api/openapi.yaml (routes_test). None of
// them takes a key (route.public). They answer as a deployment without
// OIDC does (HUM_OIDC_ISSUER unset).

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

// oidcNotConfigured is 404 OIDC_NOT_CONFIGURED, what start, callback and
// exchange answer on a deployment without OIDC.
func oidcNotConfigured() error {
	return &core.Error{Code: apierr.OIDCNotConfigured, Message: "OIDC login is not configured on this server (HUM_OIDC_ISSUER is unset)"}
}

// oidcOff answers GET /auth/oidc/start and /auth/oidc/callback with 404
// OIDC_NOT_CONFIGURED. Stub until #266 is implemented.
func (rc *reqCtx) oidcOff() (int, any, error) { return 0, nil, oidcNotConfigured() }

// oidcWriteOff answers POST /auth/oidc/exchange with 404
// OIDC_NOT_CONFIGURED, after serveWrite has required the Idempotency-Key
// and before anything is reserved. Stub until #266 is implemented.
func (rc *reqCtx) oidcWriteOff() (writeOp, error) { return writeOp{}, oidcNotConfigured() }
