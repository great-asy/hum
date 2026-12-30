package oidc

import (
	"context"
	"errors"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Attempt is one login between GET /auth/oidc/start and the callback,
// kept only server-side for LoginTTL. StateHash and CookieHash are sha256
// of the random state and cookie values; the code verifier and nonce are
// kept as they are, since the token call and the ID token check need them.
type Attempt struct {
	StateHash         []byte
	CookieHash        []byte
	Nonce             string
	CodeVerifier      string
	RedirectURI       string
	ReturnTo          string
	ExchangeChallenge string
	CreatedAt         time.Time
	ExpiresAt         time.Time
}

// Outcome is what the callback stores under a one-time exchange code
// (sha256 in CodeHash) for ExchangeTTL: a failure (FailReason set) or the
// checked identity with the claims a key needs.
type Outcome struct {
	CodeHash          []byte
	ExchangeChallenge string
	Client            string // web or cli
	CreatedAt         time.Time
	ExpiresAt         time.Time

	FailReason    string // provider_error, token_invalid, provider_unreachable; "" = success
	ProviderError string

	Issuer  string
	Subject string
	// Claims are the ID token claims kept for the exchange: the name claim,
	// name, email and email_verified, when present.
	Claims map[string]any
}

// LoginKeyRequest asks the store to issue the key of a successful login
// (openapi oidcExchange): check the subject binding, pick the template,
// insert the key and its audit entry, and store the reply under Idem, in
// one transaction.
type LoginKeyRequest struct {
	Issuer, Subject, Principal string
	// Name, Email and EmailVerified are the claims a deployment template
	// takes author_name and author_email from.
	Name          string
	Email         string
	EmailVerified bool
	Client        string
	Templates     []Template
	KeyTTL        time.Duration
	// DefaultMaxLevel is max_level of a deployment template without one.
	DefaultMaxLevel core.Level
	KeyID, Secret   string
	Now             time.Time
	Idem            *core.Idempotency
}

// IssuedLogin is the key of a login and the identity it was issued for.
type IssuedLogin struct {
	core.IssuedKey
	Issuer, Subject string
}

// LoginAudit is one auth.oidc_login entry of a refused login.
type LoginAudit struct {
	At        time.Time
	Principal string // the mapped principal, or app:oidc
	ErrorCode string
	Issuer    string
	Subject   string
	Client    string
	IdemKey   string
}

// KeyOrigin is how a key came to exist (openapi Key.source, Key.oidc).
type KeyOrigin struct {
	Source  string // bootstrap, issued or oidc
	Issuer  string // "" = no OIDC identity
	Subject string
}

// Store keeps the login state and issues login keys. internal/store
// implements it on PostgreSQL (migration 0014).
type Store interface {
	CreateAttempt(ctx context.Context, a Attempt) error
	// TakeAttempt removes and returns the attempt with this state hash;
	// ok = false when there is none. Expiry is the caller's check.
	TakeAttempt(ctx context.Context, stateHash []byte) (a Attempt, ok bool, err error)
	SaveOutcome(ctx context.Context, o Outcome) error
	// TakeOutcome removes and returns the outcome under this code hash,
	// so a code works once whatever happens next.
	TakeOutcome(ctx context.Context, codeHash []byte) (o Outcome, ok bool, err error)
	// IssueLoginKey answers OIDC_SUBJECT_UNMAPPED (subject_mismatch,
	// no_template, missing_claim or email_unverified for email) as a
	// *core.Error and writes nothing then.
	// The reply stored under req.Idem is req.Idem.Encode of the returned
	// IssuedLogin.
	IssueLoginKey(ctx context.Context, req LoginKeyRequest) (IssuedLogin, error)
	AuditLogin(ctx context.Context, a LoginAudit) error
	// ExpireOutcomes removes the outcomes expired at now and, in the same
	// transaction, writes the denied entry audit(o) of each one without a
	// FailReason (a failed callback was audited when it happened). It
	// returns how many it audited.
	ExpireOutcomes(ctx context.Context, now time.Time, audit func(Outcome) LoginAudit) (int, error)
}

// SystemPrincipal is the audit principal of a login refused before a
// principal is known, and issued_by of keys from a deployment template.
const SystemPrincipal = "app:oidc"

// AuditAction is the audit action of every login (openapi oidcExchange).
const AuditAction = "auth.oidc_login"

// LoginFailedDetails is openapi OidcLoginFailedDetails.
type LoginFailedDetails struct {
	Reason        string  `json:"reason"`
	ProviderError *string `json:"provider_error"`
}

// SubjectUnmappedDetails is openapi OidcSubjectUnmappedDetails.
type SubjectUnmappedDetails struct {
	Reason    string  `json:"reason"`
	Claim     *string `json:"claim"`
	Principal *string `json:"principal"`
}

// ErrBindingTaken is the store's answer to registering a person key's OIDC
// identity (POST /keys with oidc) when the principal is bound to another
// (issuer, sub) or the (issuer, sub) to another principal.
var ErrBindingTaken = errors.New("oidc: the principal or the OIDC subject is bound to something else")
