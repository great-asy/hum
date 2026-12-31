package oidc

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"io"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Shapes of api/openapi.yaml.
var (
	challengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	verifierPattern  = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	codePattern      = regexp.MustCompile(`^hx_[A-Za-z0-9_-]{43}$`)
	confirmPattern   = regexp.MustCompile(`^hc_[A-Za-z0-9_-]{43}$`)
)

// ValidChallenge reports whether s has the exchange_challenge shape.
func ValidChallenge(s string) bool { return challengePattern.MatchString(s) }

// ValidVerifier reports whether s has the verifier shape.
func ValidVerifier(s string) bool { return verifierPattern.MatchString(s) }

// ValidExchangeCode reports whether s has the exchange code shape.
func ValidExchangeCode(s string) bool { return codePattern.MatchString(s) }

// ValidConfirmToken reports whether s has the shape of the loopback
// confirmation token (POST /auth/oidc/confirm).
func ValidConfirmToken(s string) bool { return confirmPattern.MatchString(s) }

// LoopbackPort is the port of a loopback return_to ("" if it has none).
func LoopbackPort(returnTo string) string {
	u, err := url.Parse(returnTo)
	if err != nil {
		return ""
	}
	return u.Port()
}

// Challenge is base64url (no padding) of sha256(verifier): PKCE S256
// (RFC 7636), used for both the issuer's code_challenge and humd's own
// exchange_challenge.
func Challenge(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// Hash is sha256 of a random value humd keeps only hashed.
func Hash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func equalHash(a, b []byte) bool { return len(a) == 32 && subtle.ConstantTimeCompare(a, b) == 1 }

func equalString(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// randomToken is 32 random bytes in base64url, prefixed.
func randomToken(r io.Reader, prefix string) (string, error) {
	var b [32]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// Clients of a login, by the shape of return_to (audit detail.client).
const (
	ClientWeb = "web"
	ClientCLI = "cli"
)

// CheckReturnTo accepts exactly the two return_to shapes of GET
// /auth/oidc/start and says which client it is: a path on this site (web)
// or a loopback URL on 127.0.0.1 or [::1] with a port (cli).
func CheckReturnTo(s string) (client string, ok bool) {
	if s == "" || len(s) > 2048 || strings.ContainsAny(s, "#\\") {
		return "", false
	}
	for _, r := range s {
		if r < 0x21 || r == 0x7f {
			return "", false
		}
	}
	if strings.HasPrefix(s, "/") {
		if strings.HasPrefix(s, "//") {
			return "", false
		}
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
			return "", false
		}
		return ClientWeb, true
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return "", false
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || (host != "127.0.0.1" && host != "::1") {
		return "", false
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != port {
		return "", false
	}
	if !strings.HasPrefix(u.EscapedPath(), "/") {
		return "", false
	}
	return ClientCLI, true
}

// PickRedirectURI chooses the redirect_uri for a request whose Host header
// is host: the only entry, or among several the one whose host and port
// equal it (case-insensitive, default ports filled in). ok = false when
// none matches.
func PickRedirectURI(uris []string, host string) (string, bool) {
	if len(uris) == 1 {
		return uris[0], true
	}
	want := strings.ToLower(host)
	for _, r := range uris {
		u, err := url.Parse(r)
		if err != nil {
			continue
		}
		if hostPort(u.Scheme, u.Host) == hostPort(u.Scheme, want) {
			return r, true
		}
	}
	return "", false
}

func hostPort(scheme, h string) string {
	h = strings.ToLower(h)
	if _, _, err := net.SplitHostPort(h); err == nil {
		return h
	}
	if scheme == "https" {
		return h + ":443"
	}
	return h + ":80"
}

// ReturnLocation is where the callback sends the browser: a site path
// relative to redirectURI's origin with the code in the fragment, or a
// loopback URL with the code in the query.
func ReturnLocation(returnTo, redirectURI, code string) string {
	if strings.HasPrefix(returnTo, "/") {
		origin := redirectURI
		if u, err := url.Parse(redirectURI); err == nil {
			origin = u.Scheme + "://" + u.Host
		}
		return origin + returnTo + "#hum_exchange=" + code
	}
	sep := "?"
	if strings.Contains(returnTo, "?") {
		sep = "&"
	}
	return returnTo + sep + "hum_exchange=" + code
}
