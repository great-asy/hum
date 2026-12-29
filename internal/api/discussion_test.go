package api

import (
	"context"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The HTTP side of threads and notes (D51). Behaviour on a real core is
// tested in internal/core/pgcore (discussion_test.go, notes_test.go) and
// over HTTP in internal/testserver (discussion_test.go).

// fakeDiscussionCore is fakeCore plus core.Discussion; every method
// records its call and answers what its field says.
type fakeDiscussionCore struct {
	*fakeCore
	err     error
	threads []core.Thread // what ListThreads answers
}

var _ core.Discussion = (*fakeDiscussionCore)(nil)

func (f *fakeDiscussionCore) CreateThread(_ context.Context, _ core.Caller, req core.CreateThreadRequest) (core.ThreadDetail, error) {
	f.record("CreateThread", req.Idem)
	return core.ThreadDetail{Thread: core.Thread{ID: "th_1", Anchor: req.Anchor, State: core.ThreadOpen}}, f.err
}

func (f *fakeDiscussionCore) ListThreads(context.Context, core.Caller, core.ListThreadsRequest) (core.ThreadPage, error) {
	f.record("ListThreads", nil)
	return core.ThreadPage{Threads: f.threads}, f.err
}

func (f *fakeDiscussionCore) GetThread(context.Context, core.Caller, core.GetThreadRequest) (core.ThreadDetail, error) {
	f.record("GetThread", nil)
	return core.ThreadDetail{}, f.err
}

func (f *fakeDiscussionCore) AddComment(_ context.Context, _ core.Caller, req core.AddCommentRequest) (core.Comment, error) {
	f.record("AddComment", req.Idem)
	return core.Comment{}, f.err
}

func (f *fakeDiscussionCore) SetThreadState(_ context.Context, _ core.Caller, req core.ThreadStateRequest) (core.Thread, error) {
	f.record("SetThreadState:"+string(req.State), req.Idem)
	return core.Thread{}, f.err
}

func (f *fakeDiscussionCore) EditComment(_ context.Context, _ core.Caller, req core.EditCommentRequest) (core.Comment, error) {
	f.record("EditComment", req.Idem)
	return core.Comment{}, f.err
}

func (f *fakeDiscussionCore) DeleteComment(_ context.Context, _ core.Caller, req core.DeleteCommentRequest) (core.Comment, error) {
	f.record("DeleteComment", req.Idem)
	return core.Comment{}, f.err
}

func (f *fakeDiscussionCore) CreateNote(_ context.Context, _ core.Caller, req core.CreateNoteRequest) (core.VersionNote, error) {
	f.record("CreateNote", req.Idem)
	return core.VersionNote{ID: "vn_1", Seq: 7, Prefix: req.Prefix}, f.err
}

func (f *fakeDiscussionCore) ListNotes(context.Context, core.Caller, core.ListNotesRequest) (core.VersionNotePage, error) {
	f.record("ListNotes", nil)
	return core.VersionNotePage{}, f.err
}

func (f *fakeDiscussionCore) DeleteNote(_ context.Context, _ core.Caller, req core.DeleteNoteRequest) error {
	f.record("DeleteNote", req.Idem)
	return f.err
}

func TestDiscussionWithoutCore(t *testing.T) {
	h := newHarness(t) // fakeCore has no Discussion
	h.do("POST", "/api/v1/threads", secretReadOnly, "d-1", map[string]any{"anchor": map[string]any{"kind": "path", "path": "/a"}, "body": "x"}).
		errObj(t, 503, apierr.Unavailable)
	h.do("GET", "/api/v1/notes", secretReadOnly, "", nil).errObj(t, 503, apierr.Unavailable)
}

func TestDiscussionRequestShapes(t *testing.T) {
	h := newHarness(t)
	dc := &fakeDiscussionCore{fakeCore: h.core}
	h.srv = New(Config{Core: dc, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet})

	bad := []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/v1/threads", map[string]any{"body": "x"}},
		{"POST", "/api/v1/threads", map[string]any{"anchor": map[string]any{"kind": "line", "path": "/a"}, "body": "x"}},
		{"POST", "/api/v1/threads", map[string]any{"anchor": map[string]any{"kind": "draft", "draft_id": "d_1", "rev": 0}, "body": "x"}},
		{"POST", "/api/v1/threads", map[string]any{"anchor": map[string]any{"kind": "path", "path": "/a"}}},
		{"POST", "/api/v1/threads/th_1/comments", map[string]any{"body": ""}},
		{"PATCH", "/api/v1/comments/cm_1", map[string]any{}},
		{"POST", "/api/v1/notes", map[string]any{"version": "main", "body": "x"}},
	}
	for i, b := range bad {
		h.do(b.method, b.path, secretWriter, "bad-"+string(rune('a'+i)), b.body).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("GET", "/api/v1/threads?updated_after=nope", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/notes?to_seq=-2", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	for _, name := range []string{"CreateThread", "AddComment", "EditComment", "CreateNote", "ListThreads", "ListNotes"} {
		noCall(t, h, name)
	}

	// Writes need an Idempotency-Key; notes need the write op (x-hum-ops).
	h.do("POST", "/api/v1/threads/th_1/resolve", secretReadOnly, "", nil).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", "/api/v1/notes", secretReadOnly, "n-1", map[string]any{"version": "main", "prefix": "/a/", "body": "x"}).errObj(t, 403, apierr.OpForbidden)
	noCall(t, h, "CreateNote")

	// Well-formed calls reach core with the key and the right status.
	r := h.do("POST", "/api/v1/threads", secretReadOnly, "t-1", map[string]any{"anchor": map[string]any{"kind": "path", "path": "/a"}, "body": "x"})
	if r.status != 201 || r.json(t)["thread"].(map[string]any)["anchor"].(map[string]any)["path"] != "/a" || h.core.lastIdem("CreateThread") == nil {
		t.Fatalf("create %d %s", r.status, r.body)
	}
	if r := h.do("POST", "/api/v1/threads/th_1/reopen", secretReadOnly, "t-2", nil); r.status != 200 || h.core.count("SetThreadState:open") != 1 {
		t.Fatalf("reopen %d %s", r.status, r.body)
	}
	if r := h.do("DELETE", "/api/v1/notes/vn_1", secretReadOnly, "t-3", nil); r.status != 204 || len(r.body) != 0 {
		t.Fatalf("delete note %d %s", r.status, r.body)
	}
	r = h.do("POST", "/api/v1/notes", secretWriter, "t-4", map[string]any{"version": "main", "prefix": "/a/", "body": "x"})
	if m := r.json(t); r.status != 201 || m["version"] != "main@7" || m["seq"] != float64(7) {
		t.Fatalf("create note %d %s", r.status, r.body)
	}
	// Core's errors pass through.
	dc.err = &core.Error{Code: apierr.NotFound, Message: "thread th_1 not found"}
	h.do("GET", "/api/v1/threads/th_1", secretReadOnly, "", nil).errObj(t, 404, apierr.NotFound)
}
