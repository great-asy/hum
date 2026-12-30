package pgcore

import (
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Version notes (D51, #277) on a real PostgreSQL.

func (d *discEnv) note(c core.Caller, version, prefix, body string) core.VersionNote {
	d.t.Helper()
	n, err := d.svc.CreateNote(d.ctx, c, core.CreateNoteRequest{Version: version, Prefix: prefix, Body: body})
	if err != nil {
		d.t.Fatalf("create note %s %s: %v", version, prefix, err)
	}
	return n
}

func TestCreateNote(t *testing.T) {
	d := newDiscEnv(t)
	n := d.note(d.writer, "main", "/kb/docs/", "R1 lands here")
	if !strings.HasPrefix(n.ID, "vn_") || n.Seq != d.seq || n.Prefix != "/kb/docs/" || n.Author.KeyID != d.writer.KeyID {
		t.Fatalf("note %+v", n)
	}
	// An older version, and a file prefix.
	n = d.note(d.writer, "main@"+itoa(d.seq), "/kb/a.md", "about a")
	if n.Seq != d.seq {
		t.Fatalf("pinned %+v", n)
	}
	if c := d.count(`SELECT count(*) FROM audit_log WHERE action = 'note.create' AND result = 1`); c != 2 {
		t.Fatalf("note.create audit = %d", c)
	}

	readOnlySecret := d.leveled(2, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	cases := []struct {
		name string
		c    core.Caller
		req  core.CreateNoteRequest
		code apierr.Code
	}{
		{"no version", d.writer, core.CreateNoteRequest{Prefix: "/kb/", Body: "x"}, apierr.InvalidArgument},
		{"draft version", d.writer, core.CreateNoteRequest{Version: "draft/d_1", Prefix: "/kb/", Body: "x"}, apierr.InvalidArgument},
		{"empty body", d.writer, core.CreateNoteRequest{Version: "main", Prefix: "/kb/", Body: ""}, apierr.InvalidArgument},
		{"long body", d.writer, core.CreateNoteRequest{Version: "main", Prefix: "/kb/", Body: strings.Repeat("x", core.MaxNoteBody+1)}, apierr.InvalidArgument},
		{"bad prefix", d.writer, core.CreateNoteRequest{Version: "main", Prefix: "kb/", Body: "x"}, apierr.InvalidPath},
		// read first: not covered is 403, concealed is 404.
		{"uncovered", d.other, core.CreateNoteRequest{Version: "main", Prefix: "/kb/", Body: "x"}, apierr.PathForbidden},
		{"concealed", d.writer, core.CreateNoteRequest{Version: "main", Prefix: "/kb/secret/", Body: "x"}, apierr.NotFound},
		// then exists: the same 404.
		{"missing", d.writer, core.CreateNoteRequest{Version: "main", Prefix: "/kb/nope/", Body: "x"}, apierr.NotFound},
		{"beyond head", d.writer, core.CreateNoteRequest{Version: "main@999", Prefix: "/kb/", Body: "x"}, apierr.NotFound},
		// then write. A key without the write op is stopped by the
		// access layer (x-hum-ops: write) before core; core answers
		// OP_FORBIDDEN too, after the read and exists checks.
		{"read only", d.reader, core.CreateNoteRequest{Version: "main", Prefix: "/kb/docs/", Body: "x"}, apierr.OpForbidden},
		{"read only, missing", d.reader, core.CreateNoteRequest{Version: "main", Prefix: "/kb/nope/", Body: "x"}, apierr.NotFound},
		{"read only on a level", readOnlySecret, core.CreateNoteRequest{Version: "main", Prefix: "/kb/secret/", Body: "x"}, apierr.OpForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := d.svc.CreateNote(d.ctx, tc.c, tc.req)
			wantCode(t, err, tc.code)
		})
	}
	// A deleted directory no longer exists at the head, but does at the
	// version before.
	m := d.commit(d.writer, core.Change{Path: "/kb/docs/b.md", Op: core.OpDelete, BaseBlob: d.blobOf(d.writer, "/kb/docs/b.md")})
	_, err := d.svc.CreateNote(d.ctx, d.writer, core.CreateNoteRequest{Version: "main@" + itoa(m.Seq), Prefix: "/kb/docs/", Body: "x"})
	wantCode(t, err, apierr.NotFound)
	d.note(d.writer, "main@"+itoa(d.seq), "/kb/docs/", "still there before")
}

func TestListAndDeleteNotes(t *testing.T) {
	d := newDiscEnv(t)
	s1 := d.seq
	m := d.commit(d.writer, put("/kb/docs/c.md", "c\n"))
	s2 := m.Seq
	n1 := d.note(d.writer, "main@"+itoa(s1), "/kb/", "whole repo at s1")
	n2 := d.note(d.writer, "main@"+itoa(s2), "/kb/docs/", "docs at s2")
	n3 := d.note(d.admin, "main@"+itoa(s2), "/kb/docs/c.md", "c at s2")
	n4 := d.note(d.adminAt(2), "main@"+itoa(s2), "/kb/secret/", "hidden")
	n5 := d.note(d.writer, "main@"+itoa(s2), "/other/", "other repo")

	list := func(c core.Caller, req core.ListNotesRequest) []string {
		t.Helper()
		p, err := d.svc.ListNotes(d.ctx, c, req)
		must(t, err)
		var out []string
		for _, n := range p.Notes {
			out = append(out, n.ID)
		}
		return out
	}
	eq := func(got []string, want ...string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	// Newest version first, then newest note; the reader does not see the
	// concealed note or /other/.
	eq(list(d.reader, core.ListNotesRequest{}), n3.ID, n2.ID, n1.ID)
	eq(list(d.adminAt(2), core.ListNotesRequest{}), n5.ID, n4.ID, n3.ID, n2.ID, n1.ID)
	// path: notes whose prefix contains it, or lies under it.
	eq(list(d.reader, core.ListNotesRequest{Path: "/kb/docs/c.md"}), n3.ID, n2.ID, n1.ID)
	eq(list(d.reader, core.ListNotesRequest{Path: "/kb/docs/"}), n3.ID, n2.ID, n1.ID)
	eq(list(d.reader, core.ListNotesRequest{Path: "/kb/a.md"}), n1.ID)
	eq(list(d.other, core.ListNotesRequest{Path: "/kb/"}))
	// seq range, inclusive; author.
	eq(list(d.reader, core.ListNotesRequest{ToSeq: &s1}), n1.ID)
	eq(list(d.reader, core.ListNotesRequest{FromSeq: &s2, ToSeq: &s2}), n3.ID, n2.ID)
	eq(list(d.reader, core.ListNotesRequest{Author: "user:nobody"}))
	// pages.
	p, err := d.svc.ListNotes(d.ctx, d.reader, core.ListNotesRequest{Page: core.Page{Limit: 2}})
	must(t, err)
	if len(p.Notes) != 2 || p.NextCursor == "" {
		t.Fatalf("page 1 %+v", p)
	}
	p, err = d.svc.ListNotes(d.ctx, d.reader, core.ListNotesRequest{Page: core.Page{Limit: 2, Cursor: p.NextCursor}})
	must(t, err)
	if len(p.Notes) != 1 || p.Notes[0].ID != n1.ID || p.NextCursor != "" {
		t.Fatalf("page 2 %+v", p)
	}
	neg := int64(-1)
	for _, bad := range []core.ListNotesRequest{{Page: core.Page{Cursor: "zz"}}, {FromSeq: &neg}, {Path: "kb"}} {
		if _, err := d.svc.ListNotes(d.ctx, d.reader, bad); err == nil {
			t.Fatalf("%+v: no error", bad)
		}
	}

	// Delete: the author (a key of the same principal without a session),
	// or admin; others 403; a note the key cannot see 404.
	sess, _ := d.key(core.IssueKeyRequest{Kind: core.KeySession, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, AgentSession: "s-n", ExpiresIn: time.Hour})
	bob, _ := d.key(core.IssueKeyRequest{Principal: "user:bob", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	err = d.svc.DeleteNote(d.ctx, sess, core.DeleteNoteRequest{NoteID: n2.ID})
	wantCode(t, err, apierr.OpForbidden) // the writer's note; a session of the same principal is not its author
	err = d.svc.DeleteNote(d.ctx, bob, core.DeleteNoteRequest{NoteID: n2.ID})
	ce := wantCode(t, err, apierr.OpForbidden)
	if det, ok := ce.Details.(*core.PathForbiddenDetails); !ok || det.Need != core.OpAdmin {
		t.Fatalf("details %+v", ce.Details)
	}
	err = d.svc.DeleteNote(d.ctx, d.reader, core.DeleteNoteRequest{NoteID: n4.ID})
	wantCode(t, err, apierr.NotFound)
	err = d.svc.DeleteNote(d.ctx, d.reader, core.DeleteNoteRequest{NoteID: "vn_01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	wantCode(t, err, apierr.NotFound)
	err = d.svc.DeleteNote(d.ctx, d.reader, core.DeleteNoteRequest{NoteID: "nope"})
	wantCode(t, err, apierr.InvalidArgument)
	must(t, d.svc.DeleteNote(d.ctx, d.reader, core.DeleteNoteRequest{NoteID: n2.ID})) // reader: same principal (user:root), no session
	must(t, d.svc.DeleteNote(d.ctx, d.admin, core.DeleteNoteRequest{NoteID: n1.ID}))
	err = d.svc.DeleteNote(d.ctx, d.admin, core.DeleteNoteRequest{NoteID: n1.ID})
	wantCode(t, err, apierr.NotFound)
	eq(list(d.reader, core.ListNotesRequest{}), n3.ID)
	if c := d.count(`SELECT count(*) FROM audit_log WHERE action = 'note.delete' AND result = 1`); c != 2 {
		t.Fatalf("note.delete audit = %d", c)
	}
	if c := d.count(`SELECT count(*) FROM audit_log WHERE action = 'note.delete' AND result = 2`); c != 2 {
		t.Fatalf("denied note.delete audit = %d", c)
	}
}
