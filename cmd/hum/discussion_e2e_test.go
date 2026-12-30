package main

// End-to-end test of hum thread and hum note (D51) against a whole humd in
// this process (internal/testserver). It needs PostgreSQL: set
// HUM_TEST_PG_DSN (a role that may CREATE DATABASE); without it it skips.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/testserver"
)

func TestDiscussionE2E(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn, JobPoll: time.Hour})
	if err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer srv.Close()
	home := t.TempDir()
	hum := func(args ...string) result {
		t.Helper()
		vars := map[string]string{"HOME": home, "HUM_SERVER": srv.URL, "HUM_KEY": srv.AdminKey,
			"HUM_CONFIG": filepath.Join(home, "none.yaml")}
		var stdout, stderr bytes.Buffer
		a := &app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr, wd: home,
			getenv: func(k string) string { return vars[k] }}
		code := a.run(ctx, args)
		r := result{code, stdout.String(), stderr.String()}
		if code != 0 {
			t.Fatalf("hum %s: exit %d: %s", strings.Join(args, " "), code, r.stdout)
		}
		return r
	}
	hum("repo", "create", "talk")
	src := filepath.Join(t.TempDir(), "a.md")
	if err := os.WriteFile(src, []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head := "main@" + strconv.FormatInt(int64(hum("commit", "-m", "seed", "/talk/docs/a.md="+src).out(t)["seq"].(float64)), 10)

	// The writes through hum: a line thread, a reply, a note.
	id := hum("thread", "new", "-m", "why two?", "--path", "/talk/docs/a.md", "--lines", "2").out(t)["thread"].(map[string]any)["thread_id"].(string)
	cm := hum("thread", "reply", id, "-m", "because").out(t)["comment_id"].(string)
	hum("note", "add", "/talk/docs/", "-m", "docs freeze", "--version", head)
	list := hum("thread", "list", "--path", "/talk/docs/", "--kind", "line", "--state", "open").out(t)["threads"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["thread_id"] != id {
		t.Fatalf("thread list: %v", list)
	}
	if got := hum("thread", "list", "--version", head, "--jsonl").stdout; strings.Count(got, "\n") != 1 || !strings.Contains(got, id) {
		t.Fatalf("thread list --version --jsonl: %q", got)
	}
	show := hum("thread", "show", id).out(t)
	if cs := show["comments"].([]any); len(cs) != 2 || cs[1].(map[string]any)["body"] != "because" {
		t.Fatalf("thread show: %v", show)
	}
	if out := hum("thread", "show", id, "-H").stdout; !strings.Contains(out, "current, lines 2-2 at "+head) || !strings.Contains(out, "  why two?") {
		t.Fatalf("thread show -H:\n%s", out)
	}
	notes := hum("note", "list", "/talk/docs/a.md", "--to", head).out(t)["notes"].([]any)
	if len(notes) != 1 || notes[0].(map[string]any)["body"] != "docs freeze" {
		t.Fatalf("note list: %v", notes)
	}
	note := notes[0].(map[string]any)["note_id"].(string)

	// Edit, delete, resolve, reopen; then the thread reads back that way.
	if m := hum("comment", "edit", cm, "-m", "because three").out(t); m["body"] != "because three" || m["edited_at"] == nil {
		t.Fatalf("comment edit: %v", m)
	}
	if m := hum("thread", "resolve", id).out(t); m["state"] != "resolved" {
		t.Fatalf("resolve: %v", m)
	}
	if got := hum("thread", "list", "--state", "open").out(t)["threads"].([]any); len(got) != 0 {
		t.Fatalf("open threads after resolve: %v", got)
	}
	if m := hum("thread", "reopen", id, "--idempotency-key", "reopen-1").out(t); m["state"] != "open" {
		t.Fatalf("reopen: %v", m)
	}
	if m := hum("comment", "rm", cm).out(t); m["deleted"] != true || m["body"] != "" {
		t.Fatalf("comment rm: %v", m)
	}
	show = hum("thread", "show", id).out(t)
	if th := show["thread"].(map[string]any); th["state"] != "open" || th["comment_count"] != float64(1) {
		t.Fatalf("thread after edits: %v", th)
	}
	hum("note", "rm", note)
	if got := hum("note", "list").out(t)["notes"].([]any); len(got) != 0 {
		t.Fatalf("notes after rm: %v", got)
	}

	// A read-only key may comment (D51) but not leave a note, which needs
	// write (OP_FORBIDDEN, need write).
	keyFile := filepath.Join(t.TempDir(), "reader")
	hum("key", "create", "--paths", "/talk/", "--ops", "read", "--principal", "user:rita",
		"--author-name", "Rita", "--author-email", "rita@example.com", "--out", keyFile)
	asReader := func(args ...string) result {
		t.Helper()
		vars := map[string]string{"HOME": home, "HUM_SERVER": srv.URL, "HUM_KEY_FILE": keyFile,
			"HUM_CONFIG": filepath.Join(home, "none.yaml")}
		var stdout, stderr bytes.Buffer
		a := &app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr, wd: home,
			getenv: func(k string) string { return vars[k] }}
		return result{a.run(ctx, args), stdout.String(), stderr.String()}
	}
	if r := asReader("thread", "reply", id, "-m", "read-only reviewer here"); r.code != 0 {
		t.Fatalf("reader reply: exit %d: %s", r.code, r.stdout)
	}
	if r := asReader("note", "add", "/talk/docs/", "-m", "x"); r.code == 0 || r.errCode(t) != "OP_FORBIDDEN" {
		t.Fatalf("reader note add: exit %d: %s", r.code, r.stdout)
	}
}
