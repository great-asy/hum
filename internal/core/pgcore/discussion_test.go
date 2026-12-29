package pgcore

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Discussion threads and comments (D51, #277) on a real PostgreSQL.

// discEnv: repo kb with /kb/a.md (five lines), /kb/docs/b.md, a binary
// /kb/bin.dat and /kb/secret/s.md on a concealed level (2).
type discEnv struct {
	*env
	writer core.Caller // read, write, merge on /kb/
	reader core.Caller // read on /kb/
	other  core.Caller // read on /other/ only
	seq    int64       // head after the seed
}

const fiveLines = "one\ntwo\nthree\nfour\nfive\n"

func newDiscEnv(t *testing.T) *discEnv {
	e := newEnv(t)
	e.repo("kb")
	e.repo("other")
	d := &discEnv{env: e}
	d.writer = e.agent("/kb/", "/other/")
	m := e.commit(d.writer, put("/kb/a.md", fiveLines), put("/kb/docs/b.md", "b\n"), put("/kb/bin.dat", "x\x00y"),
		put("/kb/secret/s.md", "secret\n"), put("/other/o.md", "o\n"))
	d.seq = m.Seq
	e.setPolicy("kb", m.Seq, true, nil, core.PolicyRule{Prefix: "/kb/secret/", Level: lv(2)})
	d.reader, _ = e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	d.other, _ = e.key(core.IssueKeyRequest{Paths: []string{"/other/"}, Ops: []core.Op{core.OpRead}})
	return d
}

func (d *discEnv) thread(c core.Caller, a core.ThreadAnchor, body string) core.ThreadDetail {
	d.t.Helper()
	td, err := d.svc.CreateThread(d.ctx, c, core.CreateThreadRequest{Anchor: a, Body: body})
	if err != nil {
		d.t.Fatalf("create thread %+v: %v", a, err)
	}
	return td
}

func lineAnchor(path, version string, from, to int) core.ThreadAnchor {
	return core.ThreadAnchor{Kind: core.AnchorLine, Path: path, Version: version, Lines: core.LineRange{From: from, To: to}}
}

func TestCreateThreadAnchors(t *testing.T) {
	d := newDiscEnv(t)
	main := "main@" + itoa(d.seq)

	// line on main: pinned to main@N, blob set, position current.
	td := d.thread(d.reader, lineAnchor("/kb/a.md", "main", 2, 3), "why two?")
	th := td.Thread
	if !strings.HasPrefix(th.ID, "th_") || th.Anchor.Version != main || th.Anchor.Blob != h(fiveLines) || th.State != core.ThreadOpen {
		t.Fatalf("line thread %+v", th)
	}
	if len(th.Paths) != 1 || th.Paths[0] != "/kb/a.md" || th.CommentCount != 1 || len(td.Comments) != 1 {
		t.Fatalf("line thread paths/comments %+v %+v", th, td.Comments)
	}
	if th.Position == nil || th.Position.State != core.PositionCurrent || th.Position.Lines != (core.LineRange{From: 2, To: 3}) || th.Position.At != main {
		t.Fatalf("position %+v", th.Position)
	}
	if c := td.Comments[0]; c.Body != "why two?" || c.PostedOn != main || c.Author.Principal != d.reader.Principal || c.Author.KeyID != d.reader.KeyID {
		t.Fatalf("first comment %+v", c)
	}

	// version anchor on a prefix.
	td = d.thread(d.reader, core.ThreadAnchor{Kind: core.AnchorVersion, Version: main, Prefix: "/kb/docs/"}, "release note")
	if a := td.Thread.Anchor; a.Version != main || a.Prefix != "/kb/docs/" || td.Thread.Paths[0] != "/kb/docs/" {
		t.Fatalf("version anchor %+v", td.Thread)
	}
	// path anchor, file and directory.
	td = d.thread(d.reader, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/docs/"}, "about docs")
	if td.Thread.Anchor.Path != "/kb/docs/" || td.Thread.Position != nil {
		t.Fatalf("path anchor %+v", td.Thread)
	}
	d.thread(d.reader, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/a.md"}, "about a")

	// draft anchor and a line in the draft (current revision pinned).
	dr := d.open(d.writer, "work", "/kb/docs/")
	w := d.write(d.writer, dr.Draft.ID, 0, put("/kb/docs/c.md", "c1\nc2\n"))
	td = d.thread(d.writer, core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: dr.Draft.ID}, "draft review")
	if a := td.Thread.Anchor; a.DraftID != dr.Draft.ID || a.Rev != 0 || td.Thread.Paths[0] != "/kb/docs/" {
		t.Fatalf("draft anchor %+v", td.Thread)
	}
	if td.Comments[0].PostedOn != "draft/"+dr.Draft.ID+"@r"+itoa(int64(w.Rev)) {
		t.Fatalf("posted_on %q", td.Comments[0].PostedOn)
	}
	td = d.thread(d.writer, lineAnchor("/kb/docs/c.md", "draft/"+dr.Draft.ID, 2, 2), "c2?")
	if a := td.Thread.Anchor; a.Version != "draft/"+dr.Draft.ID+"@r"+itoa(int64(w.Rev)) || a.DraftID != dr.Draft.ID {
		t.Fatalf("draft line anchor %+v", a)
	}
	if p := td.Thread.Position; p == nil || p.State != core.PositionCurrent {
		t.Fatalf("draft line position %+v", p)
	}
	// rev anchor
	td = d.thread(d.writer, core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: dr.Draft.ID, Rev: 1}, "rev 1")
	if td.Thread.Anchor.Rev != 1 {
		t.Fatalf("rev anchor %+v", td.Thread.Anchor)
	}

	// the audit log has the creates.
	if n := d.count(`SELECT count(*) FROM audit_log WHERE action = 'thread.create' AND result = 1`); n != 7 {
		t.Fatalf("thread.create audit entries = %d", n)
	}
}

func TestCreateThreadErrors(t *testing.T) {
	d := newDiscEnv(t)
	cases := []struct {
		name string
		c    core.Caller
		a    core.ThreadAnchor
		body string
		code apierr.Code
	}{
		{"empty body", d.reader, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/a.md"}, "", apierr.InvalidArgument},
		{"long body", d.reader, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/a.md"}, strings.Repeat("é", core.MaxCommentBody+1), apierr.InvalidArgument},
		{"bad kind", d.reader, core.ThreadAnchor{Kind: "file", Path: "/kb/a.md"}, "x", apierr.InvalidArgument},
		{"no draft id", d.reader, core.ThreadAnchor{Kind: core.AnchorDraft}, "x", apierr.InvalidArgument},
		{"lines reversed", d.reader, lineAnchor("/kb/a.md", "main", 3, 2), "x", apierr.InvalidArgument},
		{"lines past end", d.reader, lineAnchor("/kb/a.md", "main", 4, 9), "x", apierr.InvalidArgument},
		{"line version git", d.reader, lineAnchor("/kb/a.md", "git:abcdef1", 1, 1), "x", apierr.InvalidArgument},
		{"version anchor bare main", d.reader, core.ThreadAnchor{Kind: core.AnchorVersion, Version: "main", Prefix: "/kb/"}, "x", apierr.InvalidArgument},
		{"version anchor not main", d.reader, core.ThreadAnchor{Kind: core.AnchorVersion, Version: "draft/d_1", Prefix: "/kb/"}, "x", apierr.InvalidArgument},
		{"bad path", d.reader, core.ThreadAnchor{Kind: core.AnchorPath, Path: "kb/a.md"}, "x", apierr.InvalidPath},
		{"not text", d.reader, lineAnchor("/kb/bin.dat", "main", 1, 1), "x", apierr.NotText},
		{"uncovered path", d.other, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/a.md"}, "x", apierr.PathForbidden},
		{"uncovered line", d.other, lineAnchor("/kb/a.md", "main", 1, 1), "x", apierr.PathForbidden},
		{"concealed", d.reader, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/secret/s.md"}, "x", apierr.NotFound},
		{"missing path", d.reader, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/nope.md"}, "x", apierr.NotFound},
		{"missing dir", d.reader, core.ThreadAnchor{Kind: core.AnchorVersion, Version: "main@" + itoa(d.seq), Prefix: "/kb/nope/"}, "x", apierr.NotFound},
		{"version beyond head", d.reader, core.ThreadAnchor{Kind: core.AnchorVersion, Version: "main@999", Prefix: "/kb/"}, "x", apierr.NotFound},
		{"missing line file", d.reader, lineAnchor("/kb/nope.md", "main", 1, 1), "x", apierr.NotFound},
		{"missing draft", d.reader, core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: "d_01ARZ3NDEKTSV4RRFFQ69G5FAV"}, "x", apierr.NotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := d.svc.CreateThread(d.ctx, tc.c, core.CreateThreadRequest{Anchor: tc.a, Body: tc.body})
			wantCode(t, err, tc.code)
		})
	}
	// A draft the key may not read (another principal, no merge) is 404.
	carol, _ := d.key(core.IssueKeyRequest{Principal: "user:carol", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	dr := d.open(d.writer, "work", "/kb/docs/")
	_, err := d.svc.CreateThread(d.ctx, carol, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: dr.Draft.ID}, Body: "x"})
	wantCode(t, err, apierr.NotFound)
	_, err = d.svc.CreateThread(d.ctx, d.writer, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: dr.Draft.ID, Rev: 9}, Body: "x"})
	wantCode(t, err, apierr.NotFound)
	// A key without read.
	noRead, _ := d.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpIssue}})
	_, err = d.svc.CreateThread(d.ctx, noRead, core.CreateThreadRequest{Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/a.md"}, Body: "x"})
	wantCode(t, err, apierr.OpForbidden)
	if n := d.count(`SELECT count(*) FROM threads`); n != 0 {
		t.Fatalf("threads after errors = %d", n)
	}
}

func TestThreadVisibility(t *testing.T) {
	d := newDiscEnv(t)
	root := d.thread(d.admin, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/"}, "root of kb")
	docs := d.thread(d.reader, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/docs/"}, "docs")
	secret := d.thread(d.adminAt(2), core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/secret/s.md"}, "hidden")
	docsKey, _ := d.key(core.IssueKeyRequest{Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead}})

	// A key for /kb/docs/ sees the docs thread but not the one on /kb/
	// (not "some path under it"), nor the concealed one.
	for _, tc := range []struct {
		c    core.Caller
		id   string
		want bool
	}{
		{docsKey, docs.Thread.ID, true},
		{docsKey, root.Thread.ID, false},
		{d.reader, root.Thread.ID, true},
		{d.reader, secret.Thread.ID, false},
		{d.other, docs.Thread.ID, false},
	} {
		_, err := d.svc.GetThread(d.ctx, tc.c, core.GetThreadRequest{ThreadID: tc.id})
		if tc.want && err != nil {
			t.Fatalf("%s get %s: %v", tc.c.KeyID, tc.id, err)
		}
		if !tc.want {
			wantCode(t, err, apierr.NotFound)
		}
	}
	page, err := d.svc.ListThreads(d.ctx, docsKey, core.ListThreadsRequest{})
	must(t, err)
	if len(page.Threads) != 1 || page.Threads[0].ID != docs.Thread.ID {
		t.Fatalf("docs key lists %+v", page.Threads)
	}
	// A filter on a path the key cannot read is an empty list.
	page, err = d.svc.ListThreads(d.ctx, d.other, core.ListThreadsRequest{Path: "/kb/"})
	must(t, err)
	if len(page.Threads) != 0 {
		t.Fatalf("other key lists %+v", page.Threads)
	}
	// Unknown and malformed ids.
	_, err = d.svc.GetThread(d.ctx, d.reader, core.GetThreadRequest{ThreadID: "th_01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	wantCode(t, err, apierr.NotFound)
	_, err = d.svc.GetThread(d.ctx, d.reader, core.GetThreadRequest{ThreadID: "nope"})
	wantCode(t, err, apierr.InvalidArgument)

	// A draft thread needs the draft: carol may read /kb/docs/ but not the
	// writer's draft (another principal, no merge).
	carol, _ := d.key(core.IssueKeyRequest{Principal: "user:carol", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	dr := d.open(d.writer, "work", "/kb/docs/")
	dt := d.thread(d.writer, core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: dr.Draft.ID}, "mine")
	if _, err := d.svc.GetThread(d.ctx, carol, core.GetThreadRequest{ThreadID: docs.Thread.ID}); err != nil {
		t.Fatal(err)
	}
	_, err = d.svc.GetThread(d.ctx, carol, core.GetThreadRequest{ThreadID: dt.Thread.ID})
	wantCode(t, err, apierr.NotFound)
	if _, err := d.svc.GetThread(d.ctx, d.writer, core.GetThreadRequest{ThreadID: dt.Thread.ID}); err != nil {
		t.Fatal(err)
	}
	// After a policy change the thread on a path that became concealed
	// disappears (decided now, not when it was created).
	d.setPolicy("kb", d.seq+1, true, nil, core.PolicyRule{Prefix: "/kb/secret/", Level: lv(2)}, core.PolicyRule{Prefix: "/kb/docs/", Level: lv(2)})
	_, err = d.svc.GetThread(d.ctx, d.reader, core.GetThreadRequest{ThreadID: docs.Thread.ID})
	wantCode(t, err, apierr.NotFound)
}

func TestListThreadsFiltersAndPages(t *testing.T) {
	d := newDiscEnv(t)
	main := "main@" + itoa(d.seq)
	sess, _ := d.key(core.IssueKeyRequest{Kind: core.KeySession, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead},
		AgentSession: "s-list", ExpiresIn: time.Hour})
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, d.thread(d.reader, lineAnchor("/kb/a.md", "main", i+1, i+1), "line "+itoa(int64(i))).Thread.ID)
	}
	ids = append(ids, d.thread(sess, core.ThreadAnchor{Kind: core.AnchorVersion, Version: main, Prefix: "/kb/docs/"}, "v").Thread.ID)
	ids = append(ids, d.thread(d.admin, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/docs/b.md"}, "p").Thread.ID)

	list := func(req core.ListThreadsRequest) []string {
		t.Helper()
		p, err := d.svc.ListThreads(d.ctx, d.reader, req)
		must(t, err)
		var out []string
		for _, th := range p.Threads {
			out = append(out, th.ID)
		}
		return out
	}
	// newest first, paged by thread id.
	var all []string
	cur := ""
	for {
		p, err := d.svc.ListThreads(d.ctx, d.reader, core.ListThreadsRequest{Page: core.Page{Cursor: cur, Limit: 3}})
		must(t, err)
		for _, th := range p.Threads {
			all = append(all, th.ID)
			if th.FirstComment == nil || th.LastComment == nil || th.CommentCount != 1 {
				t.Fatalf("summary %+v", th)
			}
		}
		if p.NextCursor == "" {
			break
		}
		cur = p.NextCursor
	}
	if len(all) != 7 || all[0] != ids[6] || all[6] != ids[0] {
		t.Fatalf("paged %v, created %v", all, ids)
	}
	if got := list(core.ListThreadsRequest{Kinds: []core.AnchorKind{core.AnchorLine}}); len(got) != 5 {
		t.Fatalf("kind=line %v", got)
	}
	if got := list(core.ListThreadsRequest{Path: "/kb/docs/"}); len(got) != 2 {
		t.Fatalf("path=/kb/docs/ %v", got)
	}
	if got := list(core.ListThreadsRequest{Path: "/kb/a.md"}); len(got) != 5 {
		t.Fatalf("path=/kb/a.md %v", got)
	}
	if got := list(core.ListThreadsRequest{Version: main}); len(got) != 6 {
		t.Fatalf("version %v", got)
	}
	if got := list(core.ListThreadsRequest{Session: "s-list"}); len(got) != 1 || got[0] != ids[5] {
		t.Fatalf("session %v", got)
	}
	if got := list(core.ListThreadsRequest{Author: "user:nobody"}); len(got) != 0 {
		t.Fatalf("author %v", got)
	}
	resolved := ids[0]
	_, err := d.svc.SetThreadState(d.ctx, d.reader, core.ThreadStateRequest{ThreadID: resolved, State: core.ThreadResolved})
	must(t, err)
	if got := list(core.ListThreadsRequest{State: core.ThreadResolved}); len(got) != 1 || got[0] != resolved {
		t.Fatalf("state=resolved %v", got)
	}
	if got := list(core.ListThreadsRequest{State: core.ThreadOpen}); len(got) != 6 {
		t.Fatalf("state=open %v", got)
	}
	future := time.Now().Add(time.Hour)
	if got := list(core.ListThreadsRequest{UpdatedAfter: &future}); len(got) != 0 {
		t.Fatalf("updated_after future %v", got)
	}
	for _, bad := range []core.ListThreadsRequest{{Version: "main"}, {Kinds: []core.AnchorKind{"x"}}, {State: "closed"}, {Page: core.Page{Cursor: "zz"}}, {Path: "nope"}} {
		_, err := d.svc.ListThreads(d.ctx, d.reader, bad)
		if err == nil {
			t.Fatalf("%+v: no error", bad)
		}
	}
}

func TestCommentsResolveEditDelete(t *testing.T) {
	d := newDiscEnv(t)
	// Two session keys of the same principal, and the person's own key.
	s1, _ := d.key(core.IssueKeyRequest{Kind: core.KeySession, Principal: "user:ann", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, AgentSession: "s1", ExpiresIn: time.Hour})
	s2, _ := d.key(core.IssueKeyRequest{Kind: core.KeySession, Principal: "user:ann", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, AgentSession: "s2", ExpiresIn: time.Hour})
	ann, _ := d.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:ann", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	bob, _ := d.key(core.IssueKeyRequest{Kind: core.KeyPerson, Principal: "user:bob", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})

	td := d.thread(s1, core.ThreadAnchor{Kind: core.AnchorPath, Path: "/kb/a.md"}, "start")
	id := td.Thread.ID

	// Reply: any key that sees the thread; not one that does not.
	reply, err := d.svc.AddComment(d.ctx, bob, core.AddCommentRequest{ThreadID: id, Body: "reply"})
	must(t, err)
	if reply.ThreadID != id || reply.Author.Principal != "user:bob" || reply.PostedOn != "main@"+itoa(d.seq) {
		t.Fatalf("reply %+v", reply)
	}
	_, err = d.svc.AddComment(d.ctx, d.other, core.AddCommentRequest{ThreadID: id, Body: "x"})
	wantCode(t, err, apierr.NotFound)
	_, err = d.svc.AddComment(d.ctx, bob, core.AddCommentRequest{ThreadID: id, Body: ""})
	wantCode(t, err, apierr.InvalidArgument)
	_, err = d.svc.AddComment(d.ctx, bob, core.AddCommentRequest{ThreadID: "th_01ARZ3NDEKTSV4RRFFQ69G5FAV", Body: "x"})
	wantCode(t, err, apierr.NotFound)

	// Resolve: bob (read only, not the starter) may not; another session
	// of ann may not; the writer may (write on /kb/a.md); the starter may.
	_, err = d.svc.SetThreadState(d.ctx, bob, core.ThreadStateRequest{ThreadID: id, State: core.ThreadResolved})
	ce := wantCode(t, err, apierr.OpForbidden)
	if det, ok := ce.Details.(*core.PathForbiddenDetails); !ok || det.Need != core.OpWrite {
		t.Fatalf("details %+v", ce.Details)
	}
	_, err = d.svc.SetThreadState(d.ctx, s2, core.ThreadStateRequest{ThreadID: id, State: core.ThreadResolved})
	wantCode(t, err, apierr.OpForbidden)
	_, err = d.svc.SetThreadState(d.ctx, d.other, core.ThreadStateRequest{ThreadID: id, State: core.ThreadResolved})
	wantCode(t, err, apierr.NotFound)
	_, err = d.svc.SetThreadState(d.ctx, s1, core.ThreadStateRequest{ThreadID: id, State: "closed"})
	wantCode(t, err, apierr.InvalidArgument)
	th, err := d.svc.SetThreadState(d.ctx, d.writer, core.ThreadStateRequest{ThreadID: id, State: core.ThreadResolved})
	must(t, err)
	if th.State != core.ThreadResolved || th.ResolvedBy == nil || th.ResolvedBy.KeyID != d.writer.KeyID || th.ResolvedAt == nil || th.CommentCount != 2 {
		t.Fatalf("resolved %+v", th)
	}
	// Resolving again changes nothing; replying keeps it resolved.
	th, err = d.svc.SetThreadState(d.ctx, s1, core.ThreadStateRequest{ThreadID: id, State: core.ThreadResolved})
	must(t, err)
	if th.State != core.ThreadResolved || th.ResolvedBy.KeyID != d.writer.KeyID {
		t.Fatalf("resolve again %+v", th)
	}
	if n := d.count(`SELECT count(*) FROM audit_log WHERE action = 'thread.resolve' AND result = 3`); n != 1 {
		t.Fatalf("unchanged resolve audit = %d", n)
	}
	if n := d.count(`SELECT count(*) FROM audit_log WHERE action = 'thread.resolve' AND result = 2`); n != 2 {
		t.Fatalf("denied resolve audit = %d", n)
	}
	_, err = d.svc.AddComment(d.ctx, bob, core.AddCommentRequest{ThreadID: id, Body: "after"})
	must(t, err)
	th, err = d.svc.SetThreadState(d.ctx, ann, core.ThreadStateRequest{ThreadID: id, State: core.ThreadOpen})
	must(t, err)
	if th.State != core.ThreadOpen || th.ResolvedBy != nil || th.ResolvedAt != nil || th.CommentCount != 3 {
		t.Fatalf("reopened %+v", th)
	}

	first := td.Comments[0].ID
	// Edit: the author (session s1) or the person (ann); not s2, not bob.
	_, err = d.svc.EditComment(d.ctx, s2, core.EditCommentRequest{CommentID: first, Body: "s2"})
	wantCode(t, err, apierr.OpForbidden)
	_, err = d.svc.EditComment(d.ctx, bob, core.EditCommentRequest{CommentID: first, Body: "bob"})
	wantCode(t, err, apierr.OpForbidden)
	_, err = d.svc.EditComment(d.ctx, d.other, core.EditCommentRequest{CommentID: first, Body: "x"})
	wantCode(t, err, apierr.NotFound)
	_, err = d.svc.EditComment(d.ctx, s1, core.EditCommentRequest{CommentID: first, Body: ""})
	wantCode(t, err, apierr.InvalidArgument)
	_, err = d.svc.EditComment(d.ctx, s1, core.EditCommentRequest{CommentID: "cm_01ARZ3NDEKTSV4RRFFQ69G5FAV", Body: "x"})
	wantCode(t, err, apierr.NotFound)
	cm, err := d.svc.EditComment(d.ctx, s1, core.EditCommentRequest{CommentID: first, Body: "start, edited"})
	must(t, err)
	if cm.Body != "start, edited" || cm.EditedAt == nil {
		t.Fatalf("edited %+v", cm)
	}
	cm, err = d.svc.EditComment(d.ctx, ann, core.EditCommentRequest{CommentID: first, Body: "fixed by ann"})
	must(t, err)
	if cm.Body != "fixed by ann" {
		t.Fatalf("edited by person %+v", cm)
	}
	// A comment written by the person is not editable by her session.
	_, err = d.svc.EditComment(d.ctx, s1, core.EditCommentRequest{CommentID: reply.ID, Body: "x"})
	wantCode(t, err, apierr.OpForbidden)

	// Delete: bob deletes his reply; s2 may not delete s1's; admin may.
	_, err = d.svc.DeleteComment(d.ctx, s2, core.DeleteCommentRequest{CommentID: first})
	ce = wantCode(t, err, apierr.OpForbidden)
	if det, ok := ce.Details.(*core.PathForbiddenDetails); !ok || det.Need != core.OpAdmin {
		t.Fatalf("delete details %+v", ce.Details)
	}
	cm, err = d.svc.DeleteComment(d.ctx, bob, core.DeleteCommentRequest{CommentID: reply.ID})
	must(t, err)
	if !cm.Deleted || cm.Body != "" {
		t.Fatalf("tombstone %+v", cm)
	}
	cm, err = d.svc.DeleteComment(d.ctx, bob, core.DeleteCommentRequest{CommentID: reply.ID})
	must(t, err)
	if !cm.Deleted {
		t.Fatalf("delete again %+v", cm)
	}
	_, err = d.svc.DeleteComment(d.ctx, d.admin, core.DeleteCommentRequest{CommentID: first})
	must(t, err)
	_, err = d.svc.EditComment(d.ctx, s1, core.EditCommentRequest{CommentID: first, Body: "x"})
	wantCode(t, err, apierr.InvalidArgument)
	_, err = d.svc.DeleteComment(d.ctx, d.other, core.DeleteCommentRequest{CommentID: first})
	wantCode(t, err, apierr.NotFound)

	// GetThread: tombstones stay in order; count leaves them out; paging.
	got, err := d.svc.GetThread(d.ctx, bob, core.GetThreadRequest{ThreadID: id, Page: core.Page{Limit: 2}})
	must(t, err)
	if len(got.Comments) != 2 || got.Comments[0].ID != first || !got.Comments[0].Deleted || !got.Comments[1].Deleted || got.NextCursor == "" {
		t.Fatalf("page 1 %+v", got)
	}
	if got.Thread.CommentCount != 1 || got.Thread.FirstComment.ID != first || got.Thread.LastComment.Body != "after" {
		t.Fatalf("summary %+v", got.Thread)
	}
	got, err = d.svc.GetThread(d.ctx, bob, core.GetThreadRequest{ThreadID: id, Page: core.Page{Cursor: got.NextCursor, Limit: 2}})
	must(t, err)
	if len(got.Comments) != 1 || got.Comments[0].Body != "after" || got.NextCursor != "" {
		t.Fatalf("page 2 %+v", got)
	}
	for _, action := range []string{"comment.add", "comment.edit", "comment.delete", "thread.reopen"} {
		if n := d.count(`SELECT count(*) FROM audit_log WHERE action = $1 AND result = 1`, action); n == 0 {
			t.Fatalf("no %s audit entry", action)
		}
	}
}

func TestDraftOwnerResolves(t *testing.T) {
	d := newDiscEnv(t)
	dr := d.open(d.writer, "work", "/kb/docs/")
	merger, _ := d.key(core.IssueKeyRequest{Principal: "user:rev", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	td := d.thread(merger, core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: dr.Draft.ID}, "please fix")
	if _, err := d.svc.SetThreadState(d.ctx, d.writer, core.ThreadStateRequest{ThreadID: td.Thread.ID, State: core.ThreadResolved}); err != nil {
		t.Fatalf("draft owner resolves: %v", err)
	}
}

func TestLinePositions(t *testing.T) {
	d := newDiscEnv(t)
	td := d.thread(d.reader, lineAnchor("/kb/a.md", "main", 3, 4), "three and four")
	id := td.Thread.ID
	pos := func(at string) core.LinePosition {
		t.Helper()
		got, err := d.svc.GetThread(d.ctx, d.reader, core.GetThreadRequest{ThreadID: id, At: at})
		must(t, err)
		if got.Thread.Position == nil {
			t.Fatal("no position")
		}
		if got.Thread.Anchor.Lines != (core.LineRange{From: 3, To: 4}) || got.Thread.Anchor.Blob != h(fiveLines) {
			t.Fatalf("origin changed %+v", got.Thread.Anchor)
		}
		return *got.Thread.Position
	}
	// Two lines inserted above: moved.
	m := d.commit(d.writer, modify("/kb/a.md", h(fiveLines), "zero\nhalf\n"+fiveLines))
	if p := pos(""); p.State != core.PositionMoved || p.Lines != (core.LineRange{From: 5, To: 6}) || p.At != "main@"+itoa(m.Seq) {
		t.Fatalf("after insert %+v", p)
	}
	// The origin version still answers current.
	if p := pos("main@" + itoa(d.seq)); p.State != core.PositionCurrent || p.Lines.From != 3 {
		t.Fatalf("at origin %+v", p)
	}
	// A line below changed: still moved.
	m2 := d.commit(d.writer, modify("/kb/a.md", h("zero\nhalf\n"+fiveLines), "zero\nhalf\none\ntwo\nthree\nfour\nFIVE\n"))
	if p := pos(""); p.State != core.PositionMoved || p.Lines.From != 5 {
		t.Fatalf("after change below %+v", p)
	}
	// A line inside changed: outdated, changed.
	d.commit(d.writer, modify("/kb/a.md", h("zero\nhalf\none\ntwo\nthree\nfour\nFIVE\n"), "zero\nhalf\none\ntwo\nTHREE\nfour\nFIVE\n"))
	if p := pos(""); p.State != core.PositionOutdated || p.Reason != core.OutdatedChanged {
		t.Fatalf("after change inside %+v", p)
	}
	if p := pos("main@" + itoa(m2.Seq)); p.State != core.PositionMoved {
		t.Fatalf("at m2 %+v", p)
	}
	// Deleted: outdated, deleted.
	d.commit(d.writer, core.Change{Path: "/kb/a.md", Op: core.OpDelete, BaseBlob: d.blobOf(d.writer, "/kb/a.md")})
	if p := pos(""); p.State != core.PositionOutdated || p.Reason != core.OutdatedDeleted {
		t.Fatalf("after delete %+v", p)
	}
	// A version or draft that does not exist, or that the key may not
	// see: this thread cannot be placed there (outdated, pruned); neither
	// GetThread nor ListThreads is refused for it.
	for _, at := range []string{"main@999", "draft/d_01ARZ3NDEKTSV4RRFFQ69G5FAV"} {
		if p := pos(at); p.State != core.PositionOutdated || p.Reason != core.OutdatedPruned || p.At != at {
			t.Fatalf("at %s: %+v", at, p)
		}
		page, err := d.svc.ListThreads(d.ctx, d.reader, core.ListThreadsRequest{At: at})
		must(t, err)
		if len(page.Threads) != 1 || page.Threads[0].Position == nil || page.Threads[0].Position.Reason != core.OutdatedPruned {
			t.Fatalf("list at %s: %+v", at, page.Threads)
		}
	}
	// An at that is not a version at all is the request's error, even when
	// no line thread is listed.
	for _, at := range []string{"nope", "tag:v1", "main@x"} {
		_, err := d.svc.GetThread(d.ctx, d.reader, core.GetThreadRequest{ThreadID: id, At: at})
		wantCode(t, err, apierr.InvalidArgument)
		_, err = d.svc.ListThreads(d.ctx, d.reader, core.ListThreadsRequest{Kinds: []core.AnchorKind{core.AnchorPath}, At: at})
		wantCode(t, err, apierr.InvalidArgument)
	}

	if f, to, ok := mapLines([]byte("a\nb\nc\n"), []byte("a\nX\nb\nc\n"), 1, 3); ok {
		t.Fatalf("insert inside the range mapped to %d-%d", f, to)
	}
	if f, to, ok := mapLines([]byte("a\nb\nc\n"), []byte("a\nb\nc\nd\n"), 2, 3); !ok || f != 2 || to != 3 {
		t.Fatalf("append below: %d-%d %v", f, to, ok)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
