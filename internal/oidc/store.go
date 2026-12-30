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
	// name, email and email_verified, when present, and the groups claim
	// (HUM_OIDC_GROUPS_CLAIM) or GroupsOmittedClaim.
	Claims map[string]any

	// AwaitingConfirm: a loopback login waiting for the person's click
	// (POST /auth/oidc/confirm); CodeHash is then the sha256 of the
	// confirmation token, and the row is never exchanged. ReturnTo is the
	// loopback URL the click sends the browser to.
	AwaitingConfirm bool
	ReturnTo        string
}

// GroupsOmittedClaim is the key Outcome.Claims holds (true) when the
// issuer left the groups claim out of the ID token and pointed elsewhere
// (_claim_names, OIDC Core 5.6.2: too many groups).
const GroupsOmittedClaim = "hum:groups_omitted"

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
	// CodeHash is the exchange code being redeemed: IssueLoginKey deletes
	// its outcome in the same transaction, so the code is used up only if
	// the key is issued. No such outcome (another exchange took it, or it
	// expired at Now): ExchangeExpired, nothing written. nil = no code.
	CodeHash []byte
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
	// CreateAttempt stores a, unless maxPending or more attempts are
	// unexpired at a.CreatedAt: then ErrTooManyPending and nothing is
	// stored. maxPending <= 0 = no cap.
	CreateAttempt(ctx context.Context, a Attempt, maxPending int) error
	// TakeAttempt removes and returns the attempt with this state hash;
	// ok = false when there is none. Expiry is the caller's check.
	TakeAttempt(ctx context.Context, stateHash []byte) (a Attempt, ok bool, err error)
	SaveOutcome(ctx context.Context, o Outcome) error
	// PeekOutcome returns the outcome under this code hash without
	// removing it; ok = false when there is none or it awaits
	// confirmation. Expiry is the caller's check.
	PeekOutcome(ctx context.Context, codeHash []byte) (o Outcome, ok bool, err error)
	// ConsumeOutcome removes the outcome under this code hash (a refused
	// exchange) and, in the same transaction, writes the denied entry
	// audit when it is not nil. ok = false when it was gone already
	// (another exchange took it); nothing is written then.
	ConsumeOutcome(ctx context.Context, codeHash []byte, audit *LoginAudit) (ok bool, err error)
	// ConfirmOutcome is the person's click on a loopback login: the outcome
	// awaiting confirmation under tokenHash, unexpired at now, is moved to
	// codeHash with expiresAt and stops waiting. It returns its return_to;
	// ok = false when there is no such outcome (unknown, used, expired).
	ConfirmOutcome(ctx context.Context, tokenHash, codeHash []byte, now, expiresAt time.Time) (returnTo string, ok bool, err error)
	// IssueLoginKey answers OIDC_SUBJECT_UNMAPPED (subject_mismatch,
	// needs_registration, registered_key_unusable, no_template,
	// missing_claim or email_unverified for email) as a *core.Error, and
	// OIDC_EXCHANGE_EXPIRED when req.CodeHash names no outcome, and writes
	// nothing then (the code stays as it was). Any other error also
	// leaves the code in place, so the same code may be tried again.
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

// ErrTooManyPending is CreateAttempt's answer when the cap on unfinished
// logins (HUM_OIDC_MAX_PENDING_LOGINS) is reached.
var ErrTooManyPending = errors.New("oidc: too many logins in flight")

// TemplateExistsError is the store's answer to registering a person key's
// OIDC identity when the principal already has a registered person key
// that is neither revoked nor expired: one login template per person.
type TemplateExistsError struct{ KeyID string }

func (e *TemplateExistsError) Error() string {
	return "oidc: the principal already has a login template key " + e.KeyID
}

// RegisterAction is the audit action of registering a person key's OIDC
// identity (POST /keys with oidc): written with the registration, in its
// transaction, beside core's key.issue entry for the key.
const RegisterAction = "auth.oidc_register"

// RegisterRequest is POST /keys with oidc at the store
// (LockedRegisterKeyOIDC): register (Issuer, Subject) on the person key of
// Principal that issue makes. Caller and IdemKey go into the
// RegisterAction entry.
type RegisterRequest struct {
	Principal, Issuer, Subject string
	Caller                     core.Caller
	IdemKey                    string
	Now                        time.Time
}

// UnbindAction is the audit action of DELETE /auth/oidc/bindings/{principal}.
const UnbindAction = "auth.oidc_unbind"

// UnbindRequest removes a principal's subject binding (DELETE
// /auth/oidc/bindings/{principal}).
type UnbindRequest struct {
	Principal string
	Caller    core.Caller
	Reason    string
	Now       time.Time
	Idem      *core.Idempotency
}

// Unbound is what an unbind removed: the binding, the person keys whose
// registered OIDC identity was cleared, and how many keys were revoked
// (the binding's login keys and every key below them).
type Unbound struct {
	Principal, Issuer, Subject string
	BoundAt                    time.Time
	Unregistered               []string
	Revoked                    int
}

// ExchangeExpired is 400 OIDC_EXCHANGE_EXPIRED.
func ExchangeExpired() *core.Error { return exchangeExpired() }
