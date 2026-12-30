// Package oidc is humd's side of person login with OIDC (13.1, issue
// #266): humd is the relying party of one standard OIDC issuer, and a
// login ends in a person key (source oidc). See api/openapi.yaml
// /auth/oidc/* for the contract.
//
// This package holds the protocol (discovery, JWKS, the ID token checks,
// PKCE, the return_to rules) and the settings; the login attempts,
// exchange codes, subject bindings and the key itself are kept by a Store
// (internal/store implements it on PostgreSQL), and the HTTP handlers are
// internal/api's.
package oidc

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/airingursb/hum/internal/auth"
)

// Defaults of api/openapi.yaml (info, person login with OIDC).
const (
	DefaultScopes      = "openid profile email"
	DefaultNameClaim   = "preferred_username"
	DefaultKeyTTL      = 12 * time.Hour
	DefaultLoginTTL    = 10 * time.Minute
	DefaultExchangeTTL = 60 * time.Second
	// DefaultMaxPendingLogins caps unexpired login attempts (started, not
	// yet back at the callback): GET /auth/oidc/start answers 429
	// RATE_LIMITED past it.
	DefaultMaxPendingLogins = 10000
	CallbackPath            = "/api/v1/auth/oidc/callback"
)

// Config is humd's OIDC settings, read from the environment (LoadEnv).
type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string // "" = public client (PKCE only)
	RedirectURIs []string
	Scopes       []string
	NameClaim    string
	// GroupsClaim is HUM_OIDC_GROUPS_CLAIM: "" = groups are not read. Set,
	// every login must carry it as a list of group ids (an omitted or
	// missing claim is refused); matching templates by group is later.
	GroupsClaim string
	// MaxPendingLogins caps unexpired login attempts; <= 0 = no cap.
	MaxPendingLogins int
	Templates        []Template
	KeyTTL           time.Duration
	LoginTTL         time.Duration
	ExchangeTTL      time.Duration
	// SecureCookie is HUM_PUBLIC_URL being https: the attempt cookie is
	// then __Host-hum_oidc with Secure.
	SecureCookie bool
}

// Template is one deployment key template of HUM_OIDC_TEMPLATES_FILE
// (openapi oidcExchange, scope rule 2).
type Template struct {
	Name       string            `yaml:"name"`
	Principals []string          `yaml:"principals"` // exact principal or "user:*"
	Paths      []string          `yaml:"paths"`
	Ops        []string          `yaml:"ops"`
	Labels     map[string]string `yaml:"labels"`
	MaxLevel   *int              `yaml:"max_level"` // nil = the deployment's key default
	ExpiresIn  time.Duration     `yaml:"-"`
	RawExpires string            `yaml:"expires_in"` // a Go duration like 8h
}

// Matches reports whether the template applies to principal.
func (t Template) Matches(principal string) bool {
	for _, p := range t.Principals {
		if p == principal || (p == "user:*" && strings.HasPrefix(principal, "user:")) {
			return true
		}
	}
	return false
}

// MatchTemplate is the first template that applies to principal.
func MatchTemplate(ts []Template, principal string) (Template, bool) {
	for _, t := range ts {
		if t.Matches(principal) {
			return t, true
		}
	}
	return Template{}, false
}

// LoadEnv reads the HUM_OIDC_* settings. It returns nil, nil when
// HUM_OIDC_ISSUER is unset (OIDC off). readFile reads the client secret
// and templates files; publicURL is HUM_PUBLIC_URL (no trailing slash).
// Every problem is reported at once.
func LoadEnv(getenv func(string) string, readFile func(string) ([]byte, error), publicURL string) (*Config, error) {
	issuer := getenv("HUM_OIDC_ISSUER")
	if issuer == "" {
		var errs []error
		for _, n := range []string{"HUM_OIDC_CLIENT_ID", "HUM_OIDC_CLIENT_SECRET_FILE", "HUM_OIDC_REDIRECT_URIS", "HUM_OIDC_TEMPLATES_FILE"} {
			if getenv(n) != "" {
				errs = append(errs, fmt.Errorf("%s: set without HUM_OIDC_ISSUER", n))
			}
		}
		return nil, errors.Join(errs...)
	}
	var errs []error
	bad := func(name, why string) { errs = append(errs, fmt.Errorf("%s: %s", name, why)) }
	c := &Config{
		Issuer:           issuer,
		ClientID:         getenv("HUM_OIDC_CLIENT_ID"),
		NameClaim:        or(getenv("HUM_OIDC_NAME_CLAIM"), DefaultNameClaim),
		GroupsClaim:      getenv("HUM_OIDC_GROUPS_CLAIM"),
		MaxPendingLogins: DefaultMaxPendingLogins,
		Scopes:           strings.Fields(or(getenv("HUM_OIDC_SCOPES"), DefaultScopes)),
		KeyTTL:           DefaultKeyTTL,
		LoginTTL:         DefaultLoginTTL,
		ExchangeTTL:      DefaultExchangeTTL,
		SecureCookie:     strings.HasPrefix(publicURL, "https://"),
	}
	if u, err := url.Parse(issuer); err != nil || u.Scheme == "" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		bad("HUM_OIDC_ISSUER", "must be an absolute URL without query or fragment")
	} else if u.Scheme != "https" && !isLoopbackHost(u.Hostname()) {
		bad("HUM_OIDC_ISSUER", "must be https (http only for a loopback issuer in development)")
	}
	if c.ClientID == "" {
		bad("HUM_OIDC_CLIENT_ID", "required with HUM_OIDC_ISSUER")
	}
	if f := getenv("HUM_OIDC_CLIENT_SECRET_FILE"); f != "" {
		b, err := readFile(f)
		if err != nil {
			bad("HUM_OIDC_CLIENT_SECRET_FILE", err.Error())
		}
		c.ClientSecret = strings.TrimSpace(string(b))
		if err == nil && c.ClientSecret == "" {
			bad("HUM_OIDC_CLIENT_SECRET_FILE", "file is empty")
		}
	}
	if !slices.Contains(c.Scopes, "openid") {
		bad("HUM_OIDC_SCOPES", "must include openid")
	}
	if v := getenv("HUM_OIDC_REDIRECT_URIS"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				c.RedirectURIs = append(c.RedirectURIs, s)
			}
		}
	} else {
		c.RedirectURIs = []string{publicURL + CallbackPath}
	}
	for _, r := range c.RedirectURIs {
		u, err := url.Parse(r)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Fragment != "" || u.User != nil {
			bad("HUM_OIDC_REDIRECT_URIS", fmt.Sprintf("%q is not an absolute http(s) URL", r))
		}
	}
	if len(c.RedirectURIs) == 0 {
		bad("HUM_OIDC_REDIRECT_URIS", "lists no URL")
	}
	for _, d := range []struct {
		name string
		to   *time.Duration
	}{{"HUM_OIDC_KEY_TTL", &c.KeyTTL}, {"HUM_OIDC_LOGIN_TTL", &c.LoginTTL}, {"HUM_OIDC_EXCHANGE_TTL", &c.ExchangeTTL}} {
		if v := getenv(d.name); v != "" {
			x, err := time.ParseDuration(v)
			if err != nil || x < time.Second {
				bad(d.name, "must be a duration of at least 1s, like 10m")
				continue
			}
			*d.to = x
		}
	}
	if v := getenv("HUM_OIDC_MAX_PENDING_LOGINS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			bad("HUM_OIDC_MAX_PENDING_LOGINS", "must be a whole number of at least 1")
		} else {
			c.MaxPendingLogins = n
		}
	}
	if c.GroupsClaim != "" && (c.GroupsClaim == c.NameClaim || strings.ContainsAny(c.GroupsClaim, " \t\r\n")) {
		bad("HUM_OIDC_GROUPS_CLAIM", "must be one claim name, not the name claim")
	}
	if f := getenv("HUM_OIDC_TEMPLATES_FILE"); f != "" {
		b, err := readFile(f)
		if err != nil {
			bad("HUM_OIDC_TEMPLATES_FILE", err.Error())
		} else if ts, err := ParseTemplates(b); err != nil {
			bad("HUM_OIDC_TEMPLATES_FILE", err.Error())
		} else {
			c.Templates = ts
		}
	}
	return c, errors.Join(errs...)
}

// ParseTemplates reads a templates file (YAML, or JSON):
//
//	templates:
//	  - name: staff
//	    principals: ["user:*"]
//	    paths: ["/kb/"]
//	    ops: [read, write]
//	    labels: {team: docs}   # optional
//	    max_level: 1           # optional
//	    expires_in: 8h         # optional, lowers HUM_OIDC_KEY_TTL
func ParseTemplates(b []byte) ([]Template, error) {
	var f struct {
		Templates []Template `yaml:"templates"`
	}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("not a templates file: %v", err)
	}
	names := map[string]bool{}
	for i := range f.Templates {
		t := &f.Templates[i]
		at := fmt.Sprintf("templates[%d]", i)
		if t.Name == "" || strings.ContainsAny(t.Name, " \t\r\n") {
			return nil, fmt.Errorf("%s: name is required (no spaces)", at)
		}
		if names[t.Name] {
			return nil, fmt.Errorf("%s: name %q is used twice", at, t.Name)
		}
		names[t.Name] = true
		if len(t.Principals) == 0 {
			return nil, fmt.Errorf("%s: principals is required", at)
		}
		for _, p := range t.Principals {
			if p != "user:*" && !ValidPrincipal(p) {
				return nil, fmt.Errorf("%s: principal %q is not user:<name> or user:*", at, p)
			}
		}
		if len(t.Paths) == 0 {
			return nil, fmt.Errorf("%s: paths is required", at)
		}
		for _, p := range t.Paths {
			if !auth.Canonical(p) {
				return nil, fmt.Errorf("%s: path %q is not a canonical prefix like /repo/dir/", at, p)
			}
		}
		if len(t.Ops) == 0 {
			return nil, fmt.Errorf("%s: ops is required", at)
		}
		for _, o := range t.Ops {
			if !auth.KnownOp(o) {
				return nil, fmt.Errorf("%s: unknown op %q", at, o)
			}
		}
		if t.MaxLevel != nil && (*t.MaxLevel < 0 || *t.MaxLevel > 32767) {
			return nil, fmt.Errorf("%s: max_level must be a level id from 0 to 32767", at)
		}
		if t.RawExpires != "" {
			d, err := time.ParseDuration(t.RawExpires)
			if err != nil || d < time.Minute {
				return nil, fmt.Errorf("%s: expires_in must be a duration of at least 1m, like 8h", at)
			}
			t.ExpiresIn = d
		}
	}
	return f.Templates, nil
}

// ValidPrincipal is the shape of a user principal from a login:
// user:<name>, the name without whitespace or control characters, at most
// 200 bytes in all (pgcore's validPrincipal, narrowed to users).
func ValidPrincipal(p string) bool {
	name, ok := strings.CutPrefix(p, "user:")
	if !ok || name == "" || len(p) > 200 {
		return false
	}
	for _, r := range name {
		if r <= ' ' || r == 0x7f || r == '*' {
			return false
		}
	}
	return true
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func isLoopbackHost(h string) bool { return h == "127.0.0.1" || h == "::1" || h == "localhost" }
