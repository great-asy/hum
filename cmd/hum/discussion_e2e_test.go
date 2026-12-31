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

	"github.com/airingursb/hum/internal/client"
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

	c := client.New(srv.URL, srv.AdminKey)
	th, err := c.CreateThread(ctx, client.CreateThreadRequest{Anchor: client.ThreadAnchor{Kind: "line", Path: "/talk/docs/a.md",
		Version: "main", Lines: &client.LineRange{From: 2, To: 2}}, Body: "why two?"}, "")
	if err != nil {
		t.Fatalf("create thread: %v", err)
	}
	id := th.Thread.ThreadID
	if _, err := c.AddComment(ctx, id, "because", ""); err != nil {
		t.Fatalf("add comment: %v", err)
	}
	if _, err := c.CreateNote(ctx, client.CreateNoteRequest{Version: head, Prefix: "/talk/docs/", Body: "docs freeze"}, ""); err != nil {
		t.Fatalf("create note: %v", err)
	}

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
}
