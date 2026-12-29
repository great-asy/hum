package client_test

import (
	"context"
	"errors"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// Review approvals (D52) through the client against the fake humd.
func TestApprovalsClient(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	base := clienttest.Blob("a")
	if _, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: 0, Changes: []client.Change{
		{Path: "/hum/a.md", Op: "modify", BaseBlob: &base, ContentB64: client.InlineContent([]byte("a2"))},
		{Path: "/hum/b.md", Op: "add", ContentB64: client.InlineContent([]byte("b"))}}}, ""); err != nil {
		t.Fatal(err)
	}

	// The fake key owns the draft: self-review is refused (D52).
	_, err = c.Approve(ctx, d.DraftID, client.ApproveRequest{Rev: 1, Decision: "approve"}, "")
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Status != 403 || ce.Code != apierr.OpForbidden {
		t.Fatalf("self-review: %v", err)
	}

	srv.SetReviewAs("user:rae")
	a, err := c.Approve(ctx, d.DraftID, client.ApproveRequest{Rev: 1, Decision: "approve", Comment: "lgtm"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if a.DraftID != d.DraftID || a.Rev != 1 || a.Reviewer.Principal != "user:rae" || len(a.Files) != 2 || !a.Files[0].Current ||
		a.Comment == nil || *a.Comment != "lgtm" || len(a.Raw) == 0 {
		t.Fatalf("approval %+v", a)
	}
	last := srv.Requests()[len(srv.Requests())-1]
	if last.Method != "POST" || last.Path != "/drafts/"+d.DraftID+"/approvals" || last.IdempotencyKey == "" ||
		last.Body != `{"rev":1,"decision":"approve","comment":"lgtm"}` {
		t.Fatalf("request %+v", last)
	}
	if _, err := c.Approve(ctx, d.DraftID, client.ApproveRequest{Rev: 1, Decision: "request_changes", Paths: []string{"/hum/b.md"}}, ""); err != nil {
		t.Fatal(err)
	}
	_, err = c.Approve(ctx, d.DraftID, client.ApproveRequest{Rev: 2, Decision: "approve"}, "")
	if !errors.As(err, &ce) || ce.Code != apierr.RevMismatch {
		t.Fatalf("old rev: %v", err)
	}

	list, err := c.ListApprovals(ctx, d.DraftID, "", 10)
	if err != nil || len(list.Approvals) != 2 || list.Approvals[0].Decision != "request_changes" || list.NextCursor != nil {
		t.Fatalf("list: %v %+v", err, list)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != "limit=10" {
		t.Fatalf("list query %q", q)
	}

	st, err := c.ReviewStatus(ctx, d.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Rev != 1 || len(st.Files) != 2 || string(st.Rules) != "null" {
		t.Fatalf("status %+v", st)
	}
	fa, fb := st.Files[0], st.Files[1]
	if fa.Path != "/hum/a.md" || len(fa.ApprovedBy) != 1 || len(fa.ChangesRequested) != 0 {
		t.Fatalf("a.md %+v", fa)
	}
	// rae approved b.md, then asked for changes on it: the request is open
	// and the approval withdrawn.
	if fb.Path != "/hum/b.md" || len(fb.ApprovedBy) != 0 || len(fb.ChangesRequested) != 1 || fb.ChangesRequested[0].Reviewer.Principal != "user:rae" {
		t.Fatalf("b.md %+v", fb)
	}

	evs, err := c.ListEvents(ctx, client.EventQuery{Types: []string{"approval.added"}})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range evs.Events {
		if e.Type == "approval.added" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("approval.added events = %d (%s)", n, evs.Raw)
	}
}
