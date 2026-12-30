package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/testserver"
)

// #291 through a real humd: the bootstrap key holds every known op, and an
// admin key of an older deployment (the five v0.1 ops only) issues attest
// and review keys over POST /keys that then work on POST /attestations and
// POST /drafts/{id}/approvals. Non-admin issuers and wider paths still fail.
func TestAdminIssuesAttestAndReviewKeysOnRealServer(t *testing.T) {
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
	do := func(secret, method, path, idem string, body any) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+"/api/v1"+path, rd)
		req.Header.Set("Authorization", "Bearer "+secret)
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
		var m map[string]any
		if len(b) > 0 {
			must(json.Unmarshal(b, &m))
		}
		return resp.StatusCode, m
	}
	strs := func(v any) []string {
		var out []string
		for _, x := range v.([]any) {
			out = append(out, x.(string))
		}
		return out
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		s, _ := e["code"].(string)
		return s
	}
	issue := func(secret, idem string, body map[string]any) (int, map[string]any) {
		t.Helper()
		body["kind"] = "service"
		if body["name"] == nil {
			body["name"] = idem
		}
		return do(secret, "POST", "/keys", idem, body)
	}

	// A new deployment: the bootstrap key holds every known op.
	st, me := do(srv.AdminKey, "GET", "/whoami", "", nil)
	if st != 200 {
		t.Fatalf("whoami: %d %v", st, me)
	}
	if ops := strs(me["ops"]); !slices.Equal(ops, auth.KnownOps()) {
		t.Fatalf("bootstrap ops %v", ops)
	}

	// An older deployment: cut the bootstrap key back to the v0.1 ops.
	_, err = srv.Pool.Exec(ctx, `UPDATE access_keys SET ops = ARRAY['read','write','merge','admin','issue'] WHERE key_id = $1`, a.KeyID)
	must(err)
	if _, me = do(srv.AdminKey, "GET", "/whoami", "", nil); slices.Contains(strs(me["ops"]), "attest") {
		t.Fatalf("ops not cut back: %v", me["ops"])
	}

	_, err = c.CreateRepo(ctx, a, core.CreateRepoRequest{Name: "kb"})
	must(err)
	d, err := c.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "commit"})
	must(err)
	w, err := c.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID,
		Changes: []core.Change{{Path: "/kb/src/a.go", Op: core.OpAdd, Content: []byte("package a\n")}}})
	must(err)
	m, err := c.Merge(ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(err)

	// The admin key issues an attest key and a review key it does not hold.
	st, att := issue(srv.AdminKey, "k-att", map[string]any{"paths": []string{"/kb/"}, "ops": []string{"read", "attest"}})
	if st != 201 || !slices.Equal(strs(att["key"].(map[string]any)["ops"]), []string{"read", "attest"}) {
		t.Fatalf("issue attest key: %d %v", st, att)
	}
	attSecret := att["secret"].(string)
	st, rev := issue(srv.AdminKey, "k-rev", map[string]any{"principal": "user:rev", "paths": []string{"/kb/"}, "ops": []string{"read", "review"}})
	if st != 201 {
		t.Fatalf("issue review key: %d %v", st, rev)
	}
	revSecret := rev["secret"].(string)

	// The attest key reports evidence.
	st, body := do(attSecret, "POST", "/attestations", "att-1", map[string]any{"version": "main@" + strconv.FormatInt(m.Seq, 10),
		"check": "ci:unit", "status": "pass", "watch": []string{"/kb/src/"}})
	if st != 201 || body["check"] != "ci:unit" {
		t.Fatalf("attest with issued key: %d %v", st, body)
	}

	// The review key approves another principal's draft.
	d2, err := c.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "change"})
	must(err)
	w2, err := c.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d2.Draft.ID,
		Changes: []core.Change{{Path: "/kb/src/b.go", Op: core.OpAdd, Content: []byte("package a\n")}}})
	must(err)
	st, body = do(revSecret, "POST", "/drafts/"+d2.Draft.ID+"/approvals", "ap-1", map[string]any{"rev": w2.Rev, "decision": "approve"})
	if st != 201 {
		t.Fatalf("approve with issued key: %d %v", st, body)
	}

	// An admin key scoped to /kb/ (issued from the cut-back root) can't
	// issue attest outside /kb/.
	st, kb := issue(srv.AdminKey, "k-kbadmin", map[string]any{"paths": []string{"/kb/"}, "ops": []string{"read", "admin", "issue"}})
	if st != 201 {
		t.Fatalf("issue kb admin: %d %v", st, kb)
	}
	if st, body = issue(kb["secret"].(string), "k-wide", map[string]any{"paths": []string{"/other/"}, "ops": []string{"attest"}}); st != 403 || errCode(body) != "PATH_FORBIDDEN" {
		t.Fatalf("admin wider path: %d %v", st, body)
	}
	if st, body = issue(kb["secret"].(string), "k-narrow", map[string]any{"paths": []string{"/kb/src/"}, "ops": []string{"review"}}); st != 201 {
		t.Fatalf("kb admin grants review: %d %v", st, body)
	}

	// A key with issue but no admin still grants only what it holds.
	st, iss := issue(srv.AdminKey, "k-issuer", map[string]any{"paths": []string{"/kb/"}, "ops": []string{"read", "write", "issue"}})
	if st != 201 {
		t.Fatalf("issue issuer: %d %v", st, iss)
	}
	for _, op := range []string{"attest", "review"} {
		st, body = issue(iss["secret"].(string), "k-no-"+op, map[string]any{"paths": []string{"/kb/"}, "ops": []string{"read", op}})
		if st != 403 || errCode(body) != "OP_FORBIDDEN" || body["error"].(map[string]any)["details"].(map[string]any)["need"] != op {
			t.Fatalf("non-admin grants %s: %d %v", op, st, body)
		}
	}
	// An unknown op is 400 before core.
	if st, body = issue(srv.AdminKey, "k-sudo", map[string]any{"paths": []string{"/kb/"}, "ops": []string{"sudo"}}); st != 400 || errCode(body) != "INVALID_ARGUMENT" {
		t.Fatalf("unknown op: %d %v", st, body)
	}
}
