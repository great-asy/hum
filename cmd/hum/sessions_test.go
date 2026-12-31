package main

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestSessionList(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	for _, s := range []string{"s-a", "s-b"} {
		if r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/", "--session", s, "--ttl", "1h", "--ops", "read"); r.code != 0 {
			t.Fatalf("key create %s: exit %d: %s", s, r.code, r.stdout)
		}
	}

	r := run(t, srv, nil, "", "session", "list", "--state", "active", "--principal", "user:tester", "--runtime", "claude-code",
		"--model", "m1", "--limit", "5", "--cursor", "c1")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	req := srv.Requests()[len(srv.Requests())-1]
	if req.Path != "/sessions" || req.Query != "cursor=c1&limit=5&model=m1&principal=user%3Atester&runtime=claude-code&state=active" {
		t.Fatalf("request %+v", req)
	}
	m := r.out(t)
	if m["ok"] != true || len(m["sessions"].([]any)) != 2 {
		t.Fatalf("list %s", r.stdout)
	}

	r = run(t, srv, nil, "", "sessions", "--jsonl")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 2 || !strings.Contains(lines[0], `"session_id":"s-a"`) || strings.Contains(r.stdout, `"ok"`) {
		t.Fatalf("jsonl: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "session", "list", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "SESSION") || !strings.Contains(r.stdout, "s-b") || !strings.Contains(r.stdout, "active") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}

	for _, bad := range [][]string{{"session", "list", "--state", "done"}, {"session", "list", "extra"}} {
		n := len(srv.Requests())
		r = run(t, srv, nil, "", bad...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || len(srv.Requests()) != n {
			t.Fatalf("%v: exit %d: %s", bad, r.code, r.stdout)
		}
	}
	r = run(t, srv, nil, "", "session")
	if r.code != apierr.ExitUsage || !strings.Contains(r.stdout, "list, show or timeline") {
		t.Fatalf("no subcommand: exit %d: %s", r.code, r.stdout)
	}
}

func TestSessionShowAndTimeline(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	if r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/", "--session", "s-9f2c", "--ttl", "1h", "--ops", "read"); r.code != 0 {
		t.Fatalf("key create: exit %d: %s", r.code, r.stdout)
	}

	r := run(t, srv, nil, "", "session", "show", "s-9f2c", "--principal", "user:tester")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	if req := srv.Requests()[len(srv.Requests())-1]; req.Path != "/sessions/s-9f2c" || req.Query != "principal=user%3Atester" {
		t.Fatalf("request %+v", req)
	}
	if m := r.out(t); m["ok"] != true || m["session_id"] != "s-9f2c" || len(m["keys"].([]any)) != 1 {
		t.Fatalf("show %s", r.stdout)
	}

	r = run(t, srv, nil, "", "session", "show", "s-9f2c", "-H")
	for _, want := range []string{"session:", "s-9f2c", "counts:", "0 drafts", "keys:", "next: hum session timeline s-9f2c -H"} {
		if r.code != 0 || !strings.Contains(r.stdout, want) {
			t.Fatalf("-H lacks %q: exit %d: %s", want, r.code, r.stdout)
		}
	}

	r = run(t, srv, nil, "", "session", "show", "s-none")
	if r.code == 0 || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("unknown: exit %d: %s", r.code, r.stdout)
	}

	// Without an id: a person's key has no session to default to, and hum
	// says so without reading /sessions.
	n := len(srv.Requests())
	r = run(t, srv, nil, "", "session", "show")
	if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || !strings.Contains(r.stdout, "no agent session") {
		t.Fatalf("person key: exit %d: %s", r.code, r.stdout)
	}
	if reqs := srv.Requests()[n:]; len(reqs) != 1 || reqs[0].Path != "/whoami" {
		t.Fatalf("person key requests %+v", reqs)
	}
	// A session key reads its own session.
	srv.AgentSession = "s-9f2c"
	r = run(t, srv, nil, "", "session", "show")
	if r.code != 0 || r.out(t)["session_id"] != "s-9f2c" {
		t.Fatalf("own session: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "session", "timeline", "--action", "draft.merge", "--limit", "3")
	if r.code != 0 {
		t.Fatalf("timeline: exit %d: %s", r.code, r.stdout)
	}
	if req := srv.Requests()[len(srv.Requests())-1]; req.Path != "/sessions/s-9f2c/timeline" || req.Query != "action=draft.merge&limit=3" {
		t.Fatalf("timeline request %+v", req)
	}
	if m := r.out(t); m["ok"] != true || m["session_id"] != "s-9f2c" {
		t.Fatalf("timeline %s", r.stdout)
	}
	r = run(t, srv, nil, "", "session", "timeline", "s-9f2c", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "ACTION") {
		t.Fatalf("timeline -H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "session", "timeline", "s-9f2c", "--jsonl")
	if r.code != 0 || r.stdout != "" {
		t.Fatalf("timeline jsonl (no entries): exit %d: %q", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "session", "timeline", "a", "b")
	if r.code != apierr.ExitUsage {
		t.Fatalf("two ids: exit %d: %s", r.code, r.stdout)
	}
}

func TestActivity(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	var drafts []string
	for _, title := range []string{"one", "two", "three"} {
		r := run(t, srv, nil, "", "draft", "new", title, "--paths", "/hum/")
		if r.code != 0 {
			t.Fatalf("draft new: exit %d: %s", r.code, r.stdout)
		}
		drafts = append(drafts, r.out(t)["draft_id"].(string))
	}

	r := run(t, srv, nil, "", "activity", "--limit", "2")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	items := m["items"].([]any)
	if m["ok"] != true || len(items) != 2 || m["next_cursor"] == nil || items[0].(map[string]any)["repo"] != "hum" {
		t.Fatalf("page %s", r.stdout)
	}
	newest := int64(items[0].(map[string]any)["id"].(float64))

	r = run(t, srv, nil, "", "activity", "--jsonl", "--limit", "1", "--types", "draft.created")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 3 || !strings.Contains(lines[2], drafts[0]) {
		t.Fatalf("jsonl: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "activity", "--repo", "hum", "--prefix", "/hum/", "--types", "draft.created,thread.created",
		"--principal", "user:tester", "--session", "s-1", "--actor-kind", "agent,human", "--draft", drafts[1], "--after", "1")
	if r.code != 0 {
		t.Fatalf("filters: exit %d: %s", r.code, r.stdout)
	}
	want := "actor_kind=agent%2Chuman&after=1&draft_id=" + drafts[1] + "&prefix=%2Fhum%2F&principal=user%3Atester&repo=hum" +
		"&session=s-1&types=draft.created%2Cthread.created"
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != want {
		t.Fatalf("query\n %q\nwant\n %q", q, want)
	}

	r = run(t, srv, nil, "", "activity", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "draft.created") || !strings.Contains(r.stdout, "user:tester") ||
		!strings.Contains(r.stdout, "newer: hum activity --after ") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "activity", "--after", strconv.FormatInt(newest, 10))
	if r.code != 0 || len(r.out(t)["items"].([]any)) != 0 {
		t.Fatalf("refresh: exit %d: %s", r.code, r.stdout)
	}

	for _, bad := range [][]string{
		{"activity", "--actor-kind", "robot"},
		{"activity", "--repo", "/hum/"},
		{"activity", "--prefix", "hum/"},
		{"activity", "--after", "-1"},
		{"activity", "extra"},
	} {
		n := len(srv.Requests())
		r = run(t, srv, nil, "", bad...)
		if r.code != apierr.ExitUsage || len(srv.Requests()) != n {
			t.Fatalf("%v: exit %d, %d requests: %s", bad, r.code, len(srv.Requests())-n, r.stdout)
		}
	}
}

// TestEventTypesHelpMatchesOpenAPI keeps the --types list of hum events and
// hum activity equal to the EventType enum.
func TestEventTypesHelpMatchesOpenAPI(t *testing.T) {
	b, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Skip("openapi.yaml not found:", err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Enum []string `yaml:"enum"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(b, &spec); err != nil {
		t.Fatal(err)
	}
	want := spec.Components.Schemas["EventType"].Enum
	got := strings.Split(eventTypesHelp, ", ")
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("eventTypesHelp\n %v\nopenapi EventType\n %v", got, want)
	}
	kinds := spec.Components.Schemas["ActorKind"].Enum
	if len(kinds) != len(actorKinds) {
		t.Errorf("actorKinds %v, openapi ActorKind %v", actorKinds, kinds)
	}
	for _, k := range kinds {
		if !actorKinds[k] {
			t.Errorf("actor kind %q missing", k)
		}
	}
}
