// Package issuer is a minimal OpenID Connect issuer for development and
// tests of humd's person login (#266): discovery, JWKS, an authorization
// endpoint that signs in a synthetic user at once (no login form, no
// consent), and a token endpoint for the authorization code grant with
// PKCE S256. ID tokens are RS256 with a key made at start.
//
// It only knows the synthetic users it is given; it is not an identity
// provider and must never front real accounts.
package issuer

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// User is one synthetic user.
type User struct {
	Username      string // preferred_username
	Subject       string // sub; "" = derived from Username
	Name          string
	Email         string
	EmailVerified bool
}

// Config sets up an Issuer.
type Config struct {
	// Issuer is the public base URL (iss, and where discovery points).
	Issuer       string
	ClientID     string
	ClientSecret string // "" = public client
	// RedirectURIs allowed at /authorize; empty = any http(s) URL (dev).
	RedirectURIs []string
	// Users; the first is signed in unless login_hint names another.
	Users []User
	// TokenTTL is the ID token lifetime; 0 = 5 minutes.
	TokenTTL time.Duration
	Now      func() time.Time
}

// Issuer serves the endpoints. Its Tamper fields let tests send bad tokens.
type Issuer struct {
	cfg   Config
	key   *rsa.PrivateKey
	other *rsa.PrivateKey // signs when Tamper.WrongKey
	kid   string

	mu    sync.Mutex
	codes map[string]grant

	// Tamper changes the next tokens (tests).
	Tamper Tamper
}

// Tamper makes the token endpoint misbehave.
type Tamper struct {
	mu sync.Mutex
	// Claims edits the ID token claims before signing.
	Claims func(map[string]any)
	// WrongKey signs with a key not in the JWKS (same kid).
	WrongKey bool
	// TokenStatus, when not 0, answers the token call with this status.
	TokenStatus int
}

// Set replaces the tampering under its lock.
func (t *Tamper) Set(claims func(map[string]any), wrongKey bool, tokenStatus int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Claims, t.WrongKey, t.TokenStatus = claims, wrongKey, tokenStatus
}

func (t *Tamper) get() (func(map[string]any), bool, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.Claims, t.WrongKey, t.TokenStatus
}

type grant struct {
	user                       User
	clientID, redirect, nonce  string
	challenge, challengeMethod string
	expires                    time.Time
}

// New makes an Issuer with a fresh RSA key.
func New(cfg Config) (*Issuer, error) {
	if cfg.Issuer == "" || cfg.ClientID == "" || len(cfg.Users) == 0 {
		return nil, fmt.Errorf("issuer: Issuer, ClientID and at least one user are required")
	}
	if cfg.TokenTTL == 0 {
		cfg.TokenTTL = 5 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	for i := range cfg.Users {
		u := &cfg.Users[i]
		if u.Username == "" {
			return nil, fmt.Errorf("issuer: user %d has no username", i)
		}
		if u.Subject == "" {
			h := sha256.Sum256([]byte("hum-dev-issuer\x00" + u.Username))
			u.Subject = "dev-" + base64.RawURLEncoding.EncodeToString(h[:12])
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	var kb [8]byte
	_, _ = rand.Read(kb[:])
	return &Issuer{cfg: cfg, key: key, other: other, kid: base64.RawURLEncoding.EncodeToString(kb[:]), codes: map[string]grant{}}, nil
}

// Users returns the users with their subjects filled in.
func (s *Issuer) Users() []User { return append([]User(nil), s.cfg.Users...) }

// Handler serves discovery, JWKS, authorize and token.
func (s *Issuer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", s.discovery)
	mux.HandleFunc("GET /jwks", s.jwks)
	mux.HandleFunc("GET /authorize", s.authorize)
	mux.HandleFunc("POST /token", s.token)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Issuer) base() string { return strings.TrimRight(s.cfg.Issuer, "/") }

func (s *Issuer) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{
		"issuer":                                s.cfg.Issuer,
		"authorization_endpoint":                s.base() + "/authorize",
		"token_endpoint":                        s.base() + "/token",
		"jwks_uri":                              s.base() + "/jwks",
		"response_types_supported":              []string{"code"},
		"response_modes_supported":              []string{"query"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post", "none"},
		"scopes_supported":                      []string{"openid", "profile", "email"},
		"claims_supported":                      []string{"sub", "preferred_username", "name", "email", "email_verified"},
	})
}

func (s *Issuer) jwks(w http.ResponseWriter, _ *http.Request) {
	pub := s.key.PublicKey
	writeJSON(w, 200, map[string]any{"keys": []map[string]any{{
		"kty": "RSA", "use": "sig", "alg": "RS256", "kid": s.kid,
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}}})
}

func (s *Issuer) redirectAllowed(r string) bool {
	if len(s.cfg.RedirectURIs) == 0 {
		u, err := url.Parse(r)
		return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
	}
	for _, x := range s.cfg.RedirectURIs {
		if x == r {
			return true
		}
	}
	return false
}

// authorize signs the user in at once and sends the browser back with a
// code (or with error=... for a bad request).
func (s *Issuer) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect := q.Get("redirect_uri")
	if q.Get("client_id") != s.cfg.ClientID || !s.redirectAllowed(redirect) {
		http.Error(w, "unknown client_id or redirect_uri", http.StatusBadRequest)
		return
	}
	back := func(params url.Values) {
		params.Set("iss", s.cfg.Issuer)
		if st := q.Get("state"); st != "" {
			params.Set("state", st)
		}
		sep := "?"
		if strings.Contains(redirect, "?") {
			sep = "&"
		}
		http.Redirect(w, r, redirect+sep+params.Encode(), http.StatusFound)
	}
	switch {
	case q.Get("response_type") != "code":
		back(url.Values{"error": {"unsupported_response_type"}})
		return
	case !strings.Contains(" "+q.Get("scope")+" ", " openid "):
		back(url.Values{"error": {"invalid_scope"}})
		return
	case q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		back(url.Values{"error": {"invalid_request"}})
		return
	case q.Get("prompt") == "deny":
		// Tests and demos: act as if the user clicked "deny".
		back(url.Values{"error": {"access_denied"}})
		return
	}
	user := s.cfg.Users[0]
	if hint := q.Get("login_hint"); hint != "" {
		for _, u := range s.cfg.Users {
			if u.Username == hint {
				user = u
			}
		}
	}
	code, err := randomString()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	s.codes[code] = grant{user: user, clientID: s.cfg.ClientID, redirect: redirect, nonce: q.Get("nonce"),
		challenge: q.Get("code_challenge"), challengeMethod: "S256", expires: s.cfg.Now().Add(time.Minute)}
	s.mu.Unlock()
	back(url.Values{"code": {code}})
}

func randomString() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func (s *Issuer) clientOK(r *http.Request) bool {
	id, secret, basic := r.BasicAuth()
	if basic {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != s.cfg.ClientID {
		return false
	}
	if s.cfg.ClientSecret == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(secret), []byte(s.cfg.ClientSecret)) == 1
}

func (s *Issuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid_request"})
		return
	}
	claimsEdit, wrongKey, status := s.Tamper.get()
	if status != 0 {
		writeJSON(w, status, map[string]string{"error": "server_error"})
		return
	}
	if !s.clientOK(r) {
		writeJSON(w, 401, map[string]string{"error": "invalid_client"})
		return
	}
	if r.PostForm.Get("grant_type") != "authorization_code" {
		writeJSON(w, 400, map[string]string{"error": "unsupported_grant_type"})
		return
	}
	code := r.PostForm.Get("code")
	s.mu.Lock()
	g, ok := s.codes[code]
	delete(s.codes, code)
	s.mu.Unlock()
	now := s.cfg.Now()
	if !ok || now.After(g.expires) || g.redirect != r.PostForm.Get("redirect_uri") {
		writeJSON(w, 400, map[string]string{"error": "invalid_grant"})
		return
	}
	h := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(h[:]) != g.challenge {
		writeJSON(w, 400, map[string]string{"error": "invalid_grant", "error_description": "PKCE verifier does not match"})
		return
	}
	claims := map[string]any{
		"iss": s.cfg.Issuer, "sub": g.user.Subject, "aud": s.cfg.ClientID,
		"iat": now.Unix(), "exp": now.Add(s.cfg.TokenTTL).Unix(), "auth_time": now.Unix(),
		"preferred_username": g.user.Username,
	}
	if g.nonce != "" {
		claims["nonce"] = g.nonce
	}
	if g.user.Name != "" {
		claims["name"] = g.user.Name
	}
	if g.user.Email != "" {
		claims["email"] = g.user.Email
		claims["email_verified"] = g.user.EmailVerified
	}
	if claimsEdit != nil {
		claimsEdit(claims)
	}
	key := s.key
	if wrongKey {
		key = s.other
	}
	idToken, err := sign(key, s.kid, claims)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server_error"})
		return
	}
	at, _ := randomString()
	writeJSON(w, 200, map[string]any{"access_token": at, "token_type": "Bearer", "expires_in": int(s.cfg.TokenTTL.Seconds()), "id_token": idToken})
}

// sign makes an RS256 compact JWS.
func sign(key *rsa.PrivateKey, kid string, claims map[string]any) (string, error) {
	hdr, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	in := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(body)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, d[:])
	if err != nil {
		return "", err
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
