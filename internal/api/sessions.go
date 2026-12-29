package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Activity and agent sessions (v0.3, D51): GET /activity, GET /sessions,
// GET /sessions/{session_id} and its timeline. Who sees which session, and
// which drafts, merges, keys and timeline entries, is core's
// (core.Sessions); the activity feed is filtered like GET /events by the
// Activity implementation. Both are optional: without them the routes
// answer 503 UNAVAILABLE.

// sessionsOf is Core's session surface, nil when core has none.
func sessionsOf(c Core) core.Sessions {
	s, _ := c.(core.Sessions)
	return s
}

// activityOf picks the Activity implementation: Config.Activity, else
// Config.Events when it serves the feed too (store.EventsAPI).
func activityOf(cfg Config) Activity {
	if cfg.Activity != nil {
		return cfg.Activity
	}
	a, _ := cfg.Events.(Activity)
	return a
}

// draftIDRE is the DraftId schema of api/openapi.yaml.
var draftIDRE = regexp.MustCompile(`^d_[0-9A-HJKMNP-TV-Z]{26}$`)

// principalRE is the Principal schema of api/openapi.yaml.
var principalRE = regexp.MustCompile(`^(user|app):[A-Za-z0-9._@-]+$`)

// principalParam reads the principal query parameter: "" when absent,
// INVALID_ARGUMENT when it is not a Principal.
func principalParam(q url.Values) (string, error) {
	p := q.Get("principal")
	if p != "" && !principalRE.MatchString(p) {
		return "", badArg("principal must be user:<name> or app:<name> (letters, digits and ._@- characters)")
	}
	return p, nil
}

// actorKinds are the ActorKind values of api/openapi.yaml.
var actorKinds = []string{"human", "agent", "service", "import"}

func (rc *reqCtx) listActivity() (int, any, error) {
	if rc.s.activity == nil {
		return 0, nil, featureOff("activity")
	}
	q := rc.r.URL.Query()
	in := ActivityQuery{Repo: q.Get("repo"), Prefix: q.Get("prefix"),
		Session: q.Get("session"), DraftID: q.Get("draft_id"), Cursor: q.Get("cursor")}
	var err error
	if in.Principal, err = principalParam(q); err != nil {
		return 0, nil, err
	}
	if in.Repo != "" {
		if err := validRepoName("repo", in.Repo); err != nil {
			return 0, nil, err
		}
	}
	if err := prefixParam("prefix", in.Prefix); err != nil {
		return 0, nil, err
	}
	if raw := q.Get("types"); raw != "" {
		if in.Types, err = parseEventTypes("types", strings.Split(raw, ",")); err != nil {
			return 0, nil, err
		}
	}
	if in.Session != "" && !core.ValidSessionID(in.Session) {
		return 0, nil, badArg("session must be 1 to 200 letters, digits and ._:- characters")
	}
	if raw := q.Get("actor_kind"); raw != "" {
		for _, k := range strings.Split(raw, ",") {
			if !containsStr(actorKinds, k) {
				return 0, nil, badArg("actor_kind: " + k + " is not one of human, agent, service, import")
			}
			in.ActorKinds = append(in.ActorKinds, k)
		}
	}
	if in.DraftID != "" && !draftIDRE.MatchString(in.DraftID) {
		return 0, nil, badArg("draft_id must be a draft id (d_ + 26 characters)")
	}
	if in.After, err = int64Param(q, "after", 0, 0); err != nil {
		return 0, nil, err
	}
	if in.Limit, err = intParam(q, "limit", core.DefaultPageLimit, 1, core.MaxPageLimit); err != nil {
		return 0, nil, err
	}
	page, err := rc.s.activity.ListActivity(rc.r.Context(), rc.caller, in)
	if err != nil {
		return 0, nil, err
	}
	out := wireActivityList{Items: make([]wireActivityItem, 0, len(page.Items)), NextCursor: strPtr(page.NextCursor)}
	for _, it := range page.Items {
		out.Items = append(out.Items, wireActivityItem{
			wireEvent: wireEvent{ID: it.ID, Type: string(it.Type), Schema: it.Schema, At: timeStr(it.At),
				Actor: rawOr(it.Actor, "{}"), Data: rawOr(it.Data, "{}")},
			Repo: strPtr(it.Repo), Title: strPtr(it.Title)})
	}
	return http.StatusOK, out, nil
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// wireActivityItem is openapi ActivityItem: the Event envelope plus repo
// and title, both always present (null when there is none).
type wireActivityItem struct {
	wireEvent
	Repo  *string `json:"repo"`
	Title *string `json:"title"`
}

type wireActivityList struct {
	Items      []wireActivityItem `json:"items"`
	NextCursor *string            `json:"next_cursor"`
}

func parseSessionState(s string) (core.SessionState, error) {
	switch s {
	case "active":
		return core.SessionActive, nil
	case "ended":
		return core.SessionEnded, nil
	}
	return 0, badArg("state " + s + " is not a session state (active, ended)")
}

func sessionStateStr(s core.SessionState) string {
	if s == core.SessionActive {
		return "active"
	}
	return "ended"
}

func (rc *reqCtx) listSessions() (int, any, error) {
	if rc.s.sessions == nil {
		return 0, nil, featureOff("sessions")
	}
	q := rc.r.URL.Query()
	in := core.ListSessionsRequest{Runtime: q.Get("runtime"), Model: q.Get("model")}
	var err error
	if in.Principal, err = principalParam(q); err != nil {
		return 0, nil, err
	}
	if raw := q.Get("state"); raw != "" {
		st, err := parseSessionState(raw)
		if err != nil {
			return 0, nil, err
		}
		in.State = st
	}
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	in.Page = page
	res, err := rc.s.sessions.ListSessions(rc.r.Context(), rc.caller, in)
	if err != nil {
		return 0, nil, err
	}
	out := wireSessionList{Sessions: make([]wireSession, 0, len(res.Sessions)), NextCursor: strPtr(res.NextCursor)}
	for _, s := range res.Sessions {
		out.Sessions = append(out.Sessions, toSession(s, false))
	}
	return http.StatusOK, out, nil
}

// sessionPathID reads {session_id}. An id outside the SessionId pattern
// cannot be read back (keys issued before v0.3, D51): NOT_FOUND.
func (rc *reqCtx) sessionPathID() (string, error) {
	id := rc.r.PathValue("session_id")
	if !core.ValidSessionID(id) {
		return "", &core.Error{Code: apierr.NotFound, Message: "no session " + id}
	}
	return id, nil
}

func (rc *reqCtx) getSession() (int, any, error) {
	if rc.s.sessions == nil {
		return 0, nil, featureOff("sessions")
	}
	id, err := rc.sessionPathID()
	if err != nil {
		return 0, nil, err
	}
	principal, err := principalParam(rc.r.URL.Query())
	if err != nil {
		return 0, nil, err
	}
	s, err := rc.s.sessions.GetSession(rc.r.Context(), rc.caller, id, principal)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toSession(s, true), nil
}

func (rc *reqCtx) getSessionTimeline() (int, any, error) {
	if rc.s.sessions == nil {
		return 0, nil, featureOff("sessions")
	}
	id, err := rc.sessionPathID()
	if err != nil {
		return 0, nil, err
	}
	q := rc.r.URL.Query()
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	// api/openapi.yaml has no principal parameter here, so an id shared by
	// several principals the caller may see is INVALID_ARGUMENT (core).
	res, err := rc.s.sessions.SessionTimeline(rc.r.Context(), rc.caller,
		core.SessionTimelineRequest{SessionID: id, Action: q.Get("action"), Page: page})
	if err != nil {
		return 0, nil, err
	}
	out := wireSessionTimeline{SessionID: res.SessionID, Entries: make([]wireTimelineEntry, 0, len(res.Entries)),
		NextCursor: strPtr(res.NextCursor)}
	for _, e := range res.Entries {
		w := wireTimelineEntry{AuditID: e.AuditID, At: auditTime(e.At), KeyID: strPtr(e.KeyID), Action: e.Action,
			Target: e.Target, Result: auditResultStr(e.Result), ErrorCode: strPtr(e.ErrorCode), IdemKey: strPtr(e.IdemKey)}
		if e.Detail != nil {
			b, err := json.Marshal(e.Detail)
			if err != nil {
				return 0, nil, err
			}
			w.Detail = b
		}
		out.Entries = append(out.Entries, w)
	}
	return http.StatusOK, out, nil
}

type wireSessionCounts struct {
	Drafts    int `json:"drafts"`
	Revisions int `json:"revisions"`
	Merges    int `json:"merges"`
	Conflicts int `json:"conflicts"`
	Comments  int `json:"comments"`
	Denied    int `json:"denied"`
}

// wireSession is openapi AgentSession. Drafts and Merges are omitted in
// lists and always present (maybe empty) for one session.
type wireSession struct {
	SessionID   string            `json:"session_id"`
	Principal   string            `json:"principal"`
	OnBehalfOf  *string           `json:"on_behalf_of"`
	Runtime     *string           `json:"runtime"`
	Model       *string           `json:"model"`
	Ticket      *string           `json:"ticket"`
	State       string            `json:"state"`
	Keys        []wireKey         `json:"keys"`
	Counts      wireSessionCounts `json:"counts"`
	Drafts      *[]string         `json:"drafts,omitempty"`
	Merges      *[]string         `json:"merges,omitempty"`
	FirstSeenAt string            `json:"first_seen_at"`
	LastUsedAt  *string           `json:"last_used_at"`
	ExpiresAt   *string           `json:"expires_at"`
}

func toSession(s core.AgentSession, full bool) wireSession {
	w := wireSession{SessionID: s.SessionID, Principal: s.Principal, OnBehalfOf: strPtr(s.OnBehalfOf),
		Runtime: strPtr(s.Runtime), Model: strPtr(s.Model), Ticket: strPtr(s.Ticket), State: sessionStateStr(s.State),
		Keys: make([]wireKey, 0, len(s.Keys)), FirstSeenAt: timeStr(s.FirstSeenAt), LastUsedAt: timePtr(s.LastUsedAt),
		ExpiresAt: timePtr(s.ExpiresAt),
		Counts: wireSessionCounts{Drafts: s.Counts.Drafts, Revisions: s.Counts.Revisions, Merges: s.Counts.Merges,
			Conflicts: s.Counts.Conflicts, Comments: s.Counts.Comments, Denied: s.Counts.Denied}}
	for _, k := range s.Keys {
		w.Keys = append(w.Keys, toKey(k))
	}
	if full {
		drafts, merges := nonNil(s.Drafts), nonNil(s.Merges)
		w.Drafts, w.Merges = &drafts, &merges
	}
	return w
}

type wireSessionList struct {
	Sessions   []wireSession `json:"sessions"`
	NextCursor *string       `json:"next_cursor"`
}

// wireTimelineEntry is openapi SessionTimelineEntry: no hashes, detail
// only for admin keys (null otherwise).
type wireTimelineEntry struct {
	AuditID   int64           `json:"audit_id"`
	At        string          `json:"at"`
	KeyID     *string         `json:"key_id"`
	Action    string          `json:"action"`
	Target    string          `json:"target"`
	Result    string          `json:"result"`
	ErrorCode *string         `json:"error_code"`
	IdemKey   *string         `json:"idem_key"`
	Detail    json.RawMessage `json:"detail"`
}

type wireSessionTimeline struct {
	SessionID  string              `json:"session_id"`
	Entries    []wireTimelineEntry `json:"entries"`
	NextCursor *string             `json:"next_cursor"`
}
