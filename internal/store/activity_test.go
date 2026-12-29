package store_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/store"
)

// appendActor appends an event with the given actor JSON, ref_id/seq and
// draft id.
func appendActor(t *testing.T, es *store.EventStore, typ core.EventType, actor, payload, draft string, seq *int64, paths ...string) int64 {
	t.Helper()
	var prefixes []string
	for _, p := range paths {
		prefixes = append(prefixes, p[:strings.Index(p[1:], "/")+2])
	}
	ev := events.OutboxEvent{Type: typ, Paths: paths, Prefixes: prefixes, DraftID: draft,
		Actor: json.RawMessage(actor), Payload: json.RawMessage(payload)}
	if seq != nil {
		ref := int16(1)
		ev.RefID, ev.Seq = &ref, seq
	}
	out, err := es.Append(context.Background(), ev)
	if err != nil {
		t.Fatal(err)
	}
	return out.EventID
}

func activityIDs(p api.ActivityPage) []int64 {
	var out []int64
	for _, it := range p.Items {
		out = append(out, it.ID)
	}
	return out
}

const (
	humanActor = `{"principal":"user:alice","key_id":"k_1","session":null,"actor_kind":"human"}`
	agentActor = `{"principal":"user:alice","key_id":"k_2","session":"s_1","actor_kind":"agent"}`
	// Written before v0.3: no actor_kind.
	oldAgentActor = `{"principal":"user:bob","key_id":"k_3","session":"s_old"}`
	serviceActor  = `{"principal":"app:ci","on_behalf":"user:carol","key_id":"k_4","session":null}`
)

func TestActivityNewestFirstFiltersAndTitles(t *testing.T) {
	ctx := context.Background()
	a, es, db := newEventsAPI(t, false)
	seq := int64(1)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO changesets (ref_id, seq, hash, parent_hash, kind, message, author, author_name,
	      author_email, actor_kind, file_count, created_at)
	    VALUES (1, 1, '\x01'::bytea, '\x00'::bytea, 1, $1, 'user:alice', 'A', 'a@example.com', 2, 1, now())`,
		"Add the intro\n\nLonger body that is not the title."); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, state, title, owner, key_id,
	      last_active_at, expires_at, created_at, updated_at)
	    VALUES ('d_1', 1, 0, 1, 1, $1, 'user:alice', 'k_2', now(), now() + interval '1 day', now(), now())`,
		strings.Repeat("é", 250)); err != nil {
		t.Fatal(err)
	}
	e1 := appendActor(t, es, core.EventDraftCreated, agentActor, `{"draft_id":"d_1","paths":["/kb/docs/"]}`, "d_1", nil, "/kb/docs/")
	e2 := appendActor(t, es, core.EventChangesetMerged, agentActor, `{"ref":"main","seq":1,"files":[{"path":"/kb/docs/a.md"}]}`, "d_1", &seq, "/kb/docs/a.md")
	e3 := appendActor(t, es, core.EventChangesetMerged, humanActor, `{"ref":"main","seq":2,"files":[{"path":"/web/x"}]}`, "", nil, "/web/x")
	e4 := appendActor(t, es, core.EventDraftRevised, oldAgentActor, `{"draft_id":"d_9"}`, "d_9", nil, "/kb/other")
	e5 := appendActor(t, es, core.EventImportCompleted, serviceActor, `{"job_id":"j_1","repo":"web","state":"succeeded"}`, "", nil)

	list := func(c core.Caller, q api.ActivityQuery) api.ActivityPage {
		t.Helper()
		p, err := a.ListActivity(ctx, c, q)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := list(adminCaller, api.ActivityQuery{})
	if got := activityIDs(p); !slices.Equal(got, []int64{e5, e4, e3, e2, e1}) || p.NextCursor != "" {
		t.Fatalf("all: %v next %q", got, p.NextCursor)
	}
	byID := map[int64]api.ActivityItem{}
	for _, it := range p.Items {
		byID[it.ID] = it
	}
	if it := byID[e2]; it.Title != "Add the intro" || it.Repo != "kb" || it.Type != core.EventChangesetMerged {
		t.Fatalf("merged item %+v", it)
	}
	if it := byID[e1]; len([]rune(it.Title)) != 200 || it.Repo != "kb" {
		t.Fatalf("draft title %d runes, repo %q", len([]rune(it.Title)), it.Repo)
	}
	if it := byID[e4]; it.Title != "" { // unknown draft: null
		t.Fatalf("unknown draft title %q", it.Title)
	}
	if it := byID[e3]; it.Title != "" || it.Repo != "web" { // no changeset row: null
		t.Fatalf("e3 %+v", it)
	}
	if it := byID[e5]; it.Repo != "web" || it.Title != "" { // repo from data
		t.Fatalf("job item %+v", it)
	}

	for _, c := range []struct {
		name string
		q    api.ActivityQuery
		want []int64
	}{
		{"repo", api.ActivityQuery{Repo: "kb"}, []int64{e4, e2, e1}},
		{"repo from data", api.ActivityQuery{Repo: "web"}, []int64{e5, e3}},
		{"prefix", api.ActivityQuery{Prefix: "/kb/docs/"}, []int64{e5, e2, e1}}, // pathless events match every prefix, as GET /events
		{"types", api.ActivityQuery{Types: []core.EventType{core.EventChangesetMerged}}, []int64{e3, e2}},
		{"principal", api.ActivityQuery{Principal: "user:alice"}, []int64{e3, e2, e1}},
		{"on_behalf", api.ActivityQuery{Principal: "user:carol"}, []int64{e5}},
		{"session", api.ActivityQuery{Session: "s_1"}, []int64{e2, e1}},
		{"agents", api.ActivityQuery{ActorKinds: []string{"agent"}}, []int64{e4, e2, e1}},
		{"people", api.ActivityQuery{ActorKinds: []string{"human"}}, []int64{e3}},
		{"services", api.ActivityQuery{ActorKinds: []string{"service", "import"}}, []int64{e5}},
		{"draft", api.ActivityQuery{DraftID: "d_1"}, []int64{e2, e1}},
		{"after", api.ActivityQuery{After: e3}, []int64{e5, e4}},
	} {
		if got := activityIDs(list(adminCaller, c.q)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}

	// Pages of one: every item once, newest first.
	var got []int64
	cursor := ""
	for i := 0; i < 10; i++ {
		p := list(adminCaller, api.ActivityQuery{Limit: 1, Cursor: cursor})
		got = append(got, activityIDs(p)...)
		if cursor = p.NextCursor; cursor == "" {
			break
		}
	}
	if !slices.Equal(got, []int64{e5, e4, e3, e2, e1}) {
		t.Fatalf("paged %v", got)
	}

	if _, err := a.ListActivity(ctx, adminCaller, api.ActivityQuery{Cursor: "x"}); !isCode(err, apierr.InvalidArgument) {
		t.Fatalf("bad cursor: %v", err)
	}
}

// The feed is filtered and redacted like GET /events (D38): a key on /kb/
// does not see /web/ events, and a mixed changeset shows only its /kb/
// files.
func TestActivityFilteredLikeEvents(t *testing.T) {
	ctx := context.Background()
	a, es, _ := newEventsAPI(t, false)
	e1 := appendActor(t, es, core.EventChangesetMerged, humanActor, `{"files":[{"path":"/kb/a"}]}`, "", nil, "/kb/a")
	appendActor(t, es, core.EventChangesetMerged, humanActor, `{"files":[{"path":"/web/b"}]}`, "", nil, "/web/b")
	e3 := appendActor(t, es, core.EventChangesetMerged, humanActor, `{"files":[{"path":"/web/c"},{"path":"/kb/c"}],"prefixes":["/kb/","/web/"]}`,
		"", nil, "/web/c", "/kb/c")
	kb := core.Caller{KeyID: "k_kb", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, MaxLevel: 1}
	p, err := a.ListActivity(ctx, kb, api.ActivityQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := activityIDs(p); !slices.Equal(got, []int64{e3, e1}) {
		t.Fatalf("kb key sees %v", got)
	}
	// Same bytes as GET /events gives this key.
	ev, err := a.ListEvents(ctx, kb, api.EventQuery{After: e3 - 1, Limit: 1})
	if err != nil || len(ev.Events) != 1 {
		t.Fatalf("events %+v %v", ev, err)
	}
	if string(p.Items[0].Data) != string(ev.Events[0].Data) || strings.Contains(string(p.Items[0].Data), "/web/") {
		t.Fatalf("activity data %s, events data %s", p.Items[0].Data, ev.Events[0].Data)
	}
	if p.Items[0].Repo != "kb" { // the first repo it may see, not /web/
		t.Fatalf("repo %q", p.Items[0].Repo)
	}
	// A repo filter for a repo the key cannot read gives nothing.
	if p, err := a.ListActivity(ctx, kb, api.ActivityQuery{Repo: "web"}); err != nil || len(p.Items) != 0 {
		t.Fatalf("web for kb key: %v %v", activityIDs(p), err)
	}
}

// Many rows the key may not see: a page stops after reading
// 10*limit rows and hands out a cursor, so a call stays bounded.
func TestActivityScanBounded(t *testing.T) {
	ctx := context.Background()
	a, es, _ := newEventsAPI(t, false)
	first := appendActor(t, es, core.EventChangesetMerged, humanActor, `{}`, "", nil, "/kb/a")
	for i := 0; i < 25; i++ {
		appendActor(t, es, core.EventChangesetMerged, humanActor, `{}`, "", nil, "/web/x")
	}
	kb := core.Caller{KeyID: "k_kb", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, MaxLevel: 1}
	var got []int64
	cursor, calls := "", 0
	for ; calls < 10; calls++ {
		p, err := a.ListActivity(ctx, kb, api.ActivityQuery{Limit: 1, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, activityIDs(p)...)
		if cursor = p.NextCursor; cursor == "" {
			break
		}
	}
	if !slices.Equal(got, []int64{first}) || calls < 2 {
		t.Fatalf("got %v after %d calls", got, calls+1)
	}
}
