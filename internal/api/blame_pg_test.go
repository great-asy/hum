package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/testserver"
)

// GET /blame through a real humd (D55): the route, the handler, pgcore and
// the body against openapi BlameResponse.
func TestBlameOnRealServer(t *testing.T) {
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
	commit := func(msg string, ch ...core.Change) int64 {
		t.Helper()
		r, err := c.Commit(ctx, a, core.CommitRequest{Message: msg, Changes: ch})
		must(err)
		return r.Seq
	}
	get := func(q string) (int, http.Header, map[string]any) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/blame?"+q, nil)
		req.Header.Set("Authorization", "Bearer "+srv.AdminKey)
		resp, err := http.DefaultClient.Do(req)
		must(err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		must(err)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s: %d %s", q, resp.StatusCode, b)
		}
		return resp.StatusCode, resp.Header, m
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		s, _ := e["code"].(string)
		return s
	}

	const p = "/kb/src/a.txt"
	v1 := "one\ntwo\nthree\n"
	v2 := "one\nTWO\nthree\nfour\n"
	s1 := commit("Add a\n\nbody", core.Change{Path: p, Op: core.OpAdd, Content: []byte(v1)})
	h1 := core.Hash(sha256.Sum256([]byte(v1)))
	s2 := commit("Edit a", core.Change{Path: p, Op: core.OpModify, BaseBlob: &h1, Content: []byte(v2)})
	commit("bin", core.Change{Path: "/kb/src/bin", Op: core.OpAdd, Content: []byte("a\x00b")})

	st, hdr, m := get("path=" + p)
	if st != 200 || hdr.Get("X-Hum-Seq") != strconv.FormatInt(s2+1, 10) {
		t.Fatalf("blame: %d %v %v", st, hdr, m)
	}
	for _, k := range []string{"path", "ref", "seq", "blob", "line_count", "ranges", "changesets", "stopped_at", "stopped_because"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("no %s: %v", k, m)
		}
	}
	h2 := sha256.Sum256([]byte(v2))
	if m["path"] != p || m["ref"] != "main" || m["seq"] != float64(s2+1) || m["blob"] != "sha256:"+hexOf(h2[:]) || m["line_count"] != float64(4) ||
		m["stopped_at"] != nil || m["stopped_because"] != nil {
		t.Fatalf("header %v", m)
	}
	rg := m["ranges"].([]any)
	want := []struct{ start, count, seq float64 }{{1, 1, float64(s1)}, {2, 1, float64(s2)}, {3, 1, float64(s1)}, {4, 1, float64(s2)}}
	if len(rg) != len(want) {
		t.Fatalf("ranges %v", rg)
	}
	for i, w := range want {
		r := rg[i].(map[string]any)
		if r["start"] != w.start || r["count"] != w.count || r["seq"] != w.seq {
			t.Fatalf("range %d %v, want %v", i, r, w)
		}
	}
	cs := m["changesets"].([]any)
	if len(cs) != 2 {
		t.Fatalf("changesets %v", cs)
	}
	c0, c1 := cs[0].(map[string]any), cs[1].(map[string]any)
	if c0["seq"] != float64(s2) || c1["seq"] != float64(s1) || c1["message"] != "Add a" || c0["kind"] != "normal" ||
		c0["created_at"] == nil || c0["by"].(map[string]any)["author"] == nil {
		t.Fatalf("changesets %v", cs)
	}
	if _, ok := c0["draft_id"]; !ok {
		t.Fatalf("no draft_id: %v", c0)
	}

	// depth: the oldest version compared and null runs
	st, _, m = get("path=" + p + "&depth=1")
	if r := m["ranges"].([]any); st != 200 || len(r) != 1 || r[0].(map[string]any)["seq"] != nil || r[0].(map[string]any)["count"] != float64(4) ||
		m["stopped_at"] != float64(s2) || m["stopped_because"] != "depth" || len(m["changesets"].([]any)) != 0 {
		t.Fatalf("depth 1: %d %v", st, m)
	}
	// a fixed version
	if st, _, m = get("path=" + p + "&ref=main@" + strconv.FormatInt(s1, 10)); st != 200 || m["seq"] != float64(s1) || len(m["ranges"].([]any)) != 1 {
		t.Fatalf("main@s1: %d %v", st, m)
	}
	// the green line of the repo
	_, err = srv.Pool.Exec(ctx, `INSERT INTO pointers (repo_id, name, kind, ref_id, seq, version, moved_by, moved_at)
	  SELECT repo_id, $1, $2, 1, $3, 0, 'test', now() FROM repos WHERE name = 'kb'`, core.PointerMainGreen, int16(core.PointerGreen), s1)
	must(err)
	if st, _, m = get("path=" + p + "&ref=main-green/kb"); st != 200 || m["seq"] != float64(s1) || m["line_count"] != float64(3) {
		t.Fatalf("main-green/kb: %d %v", st, m)
	}

	// errors
	for _, tc := range []struct {
		q    string
		st   int
		code string
	}{
		{"path=/kb/src/", 400, "INVALID_PATH"},
		{"path=/kb/src", 400, "INVALID_PATH"},
		{"path=/kb/none.txt", 404, "NOT_FOUND"},
		{"path=/kb/src/bin", 422, "NOT_TEXT"},
		{"path=" + p + "&depth=0", 400, "INVALID_ARGUMENT"},
		{"path=" + p + "&depth=5001", 400, "INVALID_ARGUMENT"},
		{"path=" + p + "&depth=x", 400, "INVALID_ARGUMENT"},
		{"", 400, "INVALID_ARGUMENT"},
	} {
		if st, _, m := get(tc.q); st != tc.st || errCode(m) != tc.code {
			t.Errorf("%q: %d %v, want %d %s", tc.q, st, m, tc.st, tc.code)
		}
	}
}
