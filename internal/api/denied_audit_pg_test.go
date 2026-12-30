package api_test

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

// A write refused by the route's op check (x-hum-ops) never reaches core;
// it must still leave a result=denied audit entry under the agent session
// (13.6), so GET /audit lists it and SessionCounts.Denied (D51) counts it.
// Seen on the demo: hum submit with a session key without merge got 403
// MERGE_NOT_ALLOWED and the session's Refused lane stayed empty.
func TestRouteRefusalsAuditedOnRealServer(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn, JobPoll: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c, a := srv.Core, srv.Admin
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = c.CreateRepo(ctx, a, core.CreateRepoRequest{Name: "kb"})
	must(err)
	issued, err := c.IssueKey(ctx, a, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_refused",
		AgentRuntime: "codex", ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite}})
	must(err)
	sk, err := c.Authenticate(ctx, issued.Secret)
	must(err)
	d, err := c.OpenDraft(ctx, sk, core.OpenDraftRequest{Title: "mine"})
	must(err)
	wr, err := c.WriteChanges(ctx, sk, core.WriteChangesRequest{DraftID: d.Draft.ID,
		Changes: []core.Change{{Path: "/kb/a.md", Op: core.OpAdd, Content: []byte("a\n")}}})
	must(err)

	do := func(key, method, path, idem string, body any) (int, []byte) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+"/api/v1"+path, rd)
		req.Header.Set("Authorization", "Bearer "+key)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		resp, err := http.DefaultClient.Do(req)
		must(err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		must(err)
		return resp.StatusCode, b
	}
	type entry struct {
		Action       string  `json:"action"`
		Target       string  `json:"target"`
		Result       string  `json:"result"`
		ErrorCode    *string `json:"error_code"`
		AgentSession *string `json:"agent_session"`
	}
	deniedEntries := func() []entry {
		t.Helper()
		st, b := do(srv.AdminKey, "GET", "/audit?limit=500", "", nil)
		if st != http.StatusOK {
			t.Fatalf("GET /audit %d %s", st, b)
		}
		var page struct {
			Entries []entry `json:"entries"`
		}
		must(json.Unmarshal(b, &page))
		var out []entry
		for _, e := range page.Entries {
			if e.Result == "denied" {
				out = append(out, e)
			}
		}
		return out
	}
	deniedCount := func() int {
		t.Helper()
		g, err := c.GetSession(ctx, a, "s_refused", a.Principal)
		must(err)
		return g.Counts.Denied
	}

	cases := []struct {
		method, path, action, target, code string
		body                               any
	}{
		{"POST", "/drafts/" + d.Draft.ID + "/merge", "draft.merge", "draft/" + d.Draft.ID, "MERGE_NOT_ALLOWED", map[string]any{"rev": wr.Rev}},
		{"POST", "/commit", "commit", "draft/-", "MERGE_NOT_ALLOWED",
			map[string]any{"message": "x", "changes": []any{map[string]any{"op": "add", "path": "/kb/b.md", "content": "b\n"}}}},
		{"POST", "/keys", "key.issue", "key/-", "OP_FORBIDDEN", map[string]any{"kind": "session", "expires_in": "1h"}},
		{"POST", "/repos", "repo.create", "repo/-", "OP_FORBIDDEN", map[string]any{"name": "other"}},
	}
	for i, tc := range cases {
		st, b := do(issued.Secret, tc.method, tc.path, "idem-"+tc.action, tc.body)
		if st != http.StatusForbidden || !bytes.Contains(b, []byte(tc.code)) {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, st, b)
		}
		es := deniedEntries()
		if len(es) != i+1 {
			t.Fatalf("%s %s: %d denied entries, want %d: %+v", tc.method, tc.path, len(es), i+1, es)
		}
		e := es[len(es)-1]
		if e.Action != tc.action || e.Target != tc.target || e.ErrorCode == nil || *e.ErrorCode != tc.code ||
			e.AgentSession == nil || *e.AgentSession != "s_refused" {
			t.Fatalf("%s %s: entry %+v", tc.method, tc.path, e)
		}
		if n := deniedCount(); n != i+1 {
			t.Fatalf("%s %s: SessionCounts.Denied = %d, want %d", tc.method, tc.path, n, i+1)
		}
	}

	// A refused read is not audited.
	if st, b := do(issued.Secret, "GET", "/audit", "", nil); st != http.StatusForbidden {
		t.Fatalf("GET /audit with a session key: %d %s", st, b)
	}
	if n := len(deniedEntries()); n != len(cases) {
		t.Fatalf("read refusal audited: %d denied entries", n)
	}
}
