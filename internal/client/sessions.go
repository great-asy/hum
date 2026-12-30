package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Activity and agent sessions (v0.3, D51): GET /activity, GET /sessions,
// GET /sessions/{id} and GET /sessions/{id}/timeline.

// ActivityQuery holds the query of GET /activity. Empty fields do not
// filter.
type ActivityQuery struct {
	Repo       string
	Prefix     string
	Types      []string // EventType values
	Principal  string   // actor.principal or actor.on_behalf
	Session    string
	ActorKinds []string // human, agent, service, import
	DraftID    string
	After      int64 // only items with a greater id (refresh)
	Cursor     string
	Limit      int // 0: server default (100)
}

// ActivityItem is an event (same envelope as GET /events) plus its first
// repo and a display title, both nil when there is none.
type ActivityItem struct {
	Event
	Repo  *string `json:"repo"`
	Title *string `json:"title"`
}

// ActivityList is the body of GET /activity, newest first.
type ActivityList struct {
	Items      []ActivityItem `json:"items"`
	NextCursor *string        `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// SessionCounts are a session's totals, not filtered by what the key may
// read.
type SessionCounts struct {
	Drafts    int `json:"drafts"`
	Revisions int `json:"revisions"`
	Merges    int `json:"merges"`
	Conflicts int `json:"conflicts"`
	Comments  int `json:"comments"`
	Denied    int `json:"denied"`
}

// AgentSession is one agent session: every key with the same
// agent_session. Drafts and Merges are nil in lists.
type AgentSession struct {
	SessionID   string        `json:"session_id"`
	Principal   string        `json:"principal"`
	OnBehalfOf  *string       `json:"on_behalf_of"`
	Runtime     *string       `json:"runtime"`
	Model       *string       `json:"model"`
	Ticket      *string       `json:"ticket"`
	State       string        `json:"state"` // active | ended
	Keys        []Key         `json:"keys"`
	Counts      SessionCounts `json:"counts"`
	Drafts      []string      `json:"drafts,omitempty"`
	Merges      []string      `json:"merges,omitempty"`
	FirstSeenAt string        `json:"first_seen_at"`
	LastUsedAt  *string       `json:"last_used_at"`
	ExpiresAt   *string       `json:"expires_at"`

	Raw json.RawMessage `json:"-"`
}

// SessionQuery holds the query of GET /sessions.
type SessionQuery struct {
	Principal string
	Runtime   string
	Model     string
	State     string // active | ended | "" for both
	Cursor    string
	Limit     int
}

// AgentSessionList is the body of GET /sessions, last used first.
type AgentSessionList struct {
	Sessions   []AgentSession `json:"sessions"`
	NextCursor *string        `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// SessionTimelineEntry is one audit entry of a session, without hashes;
// Detail only for admin keys.
type SessionTimelineEntry struct {
	AuditID   int64           `json:"audit_id"`
	At        string          `json:"at"`
	KeyID     *string         `json:"key_id"`
	Action    string          `json:"action"`
	Target    string          `json:"target"`
	Result    string          `json:"result"` // ok | denied | unchanged
	ErrorCode *string         `json:"error_code"`
	IdemKey   *string         `json:"idem_key"`
	Detail    json.RawMessage `json:"detail"`
}

// TimelineQuery holds the query of GET /sessions/{id}/timeline.
type TimelineQuery struct {
	Action string
	Cursor string
	Limit  int
}

// SessionTimeline is the body of GET /sessions/{id}/timeline, newest first.
type SessionTimeline struct {
	SessionID  string                 `json:"session_id"`
	Entries    []SessionTimelineEntry `json:"entries"`
	NextCursor *string                `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

func pageQuery(q url.Values, cursor string, limit int) {
	setIf(q, "cursor", cursor)
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
}

// ListActivity reads the activity feed, newest first: GET /activity. Pass
// NextCursor as Cursor for older items, or the newest id seen as After to
// refresh.
func (c *Client) ListActivity(ctx context.Context, r ActivityQuery) (*ActivityList, error) {
	q := url.Values{}
	setIf(q, "repo", r.Repo)
	setIf(q, "prefix", r.Prefix)
	setIf(q, "types", strings.Join(r.Types, ","))
	setIf(q, "principal", r.Principal)
	setIf(q, "session", r.Session)
	setIf(q, "actor_kind", strings.Join(r.ActorKinds, ","))
	setIf(q, "draft_id", r.DraftID)
	if r.After > 0 {
		q.Set("after", strconv.FormatInt(r.After, 10))
	}
	pageQuery(q, r.Cursor, r.Limit)
	var out ActivityList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/activity", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ListSessions lists the agent sessions the key may see: GET /sessions.
func (c *Client) ListSessions(ctx context.Context, r SessionQuery) (*AgentSessionList, error) {
	q := url.Values{}
	setIf(q, "principal", r.Principal)
	setIf(q, "runtime", r.Runtime)
	setIf(q, "model", r.Model)
	setIf(q, "state", r.State)
	pageQuery(q, r.Cursor, r.Limit)
	var out AgentSessionList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/sessions", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// GetSession reads one session: GET /sessions/{id}. principal picks one
// for an id that keys of several principals shared before v0.3; "" for
// the usual case.
func (c *Client) GetSession(ctx context.Context, sessionID, principal string) (*AgentSession, error) {
	q := url.Values{}
	setIf(q, "principal", principal)
	var out AgentSession
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/sessions/" + url.PathEscape(sessionID), query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// SessionTimeline reads a session's audit entries, newest first: GET
// /sessions/{id}/timeline.
func (c *Client) SessionTimeline(ctx context.Context, sessionID string, r TimelineQuery) (*SessionTimeline, error) {
	q := url.Values{}
	setIf(q, "action", r.Action)
	pageQuery(q, r.Cursor, r.Limit)
	var out SessionTimeline
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/sessions/" + url.PathEscape(sessionID) + "/timeline", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}
