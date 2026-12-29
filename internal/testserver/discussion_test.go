package testserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/testserver"
)

// Threads, comments and version notes over HTTP on a real humd (pgcore,
// api, PostgreSQL): D51, #277. Each endpoint: success, a key that may not
// (path outside its key or a missing op), a bad argument, and something
// that does not exist.
func TestDiscussionHTTP(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn, JobPoll: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := srv.Core
	for _, name := range []string{"kb", "other"} {
		if _, err := c.CreateRepo(ctx, srv.Admin, core.CreateRepoRequest{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	d, err := c.OpenDraft(ctx, srv.Admin, core.OpenDraftRequest{Title: "seed"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := c.WriteChanges(ctx, srv.Admin, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{
		{Path: "/kb/a.md", Op: core.OpAdd, Content: []byte("one\ntwo\nthree\n")},
		{Path: "/kb/docs/b.md", Op: core.OpAdd, Content: []byte("b\n")},
		{Path: "/other/o.md", Op: core.OpAdd, Content: []byte("o\n")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := c.Merge(ctx, srv.Admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	if err != nil {
		t.Fatal(err)
	}
	head := "main@" + itoa(m.Seq)
	issue := func(principal string, paths []string, ops ...core.Op) string {
		t.Helper()
		k, err := c.IssueKey(ctx, srv.Admin, core.IssueKeyRequest{Name: "k", Kind: core.KeyService, Principal: principal, Paths: paths, Ops: ops})
		if err != nil {
			t.Fatal(err)
		}
		return k.Secret
	}
	reader := issue("user:rita", []string{"/kb/"}, core.OpRead)
	writer := issue("user:will", []string{"/kb/"}, core.OpRead, core.OpWrite)
	outsider := issue("user:otto", []string{"/other/"}, core.OpRead)
	noRead := issue("user:nora", []string{"/kb/"}, core.OpIssue)

	type reply struct {
		status   int
		body     map[string]any
		raw      []byte
		replayed bool
	}
	n := 0
	do := func(method, path, secret string, body any, idem ...string) reply {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+"/api/v1"+path, rd)
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		if method != http.MethodGet {
			n++
			key := "disc-" + itoa(int64(n))
			if len(idem) > 0 {
				key = idem[0]
			}
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		r := reply{status: resp.StatusCode, raw: raw, replayed: resp.Header.Get("Idempotent-Replayed") == "true"}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &r.body); err != nil {
				t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
			}
		}
		return r
	}
	want := func(r reply, status int, code string) {
		t.Helper()
		if r.status != status {
			t.Fatalf("status %d, want %d: %s", r.status, status, r.raw)
		}
		if code != "" {
			e, _ := r.body["error"].(map[string]any)
			if e == nil || e["code"] != code {
				t.Fatalf("want %s: %s", code, r.raw)
			}
		}
	}

	// ---- POST /threads ----
	line := map[string]any{"anchor": map[string]any{"kind": "line", "path": "/kb/a.md", "version": "main", "lines": map[string]any{"from": 2, "to": 3}}, "body": "why?"}
	r := do("POST", "/threads", reader, line, "t-1")
	want(r, 201, "")
	th := r.body["thread"].(map[string]any)
	id := th["thread_id"].(string)
	anchor := th["anchor"].(map[string]any)
	pos := th["position"].(map[string]any)
	if anchor["version"] != head || !strings.HasPrefix(anchor["blob"].(string), "sha256:") || pos["state"] != "current" || th["state"] != "open" {
		t.Fatalf("thread %s", r.raw)
	}
	cm := r.body["comments"].([]any)[0].(map[string]any)
	if cm["body"] != "why?" || cm["posted_on"] != head || cm["deleted"] != false || cm["author"].(map[string]any)["principal"] != "user:rita" {
		t.Fatalf("first comment %s", r.raw)
	}
	again := do("POST", "/threads", reader, line, "t-1")
	if again.status != 201 || !again.replayed || !bytes.Equal(again.raw, r.raw) {
		t.Fatalf("replay %d %v %s", again.status, again.replayed, again.raw)
	}
	want(do("POST", "/threads", outsider, line), 403, "PATH_FORBIDDEN")
	want(do("POST", "/threads", noRead, line), 403, "OP_FORBIDDEN")
	want(do("POST", "/threads", reader, map[string]any{"anchor": map[string]any{"kind": "path", "path": "/kb/nope.md"}, "body": "x"}), 404, "NOT_FOUND")
	want(do("POST", "/threads", reader, map[string]any{"anchor": map[string]any{"kind": "path", "path": "/kb/a.md"}}), 400, "INVALID_ARGUMENT")
	want(do("POST", "/threads", reader, map[string]any{"anchor": map[string]any{"kind": "nope"}, "body": "x"}), 400, "INVALID_ARGUMENT")
	want(do("POST", "/threads", reader, map[string]any{"anchor": map[string]any{"kind": "line", "path": "/kb/a.md", "version": "main", "lines": map[string]any{"from": 3, "to": 9}}, "body": "x"}), 400, "INVALID_ARGUMENT")
	r = do("POST", "/threads", writer, map[string]any{"anchor": map[string]any{"kind": "version", "version": head, "prefix": "/kb/docs/"}, "body": "notes for docs"})
	want(r, 201, "")
	versionID := r.body["thread"].(map[string]any)["thread_id"].(string)

	// ---- GET /threads, GET /threads/{id} ----
	r = do("GET", "/threads", reader, nil)
	want(r, 200, "")
	if ts := r.body["threads"].([]any); len(ts) != 2 || ts[0].(map[string]any)["thread_id"] != versionID || r.body["next_cursor"] != nil {
		t.Fatalf("list %s", r.raw)
	}
	r = do("GET", "/threads?kind=line&limit=1", reader, nil)
	if ts := r.body["threads"].([]any); r.status != 200 || len(ts) != 1 || ts[0].(map[string]any)["thread_id"] != id {
		t.Fatalf("list kind=line %s", r.raw)
	}
	r = do("GET", "/threads", outsider, nil)
	if r.status != 200 || len(r.body["threads"].([]any)) != 0 {
		t.Fatalf("outsider list %s", r.raw)
	}
	want(do("GET", "/threads?state=closed", reader, nil), 400, "INVALID_ARGUMENT")
	want(do("GET", "/threads?updated_after=yesterday", reader, nil), 400, "INVALID_ARGUMENT")
	want(do("GET", "/threads", noRead, nil), 403, "OP_FORBIDDEN")
	r = do("GET", "/threads/"+id, outsider, nil)
	want(r, 404, "NOT_FOUND")
	want(do("GET", "/threads/th_01ARZ3NDEKTSV4RRFFQ69G5FAV", reader, nil), 404, "NOT_FOUND")
	want(do("GET", "/threads/"+id+"?limit=0", reader, nil), 400, "INVALID_ARGUMENT")

	// ---- POST /threads/{id}/comments ----
	r = do("POST", "/threads/"+id+"/comments", writer, map[string]any{"body": "because"})
	want(r, 201, "")
	replyID := r.body["comment_id"].(string)
	want(do("POST", "/threads/"+id+"/comments", outsider, map[string]any{"body": "x"}), 404, "NOT_FOUND")
	want(do("POST", "/threads/"+id+"/comments", writer, map[string]any{"body": ""}), 400, "INVALID_ARGUMENT")
	want(do("POST", "/threads/th_01ARZ3NDEKTSV4RRFFQ69G5FAV/comments", writer, map[string]any{"body": "x"}), 404, "NOT_FOUND")

	// ---- resolve / reopen ----
	// The version thread was started by the writer; the reader (another
	// principal, read only) may not resolve it.
	r = do("POST", "/threads/"+versionID+"/resolve", reader, nil)
	want(r, 403, "OP_FORBIDDEN")
	if det := r.body["error"].(map[string]any)["details"].(map[string]any); det["need"] != "write" {
		t.Fatalf("details %s", r.raw)
	}
	want(do("POST", "/threads/"+versionID+"/resolve", outsider, nil), 404, "NOT_FOUND")
	want(do("POST", "/threads/nope/resolve", writer, nil), 400, "INVALID_ARGUMENT")
	r = do("POST", "/threads/"+id+"/resolve", writer, nil) // write on /kb/a.md
	want(r, 200, "")
	if r.body["state"] != "resolved" || r.body["resolved_by"].(map[string]any)["principal"] != "user:will" || r.body["comment_count"] != float64(2) {
		t.Fatalf("resolved %s", r.raw)
	}
	r = do("POST", "/threads/"+id+"/reopen", reader, nil) // the starter
	if r.status != 200 || r.body["state"] != "open" || r.body["resolved_by"] != nil {
		t.Fatalf("reopened %s", r.raw)
	}

	// ---- PATCH / DELETE /comments/{id} ----
	want(do("PATCH", "/comments/"+replyID, reader, map[string]any{"body": "not mine"}), 403, "OP_FORBIDDEN")
	want(do("PATCH", "/comments/"+replyID, writer, map[string]any{}), 400, "INVALID_ARGUMENT")
	want(do("PATCH", "/comments/cm_01ARZ3NDEKTSV4RRFFQ69G5FAV", writer, map[string]any{"body": "x"}), 404, "NOT_FOUND")
	want(do("PATCH", "/comments/"+replyID, outsider, map[string]any{"body": "x"}), 404, "NOT_FOUND")
	r = do("PATCH", "/comments/"+replyID, writer, map[string]any{"body": "because, edited"})
	if r.status != 200 || r.body["body"] != "because, edited" || r.body["edited_at"] == nil {
		t.Fatalf("edit %s", r.raw)
	}
	want(do("DELETE", "/comments/"+replyID, reader, nil), 403, "OP_FORBIDDEN")
	want(do("DELETE", "/comments/nope", reader, nil), 400, "INVALID_ARGUMENT")
	r = do("DELETE", "/comments/"+replyID, srv.AdminKey, nil)
	if r.status != 200 || r.body["deleted"] != true || r.body["body"] != "" {
		t.Fatalf("delete %s", r.raw)
	}
	r = do("GET", "/threads/"+id, reader, nil)
	if cs := r.body["comments"].([]any); r.status != 200 || len(cs) != 2 || cs[1].(map[string]any)["deleted"] != true ||
		r.body["thread"].(map[string]any)["comment_count"] != float64(1) {
		t.Fatalf("after delete %s", r.raw)
	}

	// ---- notes ----
	note := map[string]any{"version": "main", "prefix": "/kb/docs/", "body": "R1 lands here"}
	want(do("POST", "/notes", reader, note), 403, "OP_FORBIDDEN") // x-hum-ops: write
	want(do("POST", "/notes", writer, map[string]any{"version": "draft/x", "prefix": "/kb/", "body": "x"}), 400, "INVALID_ARGUMENT")
	want(do("POST", "/notes", writer, map[string]any{"version": "main", "prefix": "/kb/nope/", "body": "x"}), 404, "NOT_FOUND")
	otherWriter := issue("user:owen", []string{"/other/"}, core.OpRead, core.OpWrite)
	want(do("POST", "/notes", otherWriter, note), 403, "PATH_FORBIDDEN")
	r = do("POST", "/notes", writer, note)
	want(r, 201, "")
	noteID := r.body["note_id"].(string)
	if r.body["version"] != head || r.body["seq"] != float64(m.Seq) || r.body["prefix"] != "/kb/docs/" {
		t.Fatalf("note %s", r.raw)
	}
	r = do("GET", "/notes?path=/kb/docs/b.md&to_seq="+itoa(m.Seq), reader, nil)
	if ns := r.body["notes"].([]any); r.status != 200 || len(ns) != 1 || ns[0].(map[string]any)["note_id"] != noteID {
		t.Fatalf("notes %s", r.raw)
	}
	r = do("GET", "/notes", outsider, nil)
	if r.status != 200 || len(r.body["notes"].([]any)) != 0 {
		t.Fatalf("outsider notes %s", r.raw)
	}
	want(do("GET", "/notes?from_seq=-1", reader, nil), 400, "INVALID_ARGUMENT")
	want(do("DELETE", "/notes/"+noteID, reader, nil), 403, "OP_FORBIDDEN")
	want(do("DELETE", "/notes/"+noteID, outsider, nil), 404, "NOT_FOUND")
	want(do("DELETE", "/notes/nope", writer, nil), 400, "INVALID_ARGUMENT")
	r = do("DELETE", "/notes/"+noteID, writer, nil)
	if r.status != 204 || len(r.raw) != 0 {
		t.Fatalf("delete note %d %s", r.status, r.raw)
	}
	want(do("DELETE", "/notes/"+noteID, writer, nil), 404, "NOT_FOUND")

	// ---- the same through internal/client ----
	cl := client.New(srv.URL, writer)
	td, err := cl.CreateThread(ctx, client.CreateThreadRequest{Anchor: client.ThreadAnchor{Kind: "path", Path: "/kb/docs/"}, Body: "via client"}, "")
	if err != nil || td.Thread.Anchor.Path != "/kb/docs/" || len(td.Comments) != 1 {
		t.Fatalf("client create %+v %v", td, err)
	}
	tl, err := cl.ListThreads(ctx, client.ListThreadsQuery{Kinds: []string{"path"}, Path: "/kb/"})
	if err != nil || len(tl.Threads) != 1 || tl.Threads[0].ThreadID != td.Thread.ThreadID {
		t.Fatalf("client list %+v %v", tl, err)
	}
	cmt, err := cl.AddComment(ctx, td.Thread.ThreadID, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.EditComment(ctx, cmt.CommentID, "second, edited", ""); err != nil {
		t.Fatal(err)
	}
	if th, err := cl.ResolveThread(ctx, td.Thread.ThreadID, ""); err != nil || th.State != "resolved" {
		t.Fatalf("client resolve %+v %v", th, err)
	}
	if th, err := cl.ReopenThread(ctx, td.Thread.ThreadID, ""); err != nil || th.State != "open" {
		t.Fatalf("client reopen %+v %v", th, err)
	}
	if c, err := cl.DeleteComment(ctx, cmt.CommentID, ""); err != nil || !c.Deleted {
		t.Fatalf("client delete comment %+v %v", c, err)
	}
	got, err := cl.GetThread(ctx, td.Thread.ThreadID, "", "", 0)
	if err != nil || len(got.Comments) != 2 || got.Thread.CommentCount != 1 {
		t.Fatalf("client get %+v %v", got, err)
	}
	vn, err := cl.CreateNote(ctx, client.CreateNoteRequest{Version: "main", Prefix: "/kb/", Body: "via client"}, "")
	if err != nil || vn.Version != head {
		t.Fatalf("client note %+v %v", vn, err)
	}
	seq := m.Seq
	nl, err := cl.ListNotes(ctx, client.ListNotesQuery{Path: "/kb/a.md", FromSeq: &seq})
	if err != nil || len(nl.Notes) != 1 {
		t.Fatalf("client notes %+v %v", nl, err)
	}
	if err := cl.DeleteNote(ctx, vn.NoteID, ""); err != nil {
		t.Fatal(err)
	}
	_, err = client.New(srv.URL, outsider).GetThread(ctx, td.Thread.ThreadID, "", "", 0)
	if ce, ok := err.(*client.Error); !ok || ce.Status != 404 {
		t.Fatalf("client get as outsider: %v", err)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
