package api

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// secretReviewer holds review (and read, merge) on /hum/; it is not the
// owner of any draft the tests make up.
var secretReviewer = "hum_" + strings.Repeat("R", 42) + "A"

func init() {
	callers[secretReviewer] = core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0R1A", Principal: "user:rae", Kind: core.KeySession,
		AgentSession: "s_rae", AgentModel: "m-1", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpMerge, core.OpReview}}
}

// fakeApprovalsCore is fakeCore plus core.Approvals.
type fakeApprovalsCore struct {
	*fakeCore
	approve func(core.Caller, core.ApproveRequest) (core.Approval, error)
	list    func(core.Caller, core.ListApprovalsRequest) (core.ApprovalPage, error)
	status  func(core.Caller, string) (core.ReviewStatus, error)
}

var _ core.Approvals = (*fakeApprovalsCore)(nil)

func (f *fakeApprovalsCore) Approve(_ context.Context, c core.Caller, req core.ApproveRequest) (core.Approval, error) {
	f.record("Approve", req.Idem)
	return f.approve(c, req)
}

func (f *fakeApprovalsCore) ListApprovals(_ context.Context, c core.Caller, req core.ListApprovalsRequest) (core.ApprovalPage, error) {
	f.record("ListApprovals", nil)
	return f.list(c, req)
}

func (f *fakeApprovalsCore) ReviewStatus(_ context.Context, c core.Caller, id string) (core.ReviewStatus, error) {
	f.record("ReviewStatus", nil)
	return f.status(c, id)
}

func newApprovalsHarness(t *testing.T) (*harness, *fakeApprovalsCore) {
	h := newHarness(t)
	ac := &fakeApprovalsCore{fakeCore: h.core}
	h.srv = New(Config{Core: ac, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet})
	return h, ac
}

const apDraft = "d_01JFR2K9Q8AB3CD4EF5GH6JK7M"

var (
	apBlobA = core.Hash{0xaa}
	apBob   = core.EventActor{Principal: "user:bob", KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B2D"}
	apRae   = core.EventActor{Principal: "user:rae", KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0R1A", Session: "s_rae", Model: "m-1"}
)

func testApproval() core.Approval {
	return core.Approval{ID: "ap_01JFR5AAAAAAAAAAAAAAAAAAAA", DraftID: apDraft, Rev: 2, Decision: core.DecisionApprove,
		Reviewer: apRae, ReviewerKind: core.ReviewerAgent, CreatedAt: t0, Comment: "lgtm",
		Files: []core.ApprovedFile{{Path: "/hum/a.go", Blob: &apBlobA, Current: true}, {Path: "/hum/gone.go", Current: false}}}
}

// Without core.Approvals the three routes answer 503, as before.
func TestApprovalsOffWithoutCore(t *testing.T) {
	h := newHarness(t)
	h.do("POST", "/api/v1/drafts/"+apDraft+"/approvals", secretReviewer, "ap-off", map[string]any{"rev": 1, "decision": "approve"}).
		errObj(t, 503, apierr.Unavailable)
	h.do("GET", "/api/v1/drafts/"+apDraft+"/approvals", secretReviewer, "", nil).errObj(t, 503, apierr.Unavailable)
	h.do("GET", "/api/v1/drafts/"+apDraft+"/review-status", secretReviewer, "", nil).errObj(t, 503, apierr.Unavailable)
}

func TestApproveRoute(t *testing.T) {
	spec := loadSpec(t)
	h, ac := newApprovalsHarness(t)
	var got []core.ApproveRequest
	ac.approve = func(c core.Caller, req core.ApproveRequest) (core.Approval, error) {
		if c.KeyID != callers[secretReviewer].KeyID {
			t.Errorf("caller %s", c.KeyID)
		}
		got = append(got, req)
		return testApproval(), nil
	}
	path := "/api/v1/drafts/" + apDraft + "/approvals"
	body := map[string]any{"rev": 2, "decision": "approve", "paths": []string{"/hum/a.go", "/hum/gone.go"}, "comment": "lgtm"}
	r := h.do("POST", path, secretReviewer, "ap-1", body)
	if r.status != 201 || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "Approval"), any(m), "Approval")
	const want = `{"approval_id":"ap_01JFR5AAAAAAAAAAAAAAAAAAAA","draft_id":"d_01JFR2K9Q8AB3CD4EF5GH6JK7M","rev":2,"decision":"approve",` +
		`"reviewer":{"principal":"user:rae","on_behalf":null,"key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0R1A","session":"s_rae","runtime":null,"model":"m-1","ticket":null},` +
		`"reviewer_kind":"agent","files":[{"path":"/hum/a.go","blob":"sha256:aa00000000000000000000000000000000000000000000000000000000000000","current":true},` +
		`{"path":"/hum/gone.go","blob":null,"current":false}],"comment":"lgtm","created_at":"2026-12-19T10:00:00Z"}`
	if b := string(bytes.TrimSpace(r.body)); b != want {
		t.Errorf("body\n got %s\nwant %s", b, want)
	}
	if len(got) != 1 || got[0].DraftID != apDraft || got[0].Rev != 2 || got[0].Decision != core.DecisionApprove ||
		len(got[0].Paths) != 2 || got[0].Comment != "lgtm" || got[0].Idem == nil {
		t.Fatalf("core got %+v", got)
	}

	// The same key and body replay the first reply without calling core.
	r2 := h.do("POST", path, secretReviewer, "ap-1", body)
	if r2.status != 201 || r2.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(r.body, r2.body) || ac.count("Approve") != 1 {
		t.Fatalf("replay: %d %q %s (core calls %d)", r2.status, r2.header.Get("Idempotent-Replayed"), r2.body, ac.count("Approve"))
	}
	h.do("POST", path, secretReviewer, "ap-1", map[string]any{"rev": 3, "decision": "approve"}).errObj(t, 422, apierr.IdemKeyReused)

	// No paths: every changed file; request_changes; no comment.
	r = h.do("POST", path, secretReviewer, "ap-2", map[string]any{"rev": 2, "decision": "request_changes"})
	if r.status != 201 || got[1].Paths != nil || got[1].Decision != core.DecisionRequestChanges || got[1].Comment != "" {
		t.Fatalf("defaults: %d %s %+v", r.status, r.body, got[1])
	}

	// Shape errors are the HTTP layer's, before core.
	calls := ac.count("Approve")
	for i, bad := range []any{
		map[string]any{"decision": "approve"},
		map[string]any{"rev": 0, "decision": "approve"},
		map[string]any{"rev": 2},
		map[string]any{"rev": 2, "decision": "ok"},
		map[string]any{"rev": 2, "decision": "approve", "paths": []string{}},
		map[string]any{"rev": 2, "decision": "approve", "paths": []string{"hum/a.go"}},
		map[string]any{"rev": 2, "decision": "approve", "comment": strings.Repeat("x", core.ApprovalCommentMax+1)},
		map[string]any{"rev": "2", "decision": "approve"},
	} {
		if r := h.do("POST", path, secretReviewer, "bad-"+string(rune('a'+i)), bad); r.status != 400 {
			t.Errorf("bad %d: %d %s", i, r.status, r.body)
		}
	}
	h.do("POST", path, secretReviewer, "", body).errObj(t, 400, apierr.IdemKeyRequired)
	// x-hum-ops: review. A key without it is refused before core.
	if e := h.do("POST", path, secretAdmin, "ap-3", body).errObj(t, 403, apierr.OpForbidden); e["details"].(map[string]any)["need"] != "review" {
		t.Errorf("need: %v", e["details"])
	}
	if ac.count("Approve") != calls {
		t.Fatal("rejected requests reached the core")
	}

	// Core's refusals pass through with their status.
	for _, c := range []struct {
		err    error
		status int
	}{
		{&core.Error{Code: apierr.RevMismatch, Message: "moved", Details: &core.RevMismatchDetails{DraftID: apDraft, Expected: 2, Current: 3}}, 412},
		{&core.Error{Code: apierr.OpForbidden, Message: "self", Details: &core.PathForbiddenDetails{Need: core.OpReview}}, 403},
		{&core.Error{Code: apierr.NotFound, Message: "no draft"}, 404},
		{&core.Error{Code: apierr.DraftClosed, Message: "closed", Details: &core.DraftClosedDetails{DraftID: apDraft, State: core.DraftMerged}}, 409},
		{&core.Error{Code: apierr.PathForbidden, Message: "no", Details: &core.PathForbiddenDetails{Path: "/hum/b.go", Need: core.OpRead}}, 403},
	} {
		ac.approve = func(core.Caller, core.ApproveRequest) (core.Approval, error) { return core.Approval{}, c.err }
		code := c.err.(*core.Error).Code
		h.do("POST", path, secretReviewer, "err-"+string(code), body).errObj(t, c.status, code)
	}
}

func TestListApprovalsRoute(t *testing.T) {
	spec := loadSpec(t)
	h, ac := newApprovalsHarness(t)
	var got []core.ListApprovalsRequest
	ac.list = func(_ core.Caller, req core.ListApprovalsRequest) (core.ApprovalPage, error) {
		got = append(got, req)
		return core.ApprovalPage{Approvals: []core.Approval{testApproval()}, NextCursor: "next/+="}, nil
	}
	r := h.do("GET", "/api/v1/drafts/"+apDraft+"/approvals?limit=5&cursor=c%2B1", secretReadOnly, "", nil)
	if r.status != 200 {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "ApprovalList"), any(m), "ApprovalList")
	if m["next_cursor"] != "next/+=" || len(m["approvals"].([]any)) != 1 {
		t.Fatalf("list body %s", r.body)
	}
	if want := (core.ListApprovalsRequest{DraftID: apDraft, Page: core.Page{Cursor: "c+1", Limit: 5}}); len(got) != 1 || got[0] != want {
		t.Fatalf("core got %+v", got)
	}
	ac.list = func(core.Caller, core.ListApprovalsRequest) (core.ApprovalPage, error) {
		return core.ApprovalPage{}, nil
	}
	if b := string(bytes.TrimSpace(h.do("GET", "/api/v1/drafts/"+apDraft+"/approvals", secretReadOnly, "", nil).body)); b != `{"approvals":[],"next_cursor":null}` {
		t.Fatalf("empty: %s", b)
	}
	h.do("GET", "/api/v1/drafts/"+apDraft+"/approvals?limit=0", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/drafts/"+apDraft+"/approvals", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
	ac.list = func(core.Caller, core.ListApprovalsRequest) (core.ApprovalPage, error) {
		return core.ApprovalPage{}, &core.Error{Code: apierr.NotFound, Message: "draft not found"}
	}
	h.do("GET", "/api/v1/drafts/"+apDraft+"/approvals", secretReadOnly, "", nil).errObj(t, 404, apierr.NotFound)
}

func TestReviewStatusRoute(t *testing.T) {
	spec := loadSpec(t)
	h, ac := newApprovalsHarness(t)
	mark := func(id string, who core.EventActor, kind core.ReviewerKind, rev int, comment string) core.ReviewMark {
		return core.ReviewMark{ApprovalID: id, Reviewer: who, ReviewerKind: kind, Rev: rev, Comment: comment, CreatedAt: t0}
	}
	ac.status = func(_ core.Caller, id string) (core.ReviewStatus, error) {
		if id != apDraft {
			t.Errorf("draft %s", id)
		}
		return core.ReviewStatus{DraftID: apDraft, Rev: 3, Files: []core.FileReview{
			{Path: "/hum/a.go", Blob: &apBlobA, ApprovedBy: []core.ReviewMark{mark("ap_2", apRae, core.ReviewerAgent, 3, "")},
				Stale: []core.ReviewMark{mark("ap_1", apBob, core.ReviewerPerson, 1, "ok")}},
			{Path: "/hum/gone.go", ChangesRequested: []core.ReviewMark{mark("ap_3", apBob, core.ReviewerPerson, 2, "keep it")}},
		}}, nil
	}
	r := h.do("GET", "/api/v1/drafts/"+apDraft+"/review-status", secretReadOnly, "", nil)
	if r.status != 200 {
		t.Fatalf("status: %d %s", r.status, r.body)
	}
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "ReviewStatus"), any(m), "ReviewStatus")
	if v, ok := m["rules"]; !ok || v != nil {
		t.Errorf("rules must be present and null: %s", r.body)
	}
	files := m["files"].([]any)
	gone := files[1].(map[string]any)
	if gone["blob"] != nil || len(gone["approved_by"].([]any)) != 0 || len(gone["stale"].([]any)) != 0 {
		t.Errorf("empty lists must be arrays: %v", gone)
	}
	cr := gone["changes_requested"].([]any)[0].(map[string]any)
	if cr["reviewer_kind"] != "person" || cr["comment"] != "keep it" || cr["rev"] != float64(2) {
		t.Errorf("changes_requested %v", cr)
	}
	ab := files[0].(map[string]any)["approved_by"].([]any)[0].(map[string]any)
	if ab["comment"] != nil || ab["reviewer"].(map[string]any)["session"] != "s_rae" {
		t.Errorf("approved_by %v", ab)
	}
	h.do("GET", "/api/v1/drafts/"+apDraft+"/review-status", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
	h.do("GET", "/api/v1/drafts/"+apDraft+"/review-status", "", "", nil).errObj(t, 401, apierr.Unauthenticated)
}
