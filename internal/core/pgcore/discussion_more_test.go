package pgcore

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// More of D51 (#277 review): draft line positions, the pruned and not_text
// reasons, the list scan cap, and resolving with a write key.

// TestDraftLinePositionDefault: a line anchor in a draft is placed, by
// default, at the draft's current revision; at its own revision it is
// current; on main, where the file does not exist, it is deleted. Two
// threads on the same file get their own lines from one diff.
func TestDraftLinePositionDefault(t *testing.T) {
	d := newDiscEnv(t)
	dr := d.open(d.writer, "work", "/kb/docs/")
	id := dr.Draft.ID
	const c1 = "c1\nc2\nc3\n"
	w1 := d.write(d.writer, id, 0, put("/kb/docs/c.md", c1))
	first := d.thread(d.writer, lineAnchor("/kb/docs/c.md", "draft/"+id, 2, 3), "c2 and c3").Thread
	second := d.thread(d.writer, lineAnchor("/kb/docs/c.md", "draft/"+id, 1, 1), "c1").Thread
	r1 := "draft/" + id + "@r" + itoa(int64(w1.Rev))
	if first.Anchor.Version != r1 || first.Position == nil || first.Position.State != core.PositionCurrent || first.Position.At != r1 {
		t.Fatalf("created %+v %+v", first.Anchor, first.Position)
	}

	// A line inserted on top in the next revision.
	w2 := d.write(d.writer, id, w1.Rev, modify("/kb/docs/c.md", h(c1), "c0\n"+c1))
	r2 := "draft/" + id + "@r" + itoa(int64(w2.Rev))
	got, err := d.svc.GetThread(d.ctx, d.writer, core.GetThreadRequest{ThreadID: first.ID})
	must(t, err)
	if p := got.Thread.Position; p == nil || p.State != core.PositionMoved || p.Lines != (core.LineRange{From: 3, To: 4}) || p.At != r2 {
		t.Fatalf("default at, after insert: %+v", p)
	}
	if got.Thread.Anchor.Version != r1 || got.Thread.Anchor.Lines != (core.LineRange{From: 2, To: 3}) {
		t.Fatalf("anchor moved %+v", got.Thread.Anchor)
	}
	page, err := d.svc.ListThreads(d.ctx, d.writer, core.ListThreadsRequest{DraftID: id})
	must(t, err)
	want := map[string]core.LineRange{first.ID: {From: 3, To: 4}, second.ID: {From: 2, To: 2}}
	if len(page.Threads) != 2 {
		t.Fatalf("list %+v", page.Threads)
	}
	for _, th := range page.Threads {
		if p := th.Position; p == nil || p.State != core.PositionMoved || p.Lines != want[th.ID] || p.At != r2 {
			t.Fatalf("list %s: %+v", th.ID, p)
		}
	}
	// At its own revision: current. On main: the file is not there.
	got, err = d.svc.GetThread(d.ctx, d.writer, core.GetThreadRequest{ThreadID: first.ID, At: r1})
	must(t, err)
	if p := got.Thread.Position; p.State != core.PositionCurrent || p.Lines != (core.LineRange{From: 2, To: 3}) {
		t.Fatalf("at %s: %+v", r1, p)
	}
	got, err = d.svc.GetThread(d.ctx, d.writer, core.GetThreadRequest{ThreadID: first.ID, At: "main"})
	must(t, err)
	if p := got.Thread.Position; p.State != core.PositionOutdated || p.Reason != core.OutdatedDeleted {
		t.Fatalf("at main: %+v", p)
	}
}

// TestLinePositionPrunedAndNotText: the file became binary (not_text); the
// origin content was reclaimed (pruned).
func TestLinePositionPrunedAndNotText(t *testing.T) {
	d := newDiscEnv(t)
	const docs = "b\n"
	notText := d.thread(d.reader, lineAnchor("/kb/docs/b.md", "main", 1, 1), "b").Thread
	pruned := d.thread(d.reader, lineAnchor("/kb/a.md", "main", 3, 4), "three and four").Thread
	d.commit(d.writer, modify("/kb/docs/b.md", h(docs), "b\x00binary"), modify("/kb/a.md", h(fiveLines), "zero\n"+fiveLines))
	pos := func(id string) core.LinePosition {
		t.Helper()
		got, err := d.svc.GetThread(d.ctx, d.reader, core.GetThreadRequest{ThreadID: id})
		must(t, err)
		if got.Thread.Position == nil {
			t.Fatal("no position")
		}
		return *got.Thread.Position
	}
	if p := pos(notText.ID); p.State != core.PositionOutdated || p.Reason != core.OutdatedNotText {
		t.Fatalf("binary now: %+v", p)
	}
	if p := pos(pruned.ID); p.State != core.PositionMoved || p.Lines != (core.LineRange{From: 4, To: 5}) {
		t.Fatalf("before reclaim: %+v", p)
	}
	origin := h(fiveLines)
	if _, err := d.pool.Exec(d.ctx, `UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1`, origin[:]); err != nil {
		t.Fatal(err)
	}
	if p := pos(pruned.ID); p.State != core.PositionOutdated || p.Reason != core.OutdatedPruned {
		t.Fatalf("origin reclaimed: %+v", p)
	}
	page, err := d.svc.ListThreads(d.ctx, d.reader, core.ListThreadsRequest{Kinds: []core.AnchorKind{core.AnchorLine}})
	must(t, err)
	reasons := map[string]string{}
	for _, th := range page.Threads {
		reasons[th.ID] = th.Position.Reason
	}
	if reasons[notText.ID] != core.OutdatedNotText || reasons[pruned.ID] != core.OutdatedPruned {
		t.Fatalf("list reasons %v", reasons)
	}
}

// TestListThreadsScanCap: a key that sees few threads among many gets a
// page cut at listScanCap rows looked at, with a cursor; following the
// cursors reaches every thread it sees, each once.
func TestListThreadsScanCap(t *testing.T) {
	d := newDiscEnv(t)
	n := listScanCap + 250
	// Ids sort as created: th_000…1 oldest, visible; then n the reader
	// cannot see (/other/); then one more it sees, newest.
	ins := func(from, to int, path string) {
		t.Helper()
		if _, err := d.pool.Exec(d.ctx, `INSERT INTO threads (thread_id, anchor_kind, path, paths, principal, actor, created_at, last_activity_at)
		    SELECT 'th_' || lpad(i::text, 26, '0'), 4, $3::text, ARRAY[$3::text], 'user:x', '{"principal": "user:x"}'::jsonb, now(), now()
		    FROM generate_series($1::int, $2::int) i`, from, to, path); err != nil {
			t.Fatal(err)
		}
	}
	ins(1, 1, "/kb/a.md")
	ins(2, n+1, "/other/o.md")
	ins(n+2, n+2, "/kb/docs/b.md")
	id := func(i int) string {
		s := itoa(int64(i))
		for len(s) < 26 {
			s = "0" + s
		}
		return "th_" + s
	}

	var seen []string
	pages, cur := 0, ""
	for {
		p, err := d.svc.ListThreads(d.ctx, d.reader, core.ListThreadsRequest{Page: core.Page{Cursor: cur, Limit: 10}})
		must(t, err)
		pages++
		if pages == 1 && (len(p.Threads) != 1 || p.NextCursor == "") {
			t.Fatalf("first page: %d threads, cursor %q; want the newest and a cursor (scan cap)", len(p.Threads), p.NextCursor)
		}
		for _, th := range p.Threads {
			seen = append(seen, th.ID)
		}
		if p.NextCursor == "" {
			break
		}
		if pages > 5 {
			t.Fatal("cursor does not move on")
		}
		cur = p.NextCursor
	}
	if len(seen) != 2 || seen[0] != id(n+2) || seen[1] != id(1) {
		t.Fatalf("seen %v over %d pages", seen, pages)
	}
	// The other key sees the n in between, newest first, across pages.
	total := 0
	cur = ""
	for {
		p, err := d.svc.ListThreads(d.ctx, d.other, core.ListThreadsRequest{Page: core.Page{Cursor: cur, Limit: 1000}})
		must(t, err)
		total += len(p.Threads)
		if p.NextCursor == "" {
			break
		}
		cur = p.NextCursor
	}
	if total != n {
		t.Fatalf("other key saw %d, want %d", total, n)
	}
}

// TestWriteKeyResolves: a key with write on the thread's paths may resolve
// and reopen it although it neither started it nor owns a draft (D51).
func TestWriteKeyResolves(t *testing.T) {
	d := newDiscEnv(t)
	wally, _ := d.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:wally", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite}})
	for _, a := range []core.ThreadAnchor{
		{Kind: core.AnchorPath, Path: "/kb/a.md"},
		lineAnchor("/kb/a.md", "main", 1, 2),
		{Kind: core.AnchorVersion, Version: "main@" + itoa(d.seq), Prefix: "/kb/docs/"},
	} {
		th := d.thread(d.reader, a, "started by the reader").Thread
		got, err := d.svc.SetThreadState(d.ctx, wally, core.ThreadStateRequest{ThreadID: th.ID, State: core.ThreadResolved})
		must(t, err)
		if got.State != core.ThreadResolved || got.ResolvedBy == nil || got.ResolvedBy.Principal != "user:wally" || got.ResolvedBy.KeyID != wally.KeyID {
			t.Fatalf("%s: resolved %+v", a.Kind, got)
		}
		got, err = d.svc.SetThreadState(d.ctx, wally, core.ThreadStateRequest{ThreadID: th.ID, State: core.ThreadOpen})
		must(t, err)
		if got.State != core.ThreadOpen {
			t.Fatalf("%s: reopened %+v", a.Kind, got)
		}
	}
	if n := d.count(`SELECT count(*) FROM audit_log WHERE action IN ('thread.resolve', 'thread.reopen') AND result = 1 AND key_id = $1`, wally.KeyID); n != 6 {
		t.Fatalf("wally's resolve and reopen audit entries = %d", n)
	}
	// The same key without write may not.
	rita, _ := d.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:rita", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	th := d.thread(d.reader, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/a.md"}, "x").Thread
	_, err := d.svc.SetThreadState(d.ctx, rita, core.ThreadStateRequest{ThreadID: th.ID, State: core.ThreadResolved})
	wantCode(t, err, apierr.OpForbidden)
}
