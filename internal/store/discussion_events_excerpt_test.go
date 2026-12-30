package store_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/store"
)

// Follow-ups to the D51 events: the draft check is batched, the excerpt is
// what the comment or note says now on every read path (GET /events,
// GET /activity, webhook delivery), and a failed write leaves no event.

// countingTitles is fixedTitles that counts its calls and the ids asked.
type countingTitles struct {
	fixedTitles
	mu    sync.Mutex
	calls int
	ids   int
}

func (c *countingTitles) DraftTitles(ctx context.Context, cl core.Caller, ids []string) (map[string]string, error) {
	c.mu.Lock()
	c.calls++
	c.ids += len(ids)
	c.mu.Unlock()
	return c.fixedTitles.DraftTitles(ctx, cl, ids)
}

func (c *countingTitles) reset() {
	c.mu.Lock()
	c.calls, c.ids = 0, 0
	c.mu.Unlock()
}

// One page of GET /events or GET /activity asks DraftTitles once per batch
// of outbox rows for all the drafts its thread events name, not once per
// draft; the answers still decide per draft.
func TestDiscussionEventsDraftCheckBatched(t *testing.T) {
	ctx := context.Background()
	titles := &countingTitles{fixedTitles: fixedTitles{}}
	_, es, _ := newFilterAPI(t, kbPolicy(t))
	a, err := store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}, Policy: kbPolicy(t), Drafts: titles})
	if err != nil {
		t.Fatal(err)
	}
	const drafts, perDraft = 20, 3
	for d := 0; d < drafts; d++ {
		id := fmt.Sprintf("d_%02d", d)
		if d%2 == 0 {
			titles.fixedTitles[id] = "t" // even drafts readable
		}
		for i := 0; i < perDraft; i++ {
			payload := fmt.Sprintf(`{"thread_id":"th_%d","anchor":{"kind":"draft","draft_id":%q,"rev":null},"paths":["/kb/a.md"],"comment_id":"cm_%d_%d","excerpt":"x"}`, d, id, d, i)
			appendActor(t, es, core.EventCommentAdded, humanActor, payload, id, nil, "/kb/a.md")
		}
	}
	top := keyAt([]string{"/"}, lvRestricted)
	want := drafts / 2 * perDraft

	page, err := a.ListEvents(ctx, top, api.EventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != want {
		t.Errorf("GET /events: %d events, want %d", len(page.Events), want)
	}
	if titles.calls != 1 || titles.ids != drafts {
		t.Errorf("GET /events: DraftTitles called %d times for %d ids, want once for %d", titles.calls, titles.ids, drafts)
	}

	titles.reset()
	act, err := a.ListActivity(ctx, top, api.ActivityQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(act.Items) != want {
		t.Errorf("GET /activity: %d items, want %d", len(act.Items), want)
	}
	if titles.calls != 1 || titles.ids != drafts {
		t.Errorf("GET /activity: DraftTitles called %d times for %d ids, want once for %d", titles.calls, titles.ids, drafts)
	}

	// Several pages (limit 4: a batch is at most 4 rows, 2 drafts): the
	// result is the same, and the calls still go per batch.
	titles.reset()
	var got int
	after := int64(0)
	for {
		p, err := a.ListEvents(ctx, top, api.EventQuery{Limit: 4, After: after})
		if err != nil {
			t.Fatal(err)
		}
		got += len(p.Events)
		if p.NextAfter == after {
			break
		}
		after = p.NextAfter
	}
	if got != want {
		t.Errorf("paged GET /events: %d events, want %d", got, want)
	}
	// Each call asks for every not yet judged draft of its batch, so no
	// call asks for nothing and fewer calls are made than ids asked.
	if titles.calls == 0 || titles.ids <= titles.calls {
		t.Errorf("paged GET /events: %d DraftTitles calls for %d ids, want batches of several", titles.calls, titles.ids)
	}
}

// A webhook delivered after the comment or note was deleted carries the
// excerpt as "", as GET /events does; one delivered after an edit carries
// the edited text.
func TestDiscussionEventsWebhookExcerptFollowsComment(t *testing.T) {
	f := newDiscFixture(t)
	ctx, svc := f.ctx, f.svc
	pub := f.keys["pub"]
	secret := "token=hunter2 pasted by mistake"
	th, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/r/pub/y.md"}, Body: "opening"})
	if err != nil {
		t.Fatal(err)
	}
	cm, err := svc.AddComment(ctx, pub, core.AddCommentRequest{ThreadID: th.Thread.ID, Body: secret})
	if err != nil {
		t.Fatal(err)
	}
	note, err := svc.CreateNote(ctx, pub, core.CreateNoteRequest{Version: "main", Prefix: "/r/pub/", Body: secret})
	if err != nil {
		t.Fatal(err)
	}
	deliver := func(typ core.EventType) map[string]any {
		t.Helper()
		rows := f.outboxRows(t, typ)
		if len(rows) != 1 {
			t.Fatalf("%s: %d outbox rows", typ, len(rows))
		}
		ev, ok, err := f.acc.Visible(ctx, events.Webhook{KeyID: pub.KeyID}, rows[0])
		if err != nil || !ok {
			t.Fatalf("%s: Visible: %v %v", typ, ok, err)
		}
		if strings.Contains(string(ev.Payload), "hunter2") && decodeData(t, ev.Payload)["excerpt"] != secret {
			t.Errorf("%s: payload leaks text outside excerpt: %s", typ, ev.Payload)
		}
		return decodeData(t, ev.Payload)
	}
	// Before any change: delivered byte for byte as written.
	for _, typ := range []core.EventType{core.EventCommentAdded, core.EventNoteCreated} {
		row := f.outboxRows(t, typ)[0]
		ev, _, err := f.acc.Visible(ctx, events.Webhook{KeyID: pub.KeyID}, row)
		if err != nil {
			t.Fatal(err)
		}
		if string(ev.Payload) != string(row.Payload) {
			t.Errorf("%s: live event re-encoded: %s, stored %s", typ, ev.Payload, row.Payload)
		}
	}

	if _, err := svc.DeleteComment(ctx, pub, core.DeleteCommentRequest{CommentID: cm.ID}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteNote(ctx, pub, core.DeleteNoteRequest{NoteID: note.ID}); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []core.EventType{core.EventCommentAdded, core.EventNoteCreated} {
		if d := deliver(typ); d["excerpt"] != "" {
			t.Errorf("webhook %s after delete: excerpt %q", typ, d["excerpt"])
		}
	}
	if d := deliver(core.EventThreadCreated); d["excerpt"] != "opening" {
		t.Errorf("webhook thread.created (live): excerpt %q", d["excerpt"])
	}
}

// Editing a comment changes the excerpt GET /events, GET /activity and
// webhook delivery send to the edited text (first 280 characters), so an
// edit can take out what was pasted by mistake, as the title already did.
func TestDiscussionEventsExcerptFollowsEdit(t *testing.T) {
	f := newDiscFixture(t)
	ctx, svc := f.ctx, f.svc
	pub := f.keys["pub"]
	th, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/r/pub/y.md"},
		Body: "password=hunter2\nsorry"})
	if err != nil {
		t.Fatal(err)
	}
	cm, err := svc.AddComment(ctx, pub, core.AddCommentRequest{ThreadID: th.Thread.ID, Body: "api key AKIA-oops"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EditComment(ctx, pub, core.EditCommentRequest{CommentID: th.Thread.FirstComment.ID, Body: "redacted\nsorry"}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("é", 300)
	if _, err := svc.EditComment(ctx, pub, core.EditCommentRequest{CommentID: cm.ID, Body: long}); err != nil {
		t.Fatal(err)
	}
	want := map[core.EventType]string{
		core.EventThreadCreated: "redacted\nsorry",
		core.EventCommentAdded:  strings.Repeat("é", core.ExcerptLength),
	}
	check := func(where string, typ core.EventType, raw []byte) {
		t.Helper()
		if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "AKIA") {
			t.Errorf("%s %s still has the old text: %s", where, typ, raw)
		}
		if w, ok := want[typ]; ok {
			if got := decodeData(t, raw)["excerpt"]; got != w {
				t.Errorf("%s %s: excerpt %q, want %q", where, typ, got, w)
			}
		}
	}
	for _, e := range f.discEvents(t, pub) {
		check("GET /events", e.Type, e.Data)
	}
	page, err := f.api.ListActivity(ctx, pub, api.ActivityQuery{Types: []core.EventType{core.EventThreadCreated, core.EventCommentAdded}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("activity: %d items, want 2", len(page.Items))
	}
	for _, it := range page.Items {
		check("GET /activity", it.Type, it.Data)
		if it.Type == core.EventThreadCreated && it.Title != "redacted" {
			t.Errorf("activity title %q, want redacted", it.Title)
		}
	}
	for typ := range want {
		ev, ok, err := f.acc.Visible(ctx, events.Webhook{KeyID: pub.KeyID}, f.outboxRows(t, typ)[0])
		if err != nil || !ok {
			t.Fatalf("Visible %s: %v %v", typ, ok, err)
		}
		check("webhook", typ, ev.Payload)
	}
}

// A write that fails at commit, after its event row was inserted, leaves
// no event in the outbox (the event is part of the change's transaction),
// and neither does the change itself; the same write retried without the
// fault writes exactly one event.
func TestDiscussionEventsRolledBackWithFailedWrite(t *testing.T) {
	f := newDiscFixture(t)
	ctx, svc := f.ctx, f.svc
	pub := f.keys["pub"]
	exec := func(sql string) {
		t.Helper()
		if _, err := f.db.Pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// A deferred constraint trigger fires at COMMIT, after flushOutbox has
	// inserted the outbox row in the same transaction.
	exec(`CREATE FUNCTION hum_test_fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected commit failure'; END $$`)
	arm := func(op, table, when string) func() {
		t.Helper()
		exec(fmt.Sprintf(`CREATE CONSTRAINT TRIGGER hum_test_fail AFTER %s ON %s DEFERRABLE INITIALLY DEFERRED
		  FOR EACH ROW WHEN (%s) EXECUTE FUNCTION hum_test_fail()`, op, table, when))
		return func() { exec(`DROP TRIGGER hum_test_fail ON ` + table) }
	}
	count := func(typ core.EventType) int {
		t.Helper()
		return len(f.outboxRows(t, typ))
	}
	none := func(what string, typ core.EventType, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s succeeded although its commit was made to fail", what)
		}
		if n := count(typ); n != 0 {
			t.Errorf("%s failed (%v) but the outbox has %d %s rows", what, err, n, typ)
		}
	}

	disarm := arm("INSERT", "comments", `NEW.body = 'boom'`)
	_, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/r/pub/y.md"}, Body: "boom"})
	none("CreateThread", core.EventThreadCreated, err)
	var threads int
	if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM threads`).Scan(&threads); err != nil || threads != 0 {
		t.Errorf("threads after the failed create: %d (%v)", threads, err)
	}
	th, err := svc.CreateThread(ctx, pub, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/r/pub/y.md"}, Body: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.AddComment(ctx, pub, core.AddCommentRequest{ThreadID: th.Thread.ID, Body: "boom"})
	none("AddComment", core.EventCommentAdded, err)
	disarm()

	disarm = arm("UPDATE", "threads", `NEW.state IS DISTINCT FROM OLD.state`)
	_, err = svc.SetThreadState(ctx, pub, core.ThreadStateRequest{ThreadID: th.Thread.ID, State: core.ThreadResolved})
	none("SetThreadState", core.EventThreadStateChanged, err)
	disarm()

	disarm = arm("INSERT", "version_notes", `NEW.body = 'boom'`)
	_, err = svc.CreateNote(ctx, pub, core.CreateNoteRequest{Version: "main", Prefix: "/r/pub/", Body: "boom"})
	none("CreateNote", core.EventNoteCreated, err)
	disarm()

	// Without the fault each change writes its one event.
	if _, err := svc.AddComment(ctx, pub, core.AddCommentRequest{ThreadID: th.Thread.ID, Body: "boom"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetThreadState(ctx, pub, core.ThreadStateRequest{ThreadID: th.Thread.ID, State: core.ThreadResolved}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateNote(ctx, pub, core.CreateNoteRequest{Version: "main", Prefix: "/r/pub/", Body: "boom"}); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []core.EventType{core.EventThreadCreated, core.EventCommentAdded, core.EventThreadStateChanged, core.EventNoteCreated} {
		if n := count(typ); n != 1 {
			t.Errorf("%s: %d outbox rows after the retries, want 1", typ, n)
		}
	}
}
