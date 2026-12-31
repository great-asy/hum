package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// TestReviewStatus: hum_review_status hands GET /drafts/{id}/review-status
// back as humd sent it. An approval holds while the file keeps the approved
// content and goes stale once the agent writes the file again.
func TestReviewStatus(t *testing.T) {
	srv, b := humd(t, map[string]string{"/hum/a.md": "a", "/hum/b.md": "b"})
	cs := connect(t, b)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "t", "paths": []string{"/hum/"}}, &d)
	call(t, cs, "hum_read", map[string]any{"path": "/hum/a.md"}, &client.FileResponse{})
	call(t, cs, "hum_read", map[string]any{"path": "/hum/b.md"}, &client.FileResponse{})
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "content": "a2"}, &client.RevisionResult{})
	var r client.RevisionResult
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/b.md", "content": "b2"}, &r)

	// No decision yet: both files listed, nobody on them.
	var st client.ReviewStatus
	call(t, cs, "hum_review_status", map[string]any{"draft": d.DraftID}, &st)
	if st.DraftID != d.DraftID || st.Rev != r.Rev || len(st.Files) != 2 {
		t.Fatalf("status = %+v, want draft %s rev %d with 2 files", st, d.DraftID, r.Rev)
	}
	for _, f := range st.Files {
		if len(f.ApprovedBy)+len(f.Stale)+len(f.ChangesRequested) != 0 {
			t.Fatalf("%s has decisions before any review: %+v", f.Path, f)
		}
	}

	// A reviewer approves both files, then the agent changes a.md again.
	srv.SetReviewAs("user:reviewer")
	ctx := context.Background()
	if _, err := b.C.Approve(ctx, d.DraftID, client.ApproveRequest{Rev: r.Rev, Decision: "approve"}, "rev-1"); err != nil {
		t.Fatal(err)
	}
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "content": "a3"}, &r)

	res := callRaw(t, cs, "hum_review_status", map[string]any{"draft": d.DraftID})
	if res.IsError {
		t.Fatalf("hum_review_status: %s", text(res))
	}
	want, err := b.C.ReviewStatus(ctx, d.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(t, got, want.Raw) {
		t.Fatalf("tool output %s, want humd's body %s", got, want.Raw)
	}
	byPath := map[string]client.FileReview{}
	for _, f := range want.Files {
		byPath[f.Path] = f
	}
	if a := byPath["/hum/a.md"]; len(a.ApprovedBy) != 0 || len(a.Stale) != 1 || a.Stale[0].Reviewer.Principal != "user:reviewer" {
		t.Fatalf("a.md = %+v, want one stale approval by user:reviewer", a)
	}
	if b := byPath["/hum/b.md"]; len(b.ApprovedBy) != 1 || len(b.Stale) != 0 {
		t.Fatalf("b.md = %+v, want the approval to hold", b)
	}
	if string(want.Rules) != "null" {
		t.Fatalf("rules = %s, want null in v0.3", want.Rules)
	}

	// An unknown draft is humd's NOT_FOUND, unchanged.
	if e, _ := toolErr(t, cs, "hum_review_status", map[string]any{"draft": "d_missing"}); e.Code != apierr.NotFound {
		t.Fatalf("unknown draft: code %s, want NOT_FOUND", e.Code)
	}
}

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}
