package api

import (
	"bytes"
	"context"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// fakeQueueCore is fakeCore plus core.ReviewQueuer.
type fakeQueueCore struct {
	*fakeCore
	queue func(core.Caller, core.ReviewQueueRequest) (core.ReviewQueuePage, error)
}

var _ core.ReviewQueuer = (*fakeQueueCore)(nil)

func (f *fakeQueueCore) ReviewQueue(_ context.Context, c core.Caller, req core.ReviewQueueRequest) (core.ReviewQueuePage, error) {
	f.record("ReviewQueue", nil)
	return f.queue(c, req)
}

// Without core.ReviewQueuer GET /review-queue answers 503 (D53).
func TestReviewQueueOffWithoutCore(t *testing.T) {
	h := newHarness(t)
	h.do("GET", "/api/v1/review-queue", secretReviewer, "", nil).errObj(t, 503, apierr.Unavailable)
}

func TestReviewQueueRoute(t *testing.T) {
	spec := loadSpec(t)
	h := newHarness(t)
	qc := &fakeQueueCore{fakeCore: h.core}
	h.srv = New(Config{Core: qc, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet})

	var got []core.ReviewQueueRequest
	var caller core.Caller
	decided := t0
	qc.queue = func(c core.Caller, req core.ReviewQueueRequest) (core.ReviewQueuePage, error) {
		got, caller = append(got, req), c
		return core.ReviewQueuePage{NextCursor: "next/+=", Items: []core.ReviewQueueItem{
			{Draft: core.Draft{ID: apDraft, Ref: "main", State: core.DraftOpen, Rev: 2, BaseSeq: 1234, Owner: "user:alice", Title: "t", By: core.Provenance{Author: "user:alice"},
				Paths: []string{"/hum/"}, ExpiresAt: t0.Add(core.DraftTTL), CreatedAt: t0, UpdatedAt: t0, LastActiveAt: t0},
				Files: 3, ToReview: []string{"/hum/a.go"}, ApprovedByMe: 1, ChangesRequestedByMe: 1, LastDecisionAt: &decided},
			{Draft: core.Draft{ID: "d_01JFR2K9Q8AB3CD4EF5GH6JK7N", Ref: "main", State: core.DraftConflicted, Rev: 1, Owner: "user:bob", By: core.Provenance{Author: "user:bob"},
				Paths: []string{"/hum/x/"}, ExpiresAt: t0, CreatedAt: t0, UpdatedAt: t0, LastActiveAt: t0},
				Files: 0},
		}}, nil
	}
	r := h.do("GET", "/api/v1/review-queue?limit=5&cursor=c%2B1&prefix=/hum/a/", secretReviewer, "", nil)
	if r.status != 200 {
		t.Fatalf("queue: %d %s", r.status, r.body)
	}
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "ReviewQueue"), any(m), "ReviewQueue")
	items := m["items"].([]any)
	if m["next_cursor"] != "next/+=" || len(items) != 2 {
		t.Fatalf("body %s", r.body)
	}
	first := items[0].(map[string]any)
	if first["files"] != float64(3) || first["approved_by_me"] != float64(1) || first["changes_requested_by_me"] != float64(1) ||
		first["last_decision_at"] != timeStr(t0) || first["draft"].(map[string]any)["draft_id"] != apDraft {
		t.Fatalf("first item %v", first)
	}
	second := items[1].(map[string]any)
	if tr, ok := second["to_review"].([]any); !ok || len(tr) != 0 {
		t.Fatalf("to_review must be an empty array: %v", second)
	}
	if v, ok := second["last_decision_at"]; !ok || v != nil {
		t.Fatalf("last_decision_at must be present and null: %v", second)
	}
	want := core.ReviewQueueRequest{State: core.QueueNeedsMe, Prefix: "/hum/a/", Page: core.Page{Cursor: "c+1", Limit: 5}}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("core got %+v", got)
	}
	if caller.KeyID != callers[secretReviewer].KeyID || caller.AgentSession != "s_rae" {
		t.Fatalf("caller %+v", caller)
	}

	got = nil
	h.do("GET", "/api/v1/review-queue?state=all", secretReviewer, "", nil)
	h.do("GET", "/api/v1/review-queue?state=needs_me", secretReviewer, "", nil)
	if len(got) != 2 || got[0].State != core.QueueAll || got[1].State != core.QueueNeedsMe || got[0].Page.Limit != core.DefaultPageLimit {
		t.Fatalf("states %+v", got)
	}

	qc.queue = func(core.Caller, core.ReviewQueueRequest) (core.ReviewQueuePage, error) {
		return core.ReviewQueuePage{}, nil
	}
	if b := string(bytes.TrimSpace(h.do("GET", "/api/v1/review-queue", secretReviewer, "", nil).body)); b != `{"items":[],"next_cursor":null}` {
		t.Fatalf("empty: %s", b)
	}

	got = nil
	h.do("GET", "/api/v1/review-queue?state=mine", secretReviewer, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/review-queue?prefix=hum/", secretReviewer, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/review-queue?limit=0", secretReviewer, "", nil).errObj(t, 400, apierr.InvalidArgument)
	// x-hum-ops: [review]: a read-only key is refused before core.
	h.do("GET", "/api/v1/review-queue", secretReadOnly, "", nil).errObj(t, 403, apierr.OpForbidden)
	h.do("GET", "/api/v1/review-queue", "", "", nil).errObj(t, 401, apierr.Unauthenticated)
	if len(got) != 0 {
		t.Fatalf("core called for a refused request: %+v", got)
	}
}
