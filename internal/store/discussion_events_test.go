package store_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// thread.created, comment.added, thread.state_changed and note.created
// (D51) on a real pgcore: written in the transaction of the change, with
// the openapi ThreadEventData / NoteCreatedData fields, sent all or nothing
// by thread or note visibility through GET /events, GET /activity and
// webhook delivery (KeyAccess), with the excerpt and title gone once the
// comment or note is deleted.

type discFixture struct {
	ctx   context.Context
	db    *pgtest.DB
	svc   *pgcore.Service
	api   *store.EventsAPI
	acc   *store.KeyAccess
	root  core.Caller
	head  int64
	draft string
	keys  map[string]core.Caller
}

func newDiscFixture(t *testing.T) *discFixture {
	t.Helper()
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
	seed, err := svc.OpenDraft(ctx, root, core.OpenDraftRequest{Title: "seed"})
	must(err)
	w, err := svc.WriteChanges(ctx, root, core.WriteChangesRequest{DraftID: seed.Draft.ID, Changes: []core.Change{
		{Path: "/r/pub/y.md", Op: core.OpAdd, Content: []byte("one\ntwo\nthree\n")},
		{Path: "/r/vault/x.md", Op: core.OpAdd, Content: []byte("x\n")},
	}})
	must(err)
	m, err := svc.Merge(ctx, root, core.MergeRequest{DraftID: seed.Draft.ID, Rev: w.Rev})
	must(err)

	f := &discFixture{ctx: ctx, db: db, svc: svc, root: root, head: m.Seq, keys: map[string]core.Caller{}}
	issue := func(name string, ops []core.Op, paths ...string) {
		t.Helper()
		k, err := svc.IssueKey(ctx, root, core.IssueKeyRequest{Name: name, Kind: core.KeyService, Principal: "app:" + name, Paths: paths, Ops: ops})
		must(err)
		c, err := svc.Authenticate(ctx, k.Secret)
		must(err)
		f.keys[name] = c
	}
	rwm := []core.Op{core.OpRead, core.OpWrite, core.OpMerge}
	issue("owner", rwm, "/r/")                                    // owns the draft below
	issue("merger", rwm, "/r/")                                   // merge on all of the draft's paths
	issue("reader", []core.Op{core.OpRead}, "/r/")                // reads every path, may not read the draft
	issue("pub", []core.Op{core.OpRead, core.OpWrite}, "/r/pub/") // reads /r/pub/ only
	issue("pubfile", []core.Op{core.OpRead}, "/r/pub/y.md")       // one file, not the directory
	issue("vault", []core.Op{core.OpRead}, "/r/vault/")

	d, err := svc.OpenDraft(ctx, f.keys["owner"], core.OpenDraftRequest{Title: "plan", Paths: []string{"/r/"}})
	must(err)
	f.draft = d.Draft.ID

	late := &store.LatePolicy{}
	f.api, err = store.NewEventsAPI(store.EventsAPIConfig{Store: store.NewEventStore(db.Pool), Secrets: xorBox{}, Policy: late})
	must(err)
	f.acc = store.NewKeyAccess(db.Pool, store.WithPolicy(late))
	late.Set(svc)
	return f
}

// discEvents lists the D51 events c gets from GET /events, in order.
func (f *discFixture) discEvents(t *testing.T, c core.Caller) []api.Event {
	t.Helper()
	page, err := f.api.ListEvents(f.ctx, c, api.EventQuery{Limit: 200,
		Types: []core.EventType{core.EventThreadCreated, core.EventCommentAdded, core.EventThreadStateChanged, core.EventNoteCreated}})
	if err != nil {
		t.Fatal(err)
	}
	return page.Events
}

// outboxRows is every outbox row of type typ.
func (f *discFixture) outboxRows(t *testing.T, typ core.EventType) []events.OutboxEvent {
	t.Helper()
	rows, err := store.NewEventStore(f.db.Pool).OutboxAfter(f.ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []events.OutboxEvent
	for _, r := range rows {
		if r.Type == typ {
			out = append(out, r)
		}
	}
	return out
}

func decodeData(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("data %s: %v", raw, err)
	}
	return m
}

// onlyKeys fails unless m has exactly the keys in want.
func onlyKeys(t *testing.T, what string, m map[string]any, want ...string) {
	t.Helper()
	var got []string
	for k := range m {
		got = append(got, k)
	}
	if !sameStrings(got, want...) {
		t.Errorf("%s has fields %v, want %v: %v", what, slices.Sorted(slices.Values(got)), want, m)
	}
}

// Each type is written once per change, with the openapi fields: thread_id,
// anchor (only the fields of its kind), paths, comment_id and excerpt (first
// 280 characters) or from and to; note_id, version, prefix, excerpt. The
// actor carries actor_kind. Draft threads set outbox.draft_id.
func TestDiscussionEventsWrittenWithOpenAPIFields(t *testing.T) {
	f := newDiscFixture(t)
	ctx, svc := f.ctx, f.svc
	owner, pub := f.keys["owner"], f.keys["pub"]
	head := "main@" + itoa(f.head)
	long := strings.Repeat("é", 300) + "\nsecond line"

	pathTh, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/r/pub/y.md"}, Body: long})
	if err != nil {
		t.Fatal(err)
	}
	lineTh, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorLine, Path: "/r/pub/y.md",
		Version: "main", Lines: core.LineRange{From: 2, To: 3}}, Body: "lines"})
	if err != nil {
		t.Fatal(err)
	}
	verTh, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorVersion, Version: head,
		Prefix: "/r/pub/"}, Body: "version"})
	if err != nil {
		t.Fatal(err)
	}
	draftTh, err := svc.CreateThread(ctx, owner, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: f.draft}, Body: "draft"})
	if err != nil {
		t.Fatal(err)
	}
	cm, err := svc.AddComment(ctx, pub, core.AddCommentRequest{ThreadID: pathTh.Thread.ID, Body: "reply"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetThreadState(ctx, pub, core.ThreadStateRequest{ThreadID: pathTh.Thread.ID, State: core.ThreadResolved}); err != nil {
		t.Fatal(err)
	}
	// Setting the state it already has changes nothing and sends nothing.
	if _, err := svc.SetThreadState(ctx, pub, core.ThreadStateRequest{ThreadID: pathTh.Thread.ID, State: core.ThreadResolved}); err != nil {
		t.Fatal(err)
	}
	note, err := svc.CreateNote(ctx, pub, core.CreateNoteRequest{Version: "main", Prefix: "/r/pub/", Body: long})
	if err != nil {
		t.Fatal(err)
	}
	// Edits send no event (D51).
	if _, err := svc.EditComment(ctx, pub, core.EditCommentRequest{CommentID: cm.ID, Body: "edited"}); err != nil {
		t.Fatal(err)
	}

	if n := len(f.outboxRows(t, core.EventThreadCreated)); n != 4 {
		t.Fatalf("%d thread.created rows, want 4", n)
	}
	if n := len(f.outboxRows(t, core.EventCommentAdded)); n != 1 {
		t.Fatalf("%d comment.added rows, want 1", n)
	}
	if n := len(f.outboxRows(t, core.EventThreadStateChanged)); n != 1 {
		t.Fatalf("%d thread.state_changed rows, want 1 (a no-op resolve sends none)", n)
	}
	if n := len(f.outboxRows(t, core.EventNoteCreated)); n != 1 {
		t.Fatalf("%d note.created rows, want 1", n)
	}
	for _, r := range f.outboxRows(t, core.EventThreadCreated) {
		d := decodeData(t, r.Payload)
		if d["thread_id"] == draftTh.Thread.ID {
			if r.DraftID != f.draft || !slices.Equal(r.Paths, []string{"/r/"}) {
				t.Errorf("draft thread row: draft_id %q paths %v", r.DraftID, r.Paths)
			}
		} else if r.DraftID != "" {
			t.Errorf("main thread row has draft_id %q", r.DraftID)
		}
	}

	evs := f.discEvents(t, f.root)
	if len(evs) != 7 {
		t.Fatalf("root hears %d events, want 7", len(evs))
	}
	byThread := map[string]map[core.EventType]map[string]any{}
	for _, e := range evs {
		if e.Schema != 1 {
			t.Errorf("event %d schema %d", e.ID, e.Schema)
		}
		var actor map[string]any
		if err := json.Unmarshal(e.Actor, &actor); err != nil {
			t.Fatal(err)
		}
		if actor["principal"] == "" || actor["actor_kind"] != "service" {
			t.Errorf("event %d actor %s", e.ID, e.Actor)
		}
		d := decodeData(t, e.Data)
		if e.Type == core.EventNoteCreated {
			onlyKeys(t, "note.created", d, "note_id", "version", "prefix", "excerpt")
			if d["note_id"] != note.ID || d["version"] != head || d["prefix"] != "/r/pub/" ||
				d["excerpt"] != strings.Repeat("é", 280) {
				t.Errorf("note.created %s", e.Data)
			}
			continue
		}
		id, _ := d["thread_id"].(string)
		if byThread[id] == nil {
			byThread[id] = map[core.EventType]map[string]any{}
		}
		byThread[id][e.Type] = d
		switch e.Type {
		case core.EventThreadCreated, core.EventCommentAdded:
			onlyKeys(t, string(e.Type), d, "thread_id", "anchor", "paths", "comment_id", "excerpt")
			if ex, _ := d["excerpt"].(string); utf8.RuneCountInString(ex) > 280 {
				t.Errorf("%s excerpt of %d characters", e.Type, utf8.RuneCountInString(ex))
			}
		case core.EventThreadStateChanged:
			onlyKeys(t, string(e.Type), d, "thread_id", "anchor", "paths", "from", "to")
		}
	}

	created := byThread[pathTh.Thread.ID][core.EventThreadCreated]
	if created["comment_id"] != pathTh.Comments[0].ID || created["excerpt"] != strings.Repeat("é", 280) {
		t.Errorf("path thread.created %v", created)
	}
	onlyKeys(t, "path anchor", created["anchor"].(map[string]any), "kind", "path")
	if a := created["anchor"].(map[string]any); a["kind"] != "path" || a["path"] != "/r/pub/y.md" {
		t.Errorf("path anchor %v", a)
	}
	if p := created["paths"].([]any); len(p) != 1 || p[0] != "/r/pub/y.md" {
		t.Errorf("paths %v", p)
	}
	// The edit wrote no event and left the stored row as written; GET
	// /events shows the excerpt of the comment as it is now.
	added := byThread[pathTh.Thread.ID][core.EventCommentAdded]
	if added["comment_id"] != cm.ID || added["excerpt"] != "edited" {
		t.Errorf("comment.added %v (GET /events shows the edited text)", added)
	}
	if d := decodeData(t, f.outboxRows(t, core.EventCommentAdded)[0].Payload); d["excerpt"] != "reply" {
		t.Errorf("stored comment.added %v (the edit must not rewrite the outbox row)", d)
	}
	st := byThread[pathTh.Thread.ID][core.EventThreadStateChanged]
	if st["from"] != "open" || st["to"] != "resolved" {
		t.Errorf("thread.state_changed %v", st)
	}

	la := byThread[lineTh.Thread.ID][core.EventThreadCreated]["anchor"].(map[string]any)
	onlyKeys(t, "line anchor", la, "kind", "path", "version", "lines", "blob")
	if la["version"] != head || !strings.HasPrefix(la["blob"].(string), "sha256:") ||
		la["lines"].(map[string]any)["from"] != float64(2) || la["lines"].(map[string]any)["to"] != float64(3) {
		t.Errorf("line anchor %v", la)
	}
	if la["blob"] != "sha256:"+hexOf(lineTh.Thread.Anchor.Blob) {
		t.Errorf("line anchor blob %v, thread says %x", la["blob"], lineTh.Thread.Anchor.Blob)
	}
	va := byThread[verTh.Thread.ID][core.EventThreadCreated]["anchor"].(map[string]any)
	onlyKeys(t, "version anchor", va, "kind", "version", "prefix")
	if va["version"] != head || va["prefix"] != "/r/pub/" {
		t.Errorf("version anchor %v", va)
	}
	da := byThread[draftTh.Thread.ID][core.EventThreadCreated]["anchor"].(map[string]any)
	onlyKeys(t, "draft anchor", da, "kind", "draft_id", "rev")
	if da["draft_id"] != f.draft || da["rev"] != nil {
		t.Errorf("draft anchor %v", da)
	}
}

// Who hears what: every path of the thread readable as a file at that
// path (policy.CanRead, not CanReadDir), and for a draft thread the draft
// readable as GET /drafts/{id} (owner, or merge on all of its paths). Notes:
// the prefix itself. GET /events, GET /activity and webhook delivery agree,
// and what is shown is the stored payload byte for byte.
func TestDiscussionEventsVisibility(t *testing.T) {
	f := newDiscFixture(t)
	ctx, svc := f.ctx, f.svc
	owner, pub, vault := f.keys["owner"], f.keys["pub"], f.keys["vault"]

	pubTh, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/r/pub/y.md"}, Body: "pub"})
	if err != nil {
		t.Fatal(err)
	}
	dirTh, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/r/pub/"}, Body: "dir"})
	if err != nil {
		t.Fatal(err)
	}
	vaultTh, err := svc.CreateThread(ctx, vault, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/r/vault/x.md"}, Body: "vault"})
	if err != nil {
		t.Fatal(err)
	}
	draftTh, err := svc.CreateThread(ctx, owner, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: f.draft}, Body: "draft"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddComment(ctx, owner, core.AddCommentRequest{ThreadID: draftTh.Thread.ID, Body: "more"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetThreadState(ctx, owner, core.ThreadStateRequest{ThreadID: draftTh.Thread.ID, State: core.ThreadResolved}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateNote(ctx, pub, core.CreateNoteRequest{Version: "main", Prefix: "/r/pub/", Body: "pub note"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateNote(ctx, owner, core.CreateNoteRequest{Version: "main", Prefix: "/r/", Body: "repo note"}); err != nil {
		t.Fatal(err)
	}

	// What each key should hear, as "<type> <thread or note text>".
	label := func(e api.Event) string {
		d := decodeData(t, e.Data)
		switch d["thread_id"] {
		case pubTh.Thread.ID:
			return string(e.Type) + " pub"
		case dirTh.Thread.ID:
			return string(e.Type) + " dir"
		case vaultTh.Thread.ID:
			return string(e.Type) + " vault"
		case draftTh.Thread.ID:
			return string(e.Type) + " draft"
		}
		return string(e.Type) + " " + d["prefix"].(string)
	}
	draftAll := []string{"thread.created draft", "comment.added draft", "thread.state_changed draft"}
	all := append([]string{"thread.created pub", "thread.created dir", "thread.created vault", "note.created /r/pub/", "note.created /r/"}, draftAll...)
	for _, tc := range []struct {
		name string
		key  core.Caller
		want []string
	}{
		{"root", f.root, all},
		{"owner", owner, all},
		{"merger", f.keys["merger"], all},
		// Reads every path of the draft but may not read the draft: the
		// draft thread is not for it (stricter than draft.* events).
		{"reader", f.keys["reader"], all[:5]},
		// /r/pub/ only: not the vault, not the repo-wide note on /r/ (it
		// cannot read /r/ itself), not the draft thread on /r/.
		{"pub", pub, []string{"thread.created pub", "thread.created dir", "note.created /r/pub/"}},
		// One file: a thread on the directory /r/pub/ or a note on it is
		// not a file it may read.
		{"pubfile", f.keys["pubfile"], []string{"thread.created pub"}},
		{"vault", vault, []string{"thread.created vault"}},
	} {
		evs := f.discEvents(t, tc.key)
		var got []string
		for _, e := range evs {
			got = append(got, label(e))
			if string(e.Data) != storedPayload(t, store.NewEventStore(f.db.Pool), e.ID) {
				t.Errorf("%s: event %d changed to %s", tc.name, e.ID, e.Data)
			}
		}
		if !sameStrings(got, tc.want...) {
			t.Errorf("%s hears %v, want %v", tc.name, got, tc.want)
		}

		// GET /activity lists the same events (newest first).
		page, err := f.api.ListActivity(ctx, tc.key, api.ActivityQuery{Limit: 200,
			Types: []core.EventType{core.EventThreadCreated, core.EventCommentAdded, core.EventThreadStateChanged, core.EventNoteCreated}})
		if err != nil {
			t.Fatal(err)
		}
		var feed []int64
		for _, it := range page.Items {
			feed = append(feed, it.ID)
		}
		var ids []int64
		for _, e := range evs {
			ids = append(ids, e.ID)
		}
		slices.Reverse(ids)
		if !slices.Equal(feed, ids) {
			t.Errorf("%s: activity %v, events %v", tc.name, feed, ids)
		}

		// Webhook delivery decides the same for every row.
		for _, typ := range []core.EventType{core.EventThreadCreated, core.EventCommentAdded, core.EventThreadStateChanged, core.EventNoteCreated} {
			for _, row := range f.outboxRows(t, typ) {
				_, ok, err := f.acc.Visible(ctx, events.Webhook{KeyID: tc.key.KeyID}, row)
				if err != nil {
					t.Fatalf("%s: Visible %d: %v", tc.name, row.EventID, err)
				}
				if ok != slices.ContainsFunc(evs, func(e api.Event) bool { return e.ID == row.EventID }) {
					t.Errorf("%s: webhook says %v for event %d (%s), GET /events disagrees", tc.name, ok, row.EventID, row.Type)
				}
			}
		}
	}

	// The activity draft_id filter finds the draft thread's events.
	page, err := f.api.ListActivity(ctx, owner, api.ActivityQuery{DraftID: f.draft,
		Types: []core.EventType{core.EventThreadCreated, core.EventCommentAdded, core.EventThreadStateChanged}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 3 {
		t.Errorf("activity draft_id=%s gives %d thread events, want 3", f.draft, len(page.Items))
	}
}

// GET /activity's title is the comment or note text (first line, at most
// 200 characters), repo is the thread's repo; once the comment or note is
// deleted the title is null and GET /events and GET /activity send the
// excerpt as "" (D51).
func TestDiscussionEventsActivityTitleAndDeletion(t *testing.T) {
	f := newDiscFixture(t)
	ctx, svc := f.ctx, f.svc
	pub := f.keys["pub"]
	th, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/r/pub/y.md"},
		Body: "First line of the thread\nmore"})
	if err != nil {
		t.Fatal(err)
	}
	cm, err := svc.AddComment(ctx, pub, core.AddCommentRequest{ThreadID: th.Thread.ID, Body: strings.Repeat("w", 250)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetThreadState(ctx, pub, core.ThreadStateRequest{ThreadID: th.Thread.ID, State: core.ThreadResolved}); err != nil {
		t.Fatal(err)
	}
	note, err := svc.CreateNote(ctx, pub, core.CreateNoteRequest{Version: "main", Prefix: "/r/pub/", Body: "Read me first\nbody"})
	if err != nil {
		t.Fatal(err)
	}
	types := []core.EventType{core.EventThreadCreated, core.EventCommentAdded, core.EventThreadStateChanged, core.EventNoteCreated}
	feed := func() map[core.EventType]api.ActivityItem {
		t.Helper()
		page, err := f.api.ListActivity(ctx, pub, api.ActivityQuery{Types: types, Repo: "r"})
		if err != nil {
			t.Fatal(err)
		}
		out := map[core.EventType]api.ActivityItem{}
		for _, it := range page.Items {
			out[it.Type] = it
		}
		if len(out) != 4 {
			t.Fatalf("activity has %d types, want 4", len(out))
		}
		return out
	}
	got := feed()
	for typ, want := range map[core.EventType]string{
		core.EventThreadCreated:      "First line of the thread",
		core.EventCommentAdded:       strings.Repeat("w", 200),
		core.EventThreadStateChanged: "",
		core.EventNoteCreated:        "Read me first",
	} {
		if got[typ].Title != want || got[typ].Repo != "r" {
			t.Errorf("%s: title %q repo %q, want %q, r", typ, got[typ].Title, got[typ].Repo, want)
		}
	}

	if _, err := svc.DeleteComment(ctx, pub, core.DeleteCommentRequest{CommentID: cm.ID}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteNote(ctx, pub, core.DeleteNoteRequest{NoteID: note.ID}); err != nil {
		t.Fatal(err)
	}
	got = feed()
	excerpt := func(raw json.RawMessage) any { return decodeData(t, raw)["excerpt"] }
	if it := got[core.EventCommentAdded]; it.Title != "" || excerpt(it.Data) != "" {
		t.Errorf("deleted comment: title %q data %s", it.Title, it.Data)
	}
	if it := got[core.EventNoteCreated]; it.Title != "" || excerpt(it.Data) != "" {
		t.Errorf("deleted note: title %q data %s", it.Title, it.Data)
	}
	if it := got[core.EventThreadCreated]; it.Title != "First line of the thread" || excerpt(it.Data) != "First line of the thread\nmore" {
		t.Errorf("live first comment: title %q data %s", it.Title, it.Data)
	}
	for _, e := range f.discEvents(t, pub) {
		d := decodeData(t, e.Data)
		switch e.Type {
		case core.EventCommentAdded, core.EventNoteCreated:
			if d["excerpt"] != "" {
				t.Errorf("GET /events %s after delete: %s", e.Type, e.Data)
			}
		case core.EventThreadCreated:
			if d["excerpt"] != "First line of the thread\nmore" {
				t.Errorf("GET /events thread.created: %s", e.Data)
			}
		}
	}
}

// A draft thread event is not shown when the draft cannot be checked: an
// error reading it fails GET /events (and is retried by webhook delivery),
// and with no way to read drafts at all it is shown to no one.
func TestDiscussionEventsDraftCheckFailsClosed(t *testing.T) {
	ctx := context.Background()
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	payload := `{"thread_id":"th_1","anchor":{"kind":"draft","draft_id":"d_1","rev":null},"paths":["/kb/a.md"],"comment_id":"cm_1","excerpt":"x"}`
	appendActor(t, es, core.EventThreadCreated, humanActor, payload, "d_1", nil, "/kb/a.md")
	top := keyAt([]string{"/"}, lvRestricted)
	if got := seen(t, a, top); len(got) != 0 {
		t.Errorf("no DraftTitles: a draft thread event is shown (%v)", keys(got))
	}
	withDrafts, err := store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}, Policy: kbPolicy(t), Drafts: fixedTitles{"d_1": "t"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := seen(t, withDrafts, top); len(got) != 1 {
		t.Errorf("readable draft: %d events, want 1", len(got))
	}
	failing, err := store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}, Policy: kbPolicy(t), Drafts: failingTitles{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := failing.ListEvents(ctx, top, api.EventQuery{Limit: 10}); err == nil {
		t.Error("GET /events succeeded although the draft could not be read")
	}
	if _, err := failing.ListActivity(ctx, top, api.ActivityQuery{Limit: 10}); err == nil {
		t.Error("GET /activity succeeded although the draft could not be read")
	}
}

type failingTitles struct{}

func (failingTitles) DraftTitles(context.Context, core.Caller, []string) (map[string]string, error) {
	return nil, context.DeadlineExceeded
}

func hexOf(h core.Hash) string {
	const digits = "0123456789abcdef"
	b := make([]byte, 0, 2*len(h))
	for _, x := range h {
		b = append(b, digits[x>>4], digits[x&15])
	}
	return string(b)
}
