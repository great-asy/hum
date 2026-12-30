package pgcore

import (
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// sessionWorld is two people and their agents on /kb/ (D51):
//
//	alice (person, issue)  ── s1  session s_alpha.1 (issue: it issued child)
//	                       │    └ child  session s_child
//	                       ├─ s1b session s_alpha.1 (a later turn)
//	                       └─ s2  session s_beta
//	bob   (person, issue)  ── sb  session s_bob
type sessionWorld struct {
	alice, bob, s1, s1b, s2, child, sb core.Caller
}

var rwmi = []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpIssue}

func (e *env) sessionWorld() sessionWorld {
	e.t.Helper()
	e.repo("kb")
	var w sessionWorld
	w.alice, _ = e.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:alice", Paths: []string{"/kb/"}, Ops: rwmi})
	w.bob, _ = e.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:bob", Paths: []string{"/kb/"}, Ops: rwmi})
	sess := func(parent core.Caller, id, runtime string) core.Caller {
		ttl := time.Hour
		if parent.ExpiresAt != nil {
			ttl = 30 * time.Minute // no later than the parent's expiry
		}
		c, _ := e.keyFrom(parent, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: id, AgentRuntime: runtime,
			AgentModel: "m-" + runtime, ExpiresIn: ttl, Paths: []string{"/kb/"}, Ops: rwmi})
		return c
	}
	w.s1 = sess(w.alice, "s_alpha.1", "claude-code")
	w.s1b = sess(w.alice, "s_alpha.1", "codex")
	w.s2 = sess(w.alice, "s_beta", "claude-code")
	w.child = sess(w.s1, "s_child", "claude-code")
	w.sb = sess(w.bob, "s_bob", "codex")
	return w
}

func sessionIDs(p core.SessionPage) []string {
	var out []string
	for _, s := range p.Sessions {
		out = append(out, s.Principal+"/"+s.SessionID)
	}
	slices.Sort(out)
	return out
}

func (e *env) listSessions(c core.Caller, req core.ListSessionsRequest) []string {
	e.t.Helper()
	p, err := e.svc.ListSessions(e.ctx, c, req)
	if err != nil {
		e.t.Fatalf("list sessions: %v", err)
	}
	return sessionIDs(p)
}

func TestIssueKeyAgentSessionFormat(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	for _, bad := range []string{"has space", "slash/no", "é", strings.Repeat("a", 201)} {
		_, err := e.svc.IssueKey(e.ctx, e.admin, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: bad,
			ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
		wantCode(t, err, apierr.InvalidArgument)
	}
	for _, good := range []string{"s_9f2c", "claude-code:01JF.x_y-z", strings.Repeat("a", 200)} {
		if _, err := e.svc.IssueKey(e.ctx, e.admin, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: good,
			ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}}); err != nil {
			t.Fatalf("%q: %v", good, err)
		}
	}
}

// An agent_session held by another principal's keys is 409 ALREADY_EXISTS
// with only {kind, id}; the same principal may add keys to it (per-turn
// keys), and an admin may not move it to another principal either.
func TestIssueKeyAgentSessionOtherPrincipal(t *testing.T) {
	e := newEnv(t)
	w := e.sessionWorld()
	_, err := e.svc.IssueKey(e.ctx, w.bob, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_alpha.1",
		ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	ce := wantCode(t, err, apierr.AlreadyExists)
	d, ok := ce.Details.(*core.AlreadyExistsDetails)
	if !ok || d.Kind != "agent_session" || d.ID != "s_alpha.1" {
		t.Fatalf("details %#v", ce.Details)
	}
	if strings.Contains(ce.Message, "alice") {
		t.Fatalf("message names the other principal: %s", ce.Message)
	}
	_, err = e.svc.IssueKey(e.ctx, e.admin, core.IssueKeyRequest{Kind: core.KeySession, Principal: "user:bob",
		AgentSession: "s_alpha.1", ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	wantCode(t, err, apierr.AlreadyExists)
	// No key was written.
	if n := e.count(`SELECT count(*) FROM access_keys WHERE agent_session = 's_alpha.1' AND principal <> 'user:alice'`); n != 0 {
		t.Fatalf("keys of another principal on s_alpha.1: %d", n)
	}
	// Same principal: fine. A person key for the same session too.
	e.keyFrom(w.alice, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_alpha.1", ExpiresIn: time.Hour,
		Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	e.keyFrom(w.alice, core.IssueKeyRequest{Kind: core.KeyPerson, AgentSession: "s_alpha.1",
		Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	// A child of a session key inherits its session; for another
	// principal (admin issuing) that is refused too.
	_, err = e.svc.IssueKey(e.ctx, w.s1, core.IssueKeyRequest{Kind: core.KeySession, Principal: "user:bob",
		ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	wantCode(t, err, apierr.OpForbidden) // not admin: another principal is refused before the session check
}

func TestListSessionsVisibility(t *testing.T) {
	e := newEnv(t)
	w := e.sessionWorld()
	all := []string{"user:alice/s_alpha.1", "user:alice/s_beta", "user:alice/s_child", "user:bob/s_bob"}
	for _, c := range []struct {
		name string
		c    core.Caller
		want []string
	}{
		{"admin", e.admin, all},
		// A person key sees its principal's sessions.
		{"alice", w.alice, all[:3]},
		{"bob", w.bob, all[3:]},
		// A session key sees its own session, plus what it issued, never
		// the principal's other sessions.
		{"s1", w.s1, []string{"user:alice/s_alpha.1", "user:alice/s_child"}},
		{"s1b", w.s1b, []string{"user:alice/s_alpha.1"}},
		{"s2", w.s2, []string{"user:alice/s_beta"}},
		{"child", w.child, []string{"user:alice/s_child"}},
		{"sb", w.sb, []string{"user:bob/s_bob"}},
	} {
		if got := e.listSessions(c.c, core.ListSessionsRequest{}); !slices.Equal(got, c.want) {
			t.Errorf("%s sees %v, want %v", c.name, got, c.want)
		}
	}
	// A key on the issuer chain of another principal's session sees it:
	// the admin issues carol, carol is not admin and issues nothing for
	// alice, but a key issued by carol for her own session shows to carol.
	carol, _ := e.key(core.IssueKeyRequest{Kind: core.KeyService, Principal: "app:carol", Paths: []string{"/kb/"}, Ops: rwmi})
	e.keyFrom(carol, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_carol", ExpiresIn: time.Hour,
		Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	if got := e.listSessions(carol, core.ListSessionsRequest{}); !slices.Equal(got, []string{"app:carol/s_carol"}) {
		t.Fatalf("carol sees %v", got)
	}
	if got := e.listSessions(w.alice, core.ListSessionsRequest{}); slices.Contains(got, "app:carol/s_carol") {
		t.Fatalf("alice sees carol's session: %v", got)
	}

	// Filters.
	if got := e.listSessions(e.admin, core.ListSessionsRequest{Principal: "user:bob"}); !slices.Equal(got, []string{"user:bob/s_bob"}) {
		t.Errorf("principal filter: %v", got)
	}
	if got := e.listSessions(e.admin, core.ListSessionsRequest{Runtime: "codex"}); !slices.Equal(got, []string{"user:alice/s_alpha.1", "user:bob/s_bob"}) {
		t.Errorf("runtime filter: %v", got)
	}
	if got := e.listSessions(e.admin, core.ListSessionsRequest{Model: "m-codex", Principal: "user:alice"}); !slices.Equal(got, []string{"user:alice/s_alpha.1"}) {
		t.Errorf("model filter: %v", got)
	}
	if _, err := e.svc.RevokeKey(e.ctx, e.admin, w.s2.KeyID, "done", nil); err != nil {
		t.Fatal(err)
	}
	if got := e.listSessions(e.admin, core.ListSessionsRequest{State: core.SessionEnded}); !slices.Equal(got, []string{"user:alice/s_beta"}) {
		t.Errorf("ended: %v", got)
	}
	if got := e.listSessions(e.admin, core.ListSessionsRequest{State: core.SessionActive}); slices.Contains(got, "user:alice/s_beta") || len(got) != 4 {
		t.Errorf("active: %v", got)
	}
	_, err := e.svc.ListSessions(e.ctx, e.admin, core.ListSessionsRequest{State: 7})
	wantCode(t, err, apierr.InvalidArgument)
	_, err = e.svc.ListSessions(e.ctx, e.admin, core.ListSessionsRequest{Page: core.Page{Cursor: "!!"}})
	wantCode(t, err, apierr.InvalidArgument)
	// No read op: refused.
	noRead, _ := e.key(core.IssueKeyRequest{Kind: core.KeyService, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpIssue}})
	_, err = e.svc.ListSessions(e.ctx, noRead, core.ListSessionsRequest{})
	wantCode(t, err, apierr.OpForbidden)
}

func TestListSessionsPagesLastUsedFirst(t *testing.T) {
	e := newEnv(t)
	e.sessionWorld()
	// Make the order known: s_bob used last, then s_beta.
	must(t, exec(e, `UPDATE access_keys SET last_used_at = now() + interval '2 minutes' WHERE agent_session = 's_bob'`))
	must(t, exec(e, `UPDATE access_keys SET last_used_at = now() + interval '1 minute' WHERE agent_session = 's_beta'`))
	var got []string
	cursor := ""
	for i := 0; i < 10; i++ {
		p, err := e.svc.ListSessions(e.ctx, e.admin, core.ListSessionsRequest{Page: core.Page{Limit: 1, Cursor: cursor}})
		must(t, err)
		if len(p.Sessions) > 1 {
			t.Fatalf("page of %d", len(p.Sessions))
		}
		for _, s := range p.Sessions {
			got = append(got, s.SessionID)
		}
		if cursor = p.NextCursor; cursor == "" {
			break
		}
	}
	if len(got) != 4 || got[0] != "s_bob" || got[1] != "s_beta" {
		t.Fatalf("pages %v", got)
	}
	seen := map[string]bool{}
	for _, s := range got {
		if seen[s] {
			t.Fatalf("%s twice: %v", s, got)
		}
		seen[s] = true
	}
}

func exec(e *env, sql string, args ...any) error {
	_, err := e.pool.Exec(e.ctx, sql, args...)
	return err
}

// sessionWork has s1 open a draft, write and merge it, and get one
// refusal; it returns the draft id.
func (e *env) sessionWork(w sessionWorld) string {
	e.t.Helper()
	d := e.open(w.s1, "agent work", "/kb/docs/")
	wr := e.write(w.s1, d.Draft.ID, 0, put("/kb/docs/a.md", "hello\n"))
	if _, err := e.svc.Merge(e.ctx, w.s1, core.MergeRequest{DraftID: d.Draft.ID, Rev: wr.Rev}); err != nil {
		e.t.Fatalf("merge: %v", err)
	}
	// A refused issue (wider paths) is audited under the session.
	_, err := e.svc.IssueKey(e.ctx, w.s1, core.IssueKeyRequest{Kind: core.KeySession, ExpiresIn: time.Hour,
		Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	if err == nil {
		e.t.Fatal("wider key was issued")
	}
	return d.Draft.ID
}

func TestGetSession(t *testing.T) {
	e := newEnv(t)
	w := e.sessionWorld()
	draftID := e.sessionWork(w)

	g, err := e.svc.GetSession(e.ctx, w.alice, "s_alpha.1", "")
	must(t, err)
	if g.Principal != "user:alice" || g.SessionID != "s_alpha.1" || g.State != core.SessionActive || g.ExpiresAt == nil ||
		g.Runtime != "codex" || g.Model != "m-codex" { // the newest key's
		t.Fatalf("session %+v", g)
	}
	want := core.SessionCounts{Drafts: 1, Revisions: 1, Merges: 1, Denied: 1}
	if g.Counts != want {
		t.Fatalf("counts %+v, want %+v", g.Counts, want)
	}
	if !slices.Equal(g.Drafts, []string{draftID}) || !slices.Equal(g.Merges, []string{"main@1"}) {
		t.Fatalf("drafts %v merges %v", g.Drafts, g.Merges)
	}
	// alice issued both keys and sees both, newest first; s1 sees only
	// itself; the admin sees both.
	keyIDs := func(g core.AgentSession) []string {
		var out []string
		for _, k := range g.Keys {
			out = append(out, k.KeyID)
		}
		return out
	}
	if got := keyIDs(g); !slices.Equal(got, []string{w.s1b.KeyID, w.s1.KeyID}) {
		t.Fatalf("alice sees keys %v", got)
	}
	g1, err := e.svc.GetSession(e.ctx, w.s1, "s_alpha.1", "")
	must(t, err)
	if got := keyIDs(g1); !slices.Equal(got, []string{w.s1.KeyID}) || g1.Counts != want {
		t.Fatalf("s1 sees keys %v counts %+v", got, g1.Counts)
	}
	ga, err := e.svc.GetSession(e.ctx, e.admin, "s_alpha.1", "")
	must(t, err)
	if len(ga.Keys) != 2 {
		t.Fatalf("admin sees keys %v", keyIDs(ga))
	}

	// Lists leave out drafts and merges; counts are there.
	p, err := e.svc.ListSessions(e.ctx, w.s1, core.ListSessionsRequest{})
	must(t, err)
	for _, s := range p.Sessions {
		if s.SessionID == "s_alpha.1" && (s.Drafts != nil || s.Merges != nil || s.Counts != want) {
			t.Fatalf("listed %+v", s)
		}
	}

	// Not visible, unknown, outside the pattern: all 404.
	for _, c := range []struct {
		name string
		c    core.Caller
		id   string
	}{
		{"bob", w.bob, "s_alpha.1"},
		{"sibling session", w.s2, "s_alpha.1"},
		{"bob's agent", w.sb, "s_alpha.1"},
		{"unknown", e.admin, "s_nope"},
		{"bad id", e.admin, "bad id"},
	} {
		_, err := e.svc.GetSession(e.ctx, c.c, c.id, "")
		wantCode(t, err, apierr.NotFound)
	}

	// A key of alice's principal that may not read /kb/ sees the session
	// (its principal's) with the counts, but neither the draft nor the
	// merge.
	other, _ := e.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:alice", Paths: []string{"/elsewhere/"},
		Ops: []core.Op{core.OpRead}})
	go2, err := e.svc.GetSession(e.ctx, other, "s_alpha.1", "")
	must(t, err)
	if len(go2.Drafts) != 0 || len(go2.Merges) != 0 || go2.Counts != want || len(go2.Keys) != 0 {
		t.Fatalf("narrow key sees %+v", go2)
	}
}

// insertOldKey writes a key the way keys issued before v0.3 could look:
// an agent_session shared with another principal, or outside the pattern.
func (e *env) insertOldKey(principal, session string) {
	e.t.Helper()
	secret, err := auth.GenerateSecret(rand.Reader)
	must(e.t, err)
	info := core.KeyInfo{KeyID: e.svc.ids.New("k"), Kind: core.KeySession, Principal: principal, AuthorName: "Old",
		AuthorEmail: "old@example.com", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, ParentKeyID: e.admin.KeyID,
		IssuedBy: e.admin.Principal, AgentSession: session, CreatedAt: time.Now().UTC().Truncate(time.Microsecond), MaxLevel: 1}
	must(e.t, insertKey(e.ctx, e.pool, info, secret))
}

func TestSessionsSharedAndOldIDs(t *testing.T) {
	e := newEnv(t)
	w := e.sessionWorld()
	e.insertOldKey("user:bob", "s_alpha.1")
	e.insertOldKey("user:bob", "old session id")

	got := e.listSessions(e.admin, core.ListSessionsRequest{})
	for _, want := range []string{"user:alice/s_alpha.1", "user:bob/s_alpha.1", "user:bob/old session id"} {
		if !slices.Contains(got, want) {
			t.Errorf("admin list %v lacks %s", got, want)
		}
	}
	// The admin may see both principals' s_alpha.1: it must pick one.
	_, err := e.svc.GetSession(e.ctx, e.admin, "s_alpha.1", "")
	ce := wantCode(t, err, apierr.InvalidArgument)
	if !strings.Contains(ce.Message, "user:alice") || !strings.Contains(ce.Message, "user:bob") {
		t.Fatalf("message %q", ce.Message)
	}
	g, err := e.svc.GetSession(e.ctx, e.admin, "s_alpha.1", "user:bob")
	must(t, err)
	if g.Principal != "user:bob" || len(g.Keys) != 1 {
		t.Fatalf("bob's %+v", g)
	}
	_, err = e.svc.SessionTimeline(e.ctx, e.admin, core.SessionTimelineRequest{SessionID: "s_alpha.1"})
	wantCode(t, err, apierr.InvalidArgument)
	// alice sees only hers and needs no principal.
	if g, err := e.svc.GetSession(e.ctx, w.alice, "s_alpha.1", ""); err != nil || g.Principal != "user:alice" {
		t.Fatalf("alice: %+v %v", g, err)
	}
	// An id outside the pattern lists but is 404 by id.
	_, err = e.svc.GetSession(e.ctx, e.admin, "old session id", "user:bob")
	wantCode(t, err, apierr.NotFound)
	// No new key may add a third principal.
	_, err = e.svc.IssueKey(e.ctx, e.admin, core.IssueKeyRequest{Kind: core.KeySession, Principal: "user:carol",
		AgentSession: "s_alpha.1", ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	wantCode(t, err, apierr.AlreadyExists)

	// Both principals that already hold the shared id go on issuing keys
	// for it (D51 forbids adding a principal, not continuing): bob names it,
	// the admin issues one for bob, and bob's new session key passes it on
	// to the next turn's key by inheritance; alice too.
	bobTurn, _ := e.keyFrom(w.bob, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_alpha.1",
		ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: rwmi})
	e.keyFrom(e.admin, core.IssueKeyRequest{Kind: core.KeySession, Principal: "user:bob", AgentSession: "s_alpha.1",
		ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	next, _ := e.keyFrom(bobTurn, core.IssueKeyRequest{Kind: core.KeySession, ExpiresIn: 30 * time.Minute,
		Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	if next.AgentSession != "s_alpha.1" || next.Principal != "user:bob" {
		t.Fatalf("inherited key %+v", next)
	}
	e.keyFrom(w.s1, core.IssueKeyRequest{Kind: core.KeySession, ExpiresIn: 30 * time.Minute,
		Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	if n := e.count(`SELECT count(DISTINCT principal) FROM access_keys WHERE agent_session = 's_alpha.1'`); n != 2 {
		t.Fatalf("principals on s_alpha.1: %d", n)
	}
	// carol is still refused, whoever issues.
	carol, _ := e.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:carol", Paths: []string{"/kb/"}, Ops: rwmi})
	_, err = e.svc.IssueKey(e.ctx, carol, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_alpha.1",
		ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	wantCode(t, err, apierr.AlreadyExists)
}

func TestSessionTimeline(t *testing.T) {
	e := newEnv(t)
	w := e.sessionWorld()
	draftID := e.sessionWork(w)

	timeline := func(c core.Caller, req core.SessionTimelineRequest) []core.SessionTimelineEntry {
		t.Helper()
		var out []core.SessionTimelineEntry
		for i := 0; i < 50; i++ {
			p, err := e.svc.SessionTimeline(e.ctx, c, req)
			must(t, err)
			if p.SessionID != "s_alpha.1" {
				t.Fatalf("session id %q", p.SessionID)
			}
			out = append(out, p.Entries...)
			if p.NextCursor == "" {
				return out
			}
			req.Page.Cursor = p.NextCursor
		}
		t.Fatal("too many pages")
		return nil
	}
	actions := func(es []core.SessionTimelineEntry) []string {
		var out []string
		for _, e := range es {
			out = append(out, e.Action)
		}
		return out
	}
	req := core.SessionTimelineRequest{SessionID: "s_alpha.1"}
	all := timeline(e.admin, req)
	// The oldest entry is s1 issuing the child key (sessionWorld).
	if got := actions(all); !slices.Equal(got, []string{"key.issue", "draft.merge", "draft.changes", "draft.create", "key.issue"}) {
		t.Fatalf("admin timeline %v", got)
	}
	if all[4].Target != "key/"+w.child.KeyID || all[4].Result != core.AuditOK {
		t.Fatalf("issue entry %+v", all[4])
	}
	for i := 1; i < len(all); i++ {
		if all[i].AuditID >= all[i-1].AuditID {
			t.Fatal("not newest first")
		}
	}
	if all[0].Result != core.AuditDenied || all[0].ErrorCode == "" || all[0].Target != "key/-" || all[3].Target != "draft/"+draftID {
		t.Fatalf("entries %+v", all)
	}
	if all[1].Detail == nil || all[1].KeyID != w.s1.KeyID {
		t.Fatalf("admin gets detail: %+v", all[1])
	}
	// Paged one by one: the same entries.
	req1 := req
	req1.Page.Limit = 1
	if got := actions(timeline(e.admin, req1)); !slices.Equal(got, actions(all)) {
		t.Fatalf("paged %v", got)
	}
	// Action filter.
	f := req
	f.Action = "draft.changes"
	if got := actions(timeline(e.admin, f)); !slices.Equal(got, []string{"draft.changes"}) {
		t.Fatalf("filtered %v", got)
	}

	// Without admin: no detail; targets it may read are kept.
	mine := timeline(w.s1, req)
	if got := actions(mine); !slices.Equal(got, actions(all)) {
		t.Fatalf("s1 timeline %v", got)
	}
	for _, en := range mine {
		if en.Detail != nil {
			t.Fatalf("detail without admin: %+v", en)
		}
		if en.KeyID != w.s1.KeyID { // its own key: named
			t.Fatalf("s1 entry key %q", en.KeyID)
		}
	}
	// alice issued s1 and sees it named; s1b, a later turn of the same
	// session, may not GET s1 and gets key_id null.
	for _, en := range timeline(w.alice, req) {
		if en.KeyID != w.s1.KeyID {
			t.Fatalf("alice entry key %q", en.KeyID)
		}
	}
	// (It does not see the issue of s1's child either: that target is a key
	// it may not GET.)
	later := timeline(w.s1b, req)
	if got := actions(later); !slices.Equal(got, actions(all)[:4]) {
		t.Fatalf("s1b timeline %v", got)
	}
	for _, en := range later {
		if en.KeyID != "" {
			t.Fatalf("s1b sees key %q of a key it may not GET", en.KeyID)
		}
	}
	if _, err := e.svc.GetKey(e.ctx, w.s1b, w.s1.KeyID); err == nil {
		t.Fatal("setup: s1b may GET s1")
	}
	// A key of the principal that may not read /kb/: the draft and the
	// merge's draft are left out, the refused issue ("key/-") stays, without
	// naming s1.
	other, _ := e.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:alice", Paths: []string{"/elsewhere/"},
		Ops: []core.Op{core.OpRead}})
	o1 := req
	o1.Page.Limit = 1
	narrow := timeline(other, o1)
	if got := actions(narrow); !slices.Equal(got, []string{"key.issue"}) || narrow[0].KeyID != "" {
		t.Fatalf("narrow key timeline %+v", narrow)
	}

	// Not visible, bad cursor.
	_, err := e.svc.SessionTimeline(e.ctx, w.bob, req)
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.SessionTimeline(e.ctx, w.s2, req)
	wantCode(t, err, apierr.NotFound)
	bad := req
	bad.Page.Cursor = "x"
	_, err = e.svc.SessionTimeline(e.ctx, e.admin, bad)
	wantCode(t, err, apierr.InvalidArgument)
}

// Events carry actor_kind from v0.3 (D51): agent for session keys.
func TestEventActorKind(t *testing.T) {
	e := newEnv(t)
	w := e.sessionWorld()
	e.sessionWork(w)
	e.open(w.alice, "by hand", "/kb/notes/")
	rows, err := e.pool.Query(e.ctx, `SELECT actor::text FROM outbox WHERE type = 'draft.created' ORDER BY event_id`)
	must(t, err)
	defer rows.Close()
	var kinds []string
	for rows.Next() {
		var raw string
		must(t, rows.Scan(&raw))
		var a struct {
			ActorKind string `json:"actor_kind"`
		}
		must(t, json.Unmarshal([]byte(raw), &a))
		kinds = append(kinds, a.ActorKind)
	}
	if !slices.Equal(kinds, []string{"agent", "human"}) {
		t.Fatalf("actor kinds %v", kinds)
	}
}

// draftsVisible (GetSession's drafts, GET /activity's titles) decides every
// draft as visibleDraft (GET /drafts/{id}) does, for owners, session keys,
// merge keys on part or all of a draft's paths, admins and keys elsewhere.
func TestDraftsVisibleMatches(t *testing.T) {
	e := newEnv(t)
	w := e.sessionWorld()
	d1 := e.open(w.s1, "agent", "/kb/docs/").Draft.ID
	e.write(w.s1, d1, 0, put("/kb/docs/a.md", "a\n"))
	d2 := e.open(w.alice, "wide", "/kb/").Draft.ID
	e.write(w.alice, d2, 0, put("/kb/x/a.md", "x\n"), put("/kb/docs/b.md", "b\n"))
	d3 := e.open(w.bob, "bob's", "/kb/notes/").Draft.ID
	d4 := e.open(w.s2, "beta", "/kb/docs/").Draft.ID
	ids := []string{d1, d2, d3, d4, "d_missing"}

	mergeDocs, _ := e.key(core.IssueKeyRequest{Kind: core.KeyService, Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	mergeKB, _ := e.key(core.IssueKeyRequest{Kind: core.KeyService, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	readKB, _ := e.key(core.IssueKeyRequest{Kind: core.KeyService, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	aliceDocs, _ := e.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:alice", Paths: []string{"/kb/docs/"},
		Ops: []core.Op{core.OpRead}})
	elsewhere, _ := e.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:alice", Paths: []string{"/elsewhere/"},
		Ops: []core.Op{core.OpRead}})
	// D52: review on every path reads the draft like merge does.
	reviewDocs := e.reviewKey(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:rae", Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead}})
	reviewKB := e.reviewKey(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:rae", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	callers := map[string]core.Caller{"admin": e.admin, "alice": w.alice, "bob": w.bob, "s1": w.s1, "s1b": w.s1b, "s2": w.s2,
		"child": w.child, "sb": w.sb, "mergeDocs": mergeDocs, "mergeKB": mergeKB, "readKB": readKB, "aliceDocs": aliceDocs,
		"elsewhere": elsewhere, "reviewDocs": reviewDocs, "reviewKB": reviewKB}
	someHidden, someShown := false, false
	for name, c := range callers {
		got, err := e.svc.draftsVisible(e.ctx, c, ids)
		must(t, err)
		for _, id := range ids {
			_, err := e.svc.visibleDraft(e.ctx, e.pool, c, id)
			want, err := visibleOrHidden(err)
			must(t, err)
			if _, ok := got[id]; ok != want {
				t.Errorf("%s on %s: batch %v, visibleDraft %v", name, id, ok, want)
			}
			someHidden, someShown = someHidden || !want, someShown || want
		}
	}
	if !someHidden || !someShown {
		t.Fatal("setup: every draft visible or none")
	}
	// DraftTitles names the visible ones only.
	titles, err := e.svc.DraftTitles(e.ctx, mergeDocs, ids)
	must(t, err)
	if len(titles) != 2 || titles[d1] != "agent" || titles[d4] != "beta" {
		t.Fatalf("mergeDocs titles %v", titles)
	}
	if titles, err := e.svc.DraftTitles(e.ctx, reviewDocs, ids); err != nil || len(titles) != 2 || titles[d1] != "agent" || titles[d4] != "beta" {
		t.Fatalf("reviewDocs titles %v %v", titles, err)
	}
	noRead, _ := e.key(core.IssueKeyRequest{Kind: core.KeyService, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpIssue}})
	if titles, err := e.svc.DraftTitles(e.ctx, noRead, ids); err != nil || len(titles) != 0 {
		t.Fatalf("no read: %v %v", titles, err)
	}
}
