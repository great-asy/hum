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
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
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

// fixedTitles is a DraftTitles that lets every caller read the drafts in it.
type fixedTitles map[string]string

func (f fixedTitles) DraftTitles(_ context.Context, _ core.Caller, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if t, ok := f[id]; ok {
			out[id] = t
		}
	}
	return out, nil
}

func TestActivityNewestFirstFiltersAndTitles(t *testing.T) {
	ctx := context.Background()
	noTitles, es, db := newEventsAPI(t, false)
	a, err := store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}, Policy: store.TestNoPolicy,
		Drafts: fixedTitles{"d_1": strings.Repeat("é", 250)}})
	if err != nil {
		t.Fatal(err)
	}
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
	// Without a DraftTitles no draft has a title (fail closed); changeset
	// titles do not depend on it.
	for _, it := range list2(t, noTitles, adminCaller, api.ActivityQuery{}).Items {
		if (it.ID == e1 && it.Title != "") || (it.ID == e2 && it.Title != "Add the intro") {
			t.Fatalf("without DraftTitles: %+v", it)
		}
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

func list2(t *testing.T, a *store.EventsAPI, c core.Caller, q api.ActivityQuery) api.ActivityPage {
	t.Helper()
	p, err := a.ListActivity(context.Background(), c, q)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A key hears a draft's events when it may read any one of the draft's
// paths (D38), but GET /drafts/{id} wants the owner, or merge on every path
// (#173): the feed's title follows GET /drafts, so a key that reads only
// part of the draft gets the event with title null. Through pgcore and a
// LatePolicy, as humd wires it.
func TestActivityDraftTitleNeedsTheDraft(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects, Merger: merge.Merger{}})
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root0, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	must(err)
	root, err := svc.Authenticate(ctx, root0.Secret)
	must(err)
	_, err = svc.CreateRepo(ctx, root, core.CreateRepoRequest{Name: "r"})
	must(err)
	issue := func(name string, ops []core.Op, paths ...string) core.Caller {
		t.Helper()
		k, err := svc.IssueKey(ctx, root, core.IssueKeyRequest{Name: name, Kind: core.KeyService, Paths: paths, Ops: ops})
		must(err)
		c, err := svc.Authenticate(ctx, k.Secret)
		must(err)
		return c
	}
	rwm := []core.Op{core.OpRead, core.OpWrite, core.OpMerge}
	owner := issue("owner", rwm, "/r/")
	merger := issue("merger", rwm, "/r/")
	pub := issue("pub", []core.Op{core.OpRead}, "/r/pub/")
	pubMerge := issue("pub-merge", rwm, "/r/pub/")

	d, err := svc.OpenDraft(ctx, owner, core.OpenDraftRequest{Title: "t5-secret plan", Paths: []string{"/r/"}})
	must(err)
	_, err = svc.WriteChanges(ctx, owner, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 0,
		Changes: []core.Change{{Path: "/r/vault/x.md", Op: core.OpAdd, Content: []byte("x\n")},
			{Path: "/r/pub/y.md", Op: core.OpAdd, Content: []byte("y\n")}}})
	must(err)

	late := &store.LatePolicy{}
	a, err := store.NewEventsAPI(store.EventsAPIConfig{Store: store.NewEventStore(db.Pool), Secrets: xorBox{}, Policy: late})
	must(err)
	late.Set(svc)

	titles := func(c core.Caller) map[core.EventType]string {
		t.Helper()
		out := map[core.EventType]string{}
		for _, it := range list2(t, a, c, api.ActivityQuery{DraftID: d.Draft.ID}).Items {
			out[it.Type] = it.Title
		}
		return out
	}
	for name, c := range map[string]core.Caller{"owner": owner, "merger": merger, "root": root} {
		got := titles(c)
		if len(got) == 0 {
			t.Fatalf("%s hears no draft events", name)
		}
		for typ, title := range got {
			if title != "t5-secret plan" {
				t.Errorf("%s: %s title %q", name, typ, title)
			}
		}
	}
	for name, c := range map[string]core.Caller{"pub": pub, "pub-merge": pubMerge} {
		got := titles(c)
		if len(got) == 0 {
			t.Fatalf("setup: %s hears no draft events", name)
		}
		for typ, title := range got {
			if title != "" {
				t.Errorf("%s reads only /r/pub/ and gets the title of %s: %q", name, typ, title)
			}
		}
		if _, err := svc.GetDraft(ctx, c, d.Draft.ID); err == nil {
			t.Fatalf("setup: %s may GET the draft", name)
		}
	}
}

// draft_id, principal and session go into the outbox query: rows of other
// drafts or actors do not count against the scan bound (10 rows for a page
// of one), so one call finds the match below 30 others.
func TestActivityFiltersInSQL(t *testing.T) {
	a, es, _ := newEventsAPI(t, false)
	const draft = "d_01JFR2K9Q8AB3CD4EF5GH6JK7M"
	want := appendActor(t, es, core.EventDraftRevised, agentActor, `{}`, draft, nil, "/kb/a")
	behalf := appendActor(t, es, core.EventImportCompleted, serviceActor, `{"repo":"kb"}`, "", nil)
	for i := 0; i < 30; i++ {
		appendActor(t, es, core.EventDraftRevised, oldAgentActor, `{}`, "d_other", nil, "/kb/a")
	}
	for name, c := range map[string]struct {
		q    api.ActivityQuery
		want []int64
	}{
		"draft_id":  {api.ActivityQuery{DraftID: draft, Limit: 1}, []int64{want}},
		"session":   {api.ActivityQuery{Session: "s_1", Limit: 1}, []int64{want}},
		"principal": {api.ActivityQuery{Principal: "user:alice", Limit: 1}, []int64{want}},
		"on_behalf": {api.ActivityQuery{Principal: "user:carol", Limit: 1}, []int64{behalf}},
		"nobody":    {api.ActivityQuery{Principal: "user:nobody", Limit: 1}, nil},
	} {
		p := list2(t, a, adminCaller, c.q)
		if got := activityIDs(p); !slices.Equal(got, c.want) || p.NextCursor != "" {
			t.Errorf("%s: %v next %q, want %v in one call", name, got, p.NextCursor, c.want)
		}
	}
}
