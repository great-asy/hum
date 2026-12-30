package api_test

import (
	"bytes"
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
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/testserver"
)

// Verification evidence and the green line through a real humd (D44): the
// handlers, pgcore and the idempotency store together, and the bodies
// against openapi Attestation, Pointer and the two event payloads.
func TestAttestationsOnRealServer(t *testing.T) {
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
	// The bootstrap key has no attest and cannot issue one (v01Ops); give
	// it the op in the table, as an operator would have to today.
	_, err = srv.Pool.Exec(ctx, `UPDATE access_keys SET ops = array_append(ops, 'attest') WHERE key_id = $1`, a.KeyID)
	must(err)
	_, err = c.CreateRepo(ctx, a, core.CreateRepoRequest{Name: "kb"})
	must(err)
	put := func(p, s string) core.Change { return core.Change{Path: p, Op: core.OpAdd, Content: []byte(s)} }
	commit := func(ch ...core.Change) int64 {
		t.Helper()
		d, err := c.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "commit"})
		must(err)
		w, err := c.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: ch})
		must(err)
		m, err := c.Merge(ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
		must(err)
		return m.Seq
	}
	do := func(method, path, idem string, body any) (int, http.Header, []byte) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+"/api/v1"+path, rd)
		req.Header.Set("Authorization", "Bearer "+srv.AdminKey)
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
		return resp.StatusCode, resp.Header, b
	}
	obj := func(b []byte) map[string]any {
		t.Helper()
		var m map[string]any
		must(json.Unmarshal(b, &m))
		return m
	}

	commit(put("/kb/.hum/review.yaml", "green_checks:\n  - name: ci:unit\n    watch: [src/]\n"))
	seq := commit(put("/kb/src/a.go", "package a\n"))
	vh := sha256.New()
	blob := sha256.Sum256([]byte("package a\n"))
	vh.Write([]byte("/kb/src/a.go"))
	vh.Write([]byte{0})
	vh.Write(blob[:])
	viewHash := "sha256:" + hexOf(vh.Sum(nil))

	// POST /attestations: 201, replayed byte for byte with the same key.
	body := map[string]any{"version": "main@" + strconv.FormatInt(seq, 10), "check": "ci:unit", "status": "pass",
		"watch": []string{"/kb/src/"}, "view_hash": viewHash, "url": "https://ci.example/7"}
	st, _, b1 := do("POST", "/attestations", "att-1", body)
	if st != 201 {
		t.Fatalf("attest main: %d %s", st, b1)
	}
	st, hdr, b2 := do("POST", "/attestations", "att-1", body)
	if st != 201 || hdr.Get("Idempotent-Replayed") != "true" || !bytes.Equal(b1, b2) {
		t.Fatalf("replay: %d %v\n%s\n%s", st, hdr, b1, b2)
	}
	att := obj(b1)
	for _, k := range []string{"attestation_id", "subject", "repo", "draft_id", "rev", "ref", "base_seq", "check", "status", "watch",
		"view_hash", "reporter", "key_id", "self_reported", "url", "summary", "current", "created_at"} {
		if _, ok := att[k]; !ok {
			t.Fatalf("attestation has no %s: %s", k, b1)
		}
	}
	if att["subject"] != "ref_seq" || att["repo"] != "kb" || att["base_seq"] != float64(seq) || att["view_hash"] != viewHash ||
		att["self_reported"] != true || att["draft_id"] != nil || att["current"] != true {
		// The bootstrap key is a person key: its evidence is self-reported.
		t.Fatalf("attestation %s", b1)
	}
	// A wrong view_hash: 400 with field view_hash.
	bad := map[string]any{"version": "main@1", "check": "ci:unit", "status": "pass", "watch": []string{"/kb/src/"}, "view_hash": viewHash}
	if st, _, b := do("POST", "/attestations", "att-2", bad); st != 400 || obj(b)["error"].(map[string]any)["details"].(map[string]any)["field"] != "view_hash" {
		t.Fatalf("bad view_hash: %d %s", st, b)
	}
	if st, _, b := do("GET", "/attestations?version=main@"+strconv.FormatInt(seq, 10), "", nil); st != 200 || len(obj(b)["attestations"].([]any)) != 1 {
		t.Fatalf("list main: %d %s", st, b)
	}

	// Draft evidence through the route.
	d, err := c.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "d", Paths: []string{"/kb/src/"}})
	must(err)
	w, err := c.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/src/b.go", "package b\n")}})
	must(err)
	st, _, b := do("POST", "/drafts/"+d.Draft.ID+"/attestations", "att-3", map[string]any{"rev": w.Rev, "check": "local:test", "status": "fail", "watch": []string{"/kb/src/"}})
	if st != 201 || obj(b)["subject"] != "draft_rev" || obj(b)["rev"] != float64(w.Rev) || obj(b)["current"] != true {
		t.Fatalf("attest draft: %d %s", st, b)
	}
	if st, _, b := do("POST", "/drafts/"+d.Draft.ID+"/attestations", "att-4", map[string]any{"rev": w.Rev + 1, "check": "c", "status": "pass", "watch": []string{"/kb/"}}); st != 404 {
		t.Fatalf("missing rev: %d %s", st, b)
	}
	if st, _, b := do("GET", "/drafts/"+d.Draft.ID+"/attestations", "", nil); st != 200 || len(obj(b)["attestations"].([]any)) != 1 {
		t.Fatalf("list draft: %d %s", st, b)
	}

	// The green line: nothing until the job runs; self-reported evidence
	// does not move it, CI evidence does.
	if st, _, b := do("GET", "/pointers", "", nil); st != 200 || string(b) != `{"pointers":[]}` {
		t.Fatalf("pointers before: %d %s", st, b)
	}
	_, err = srv.Pool.Exec(ctx, `INSERT INTO leases (name, holder, until) VALUES ($1, 't', now() + interval '1 hour')`, pgcore.GreenLeaseName)
	must(err)
	run := core.GreenRun{Holder: "t", Now: time.Now(), LeaseTTL: time.Minute}
	rep, err := c.AdvanceGreen(ctx, run)
	must(err)
	if len(rep.Repos) != 1 || rep.Repos[0].Moved {
		t.Fatalf("moved on self-reported evidence: %+v", rep)
	}
	_, err = srv.Pool.Exec(ctx, `UPDATE attestations SET self_reported = false WHERE subject_kind = 2`)
	must(err)
	rep, err = c.AdvanceGreen(ctx, run)
	must(err)
	if !rep.Repos[0].Moved || rep.Repos[0].To != seq {
		t.Fatalf("report %+v", rep)
	}
	st, _, b = do("GET", "/pointers?repo=kb", "", nil)
	ps := obj(b)["pointers"].([]any)
	if st != 200 || len(ps) != 1 {
		t.Fatalf("pointers: %d %s", st, b)
	}
	p := ps[0].(map[string]any)
	if p["repo"] != "kb" || p["name"] != "main-green" || p["kind"] != "green" || p["seq"] != float64(seq) || p["moved_by"] != "app:humd" ||
		len(p["attestations"].([]any)) != 1 || p["attestations"].([]any)[0] != att["attestation_id"] {
		t.Fatalf("pointer %s", b)
	}
	if st, _, b := do("GET", "/pointers?repo=nope", "", nil); st != 404 {
		t.Fatalf("missing repo: %d %s", st, b)
	}

	// Both event types reach GET /events with their openapi data.
	st, _, b = do("GET", "/events?limit=1000", "", nil)
	if st != 200 {
		t.Fatalf("events: %d %s", st, b)
	}
	seen := map[string]map[string]any{}
	for _, e := range obj(b)["events"].([]any) {
		ev := e.(map[string]any)
		if data, ok := ev["data"].(map[string]any); ok {
			seen[ev["type"].(string)] = data
		}
	}
	added, green := seen["attestation.added"], seen["ref.green_advanced"]
	if added == nil || green == nil {
		t.Fatalf("events seen %v", seen)
	}
	if added["draft"].(map[string]any)["id"] != d.Draft.ID || added["status"] != "fail" || added["subject"] != "draft_rev" {
		t.Fatalf("attestation.added %v", added)
	}
	if green["repo"] != "kb" || green["pointer"] != "main-green" || green["from_seq"] != float64(0) || green["to_seq"] != float64(seq) {
		t.Fatalf("ref.green_advanced %v", green)
	}
}

func hexOf(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, x := range b {
		out = append(out, digits[x>>4], digits[x&15])
	}
	return string(out)
}
