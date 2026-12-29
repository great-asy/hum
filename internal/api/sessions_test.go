package api

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// fakeSessionsCore is fakeCore plus core.Sessions.
type fakeSessionsCore struct {
	*fakeCore
	list     func(core.Caller, core.ListSessionsRequest) (core.SessionPage, error)
	get      func(core.Caller, string, string) (core.AgentSession, error)
	timeline func(core.Caller, core.SessionTimelineRequest) (core.SessionTimelinePage, error)
}

var _ core.Sessions = (*fakeSessionsCore)(nil)

func (f *fakeSessionsCore) ListSessions(_ context.Context, c core.Caller, req core.ListSessionsRequest) (core.SessionPage, error) {
	f.record("ListSessions", nil)
	return f.list(c, req)
}

func (f *fakeSessionsCore) GetSession(_ context.Context, c core.Caller, id, principal string) (core.AgentSession, error) {
	f.record("GetSession", nil)
	return f.get(c, id, principal)
}

func (f *fakeSessionsCore) SessionTimeline(_ context.Context, c core.Caller, req core.SessionTimelineRequest) (core.SessionTimelinePage, error) {
	f.record("SessionTimeline", nil)
	return f.timeline(c, req)
}

// fakeActivity implements Activity only.
type fakeActivity struct {
	*fakeCore
	list func(core.Caller, ActivityQuery) (ActivityPage, error)
}

func (f *fakeActivity) ListActivity(_ context.Context, c core.Caller, q ActivityQuery) (ActivityPage, error) {
	f.record("ListActivity", nil)
	return f.list(c, q)
}

func newSessionsHarness(t *testing.T) (*harness, *fakeSessionsCore, *fakeActivity) {
	h := newHarness(t)
	sc := &fakeSessionsCore{fakeCore: h.core}
	fa := &fakeActivity{fakeCore: h.core}
	h.srv = New(Config{Core: sc, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet, Activity: fa})
	return h, sc, fa
}

func testSession() core.AgentSession {
	exp := t0.Add(time.Hour)
	return core.AgentSession{SessionID: "s_9f2c", Principal: "user:carol", Runtime: "claude-code", State: core.SessionActive,
		Keys:   []core.KeyInfo{{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B3E", Kind: core.KeySession, Principal: "user:carol", AgentSession: "s_9f2c", CreatedAt: t0}},
		Counts: core.SessionCounts{Drafts: 2, Revisions: 5, Merges: 1, Conflicts: 1, Comments: 0, Denied: 3},
		Drafts: []string{"d_01JFR2K9Q8AB3CD4EF5GH6JK7M"}, Merges: []string{"main@1840"},
		FirstSeenAt: t0, LastUsedAt: &t0, ExpiresAt: &exp}
}

func TestSessionsRoutes(t *testing.T) {
	h, sc, _ := newSessionsHarness(t)
	sc.list = func(c core.Caller, req core.ListSessionsRequest) (core.SessionPage, error) {
		if req.Principal != "user:carol" || req.Runtime != "claude-code" || req.Model != "m" || req.State != core.SessionEnded ||
			req.Page.Limit != 5 || req.Page.Cursor != "c1" {
			t.Errorf("list request %+v", req)
		}
		s := testSession()
		s.Drafts, s.Merges = nil, nil
		return core.SessionPage{Sessions: []core.AgentSession{s}, NextCursor: "c2"}, nil
	}
	r := h.do("GET", "/api/v1/sessions?principal=user:carol&runtime=claude-code&model=m&state=ended&limit=5&cursor=c1", secretWriter, "", nil)
	m := r.json(t)
	if r.status != 200 || m["next_cursor"] != "c2" {
		t.Fatalf("list %d %s", r.status, r.body)
	}
	s := m["sessions"].([]any)[0].(map[string]any)
	if s["session_id"] != "s_9f2c" || s["state"] != "active" || s["model"] != nil || s["on_behalf_of"] != nil ||
		s["counts"].(map[string]any)["denied"] != float64(3) || len(s["keys"].([]any)) != 1 {
		t.Fatalf("listed %s", r.body)
	}
	if _, ok := s["drafts"]; ok {
		t.Fatalf("drafts in a list: %s", r.body)
	}
	if _, ok := s["merges"]; ok {
		t.Fatalf("merges in a list: %s", r.body)
	}

	// Parameter errors: 400 before core.
	before := h.core.count("ListSessions")
	for _, q := range []string{"state=open", "limit=0", "limit=1001", "principal=alice", "principal=user:a/b", "principal=app:"} {
		if r := h.do("GET", "/api/v1/sessions?"+q, secretWriter, "", nil); r.status != 400 {
			t.Errorf("%s: %d %s", q, r.status, r.body)
		}
	}
	if h.core.count("ListSessions") != before {
		t.Fatal("core called on a bad request")
	}
	// No read op: 403 before core.
	if r := h.do("GET", "/api/v1/sessions", secretNoRead, "", nil); r.status != 403 {
		t.Fatalf("no read: %d %s", r.status, r.body)
	}

	// One session.
	sc.get = func(c core.Caller, id, principal string) (core.AgentSession, error) {
		if id == "s_9f2c" && principal == "" {
			return testSession(), nil
		}
		if principal == "" {
			return core.AgentSession{}, &core.Error{Code: apierr.InvalidArgument, Message: "pass principal"}
		}
		return core.AgentSession{}, &core.Error{Code: apierr.NotFound, Message: "no session " + id}
	}
	r = h.do("GET", "/api/v1/sessions/s_9f2c", secretWriter, "", nil)
	m = r.json(t)
	if r.status != 200 || m["drafts"].([]any)[0] != "d_01JFR2K9Q8AB3CD4EF5GH6JK7M" || m["merges"].([]any)[0] != "main@1840" ||
		m["expires_at"] != "2026-12-19T11:00:00Z" || m["last_used_at"] != "2026-12-19T10:00:00Z" {
		t.Fatalf("get %d %s", r.status, r.body)
	}
	if r := h.do("GET", "/api/v1/sessions/s_shared", secretAdmin, "", nil); r.status != 400 {
		t.Fatalf("shared without principal: %d %s", r.status, r.body)
	}
	if r := h.do("GET", "/api/v1/sessions/s_shared?principal=user:x", secretAdmin, "", nil); r.status != 404 {
		t.Fatalf("unknown: %d %s", r.status, r.body)
	}
	// An id outside the pattern is 404 without asking core.
	before = h.core.count("GetSession")
	if r := h.do("GET", "/api/v1/sessions/bad%20id", secretAdmin, "", nil); r.status != 404 {
		t.Fatalf("bad id: %d %s", r.status, r.body)
	}
	if h.core.count("GetSession") != before {
		t.Fatal("core called for an id outside the pattern")
	}
	// A principal outside the Principal pattern is 400 without asking core.
	for _, p := range []string{"bob", "user:", "user:a%20b", "group:x"} {
		if r := h.do("GET", "/api/v1/sessions/s_shared?principal="+p, secretAdmin, "", nil); r.status != 400 ||
			!strings.Contains(string(r.body), "INVALID_ARGUMENT") {
			t.Fatalf("principal %s: %d %s", p, r.status, r.body)
		}
	}
	if h.core.count("GetSession") != before {
		t.Fatal("core called for a principal outside the pattern")
	}
	// An empty draft and merge list is [] for one session, not left out.
	sc.get = func(core.Caller, string, string) (core.AgentSession, error) {
		s := testSession()
		s.Drafts, s.Merges = nil, nil
		return s, nil
	}
	m = h.do("GET", "/api/v1/sessions/s_9f2c", secretWriter, "", nil).json(t)
	if d, ok := m["drafts"].([]any); !ok || len(d) != 0 {
		t.Fatalf("drafts %v", m["drafts"])
	}

	// Timeline.
	sc.timeline = func(c core.Caller, req core.SessionTimelineRequest) (core.SessionTimelinePage, error) {
		if req.SessionID != "s_9f2c" || req.Action != "draft.merge" || req.Page.Limit != 2 || req.Principal != "" {
			t.Errorf("timeline request %+v", req)
		}
		return core.SessionTimelinePage{SessionID: "s_9f2c", NextCursor: "17", Entries: []core.SessionTimelineEntry{
			{AuditID: 18, At: t0, KeyID: "k_1", Action: "draft.merge", Target: "draft/d_1", Result: core.AuditOK,
				Detail: map[string]any{"seq": 3}},
			{AuditID: 17, At: t0, Action: "draft.merge", Target: "draft/d_2", Result: core.AuditDenied, ErrorCode: "MERGE_CONFLICT"},
		}}, nil
	}
	r = h.do("GET", "/api/v1/sessions/s_9f2c/timeline?action=draft.merge&limit=2", secretWriter, "", nil)
	m = r.json(t)
	if r.status != 200 || m["session_id"] != "s_9f2c" || m["next_cursor"] != "17" {
		t.Fatalf("timeline %d %s", r.status, r.body)
	}
	es := m["entries"].([]any)
	e0, e1 := es[0].(map[string]any), es[1].(map[string]any)
	if e0["audit_id"] != float64(18) || e0["result"] != "ok" || e0["detail"].(map[string]any)["seq"] != float64(3) ||
		e1["result"] != "denied" || e1["error_code"] != "MERGE_CONFLICT" || e1["detail"] != nil || e1["key_id"] != nil {
		t.Fatalf("entries %s", r.body)
	}
	for _, k := range []string{"hash", "prev_hash"} {
		if _, ok := e0[k]; ok {
			t.Fatalf("timeline sends %s", k)
		}
	}
	sc.timeline = func(core.Caller, core.SessionTimelineRequest) (core.SessionTimelinePage, error) {
		return core.SessionTimelinePage{}, &core.Error{Code: apierr.NotFound, Message: "no session"}
	}
	if r := h.do("GET", "/api/v1/sessions/s_other/timeline", secretWriter, "", nil); r.status != 404 {
		t.Fatalf("timeline not found: %d %s", r.status, r.body)
	}
	if r := h.do("GET", "/api/v1/sessions/s_9f2c/timeline?limit=x", secretWriter, "", nil); r.status != 400 {
		t.Fatalf("timeline bad limit: %d %s", r.status, r.body)
	}
	if r := h.do("GET", "/api/v1/sessions/s_9f2c/timeline", secretNoRead, "", nil); r.status != 403 {
		t.Fatalf("timeline no read: %d %s", r.status, r.body)
	}
}

func TestSessionsAndActivityOffWithoutFeature(t *testing.T) {
	h := newHarness(t)
	for _, p := range []string{"/api/v1/sessions", "/api/v1/sessions/s_1", "/api/v1/sessions/s_1/timeline", "/api/v1/activity"} {
		if r := h.do("GET", p, secretAdmin, "", nil); r.status != 503 {
			t.Errorf("%s: %d %s", p, r.status, r.body)
		}
	}
}

func TestActivityRoute(t *testing.T) {
	h, _, fa := newSessionsHarness(t)
	fa.list = func(c core.Caller, q ActivityQuery) (ActivityPage, error) {
		want := ActivityQuery{Repo: "kb", Prefix: "/kb/docs/", Types: []core.EventType{core.EventChangesetMerged, core.EventDraftCreated},
			Principal: "user:carol", Session: "s_9f2c", ActorKinds: []string{"agent", "human"},
			DraftID: "d_01JFR2K9Q8AB3CD4EF5GH6JK7M", After: 40, Cursor: "c1", Limit: 3}
		if !reflect.DeepEqual(q, want) {
			t.Errorf("query %+v, want %+v", q, want)
		}
		return ActivityPage{NextCursor: "41", Items: []ActivityItem{
			{Event: Event{ID: 44, Type: core.EventChangesetMerged, Schema: 1, At: t0, Actor: json.RawMessage(`{"principal":"user:carol"}`),
				Data: json.RawMessage(`{"seq":3}`)}, Repo: "kb", Title: "Add the intro"},
			{Event: Event{ID: 42, Type: core.EventDraftCreated, Schema: 1, At: t0}},
		}}, nil
	}
	r := h.do("GET", "/api/v1/activity?repo=kb&prefix=/kb/docs/&types=changeset.merged,draft.created&principal=user:carol"+
		"&session=s_9f2c&actor_kind=agent,human&draft_id=d_01JFR2K9Q8AB3CD4EF5GH6JK7M&after=40&cursor=c1&limit=3", secretWriter, "", nil)
	m := r.json(t)
	if r.status != 200 || m["next_cursor"] != "41" {
		t.Fatalf("activity %d %s", r.status, r.body)
	}
	items := m["items"].([]any)
	i0, i1 := items[0].(map[string]any), items[1].(map[string]any)
	if i0["id"] != float64(44) || i0["type"] != "changeset.merged" || i0["schema"] != float64(1) || i0["repo"] != "kb" ||
		i0["title"] != "Add the intro" || i0["data"].(map[string]any)["seq"] != float64(3) || i0["at"] != "2026-12-19T10:00:00Z" {
		t.Fatalf("item %s", r.body)
	}
	// repo and title are always there, null when empty; actor and data {}.
	if v, ok := i1["repo"]; !ok || v != nil {
		t.Fatalf("repo %v", i1)
	}
	if v, ok := i1["title"]; !ok || v != nil {
		t.Fatalf("title %v", i1)
	}
	if len(i1["actor"].(map[string]any)) != 0 || len(i1["data"].(map[string]any)) != 0 {
		t.Fatalf("empty envelope %v", i1)
	}

	before := h.core.count("ListActivity")
	for _, q := range []string{"types=nope", "actor_kind=robot", "repo=Bad%20Repo", "prefix=kb/", "session=bad%20id",
		"draft_id=d_1", "after=-1", "limit=0", "principal=alice", "principal=user:", "principal=user:a%20b", "principal=bot:x"} {
		if r := h.do("GET", "/api/v1/activity?"+q, secretWriter, "", nil); r.status != 400 {
			t.Errorf("%s: %d %s", q, r.status, r.body)
		}
	}
	if h.core.count("ListActivity") != before {
		t.Fatal("core called on a bad request")
	}
	if r := h.do("GET", "/api/v1/activity", secretNoRead, "", nil); r.status != 403 {
		t.Fatalf("no read: %d %s", r.status, r.body)
	}
	fa.list = func(core.Caller, ActivityQuery) (ActivityPage, error) {
		return ActivityPage{}, &core.Error{Code: apierr.InvalidArgument, Message: "bad cursor"}
	}
	if r := h.do("GET", "/api/v1/activity?cursor=zz", secretWriter, "", nil); r.status != 400 {
		t.Fatalf("bad cursor: %d %s", r.status, r.body)
	}
	fa.list = func(core.Caller, ActivityQuery) (ActivityPage, error) { return ActivityPage{}, nil }
	m = h.do("GET", "/api/v1/activity", secretWriter, "", nil).json(t)
	if items, ok := m["items"].([]any); !ok || len(items) != 0 || m["next_cursor"] != nil {
		t.Fatalf("empty page %v", m)
	}
}

// eventsAndActivity is an Events that serves the feed too, like
// store.EventsAPI: Config.Events alone turns GET /activity on.
type eventsAndActivity struct{ *fakeActivity }

func (eventsAndActivity) ListEvents(context.Context, core.Caller, EventQuery) (EventPage, error) {
	return EventPage{}, nil
}

func TestActivityFromEvents(t *testing.T) {
	h := newHarness(t)
	fa := &fakeActivity{fakeCore: h.core, list: func(core.Caller, ActivityQuery) (ActivityPage, error) { return ActivityPage{}, nil }}
	h.srv = New(Config{Core: h.core, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet,
		Events: eventsAndActivity{fa}})
	if r := h.do("GET", "/api/v1/activity", secretWriter, "", nil); r.status != 200 || h.core.count("ListActivity") != 1 {
		t.Fatalf("%d %s", r.status, r.body)
	}
}

func TestIssueKeyAgentSessionChecks(t *testing.T) {
	h := newHarness(t)
	body := map[string]any{"kind": "session", "paths": []string{"/hum/"}, "ops": []string{"read"}, "expires_in": 3600,
		"agent_session": "bad id"}
	if r := h.do("POST", "/api/v1/keys", secretAdmin, "ks-1", body); r.status != 400 {
		t.Fatalf("bad agent_session: %d %s", r.status, r.body)
	}
	noCall(t, h, "IssueKey")
	h.core.issueKey = func(c core.Caller, req core.IssueKeyRequest) (core.IssuedKey, error) {
		return core.IssuedKey{}, &core.Error{Code: apierr.AlreadyExists, Message: "taken",
			Details: &core.AlreadyExistsDetails{Kind: "agent_session", ID: req.AgentSession}}
	}
	body["agent_session"] = "s_9f2c"
	r := h.do("POST", "/api/v1/keys", secretAdmin, "ks-2", body)
	m := r.json(t)
	e := m["error"].(map[string]any)
	d := e["details"].(map[string]any)
	if r.status != 409 || e["code"] != "ALREADY_EXISTS" || d["kind"] != "agent_session" || d["id"] != "s_9f2c" || len(d) != 2 {
		t.Fatalf("taken: %d %s", r.status, r.body)
	}
}
