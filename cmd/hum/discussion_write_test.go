package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
)

func TestThreadNew(t *testing.T) {
	srv := discussionServer()
	defer srv.Close()
	r := run(t, srv, nil, "", "draft", "new", "talk", "--paths", "/hum/docs/")
	if r.code != 0 {
		t.Fatalf("draft new: exit %d: %s", r.code, r.stdout)
	}
	draftID := r.out(t)["draft_id"].(string)
	if r := run(t, srv, nil, "one\nTWO\n", "write", "/hum/docs/a.md", "--draft", draftID); r.code != 0 {
		t.Fatalf("write: exit %d: %s", r.code, r.stdout)
	}

	// Each anchor form sends the anchor the contract names.
	for _, tc := range []struct {
		args   []string
		anchor string
	}{
		{[]string{"--draft", draftID}, `{"kind":"draft","draft_id":"` + draftID + `"}`},
		{[]string{"--draft", draftID, "--rev", "1"}, `{"kind":"draft","draft_id":"` + draftID + `","rev":1}`},
		{[]string{"--path", "/hum/docs/a.md", "--lines", "2-3"}, `{"kind":"line","path":"/hum/docs/a.md","version":"main","lines":{"from":2,"to":3}}`},
		{[]string{"--path", "/hum/docs/a.md", "--lines", "4", "--ref", "main@1"}, `{"kind":"line","path":"/hum/docs/a.md","version":"main@1","lines":{"from":4,"to":4}}`},
		{[]string{"--path", "/hum/docs/a.md", "--lines", "1-2", "--draft", draftID}, `{"kind":"line","path":"/hum/docs/a.md","version":"draft/` + draftID + `","lines":{"from":1,"to":2}}`},
		{[]string{"--version", "main@1", "--path", "/hum/"}, `{"kind":"version","version":"main@1","prefix":"/hum/"}`},
		{[]string{"--path", "/hum/docs/"}, `{"kind":"path","path":"/hum/docs/"}`},
	} {
		args := append([]string{"thread", "new", "-m", "look here", "--idempotency-key", "k-" + strings.Join(tc.args, "")}, tc.args...)
		r := run(t, srv, nil, "", args...)
		if r.code != 0 {
			t.Fatalf("%v: exit %d: %s", tc.args, r.code, r.stdout)
		}
		req := srv.Requests()[len(srv.Requests())-1]
		var body struct {
			Anchor json.RawMessage `json:"anchor"`
			Body   string          `json:"body"`
		}
		if err := json.Unmarshal([]byte(req.Body), &body); err != nil || req.Method != "POST" || req.Path != "/threads" ||
			string(body.Anchor) != tc.anchor || body.Body != "look here" || req.IdempotencyKey != "k-"+strings.Join(tc.args, "") {
			t.Fatalf("%v: request %+v", tc.args, req)
		}
		m := r.out(t)
		if m["ok"] != true || !strings.HasPrefix(m["thread"].(map[string]any)["thread_id"].(string), "th_") || len(m["comments"].([]any)) != 1 {
			t.Fatalf("%v: %s", tc.args, r.stdout)
		}
	}

	// The text from a file and from stdin; -H names the thread and the next step.
	file := filepath.Join(t.TempDir(), "c.md")
	if err := os.WriteFile(file, []byte("from a file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = run(t, srv, nil, "", "thread", "new", "--from", file, "--path", "/hum/go.mod", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "started th_") || !strings.Contains(r.stdout, " on /hum/go.mod") || !strings.Contains(r.stdout, "next: hum thread show th_") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "piped", "thread", "new", "--from", "-", "--path", "/hum/go.mod")
	if r.code != 0 || r.out(t)["comments"].([]any)[0].(map[string]any)["body"] != "piped" {
		t.Fatalf("stdin: exit %d: %s", r.code, r.stdout)
	}

	// Server errors come back as they are: a missing file is NOT_FOUND.
	r = run(t, srv, nil, "", "thread", "new", "-m", "x", "--path", "/hum/none.md")
	if r.code == 0 || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("missing path: exit %d: %s", r.code, r.stdout)
	}

	big := strings.Repeat("é", maxCommentChars+1)
	for name, bad := range map[string][]string{
		"no anchor":          {"thread", "new", "-m", "x"},
		"no text":            {"thread", "new", "--path", "/hum/docs/"},
		"blank text":         {"thread", "new", "-m", "  \n", "--path", "/hum/docs/"},
		"both texts":         {"thread", "new", "-m", "x", "--from", file, "--path", "/hum/docs/"},
		"missing file":       {"thread", "new", "--from", "/nonexistent/x", "--path", "/hum/docs/"},
		"relative path":      {"thread", "new", "-m", "x", "--path", "docs/"},
		"lines without path": {"thread", "new", "-m", "x", "--lines", "1-2"},
		"lines on a dir":     {"thread", "new", "-m", "x", "--path", "/hum/docs/", "--lines", "1-2"},
		"bad lines":          {"thread", "new", "-m", "x", "--path", "/hum/a", "--lines", "3-1"},
		"zero line":          {"thread", "new", "-m", "x", "--path", "/hum/a", "--lines", "0"},
		"lines and version":  {"thread", "new", "-m", "x", "--path", "/hum/a", "--lines", "1", "--version", "main@1"},
		"ref and draft":      {"thread", "new", "-m", "x", "--path", "/hum/a", "--lines", "1", "--ref", "main", "--draft", draftID},
		"bad ref":            {"thread", "new", "-m", "x", "--path", "/hum/a", "--lines", "1", "--ref", "HEAD"},
		"ref without lines":  {"thread", "new", "-m", "x", "--path", "/hum/a", "--ref", "main@1"},
		"rev without draft":  {"thread", "new", "-m", "x", "--path", "/hum/a", "--rev", "2"},
		"draft and path":     {"thread", "new", "-m", "x", "--draft", draftID, "--path", "/hum/a"},
		"version not main@N": {"thread", "new", "-m", "x", "--version", "main", "--path", "/hum/"},
		"version no path":    {"thread", "new", "-m", "x", "--version", "main@1"},
		"extra argument":     {"thread", "new", "x", "--path", "/hum/docs/"},
	} {
		n := len(srv.Requests())
		r = run(t, srv, nil, "", bad...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || len(srv.Requests()) != n {
			t.Fatalf("%s: exit %d: %s", name, r.code, r.stdout)
		}
	}
	n := len(srv.Requests())
	r = run(t, srv, nil, "", "thread", "new", "-m", big, "--path", "/hum/docs/")
	if r.code == 0 || r.errCode(t) != "TOO_LARGE" || len(srv.Requests()) != n {
		t.Fatalf("too long: exit %d: %.300s", r.code, r.stdout)
	}
}

func TestThreadReplyResolveReopen(t *testing.T) {
	srv := discussionServer()
	defer srv.Close()
	_, threads, _ := seedDiscussion(t, srv)
	id := threads[0]

	r := run(t, srv, nil, "", "thread", "reply", id, "-m", "agreed", "--idempotency-key", "rep-1")
	if r.code != 0 {
		t.Fatalf("reply: exit %d: %s", r.code, r.stdout)
	}
	req := srv.Requests()[len(srv.Requests())-1]
	if req.Method != "POST" || req.Path != "/threads/"+id+"/comments" || req.Body != `{"body":"agreed"}` || req.IdempotencyKey != "rep-1" {
		t.Fatalf("reply request %+v", req)
	}
	if m := r.out(t); m["ok"] != true || m["thread_id"] != id || m["body"] != "agreed" {
		t.Fatalf("reply %s", r.stdout)
	}
	// The same key again replays the answer: one comment, not two.
	r = run(t, srv, nil, "", "thread", "reply", id, "-m", "agreed", "--idempotency-key", "rep-1")
	if r.code != 0 {
		t.Fatalf("replay: exit %d: %s", r.code, r.stdout)
	}
	if got := run(t, srv, nil, "", "thread", "show", id).out(t)["comments"].([]any); len(got) != 2 {
		t.Fatalf("after replay: %d comments", len(got))
	}
	r = run(t, srv, nil, "", "thread", "reply", id, "-m", "more", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "added cm_") || !strings.Contains(r.stdout, "next: hum thread show "+id+" -H") {
		t.Fatalf("reply -H: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "thread", "resolve", id)
	if r.code != 0 || r.out(t)["state"] != "resolved" || srv.Requests()[len(srv.Requests())-1].Path != "/threads/"+id+"/resolve" {
		t.Fatalf("resolve: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "thread", "show", id, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "resolved:") || !strings.Contains(r.stdout, "reopen: hum thread reopen "+id) {
		t.Fatalf("show resolved -H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "thread", "reopen", id, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, id+" is open") || !strings.Contains(r.stdout, "undo: hum thread resolve "+id) {
		t.Fatalf("reopen -H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "thread", "resolve", id, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, id+" is resolved") || !strings.Contains(r.stdout, "undo: hum thread reopen "+id) {
		t.Fatalf("resolve -H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "thread", "show", id, "-H")
	if !strings.Contains(r.stdout, "reply: hum thread reply "+id) {
		t.Fatalf("show -H lacks the reply hint: %s", r.stdout)
	}

	r = run(t, srv, nil, "", "thread", "reply", "th_01JFR500000000000000000999", "-m", "x")
	if r.code == 0 || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("unknown thread: exit %d: %s", r.code, r.stdout)
	}
	for _, bad := range [][]string{
		{"thread", "reply", id},
		{"thread", "reply", "-m", "x"},
		{"thread", "reply", "cm_01JFR500000000000000000001", "-m", "x"},
		{"thread", "resolve"},
		{"thread", "reopen", id, threads[1]},
		{"thread", "resolve", "vn_01JFR500000000000000000001"},
	} {
		n := len(srv.Requests())
		r = run(t, srv, nil, "", bad...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || len(srv.Requests()) != n {
			t.Fatalf("%v: exit %d: %s", bad, r.code, r.stdout)
		}
	}
}

func TestCommentEditRm(t *testing.T) {
	srv := discussionServer()
	defer srv.Close()
	_, threads, _ := seedDiscussion(t, srv)
	r := run(t, srv, nil, "", "thread", "reply", threads[1], "-m", "typo")
	if r.code != 0 {
		t.Fatalf("reply: exit %d: %s", r.code, r.stdout)
	}
	cm := r.out(t)["comment_id"].(string)

	r = run(t, srv, nil, "", "comment", "edit", cm, "-m", "fixed", "--idempotency-key", "ed-1")
	req := srv.Requests()[len(srv.Requests())-1]
	if r.code != 0 || req.Method != "PATCH" || req.Path != "/comments/"+cm || req.Body != `{"body":"fixed"}` || req.IdempotencyKey != "ed-1" {
		t.Fatalf("edit: exit %d: %s\n%+v", r.code, r.stdout, req)
	}
	if m := r.out(t); m["body"] != "fixed" || m["edited_at"] == nil {
		t.Fatalf("edit %s", r.stdout)
	}
	r = run(t, srv, nil, "", "comment", "edit", cm, "-m", "fixed again", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "edited "+cm) || !strings.Contains(r.stdout, "next: hum thread show "+threads[1]+" -H") {
		t.Fatalf("edit -H: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "comment", "rm", cm)
	req = srv.Requests()[len(srv.Requests())-1]
	if r.code != 0 || req.Method != "DELETE" || req.Path != "/comments/"+cm || req.IdempotencyKey == "" {
		t.Fatalf("rm: exit %d: %s\n%+v", r.code, r.stdout, req)
	}
	if m := r.out(t); m["deleted"] != true || m["body"] != "" {
		t.Fatalf("rm %s", r.stdout)
	}
	r = run(t, srv, nil, "", "comment", "delete", cm, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "deleted "+cm+" (a tombstone stays in "+threads[1]+")") {
		t.Fatalf("delete -H: exit %d: %s", r.code, r.stdout)
	}

	for _, bad := range [][]string{
		{"comment", "edit", cm},
		{"comment", "edit", threads[0], "-m", "x"},
		{"comment", "rm"},
		{"comment", "rm", cm, cm},
	} {
		n := len(srv.Requests())
		r = run(t, srv, nil, "", bad...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || len(srv.Requests()) != n {
			t.Fatalf("%v: exit %d: %s", bad, r.code, r.stdout)
		}
	}
	r = run(t, srv, nil, "", "comment")
	if r.code != apierr.ExitUsage || !strings.Contains(r.stdout, "edit or rm") {
		t.Fatalf("no subcommand: exit %d: %s", r.code, r.stdout)
	}
}

func TestNoteAddRm(t *testing.T) {
	srv := discussionServer()
	defer srv.Close()

	r := run(t, srv, nil, "", "note", "add", "/hum/docs/", "-m", "docs freeze until R1", "--idempotency-key", "n-1")
	req := srv.Requests()[len(srv.Requests())-1]
	if r.code != 0 || req.Method != "POST" || req.Path != "/notes" || req.IdempotencyKey != "n-1" ||
		req.Body != `{"version":"main","prefix":"/hum/docs/","body":"docs freeze until R1"}` {
		t.Fatalf("add: exit %d: %s\n%+v", r.code, r.stdout, req)
	}
	m := r.out(t)
	id, _ := m["note_id"].(string)
	if m["ok"] != true || !strings.HasPrefix(id, "vn_") || m["version"] != "main@1" {
		t.Fatalf("add %s", r.stdout)
	}
	r = run(t, srv, nil, "", "note", "add", "/hum/go.mod", "-m", "pinned", "--version", "main@1", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "added vn_") || !strings.Contains(r.stdout, "on main@1 /hum/go.mod") ||
		!strings.Contains(r.stdout, "next: hum note list /hum/go.mod --to main@1 -H") {
		t.Fatalf("add -H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "note", "add", "/hum/none/", "-m", "x")
	if r.code == 0 || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("missing prefix: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "note", "rm", id)
	req = srv.Requests()[len(srv.Requests())-1]
	if r.code != 0 || req.Method != "DELETE" || req.Path != "/notes/"+id || r.stdout != `{"ok":true,"note_id":"`+id+`","deleted":true}`+"\n" {
		t.Fatalf("rm: exit %d: %s\n%+v", r.code, r.stdout, req)
	}
	if got := run(t, srv, nil, "", "note", "list").out(t)["notes"].([]any); len(got) != 1 {
		t.Fatalf("after rm: %d notes", len(got))
	}
	r = run(t, srv, nil, "", "note", "delete", id)
	if r.code == 0 || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("rm twice: exit %d: %s", r.code, r.stdout)
	}

	for name, bad := range map[string][]string{
		"no prefix":      {"note", "add", "-m", "x"},
		"two prefixes":   {"note", "add", "/hum/a", "/hum/b", "-m", "x"},
		"relative":       {"note", "add", "docs/", "-m", "x"},
		"bad version":    {"note", "add", "/hum/", "-m", "x", "--version", "1"},
		"no text":        {"note", "add", "/hum/"},
		"rm no id":       {"note", "rm"},
		"rm a thread id": {"note", "rm", "th_01JFR500000000000000000001"},
	} {
		n := len(srv.Requests())
		r = run(t, srv, nil, "", bad...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || len(srv.Requests()) != n {
			t.Fatalf("%s: exit %d: %s", name, r.code, r.stdout)
		}
	}
	n := len(srv.Requests())
	r = run(t, srv, nil, "", "note", "add", "/hum/", "-m", strings.Repeat("x", maxNoteChars+1))
	if r.code == 0 || r.errCode(t) != "TOO_LARGE" || len(srv.Requests()) != n {
		t.Fatalf("too long: exit %d: %.300s", r.code, r.stdout)
	}
}
