package main

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// seedDiscussion opens a draft and starts a path, a line, a version and a
// draft thread, oldest first, and leaves two notes on main@1.
func seedDiscussion(t *testing.T, srv *clienttest.Server) (draftID string, threads []string, notes []string) {
	t.Helper()
	r := run(t, srv, nil, "", "draft", "new", "talk", "--paths", "/hum/docs/")
	if r.code != 0 {
		t.Fatalf("draft new: exit %d: %s", r.code, r.stdout)
	}
	draftID = r.out(t)["draft_id"].(string)
	ctx := context.Background()
	c := client.New(srv.URL, clienttest.Key)
	for _, a := range []client.ThreadAnchor{
		{Kind: "path", Path: "/hum/docs/"},
		{Kind: "line", Path: "/hum/docs/a.md", Version: "main", Lines: &client.LineRange{From: 2, To: 3}},
		{Kind: "version", Version: "main@1", Prefix: "/hum/"},
		{Kind: "draft", DraftID: draftID},
	} {
		d, err := c.CreateThread(ctx, client.CreateThreadRequest{Anchor: a, Body: "on " + a.Kind + "\nsecond line"}, "")
		if err != nil {
			t.Fatalf("create %s thread: %v", a.Kind, err)
		}
		threads = append(threads, d.Thread.ThreadID)
	}
	for _, p := range []string{"/hum/docs/", "/hum/"} {
		n, err := c.CreateNote(ctx, client.CreateNoteRequest{Version: "main@1", Prefix: p, Body: "note on " + p}, "")
		if err != nil {
			t.Fatalf("create note: %v", err)
		}
		notes = append(notes, n.NoteID)
	}
	return draftID, threads, notes
}

func discussionServer() *clienttest.Server {
	return clienttest.New(map[string]string{"/hum/docs/a.md": "one\ntwo\nthree\nfour\n", "/hum/go.mod": "module x\n"})
}

func TestThreadList(t *testing.T) {
	srv := discussionServer()
	defer srv.Close()
	draftID, threads, _ := seedDiscussion(t, srv)

	r := run(t, srv, nil, "", "thread", "list", "--path", "/hum/docs/", "--kind", "line,path", "--state", "open",
		"--author", "user:tester", "--updated-after", "2026-12-18T00:00:00Z", "--at", "main@1", "--limit", "5", "--cursor", "th_x")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	req := srv.Requests()[len(srv.Requests())-1]
	if req.Path != "/threads" || req.Query != "at=main%401&author=user%3Atester&cursor=th_x&kind=line%2Cpath&limit=5&path=%2Fhum%2Fdocs%2F&state=open&updated_after=2026-12-18T00%3A00%3A00Z" {
		t.Fatalf("request %+v", req)
	}

	// Newest first; the line thread carries its position.
	r = run(t, srv, nil, "", "thread", "list")
	m := r.out(t)
	list := m["threads"].([]any)
	if r.code != 0 || m["ok"] != true || len(list) != 4 || list[0].(map[string]any)["thread_id"] != threads[3] {
		t.Fatalf("list: exit %d: %s", r.code, r.stdout)
	}
	line := list[2].(map[string]any)
	if line["position"].(map[string]any)["state"] != "current" {
		t.Fatalf("line thread %v", line)
	}

	r = run(t, srv, nil, "", "thread", "list", "--draft", draftID)
	if list := r.out(t)["threads"].([]any); r.code != 0 || len(list) != 1 || list[0].(map[string]any)["thread_id"] != threads[3] {
		t.Fatalf("--draft: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "thread", "list", "--version", "main@1")
	if list := r.out(t)["threads"].([]any); r.code != 0 || len(list) != 2 {
		t.Fatalf("--version: exit %d: %s", r.code, r.stdout)
	}

	// --jsonl follows the cursor through every page, one thread a line.
	r = run(t, srv, nil, "", "threads", "--jsonl", "--limit", "3")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 4 || !strings.Contains(lines[3], threads[0]) || strings.Contains(r.stdout, `"ok"`) {
		t.Fatalf("jsonl: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "thread", "list", "-H", "--limit", "3")
	for _, want := range []string{"THREAD", "ANCHOR", "draft " + draftID, "main@1 /hum/", "/hum/docs/a.md:2-3 @main@1",
		"on draft", "more: hum thread list --cursor", "next: hum thread show " + threads[3] + " -H"} {
		if r.code != 0 || !strings.Contains(r.stdout, want) {
			t.Fatalf("-H lacks %q: exit %d: %s", want, r.code, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "second line") {
		t.Fatalf("-H shows more than the first line: %s", r.stdout)
	}

	for _, bad := range [][]string{
		{"thread", "list", "extra"},
		{"thread", "list", "--path", "docs/"},
		{"thread", "list", "--version", "main"},
		{"thread", "list", "--kind", "file"},
		{"thread", "list", "--state", "closed"},
		{"thread", "list", "--updated-after", "yesterday"},
		{"thread", "list", "--at", "HEAD"},
	} {
		n := len(srv.Requests())
		r = run(t, srv, nil, "", bad...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || len(srv.Requests()) != n {
			t.Fatalf("%v: exit %d: %s", bad, r.code, r.stdout)
		}
	}
	r = run(t, srv, nil, "", "thread")
	if r.code != apierr.ExitUsage || !strings.Contains(r.stdout, "list, show, new, reply, resolve or reopen") {
		t.Fatalf("no subcommand: exit %d: %s", r.code, r.stdout)
	}
}

func TestThreadShow(t *testing.T) {
	srv := discussionServer()
	defer srv.Close()
	_, threads, _ := seedDiscussion(t, srv)
	ctx := context.Background()
	c := client.New(srv.URL, clienttest.Key)
	line := threads[1]
	for _, body := range []string{"reply one", "reply two"} {
		if _, err := c.AddComment(ctx, line, body, ""); err != nil {
			t.Fatal(err)
		}
	}
	d, _ := c.GetThread(ctx, line, "", "", 0)
	if _, err := c.DeleteComment(ctx, d.Comments[1].CommentID, ""); err != nil {
		t.Fatal(err)
	}

	r := run(t, srv, nil, "", "thread", "show", line, "--at", "main@1", "--limit", "2", "--cursor", "cm_x")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	if req := srv.Requests()[len(srv.Requests())-1]; req.Path != "/threads/"+line || req.Query != "at=main%401&cursor=cm_x&limit=2" {
		t.Fatalf("request %+v", req)
	}
	r = run(t, srv, nil, "", "thread", "show", line)
	m := r.out(t)
	if r.code != 0 || m["ok"] != true || m["thread"].(map[string]any)["thread_id"] != line || len(m["comments"].([]any)) != 3 {
		t.Fatalf("show: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "thread", "show", line, "--jsonl", "--limit", "2")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 3 || !strings.Contains(lines[2], "reply two") || strings.Contains(r.stdout, `"ok"`) {
		t.Fatalf("jsonl: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "thread", "show", line, "-H", "--limit", "2")
	for _, want := range []string{"thread:", line, "anchor:", "/hum/docs/a.md:2-3 @main@1", "position:", "current, lines 2-3 at main@1",
		"paths:", "started:", "user:tester", "comments:", "  on line", "  second line", "(deleted)", "more: hum thread show " + line + " --cursor"} {
		if r.code != 0 || !strings.Contains(r.stdout, want) {
			t.Fatalf("-H lacks %q: exit %d: %s", want, r.code, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "reply one") {
		t.Fatalf("-H shows a deleted comment's text: %s", r.stdout)
	}

	// A thread the key cannot see, or that does not exist, is 404.
	r = run(t, srv, nil, "", "thread", "show", "th_01JFR500000000000000000999")
	if r.code == 0 || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("unknown: exit %d: %s", r.code, r.stdout)
	}
	for _, bad := range [][]string{
		{"thread", "show"},
		{"thread", "show", line, threads[0]},
		{"thread", "show", "cm_01JFR500000000000000000001"},
		{"thread", "show", line, "--at", "head"},
	} {
		n := len(srv.Requests())
		r = run(t, srv, nil, "", bad...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || len(srv.Requests()) != n {
			t.Fatalf("%v: exit %d: %s", bad, r.code, r.stdout)
		}
	}
}

func TestNoteList(t *testing.T) {
	srv := discussionServer()
	defer srv.Close()
	_, _, notes := seedDiscussion(t, srv)

	r := run(t, srv, nil, "", "note", "list", "/hum/docs/a.md", "--from", "1", "--to", "main@1", "--author", "user:tester",
		"--limit", "5", "--cursor", "vn_x")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	if req := srv.Requests()[len(srv.Requests())-1]; req.Path != "/notes" ||
		req.Query != "author=user%3Atester&cursor=vn_x&from_seq=1&limit=5&path=%2Fhum%2Fdocs%2Fa.md&to_seq=1" {
		t.Fatalf("request %+v", req)
	}

	// Both notes cover /hum/docs/a.md; only the /hum/ one covers go.mod.
	r = run(t, srv, nil, "", "note", "list", "--path", "/hum/docs/a.md", "--to", "main@1")
	if m := r.out(t); r.code != 0 || m["ok"] != true || len(m["notes"].([]any)) != 2 {
		t.Fatalf("list: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "notes", "/hum/go.mod")
	if list := r.out(t)["notes"].([]any); r.code != 0 || len(list) != 1 || list[0].(map[string]any)["note_id"] != notes[1] {
		t.Fatalf("go.mod: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "note", "list", "--jsonl", "--limit", "1")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 2 || strings.Contains(r.stdout, `"ok"`) {
		t.Fatalf("jsonl: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "note", "list", "-H", "--limit", "1")
	for _, want := range []string{"NOTE", "VERSION", "PREFIX", "main@1", "note on /hum/", "more: hum note list --cursor"} {
		if r.code != 0 || !strings.Contains(r.stdout, want) {
			t.Fatalf("-H lacks %q: exit %d: %s", want, r.code, r.stdout)
		}
	}

	for _, bad := range [][]string{
		{"note", "list", "/hum/a", "/hum/b"},
		{"note", "list", "docs/"},
		{"note", "list", "--to", "head"},
		{"note", "list", "--from", "-1"},
		{"note", "list", "--from", "main@5", "--to", "main@2"},
	} {
		n := len(srv.Requests())
		r = run(t, srv, nil, "", bad...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || len(srv.Requests()) != n {
			t.Fatalf("%v: exit %d: %s", bad, r.code, r.stdout)
		}
	}
	r = run(t, srv, nil, "", "note")
	if r.code != apierr.ExitUsage || !strings.Contains(r.stdout, "list, add or rm") {
		t.Fatalf("no subcommand: exit %d: %s", r.code, r.stdout)
	}
}
