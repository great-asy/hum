package oidc

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
)

// JWK is one key of a JWK Set (RFC 7517), the fields humd reads.
type JWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid,omitempty"`
	Use string `json:"use,omitempty"`
	Alg string `json:"alg,omitempty"`
	// RSA
	N string `json:"n,omitempty"`
	E string `json:"e,omitempty"`
	// EC and OKP
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`
}

// JWKS is a JWK Set document.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// IDClaims are the ID token claims humd checks or uses. Raw keeps every
// claim, for the configurable name claim.
type IDClaims struct {
	Issuer   string
	Subject  string
	Audience []string
	AZP      string
	Nonce    string
	Expiry   time.Time
	IssuedAt time.Time
	Raw      map[string]any
}

// errToken is the cause of every refused ID token; callers map it to
// OIDC_LOGIN_FAILED (token_invalid).
var errToken = errors.New("id token invalid")

func tokenErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errToken, fmt.Sprintf(format, args...))
}

// IsTokenInvalid reports whether err came from a failed ID token check.
func IsTokenInvalid(err error) bool { return errors.Is(err, errToken) }

// clockSkew is how far exp and iat may be off against humd's clock.
const clockSkew = time.Minute

// VerifyRequest says what an ID token must satisfy (13.1, openapi
// oidcCallback).
type VerifyRequest struct {
	Issuer   string
	ClientID string
	Nonce    string
	// Algs are the discovery document's id_token_signing_alg_values_supported;
	// empty means RS256 only (OIDC Discovery 1.0, section 3).
	Algs []string
	Now  time.Time
}

// VerifyIDToken checks the compact JWS token against keys and the claims
// against req. Every refusal wraps errToken.
func VerifyIDToken(token string, keys JWKS, req VerifyRequest) (IDClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return IDClaims{}, tokenErr("not a compact JWS")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return IDClaims{}, tokenErr("header is not base64url")
	}
	var hdr struct {
		Alg  string `json:"alg"`
		Kid  string `json:"kid"`
		Typ  string `json:"typ"`
		Crit []any  `json:"crit"`
	}
	if err := json.Unmarshal(hb, &hdr); err != nil {
		return IDClaims{}, tokenErr("header is not JSON")
	}
	if len(hdr.Crit) > 0 {
		return IDClaims{}, tokenErr("crit header is not supported")
	}
	if err := checkAlg(hdr.Alg, req.Algs); err != nil {
		return IDClaims{}, err
	}
	key, err := pickKey(keys, hdr.Kid, hdr.Alg)
	if err != nil {
		return IDClaims{}, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return IDClaims{}, tokenErr("signature is not base64url")
	}
	if err := verifySig(hdr.Alg, key, []byte(parts[0]+"."+parts[1]), sig); err != nil {
		return IDClaims{}, err
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return IDClaims{}, tokenErr("payload is not base64url")
	}
	return checkClaims(pb, req)
}

// checkAlg refuses none and HS*, and anything the issuer does not list.
func checkAlg(alg string, supported []string) error {
	if alg == "" || strings.EqualFold(alg, "none") {
		return tokenErr("alg none is refused")
	}
	if strings.HasPrefix(alg, "HS") {
		return tokenErr("secret-keyed alg %s is refused", alg)
	}
	if _, ok := algHash(alg); !ok {
		return tokenErr("alg %s is not supported", alg)
	}
	if len(supported) == 0 {
		supported = []string{"RS256"}
	}
	if !slices.Contains(supported, alg) {
		return tokenErr("alg %s is not in id_token_signing_alg_values_supported", alg)
	}
	return nil
}

// algHash is the hash of an asymmetric JWS alg; EdDSA signs the message
// itself (hash 0).
func algHash(alg string) (crypto.Hash, bool) {
	switch alg {
	case "RS256", "PS256", "ES256":
		return crypto.SHA256, true
	case "RS384", "PS384", "ES384":
		return crypto.SHA384, true
	case "RS512", "PS512", "ES512":
		return crypto.SHA512, true
	case "EdDSA":
		return 0, true
	}
	return 0, false
}

// keyFits reports whether k may verify alg: key type (and curve) match,
// and the JWK's own alg, when it has one, equals alg.
func keyFits(k JWK, alg string) bool {
	if k.Alg != "" && k.Alg != alg {
		return false
	}
	if k.Use != "" && k.Use != "sig" {
		return false
	}
	switch {
	case strings.HasPrefix(alg, "RS"), strings.HasPrefix(alg, "PS"):
		return k.Kty == "RSA"
	case alg == "ES256":
		return k.Kty == "EC" && k.Crv == "P-256"
	case alg == "ES384":
		return k.Kty == "EC" && k.Crv == "P-384"
	case alg == "ES512":
		return k.Kty == "EC" && k.Crv == "P-521"
	case alg == "EdDSA":
		return k.Kty == "OKP" && k.Crv == "Ed25519"
	}
	return false
}

// pickKey finds the key named by kid; without kid, the only key that fits.
func pickKey(keys JWKS, kid, alg string) (JWK, error) {
	var found []JWK
	for _, k := range keys.Keys {
		if kid != "" && k.Kid != kid {
			continue
		}
		found = append(found, k)
	}
	if len(found) == 0 {
		return JWK{}, tokenErr("no key with kid %q in the issuer's JWKS", kid)
	}
	var fit []JWK
	for _, k := range found {
		if keyFits(k, alg) {
			fit = append(fit, k)
		}
	}
	switch {
	case len(fit) == 0:
		return JWK{}, tokenErr("the key with kid %q does not fit alg %s", kid, alg)
	case len(fit) > 1 && kid == "":
		return JWK{}, tokenErr("token has no kid and several keys fit")
	}
	return fit[0], nil
}

func b64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func verifySig(alg string, k JWK, signed, sig []byte) error {
	h, _ := algHash(alg)
	var digest []byte
	switch h {
	case crypto.SHA256:
		d := sha256.Sum256(signed)
		digest = d[:]
	case crypto.SHA384:
		d := sha512.Sum384(signed)
		digest = d[:]
	case crypto.SHA512:
		d := sha512.Sum512(signed)
		digest = d[:]
	}
	switch k.Kty {
	case "RSA":
		pub, err := rsaKey(k)
		if err != nil {
			return err
		}
		if strings.HasPrefix(alg, "PS") {
			err = rsa.VerifyPSS(pub, h, digest, sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		} else {
			err = rsa.VerifyPKCS1v15(pub, h, digest, sig)
		}
		if err != nil {
			return tokenErr("bad signature")
		}
		return nil
	case "EC":
		pub, size, err := ecKey(k)
		if err != nil {
			return err
		}
		if len(sig) != 2*size {
			return tokenErr("bad signature length")
		}
		r := new(big.Int).SetBytes(sig[:size])
		s := new(big.Int).SetBytes(sig[size:])
		if !ecdsa.Verify(pub, digest, r, s) {
			return tokenErr("bad signature")
		}
		return nil
	case "OKP":
		x, err := b64(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			return tokenErr("bad Ed25519 key")
		}
		if !ed25519.Verify(ed25519.PublicKey(x), signed, sig) {
			return tokenErr("bad signature")
		}
		return nil
	}
	return tokenErr("unsupported key type %s", k.Kty)
}

func rsaKey(k JWK) (*rsa.PublicKey, error) {
	n, err := b64(k.N)
	if err != nil || len(n) == 0 {
		return nil, tokenErr("bad RSA key")
	}
	e, err := b64(k.E)
	if err != nil || len(e) == 0 || len(e) > 4 {
		return nil, tokenErr("bad RSA key")
	}
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	if pub.N.BitLen() < 2048 {
		return nil, tokenErr("RSA key shorter than 2048 bits")
	}
	return pub, nil
}

func ecKey(k JWK) (*ecdsa.PublicKey, int, error) {
	var c elliptic.Curve
	switch k.Crv {
	case "P-256":
		c = elliptic.P256()
	case "P-384":
		c = elliptic.P384()
	case "P-521":
		c = elliptic.P521()
	default:
		return nil, 0, tokenErr("unsupported curve %s", k.Crv)
	}
	size := (c.Params().BitSize + 7) / 8
	x, err1 := b64(k.X)
	y, err2 := b64(k.Y)
	if err1 != nil || err2 != nil {
		return nil, 0, tokenErr("bad EC key")
	}
	pub := &ecdsa.PublicKey{Curve: c, X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	if !c.IsOnCurve(pub.X, pub.Y) {
		return nil, 0, tokenErr("EC key is not on its curve")
	}
	return pub, size, nil
}

func checkClaims(payload []byte, req VerifyRequest) (IDClaims, error) {
	var raw map[string]any
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return IDClaims{}, tokenErr("payload is not a JSON object")
	}
	c := IDClaims{Raw: raw}
	c.Issuer, _ = raw["iss"].(string)
	c.Subject, _ = raw["sub"].(string)
	c.AZP, _ = raw["azp"].(string)
	c.Nonce, _ = raw["nonce"].(string)
	switch a := raw["aud"].(type) {
	case string:
		c.Audience = []string{a}
	case []any:
		for _, v := range a {
			s, ok := v.(string)
			if !ok {
				return IDClaims{}, tokenErr("aud holds a non-string")
			}
			c.Audience = append(c.Audience, s)
		}
	}
	if c.Issuer != req.Issuer {
		return IDClaims{}, tokenErr("iss %q is not the configured issuer", c.Issuer)
	}
	if c.Subject == "" {
		return IDClaims{}, tokenErr("sub is missing")
	}
	if !slices.Contains(c.Audience, req.ClientID) {
		return IDClaims{}, tokenErr("aud does not name this client")
	}
	if (len(c.Audience) > 1 || c.AZP != "") && c.AZP != req.ClientID {
		return IDClaims{}, tokenErr("azp is not this client")
	}
	exp, ok := numericDate(raw["exp"])
	if !ok {
		return IDClaims{}, tokenErr("exp is missing")
	}
	iat, ok := numericDate(raw["iat"])
	if !ok {
		return IDClaims{}, tokenErr("iat is missing")
	}
	c.Expiry, c.IssuedAt = exp, iat
	if !req.Now.Before(exp.Add(clockSkew)) {
		return IDClaims{}, tokenErr("token expired")
	}
	if iat.After(req.Now.Add(clockSkew)) {
		return IDClaims{}, tokenErr("iat is in the future")
	}
	if req.Nonce == "" || c.Nonce != req.Nonce {
		return IDClaims{}, tokenErr("nonce does not match the login attempt")
	}
	return c, nil
}

func numericDate(v any) (time.Time, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil {
		return time.Time{}, false
	}
	sec := int64(f)
	return time.Unix(sec, int64((f-float64(sec))*1e9)).UTC(), true
}
