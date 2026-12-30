package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/oidc"
)

// Person login with OIDC (13.1, #266; api/openapi.yaml /auth/oidc/*). None
// of these routes takes a key (route.public). The flow itself is
// internal/oidc's; this file parses, sets the cookie and headers, and
// renders. With Config.OIDC nil (HUM_OIDC_ISSUER unset) config answers
// enabled: false and the rest 404 OIDC_NOT_CONFIGURED.

// KeyOrigins tells how keys came to exist (openapi Key.source, Key.oidc,
// Whoami.auth) and registers the OIDC identity of a person key (POST /keys
// with oidc). store.OIDCStore implements it. nil: source, oidc and auth
// are left out of key replies, and POST /keys with oidc is refused.
type KeyOrigins interface {
	KeyOrigins(ctx context.Context, keyIDs []string) (map[string]oidc.KeyOrigin, error)
	CheckKeyOIDC(ctx context.Context, principal, issuer, subject string) (bool, error)
	// LockedRegisterKeyOIDC checks the bindings again, runs issue and
	// registers the identity on the key it returns, holding off logins for
	// principal and (issuer, subject) throughout. oidc.ErrBindingTaken:
	// a binding is in the way, issue was not called. registered = false
	// with no error: the key was issued but left without oidc.
	LockedRegisterKeyOIDC(ctx context.Context, principal, issuer, subject string, now time.Time,
		issue func(ctx context.Context) (keyID string, err error)) (keyID string, registered bool, err error)
}

// wireOIDCConfig is OidcConfig of api/openapi.yaml.
type wireOIDCConfig struct {
	Enabled bool    `json:"enabled"`
	Issuer  *string `json:"issuer"`
}

// wireOIDCIdentity is OidcIdentity.
type wireOIDCIdentity struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

// redirectTo is a read result answered as a redirect (status from the
// handler, usually 302) with this Location and no body.
type redirectTo string

func (rc *reqCtx) oidcConfig() (int, any, error) {
	if rc.s.oidc == nil {
		return http.StatusOK, wireOIDCConfig{}, nil
	}
	iss := rc.s.oidc.Config().Issuer
	return http.StatusOK, wireOIDCConfig{Enabled: true, Issuer: &iss}, nil
}

// oidcNotConfigured is 404 OIDC_NOT_CONFIGURED, what start, callback and
// exchange answer on a deployment without OIDC.
func oidcNotConfigured() error {
	return &core.Error{Code: apierr.OIDCNotConfigured, Message: "OIDC login is not configured on this server (HUM_OIDC_ISSUER is unset)"}
}

func (rc *reqCtx) noStore() { rc.w.Header().Set("Cache-Control", "no-store") }

// oidcStart is GET /auth/oidc/start: record an attempt, set its cookie,
// send the browser to the issuer.
func (rc *reqCtx) oidcStart() (int, any, error) {
	if rc.s.oidc == nil {
		return 0, nil, oidcNotConfigured()
	}
	rc.noStore()
	q := rc.r.URL.Query()
	rt, ch := q.Get("return_to"), q.Get("exchange_challenge")
	if _, ok := oidc.CheckReturnTo(rt); !ok {
		return 0, nil, fieldArg("return_to", "return_to must be a path on this site (/..., not //) or http://127.0.0.1:<port>/... or http://[::1]:<port>/..., at most 2048 bytes and without a fragment")
	}
	if !oidc.ValidChallenge(ch) {
		return 0, nil, fieldArg("exchange_challenge", "exchange_challenge must be base64url (no padding) of sha256(verifier): 43 characters of [A-Za-z0-9_-]")
	}
	if _, ok := oidc.PickRedirectURI(rc.s.oidc.Config().RedirectURIs, rc.r.Host); !ok {
		return 0, nil, fieldArg("Host", "the request's Host matches none of HUM_OIDC_REDIRECT_URIS")
	}
	res, err := rc.s.oidc.Start(rc.r.Context(), oidc.StartRequest{ReturnTo: rt, ExchangeChallenge: ch, Host: rc.r.Host})
	if err != nil {
		return 0, nil, err
	}
	http.SetCookie(rc.w, rc.attemptCookie(res.Cookie, int(rc.s.oidc.Config().LoginTTL/time.Second)))
	return http.StatusFound, redirectTo(res.Location), nil
}

// attemptCookie is the login-attempt cookie; maxAge < 0 clears it.
func (rc *reqCtx) attemptCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: rc.s.oidc.CookieName(), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: rc.s.oidc.Config().SecureCookie, SameSite: http.SameSiteLaxMode,
	}
}

// oidcCallback is GET /auth/oidc/callback, the issuer's redirect back.
func (rc *reqCtx) oidcCallback() (int, any, error) {
	if rc.s.oidc == nil {
		return 0, nil, oidcNotConfigured()
	}
	rc.noStore()
	rc.w.Header().Set("Referrer-Policy", "no-referrer")
	cookie := ""
	if c, err := rc.r.Cookie(rc.s.oidc.CookieName()); err == nil {
		cookie = c.Value
	}
	// The attempt is used up whatever happens: clear the cookie on every
	// answer.
	http.SetCookie(rc.w, rc.attemptCookie("", -1))
	q := rc.r.URL.Query()
	loc, err := rc.s.oidc.Callback(rc.r.Context(), oidc.CallbackRequest{
		State: q.Get("state"), Code: q.Get("code"), Iss: q.Get("iss"), Error: q.Get("error"), Cookie: cookie,
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusFound, redirectTo(loc), nil
}

type oidcExchangeReq struct {
	Code     *string `json:"code"`
	Verifier *string `json:"verifier"`
}

// oidcExchange is POST /auth/oidc/exchange: code and verifier for a person
// key, its secret shown once.
func (rc *reqCtx) oidcExchange() (writeOp, error) {
	if rc.s.oidc == nil {
		return writeOp{}, oidcNotConfigured()
	}
	rc.noStore()
	var req oidcExchangeReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Code == nil || !oidc.ValidExchangeCode(*req.Code) {
		return writeOp{}, fieldArg("code", "code must be the hum_exchange value of the callback redirect (hx_ and 43 characters)")
	}
	if req.Verifier == nil || !oidc.ValidVerifier(*req.Verifier) {
		return writeOp{}, fieldArg("verifier", "verifier must be 43 to 128 characters of [A-Za-z0-9._~-]")
	}
	code, verifier := *req.Code, *req.Verifier
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			return rc.s.oidc.Exchange(ctx, code, verifier, idem)
		},
		wire:   wireAs(func(k oidc.IssuedLogin) any { return wireKeyIssued{Key: oidcWireKey(k), Secret: k.Secret} }),
		secret: oidcSecretReply,
	}, nil
}

// oidcWireKey is a key from a login: source oidc and the login's identity.
// The store's KeyOrigins would say the same; this needs no lookup, and the
// reply is rendered inside the issuing transaction.
func oidcWireKey(k oidc.IssuedLogin) wireKey {
	w := toKey(k.Info)
	src := "oidc"
	w.Source = &src
	w.OIDC = &wireOIDCIdentity{Issuer: k.Issuer, Subject: k.Subject}
	return w
}

// oidcSecretReply is keySecretReply for a login: the replay says to log in
// again.
var oidcSecretReply = &secretReply{
	stored: wireAs(func(k oidc.IssuedLogin) any { return storedKey{Key: oidcWireKey(k)} }),
	replay: func(b []byte) error {
		var v struct {
			Key struct {
				KeyID string `json:"key_id"`
			} `json:"key"`
		}
		if err := json.Unmarshal(b, &v); err != nil || v.Key.KeyID == "" {
			return &core.Error{Code: apierr.Internal, Message: "internal error", Cause: fmt.Errorf("stored key reply has no key id: %v", err)}
		}
		id := v.Key.KeyID
		return &core.Error{
			Code:    apierr.SecretNotReplayable,
			Message: "key " + id + " was already issued for this Idempotency-Key; its secret is shown only once and the exchange code is used up",
			Next:    []string{"hum login"},
			Details: map[string]any{"key_id": id},
		}
	},
}

// ---------- Key.source, Key.oidc, Whoami.auth ----------

// withOrigins fills source and oidc of keys from s.origins. Without it, or
// when the lookup fails (logged), the fields stay absent.
func (rc *reqCtx) withOrigins(keys []wireKey) {
	if rc.s.origins == nil || len(keys) == 0 {
		return
	}
	ids := make([]string, len(keys))
	for i, k := range keys {
		ids[i] = k.KeyID
	}
	m, err := rc.s.origins.KeyOrigins(rc.r.Context(), ids)
	if err != nil {
		rc.s.log.Error("key origins lookup failed", "request_id", rc.ec.requestID, "err", err)
		return
	}
	for i := range keys {
		o, ok := m[keys[i].KeyID]
		if !ok {
			continue
		}
		src := o.Source
		keys[i].Source = &src
		if o.Issuer != "" {
			keys[i].OIDC = &wireOIDCIdentity{Issuer: o.Issuer, Subject: o.Subject}
		}
	}
}

// wireWhoami is Whoami: the Key plus auth.
type wireWhoami struct {
	wireKey
	Auth string `json:"auth,omitempty"`
}

// keyOIDCReq is IssueKeyRequest.oidc.
type keyOIDCReq struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

// checkKeyOIDC checks POST /keys oidc before core issues anything: admin
// caller, a person key, OIDC on with this issuer, and no binding of the
// principal or the subject to something else.
func (rc *reqCtx) checkKeyOIDC(o *keyOIDCReq, kind core.KeyKind, principal string) error {
	if err := checkOps(rc.caller, []core.Op{core.OpAdmin}); err != nil {
		return err
	}
	if kind != core.KeyPerson {
		return fieldArg("oidc", "oidc is only for person keys")
	}
	if rc.s.oidc == nil || rc.s.origins == nil || o.Issuer != rc.s.oidc.Config().Issuer {
		return fieldArg("oidc.issuer", "oidc.issuer must be this server's HUM_OIDC_ISSUER (GET /auth/oidc/config)")
	}
	if o.Subject == "" || len(o.Subject) > 255 {
		return fieldArg("oidc.subject", "oidc.subject must be the ID token's sub, 1 to 255 bytes")
	}
	if principal == "" {
		principal = rc.caller.Principal
	}
	ok, err := rc.s.origins.CheckKeyOIDC(rc.r.Context(), principal, o.Issuer, o.Subject)
	if err != nil {
		return &core.Error{Code: apierr.Unavailable, Message: "the OIDC bindings could not be read", Cause: err}
	}
	if !ok {
		return bindingTaken()
	}
	return nil
}

// bindingTaken is POST /keys with oidc when a binding is in the way.
func bindingTaken() error {
	return fieldArg("oidc.subject", "the principal is bound to another OIDC subject, or this subject to another principal")
}
