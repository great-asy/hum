package core

import (
	"context"
	"regexp"
	"time"
)

// Sessions serves agent sessions as a resource (v0.3, DECISIONS D51): a
// session is every key carrying the same agent_session, one per (principal,
// agent_session) when keys issued before v0.3 share an id across
// principals.
//
// Visibility, the same for all three calls: a caller with OpAdmin sees every
// session; a caller on the issuer chain of one of the session's keys (as
// GetKey) sees it; otherwise a key without agent_session (a person's or a
// service's) sees the sessions of its own principal, and a key with an
// agent_session sees only (its principal, its agent_session). A session the
// caller may not see is left out of lists and is NOT_FOUND by id, as is an
// id outside SessionIDPattern.
//
// pgcore implements it; the HTTP layer takes it from its core with a type
// assertion and answers 503 UNAVAILABLE without it (like Purger).
type Sessions interface {
	// ListSessions lists the sessions the caller may see, last used first
	// (GET /sessions). Drafts and Merges are not filled in lists.
	ListSessions(ctx context.Context, c Caller, req ListSessionsRequest) (SessionPage, error)

	// GetSession returns one session (GET /sessions/{id}). Keys lists only
	// the keys the caller may see as GetKey; Drafts and Merges only what the
	// caller may read now (at most MaxSessionItems each); Counts cover the
	// whole session. When the caller may see the id under more than one
	// principal and principal is "", it is INVALID_ARGUMENT naming them;
	// with principal set, only that one is considered.
	GetSession(ctx context.Context, c Caller, sessionID, principal string) (AgentSession, error)

	// SessionTimeline pages the session's audit entries, newest first
	// (GET /sessions/{id}/timeline): accepted and denied. Without OpAdmin,
	// entries whose target the caller may not read now are left out,
	// Detail is nil, and KeyID is "" (null) for a key the caller may not
	// see by the rule of GetKey. Hashes are never filled. Shared ids as
	// GetSession.
	SessionTimeline(ctx context.Context, c Caller, req SessionTimelineRequest) (SessionTimelinePage, error)
}

// SessionIDPattern is SessionId of api/openapi.yaml (D51): the same rule
// as IssueKeyRequest.agent_session, so every id issued from v0.3 can be read
// back by GET /sessions/{id}.
var SessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,200}$`)

// ValidSessionID reports whether id matches SessionIDPattern.
func ValidSessionID(id string) bool { return SessionIDPattern.MatchString(id) }

// MaxSessionItems caps AgentSession.Drafts and AgentSession.Merges (openapi:
// at most 100).
const MaxSessionItems = 100

// SessionState is openapi SessionState.
type SessionState int16

const (
	// SessionActive: some key of the session is neither revoked nor expired.
	SessionActive SessionState = 1
	SessionEnded  SessionState = 2
)

type ListSessionsRequest struct {
	Principal string
	Runtime   string // a key of the session has this agent_runtime
	Model     string // a key of the session has this agent_model
	State     SessionState
	Page      Page
}

// AgentSession is openapi AgentSession. Runtime, Model and Ticket are the
// newest key's. OnBehalfOf is "" until keys carry it (act_for, reserved).
type AgentSession struct {
	SessionID   string
	Principal   string
	OnBehalfOf  string
	Runtime     string
	Model       string
	Ticket      string
	State       SessionState
	Keys        []KeyInfo // newest first, only keys the caller may see
	Counts      SessionCounts
	Drafts      []string // draft ids, newest first; nil in lists
	Merges      []string // "main@1840", newest first; nil in lists
	FirstSeenAt time.Time
	LastUsedAt  *time.Time
	ExpiresAt   *time.Time // latest expiry among its keys
}

// SessionCounts are for the whole session, not filtered by what the caller
// may read.
type SessionCounts struct {
	Drafts    int // drafts opened (kind draft, not POST /commit's)
	Revisions int // draft revisions written: changes, rebase, resolve
	Merges    int // changesets it produced on any line, imports left out
	Conflicts int // draft.conflict events on its drafts the event log still has
	Comments  int // threads started plus comments added (audit)
	Denied    int // audit entries with result denied
}

type SessionPage struct {
	Sessions   []AgentSession
	NextCursor string
}

type SessionTimelineRequest struct {
	SessionID string
	// Principal picks one principal for an id shared before v0.3 (see
	// GetSession). GET /sessions/{id}/timeline has no such parameter in
	// api/openapi.yaml yet, so the HTTP layer leaves it "".
	Principal string
	Action    string
	Page      Page
}

// SessionTimelineEntry is openapi SessionTimelineEntry: an AuditEntry
// without hashes.
type SessionTimelineEntry struct {
	AuditID   int64
	At        time.Time
	KeyID     string // "" when the caller may not see the key (GetKey)
	Action    string
	Target    string
	Result    AuditResult
	ErrorCode string
	IdemKey   string
	Detail    map[string]any // nil without OpAdmin
}

type SessionTimelinePage struct {
	SessionID  string
	Entries    []SessionTimelineEntry
	NextCursor string
}
