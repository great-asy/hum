package testserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/testserver"
)

// D51 events over HTTP on a real humd: POST /threads, POST
// /threads/{id}/comments, POST /threads/{id}/resolve and POST /notes each
// write their event once; a replay with the same Idempotency-Key answers
// the stored reply and writes no second event. GET /events and GET
// /activity list them, and a key that cannot read the path hears none.
func TestDiscussionEventsHTTPReplay(t *testing.T) {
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
		{Path: "/kb/a.md", Op: core.OpAdd, Content: []byte("one\ntwo\n")},
		{Path: "/other/o.md", Op: core.OpAdd, Content: []byte("o\n")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Merge(ctx, srv.Admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
		t.Fatal(err)
	}
	issue := func(principal string, paths []string, ops ...core.Op) string {
		t.Helper()
		k, err := c.IssueKey(ctx, srv.Admin, core.IssueKeyRequest{Name: "k", Kind: core.KeyService, Principal: principal, Paths: paths, Ops: ops})
		if err != nil {
			t.Fatal(err)
		}
		return k.Secret
	}
	writer := issue("user:will", []string{"/kb/"}, core.OpRead, core.OpWrite)
	outsider := issue("user:otto", []string{"/other/"}, core.OpRead)

	type reply struct {
		status   int
		body     map[string]any
		raw      []byte
		replayed bool
	}
	do := func(method, path, secret, idem string, body any) reply {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+"/api/v1"+path, rd)
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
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
	twice := func(method, path, idem string, body any, status int) reply {
		t.Helper()
		first := do(method, path, writer, idem, body)
		if first.status != status {
			t.Fatalf("%s %s: %d %s", method, path, first.status, first.raw)
		}
		again := do(method, path, writer, idem, body)
		if again.status != status || !again.replayed || !bytes.Equal(again.raw, first.raw) {
			t.Fatalf("%s %s replay: %d replayed=%v %s", method, path, again.status, again.replayed, again.raw)
		}
		return first
	}

	r := twice("POST", "/threads", "ev-1", map[string]any{"anchor": map[string]any{"kind": "path", "path": "/kb/a.md"}, "body": "why?"}, 201)
	id := r.body["thread"].(map[string]any)["thread_id"].(string)
	twice("POST", "/threads/"+id+"/comments", "ev-2", map[string]any{"body": "because"}, 201)
	twice("POST", "/threads/"+id+"/resolve", "ev-3", nil, 200)
	twice("POST", "/notes", "ev-4", map[string]any{"version": "main", "prefix": "/kb/", "body": "read first"}, 201)

	types := "types=thread.created,comment.added,thread.state_changed,note.created"
	count := map[string]int{}
	rows, err := srv.Pool.Query(ctx, `SELECT type, count(*) FROM outbox GROUP BY type`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var typ string
		var n int
		if err := rows.Scan(&typ, &n); err != nil {
			t.Fatal(err)
		}
		count[typ] = n
	}
	rows.Close()
	for _, typ := range []string{"thread.created", "comment.added", "thread.state_changed", "note.created"} {
		if count[typ] != 1 {
			t.Errorf("%d %s rows after a replay, want 1", count[typ], typ)
		}
	}

	ev := do("GET", "/events?"+types, writer, "", nil)
	if ev.status != 200 || len(ev.body["events"].([]any)) != 4 {
		t.Fatalf("GET /events: %d %s", ev.status, ev.raw)
	}
	for _, e := range ev.body["events"].([]any) {
		e := e.(map[string]any)
		if e["actor"].(map[string]any)["principal"] != "user:will" || e["schema"] != float64(1) {
			t.Errorf("event %v", e)
		}
	}
	act := do("GET", "/activity?"+types, writer, "", nil)
	items, _ := act.body["items"].([]any)
	if act.status != 200 || len(items) != 4 {
		t.Fatalf("GET /activity: %d %s", act.status, act.raw)
	}
	titles := map[string]any{}
	for _, it := range items {
		it := it.(map[string]any)
		if it["repo"] != "kb" {
			t.Errorf("activity item repo %v", it)
		}
		titles[it["type"].(string)] = it["title"]
	}
	if titles["thread.created"] != "why?" || titles["comment.added"] != "because" || titles["note.created"] != "read first" ||
		titles["thread.state_changed"] != nil {
		t.Errorf("activity titles %v", titles)
	}

	if ev := do("GET", "/events?"+types, outsider, "", nil); ev.status != 200 || len(ev.body["events"].([]any)) != 0 {
		t.Errorf("outsider GET /events: %d %s", ev.status, ev.raw)
	}
	if act := do("GET", "/activity?"+types, outsider, "", nil); act.status != 200 || len(act.body["items"].([]any)) != 0 {
		t.Errorf("outsider GET /activity: %d %s", act.status, act.raw)
	}
}
