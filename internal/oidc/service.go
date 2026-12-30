package oidc

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// Options are the optional parts of a Service.
type Options struct {
	// HTTPClient calls the issuer (discovery, JWKS, token). nil = a client
	// with a 10s timeout.
	HTTPClient *http.Client
	Now        func() time.Time
	Rand       io.Reader
	Logger     *slog.Logger
	// KeyDefault is the deployment's key default level (core LevelConfig
	// KeyDefault), max_level of a key from a template without max_level.
	// nil = level 1.
	KeyDefault func() core.Level
}

// Service runs the login flow for one issuer.
type Service struct {
	cfg        *Config
	store      Store
	http       *http.Client
	now        func() time.Time
	rand       io.Reader
	log        *slog.Logger
	keyDefault func() core.Level

	mu     sync.Mutex
	disc   *Discovery
	discAt time.Time
	jwks   *JWKS
	jwksAt time.Time
}

// Discovery is the part of the issuer's openid-configuration humd uses.
type Discovery struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	IDTokenAlgs           []string `json:"id_token_signing_alg_values_supported"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
}

// How long discovery and JWKS answers are reused, and the least time
// between two JWKS fetches for an unknown kid (key rotation).
const (
	metadataTTL   = time.Hour
	jwksRefetchIn = 10 * time.Second
)

// New returns the service for cfg (not nil) on st.
func New(cfg *Config, st Store, opt Options) *Service {
	s := &Service{cfg: cfg, store: st, http: opt.HTTPClient, now: opt.Now, rand: opt.Rand, log: opt.Logger, keyDefault: opt.KeyDefault}
	if s.http == nil {
		s.http = &http.Client{Timeout: 10 * time.Second}
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.rand == nil {
		s.rand = rand.Reader
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.keyDefault == nil {
		s.keyDefault = func() core.Level { return 1 }
	}
	return s
}

// Config returns the settings.
func (s *Service) Config() *Config { return s.cfg }

// CookieName is the login-attempt cookie: __Host-hum_oidc behind https,
// hum_oidc on plain http.
func (s *Service) CookieName() string {
	if s.cfg.SecureCookie {
		return "__Host-hum_oidc"
	}
	return "hum_oidc"
}

func cerr(code apierr.Code, msg string) *core.Error { return &core.Error{Code: code, Message: msg} }

func unavailable(what string, cause error) error {
	return &core.Error{Code: apierr.Unavailable, Message: what + "; retry", Cause: cause}
}

// ---------- issuer metadata ----------

func (s *Service) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", u, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

// discovery returns the issuer's metadata, fetched at most once per
// metadataTTL; a failed refresh keeps the last good answer.
func (s *Service) discovery(ctx context.Context) (*Discovery, error) {
	s.mu.Lock()
	d, at := s.disc, s.discAt
	s.mu.Unlock()
	if d != nil && s.now().Sub(at) < metadataTTL {
		return d, nil
	}
	var nd Discovery
	err := s.getJSON(ctx, strings.TrimRight(s.cfg.Issuer, "/")+"/.well-known/openid-configuration", &nd)
	if err == nil {
		switch {
		case nd.Issuer != s.cfg.Issuer:
			err = fmt.Errorf("discovery issuer %q is not HUM_OIDC_ISSUER %q", nd.Issuer, s.cfg.Issuer)
		case nd.AuthorizationEndpoint == "" || nd.TokenEndpoint == "" || nd.JWKSURI == "":
			err = errors.New("discovery document lacks authorization_endpoint, token_endpoint or jwks_uri")
		}
	}
	if err != nil {
		if d != nil {
			s.log.Warn("oidc: discovery refresh failed, keeping the last answer", "err", err)
			return d, nil
		}
		return nil, err
	}
	s.mu.Lock()
	s.disc, s.discAt = &nd, s.now()
	s.mu.Unlock()
	return &nd, nil
}

// keys returns the issuer's JWKS; force refetches it (unknown kid), at
// most once per jwksRefetchIn.
func (s *Service) keys(ctx context.Context, d *Discovery, force bool) (*JWKS, error) {
	s.mu.Lock()
	k, at := s.jwks, s.jwksAt
	s.mu.Unlock()
	age := s.now().Sub(at)
	if k != nil && age < metadataTTL && (!force || age < jwksRefetchIn) {
		return k, nil
	}
	var nk JWKS
	if err := s.getJSON(ctx, d.JWKSURI, &nk); err != nil {
		if k != nil {
			return k, nil
		}
		return nil, err
	}
	s.mu.Lock()
	s.jwks, s.jwksAt = &nk, s.now()
	s.mu.Unlock()
	return &nk, nil
}

// ---------- start ----------

// StartRequest is GET /auth/oidc/start.
type StartRequest struct {
	ReturnTo          string
	ExchangeChallenge string
	Host              string // the request's Host header
}

// StartResult is the redirect to the issuer and the attempt cookie value.
type StartResult struct {
	Location string
	Cookie   string
}

// Start records a login attempt and returns where to send the browser.
func (s *Service) Start(ctx context.Context, req StartRequest) (StartResult, error) {
	if _, ok := CheckReturnTo(req.ReturnTo); !ok {
		return StartResult{}, cerr(apierr.InvalidArgument, "return_to must be a path on this site (/...) or http://127.0.0.1:<port>/... or http://[::1]:<port>/..., without a fragment")
	}
	if !ValidChallenge(req.ExchangeChallenge) {
		return StartResult{}, cerr(apierr.InvalidArgument, "exchange_challenge must be base64url (no padding) of a sha256: 43 characters of [A-Za-z0-9_-]")
	}
	redirect, ok := PickRedirectURI(s.cfg.RedirectURIs, req.Host)
	if !ok {
		return StartResult{}, cerr(apierr.InvalidArgument, "Host does not match any of HUM_OIDC_REDIRECT_URIS")
	}
	d, err := s.discovery(ctx)
	if err != nil {
		return StartResult{}, unavailable("the issuer's discovery document could not be fetched", err)
	}
	if _, err := s.keys(ctx, d, false); err != nil {
		return StartResult{}, unavailable("the issuer's keys could not be fetched", err)
	}
	var vals [4]string
	for i := range vals {
		if vals[i], err = randomToken(s.rand, ""); err != nil {
			return StartResult{}, &core.Error{Code: apierr.Internal, Message: "internal error", Cause: err}
		}
	}
	state, nonce, verifier, cookie := vals[0], vals[1], vals[2], vals[3]
	now := s.now().UTC()
	if err := s.store.CreateAttempt(ctx, Attempt{
		StateHash: Hash(state), CookieHash: Hash(cookie), Nonce: nonce, CodeVerifier: verifier,
		RedirectURI: redirect, ReturnTo: req.ReturnTo, ExchangeChallenge: req.ExchangeChallenge,
		CreatedAt: now, ExpiresAt: now.Add(s.cfg.LoginTTL),
	}); err != nil {
		return StartResult{}, unavailable("the login attempt could not be stored", err)
	}
	s.expireOutcomes(ctx, now)
	q := url.Values{
		"response_type":         {"code"},
		"response_mode":         {"query"},
		"client_id":             {s.cfg.ClientID},
		"redirect_uri":          {redirect},
		"scope":                 {strings.Join(s.cfg.Scopes, " ")},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {Challenge(verifier)},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(d.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	return StartResult{Location: d.AuthorizationEndpoint + sep + q.Encode(), Cookie: cookie}, nil
}

// ---------- callback ----------

// CallbackRequest is GET /auth/oidc/callback.
type CallbackRequest struct {
	State, Code, Iss, Error string
	Cookie                  string // the attempt cookie's value, "" when absent
}

func stateMismatch(why string) error {
	return cerr(apierr.OIDCStateMismatch, "this login can't be finished ("+why+"); start the login again")
}

var oauthErrorPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// Callback ends the issuer's part: it uses up the attempt, redeems the
// code, checks the ID token and stores the outcome under a new exchange
// code. It returns the return_to location carrying that code.
func (s *Service) Callback(ctx context.Context, req CallbackRequest) (string, error) {
	if req.State == "" {
		return "", stateMismatch("no state")
	}
	att, ok, err := s.store.TakeAttempt(ctx, Hash(req.State))
	if err != nil {
		return "", unavailable("the login attempt could not be looked up", err)
	}
	if !ok {
		return "", stateMismatch("unknown or used state")
	}
	now := s.now().UTC()
	if !now.Before(att.ExpiresAt) {
		return "", stateMismatch("the login attempt expired")
	}
	if req.Cookie == "" || !equalHash(Hash(req.Cookie), att.CookieHash) {
		return "", stateMismatch("the login cookie does not match; was the login started in another browser?")
	}
	client, _ := CheckReturnTo(att.ReturnTo)
	out := Outcome{ExchangeChallenge: att.ExchangeChallenge, Client: client, CreatedAt: now, ExpiresAt: now.Add(s.cfg.ExchangeTTL)}
	s.redeem(ctx, att, req, &out)

	code, err := randomToken(s.rand, "hx_")
	if err != nil {
		return "", &core.Error{Code: apierr.Internal, Message: "internal error", Cause: err}
	}
	out.CodeHash = Hash(code)
	if err := s.store.SaveOutcome(ctx, out); err != nil {
		// Still one entry for this login, if the store takes it.
		e := unavailable("the login could not be stored; start the login again", err)
		s.auditDenied(ctx, LoginAudit{At: now, Principal: s.principalOf(out), ErrorCode: string(apierr.Unavailable),
			Issuer: s.cfg.Issuer, Subject: out.Subject, Client: client})
		return "", e
	}
	if out.FailReason != "" {
		// A failed callback's only entry; a successful one is audited by
		// its exchange, or as expired by expireOutcomes.
		s.auditDenied(ctx, LoginAudit{At: now, Principal: SystemPrincipal,
			ErrorCode: string(apierr.OIDCLoginFailed), Issuer: s.cfg.Issuer, Subject: out.Subject, Client: client})
	}
	return ReturnLocation(att.ReturnTo, att.RedirectURI, code), nil
}

// redeem fills out with the issuer's answer: a failure reason, or the
// identity and claims of a checked ID token.
func (s *Service) redeem(ctx context.Context, att Attempt, req CallbackRequest, out *Outcome) {
	if req.Error != "" {
		out.FailReason = "provider_error"
		if oauthErrorPattern.MatchString(req.Error) {
			out.ProviderError = req.Error
		}
		return
	}
	if req.Iss != "" && req.Iss != s.cfg.Issuer {
		out.FailReason = "token_invalid"
		return
	}
	if req.Code == "" {
		out.FailReason = "provider_error"
		return
	}
	d, err := s.discovery(ctx)
	if err != nil {
		s.log.Warn("oidc: discovery at callback", "err", err)
		out.FailReason = "provider_unreachable"
		return
	}
	idToken, err := s.token(ctx, d, att, req.Code)
	if err != nil {
		s.log.Warn("oidc: token call failed", "err", err)
		out.FailReason = "provider_unreachable"
		return
	}
	vr := VerifyRequest{Issuer: s.cfg.Issuer, ClientID: s.cfg.ClientID, Nonce: att.Nonce, Algs: d.IDTokenAlgs, Now: s.now()}
	keys, err := s.keys(ctx, d, false)
	if err != nil {
		s.log.Warn("oidc: JWKS at callback", "err", err)
		out.FailReason = "provider_unreachable"
		return
	}
	claims, err := VerifyIDToken(idToken, *keys, vr)
	if err != nil && strings.Contains(err.Error(), "no key with kid") {
		// The issuer may have rotated its keys since the last fetch.
		if fresh, ferr := s.keys(ctx, d, true); ferr == nil && fresh != keys {
			claims, err = VerifyIDToken(idToken, *fresh, vr)
		}
	}
	if err != nil {
		s.log.Info("oidc: ID token refused", "err", err)
		out.FailReason = "token_invalid"
		return
	}
	out.Issuer, out.Subject = claims.Issuer, claims.Subject
	out.Claims = map[string]any{}
	for _, k := range []string{s.cfg.NameClaim, "name", "email", "email_verified"} {
		if v, ok := claims.Raw[k]; ok {
			out.Claims[k] = v
		}
	}
}

// token redeems code at the token endpoint and returns the ID token.
func (s *Service) token(ctx context.Context, d *Discovery, att Attempt, code string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {att.RedirectURI},
		"code_verifier": {att.CodeVerifier},
		"client_id":     {s.cfg.ClientID},
	}
	basic := s.cfg.ClientSecret != ""
	if basic && len(d.TokenAuthMethods) > 0 && !contains(d.TokenAuthMethods, "client_secret_basic") && contains(d.TokenAuthMethods, "client_secret_post") {
		form.Set("client_secret", s.cfg.ClientSecret)
		basic = false
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, d.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	hr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hr.Header.Set("Accept", "application/json")
	if basic {
		hr.SetBasicAuth(url.QueryEscape(s.cfg.ClientID), url.QueryEscape(s.cfg.ClientSecret))
	}
	resp, err := s.http.Do(hr)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var tr struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return "", fmt.Errorf("token endpoint: status %d, body is not JSON", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint: status %d, error %q", resp.StatusCode, tr.Error)
	}
	if tr.IDToken == "" {
		return "", errors.New("token endpoint answered without id_token")
	}
	return tr.IDToken, nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// ---------- exchange ----------

func exchangeExpired() *core.Error {
	return cerr(apierr.OIDCExchangeExpired, "the exchange code is unknown, used or expired, or the verifier does not match; log in again")
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// unmapped is 403 OIDC_SUBJECT_UNMAPPED.
func unmapped(reason, claim, principal, msg string) *core.Error {
	return &core.Error{Code: apierr.OIDCSubjectUnmapped, Message: msg,
		Details: &SubjectUnmappedDetails{Reason: reason, Claim: strPtr(claim), Principal: strPtr(principal)}}
}

// Unmapped builds 403 OIDC_SUBJECT_UNMAPPED for stores.
func Unmapped(reason, claim, principal, msg string) *core.Error {
	return unmapped(reason, claim, principal, msg)
}

func claimTrue(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "true"
	}
	return false
}

// Exchange trades an exchange code and its verifier for a person key.
func (s *Service) Exchange(ctx context.Context, code, verifier string, idem *core.Idempotency) (IssuedLogin, error) {
	now := s.now().UTC()
	// Expired codes go first, each with its entry; this one too, if so.
	s.expireOutcomes(ctx, now)
	o, ok, err := s.store.TakeOutcome(ctx, Hash(code))
	if err != nil {
		return IssuedLogin{}, unavailable("the exchange code could not be looked up", err)
	}
	if !ok {
		// Unknown, or used (and audited) already.
		return IssuedLogin{}, exchangeExpired()
	}
	idemKey := ""
	if idem != nil {
		idemKey = idem.Key
	}
	// deny audits a login whose callback succeeded and returns e. A failed
	// callback was audited at the callback.
	deny := func(principal string, e *core.Error) (IssuedLogin, error) {
		if o.FailReason == "" {
			if principal == "" {
				principal = SystemPrincipal
			}
			s.auditDenied(ctx, LoginAudit{At: now, Principal: principal, ErrorCode: string(e.Code),
				Issuer: o.Issuer, Subject: o.Subject, Client: o.Client, IdemKey: idemKey})
		}
		return IssuedLogin{}, e
	}
	if !now.Before(o.ExpiresAt) || !equalString(Challenge(verifier), o.ExchangeChallenge) {
		// The code is used up: this is the login's only entry.
		return deny(s.principalOf(o), exchangeExpired())
	}
	if o.FailReason != "" {
		return IssuedLogin{}, &core.Error{Code: apierr.OIDCLoginFailed, Message: loginFailedMessage(o.FailReason),
			Details: &LoginFailedDetails{Reason: o.FailReason, ProviderError: strPtr(o.ProviderError)}}
	}
	internalErr := func(cause error) (IssuedLogin, error) {
		return deny(s.principalOf(o), &core.Error{Code: apierr.Internal, Message: "internal error", Cause: cause})
	}
	nc := s.cfg.NameClaim
	raw, present := o.Claims[nc]
	val, isStr := raw.(string)
	switch {
	case !present || (isStr && val == ""):
		return deny("", unmapped("missing_claim", nc, "", "the ID token has no "+nc+" claim, so no hum principal can be made"))
	case !isStr || !ValidPrincipal("user:"+val):
		return deny("", unmapped("bad_value", nc, "", "the "+nc+" claim does not make a valid principal user:<name>"))
	case nc == "email" && !claimTrue(o.Claims["email_verified"]):
		return deny("", unmapped("email_unverified", "email", "", "the issuer has not verified this email address"))
	}
	principal := "user:" + val
	email, _ := o.Claims["email"].(string)
	name, _ := o.Claims["name"].(string)
	keyID, err := newKeyID(now, s.rand)
	if err != nil {
		return internalErr(err)
	}
	secret, err := newSecret(s.rand)
	if err != nil {
		return internalErr(err)
	}
	k, err := s.store.IssueLoginKey(ctx, LoginKeyRequest{
		Issuer: o.Issuer, Subject: o.Subject, Principal: principal,
		Name: strings.TrimSpace(name), Email: email, EmailVerified: claimTrue(o.Claims["email_verified"]),
		Client: o.Client, Templates: s.cfg.Templates, KeyTTL: s.cfg.KeyTTL, DefaultMaxLevel: s.keyDefault(),
		KeyID: keyID, Secret: secret, Now: now, Idem: idem,
	})
	if err == nil {
		return k, nil
	}
	// The store wrote nothing: it audits only the key it issues.
	var ce *core.Error
	if errors.As(err, &ce) {
		return deny(principal, ce)
	}
	return deny(principal, &core.Error{Code: apierr.Internal, Message: "internal error", Cause: err})
}

// principalOf is the principal o's claims map to, "" when they map to
// none (the checks of Exchange).
func (s *Service) principalOf(o Outcome) string {
	if o.FailReason != "" {
		return ""
	}
	nc := s.cfg.NameClaim
	val, ok := o.Claims[nc].(string)
	if !ok || val == "" || !ValidPrincipal("user:"+val) || (nc == "email" && !claimTrue(o.Claims["email_verified"])) {
		return ""
	}
	return "user:" + val
}

// auditDenied writes a refused login's entry; a failure is logged, the
// refusal stands.
func (s *Service) auditDenied(ctx context.Context, a LoginAudit) {
	if a.Principal == "" {
		a.Principal = SystemPrincipal
	}
	if err := s.store.AuditLogin(context.WithoutCancel(ctx), a); err != nil {
		s.log.Error("oidc: audit of a refused login", "err", err, "error_code", a.ErrorCode)
	}
}

// expireOutcomes sweeps the exchange codes expired at now, auditing each
// unused successful callback as denied OIDC_EXCHANGE_EXPIRED. It runs on
// every start and exchange, so such an entry is written by the next login
// after the code expires. A failure is logged; the sweep retries next time.
func (s *Service) expireOutcomes(ctx context.Context, now time.Time) {
	if _, err := s.store.ExpireOutcomes(context.WithoutCancel(ctx), now, func(o Outcome) LoginAudit {
		p := s.principalOf(o)
		if p == "" {
			p = SystemPrincipal
		}
		return LoginAudit{At: now, Principal: p, ErrorCode: string(apierr.OIDCExchangeExpired),
			Issuer: o.Issuer, Subject: o.Subject, Client: o.Client}
	}); err != nil {
		s.log.Error("oidc: sweep of expired exchange codes", "err", err)
	}
}

func loginFailedMessage(reason string) string {
	switch reason {
	case "provider_error":
		return "the issuer did not complete the login"
	case "provider_unreachable":
		return "the issuer's token endpoint could not be reached or refused the code"
	}
	return "the issuer's ID token did not pass the checks"
}

func newKeyID(t time.Time, r io.Reader) (string, error) { return auth.NewKeyID(t, r) }

func newSecret(r io.Reader) (string, error) { return auth.GenerateSecret(r) }
