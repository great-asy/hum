package pgcore

import (
	"slices"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The two D52 amendments of #287 (e6eea4f): review on all of a draft's
// paths makes it readable, and a reviewer is a principal and a session.

// reviewLeveled is reviewKey with max_level set too.
func (e *env) reviewLeveled(level core.Level, req core.IssueKeyRequest) core.Caller {
	e.t.Helper()
	_, k := e.key(req)
	if _, err := e.pool.Exec(e.ctx, `UPDATE access_keys SET ops = array_append(ops, 'review'), max_level = $2 WHERE key_id = $1`,
		k.Info.KeyID, int16(level)); err != nil {
		e.t.Fatal(err)
	}
	c, err := e.svc.Authenticate(e.ctx, k.Secret)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// whoS is who with the session: "user:bob" for a person's key,
// "user:bob/s_1" for a session.
func whoS(ms []core.ReviewMark) []string {
	out := []string{}
	for _, m := range ms {
		s := m.Reviewer.Principal
		if m.Reviewer.Session != "" {
			s += "/" + m.Reviewer.Session
		}
		out = append(out, s)
	}
	return out
}

// A key with read and review on all of the draft but no merge reads the
// draft wherever a draft must be readable, and can decide on it; it still
// cannot merge or close it.
func TestReviewOnlyKeyReadsDraft(t *testing.T) {
	r := newReviewEnv(t)
	thread, err := r.svc.CreateThread(r.ctx, r.alice, core.CreateThreadRequest{
		Anchor: core.ThreadAnchor{Kind: core.AnchorDraft, DraftID: r.draft}, Body: "please look"})
	must(t, err)
	rae := r.reviewKey(core.IssueKeyRequest{Principal: "user:rae", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	rs := r.reviewKey(core.IssueKeyRequest{Principal: "user:rae", Kind: core.KeySession, AgentSession: "s_rae",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	if hasOp(rae, core.OpMerge) || !hasOp(rae, core.OpReview) {
		t.Fatalf("setup: ops %v", rae.Ops)
	}
	for name, c := range map[string]core.Caller{"person": rae, "session": rs} {
		if d, err := r.svc.GetDraft(r.ctx, c, r.draft); err != nil || d.ID != r.draft || len(d.Files) != 2 {
			t.Fatalf("%s GetDraft: %+v %v", name, d, err)
		}
		diff, err := r.svc.DraftDiff(r.ctx, c, core.DraftDiffRequest{DraftID: r.draft})
		if err != nil || len(diff.Entries) != 2 {
			t.Fatalf("%s DraftDiff: %+v %v", name, diff, err)
		}
		if _, err := r.svc.Conflicts(r.ctx, c, r.draft); err != nil {
			t.Fatalf("%s Conflicts: %v", name, err)
		}
		if _, err := r.svc.DraftAttestations(r.ctx, c, core.DraftAttestationsRequest{DraftID: r.draft}); err != nil {
			t.Fatalf("%s DraftAttestations: %v", name, err)
		}
		if rv, err := r.svc.ResolveVersion(r.ctx, c, "draft/"+r.draft); err != nil || rv.DraftID != r.draft {
			t.Fatalf("%s resolve draft/: %+v %v", name, rv, err)
		}
		tp, err := r.svc.ListThreads(r.ctx, c, core.ListThreadsRequest{DraftID: r.draft})
		if err != nil || len(tp.Threads) != 1 || tp.Threads[0].ID != thread.Thread.ID {
			t.Fatalf("%s ListThreads: %+v %v", name, tp, err)
		}
		if _, err := r.svc.GetThread(r.ctx, c, core.GetThreadRequest{ThreadID: thread.Thread.ID}); err != nil {
			t.Fatalf("%s GetThread: %v", name, err)
		}
		page, err := r.svc.ListDrafts(r.ctx, c, core.ListDraftsRequest{Owner: "user:alice"})
		if err != nil || len(page.Drafts) != 1 || page.Drafts[0].ID != r.draft {
			t.Fatalf("%s ListDrafts: %+v %v", name, page, err)
		}
		titles, err := r.svc.DraftTitles(r.ctx, c, []string{r.draft})
		if err != nil || titles[r.draft] != "review me" {
			t.Fatalf("%s DraftTitles: %v %v", name, titles, err)
		}
		if _, err := r.svc.ReviewStatus(r.ctx, c, r.draft); err != nil {
			t.Fatalf("%s ReviewStatus: %v", name, err)
		}
	}

	// It can decide: both its keys are reviewers of their own.
	a := r.approve(rae, 1, core.DecisionApprove, "ok")
	if a.ReviewerKind != core.ReviewerPerson || len(a.Files) != 2 {
		t.Fatalf("approval %+v", a)
	}
	r.approve(rs, 1, core.DecisionApprove, "")
	st := r.status(rae)
	if got := whoS(st["/hum/a.go"].ApprovedBy); !slices.Equal(got, []string{"user:rae/s_rae", "user:rae"}) {
		t.Fatalf("approved_by %v", got)
	}
	page, err := r.svc.ListApprovals(r.ctx, rae, core.ListApprovalsRequest{DraftID: r.draft})
	if err != nil || len(page.Approvals) != 2 {
		t.Fatalf("ListApprovals %+v %v", page, err)
	}

	// Reading is all review gives: no merge, no abandon, no write.
	_, err = r.svc.Merge(r.ctx, rae, core.MergeRequest{DraftID: r.draft, Rev: 1})
	wantCode(t, err, apierr.MergeNotAllowed)
	_, err = r.svc.Abandon(r.ctx, rae, r.draft, nil)
	wantCode(t, err, apierr.OpForbidden)
	rw := r.reviewKey(core.IssueKeyRequest{Principal: "user:rae", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpWrite}})
	_, err = r.svc.WriteChanges(r.ctx, rw, core.WriteChangesRequest{DraftID: r.draft, ExpectedRev: 1, Changes: []core.Change{put("/hum/c.go", "c\n")}})
	if err == nil {
		t.Fatal("a review key wrote to someone else's draft")
	}

	// review on part of the draft only, or read without review: not found.
	part := r.reviewKey(core.IssueKeyRequest{Principal: "user:sam", Paths: []string{"/hum/a.go"}, Ops: []core.Op{core.OpRead}})
	readOnly, _ := r.key(core.IssueKeyRequest{Principal: "user:tom", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	for name, c := range map[string]core.Caller{"part": part, "readOnly": readOnly} {
		_, err := r.svc.GetDraft(r.ctx, c, r.draft)
		wantCode(t, err, apierr.NotFound)
		_, err = r.svc.DraftDiff(r.ctx, c, core.DraftDiffRequest{DraftID: r.draft})
		wantCode(t, err, apierr.NotFound)
		tp, err := r.svc.ListThreads(r.ctx, c, core.ListThreadsRequest{DraftID: r.draft})
		if err == nil && len(tp.Threads) != 0 {
			t.Fatalf("%s sees the draft's thread", name)
		}
		if titles, err := r.svc.DraftTitles(r.ctx, c, []string{r.draft}); err != nil || len(titles) != 0 {
			t.Fatalf("%s DraftTitles: %v %v", name, titles, err)
		}
	}
	_, err = r.svc.Approve(r.ctx, part, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionApprove, Paths: []string{"/hum/a.go"}})
	wantCode(t, err, apierr.NotFound)
}

// Review does not raise the level: a review key whose max_level is below a
// path of the draft does not see it, as for merge keys (D43).
func TestReviewOnlyKeyNeedsLevel(t *testing.T) {
	e := newEnv(t)
	e.repo("hum")
	m := e.commit(e.admin, put("/hum/old.go", "old\n"))
	e.setPolicy("hum", m.Seq, true, nil, core.PolicyRule{Prefix: "/hum/secret/", Level: lv(2)})
	alice := e.leveled(2, core.IssueKeyRequest{Principal: "user:alice", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpWrite}})
	d := e.open(alice, "secret work", "/hum/").Draft.ID
	e.write(alice, d, 0, put("/hum/secret/s.go", "s\n"))

	low := e.reviewLeveled(0, core.IssueKeyRequest{Principal: "user:lo", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	high := e.reviewLeveled(2, core.IssueKeyRequest{Principal: "user:hi", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	_, err := e.svc.GetDraft(e.ctx, low, d)
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.Approve(e.ctx, low, core.ApproveRequest{DraftID: d, Rev: 1, Decision: core.DecisionApprove})
	wantCode(t, err, apierr.NotFound)
	if titles, err := e.svc.DraftTitles(e.ctx, low, []string{d}); err != nil || len(titles) != 0 {
		t.Fatalf("low DraftTitles: %v %v", titles, err)
	}
	if _, err := e.svc.GetDraft(e.ctx, high, d); err != nil {
		t.Fatalf("high GetDraft: %v", err)
	}
	if _, err := e.svc.Approve(e.ctx, high, core.ApproveRequest{DraftID: d, Rev: 1, Decision: core.DecisionApprove}); err != nil {
		t.Fatalf("high approve: %v", err)
	}
}

// A reviewer is a principal and a session: a person's keys without a
// session are one reviewer, each of their agent sessions another. Each
// one's later decision replaces its earlier one, and only its own.
func TestReviewerIsPrincipalAndSession(t *testing.T) {
	r := newReviewEnv(t)
	bob2 := r.reviewKey(core.IssueKeyRequest{Principal: "user:bob", Kind: core.KeyPerson, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	bs1 := r.reviewKey(core.IssueKeyRequest{Principal: "user:bob", Kind: core.KeySession, AgentSession: "s_b1", AgentRuntime: "codex",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	bs1b := r.reviewKey(core.IssueKeyRequest{Principal: "user:bob", Kind: core.KeySession, AgentSession: "s_b1",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	bs2 := r.reviewKey(core.IssueKeyRequest{Principal: "user:bob", Kind: core.KeySession, AgentSession: "s_b2",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})

	// bob's agent approves first, then bob himself: both show (the demo
	// server bug hid bob's own approval behind his agent's).
	r.approve(bs1, 1, core.DecisionApprove, "agent ok", "/hum/a.go")
	r.approve(r.bob, 1, core.DecisionApprove, "person ok", "/hum/a.go")
	fa := r.status(r.bob)["/hum/a.go"]
	if got := whoS(fa.ApprovedBy); !slices.Equal(got, []string{"user:bob", "user:bob/s_b1"}) {
		t.Fatalf("approved_by %v", got)
	}
	if fa.ApprovedBy[0].ReviewerKind != core.ReviewerPerson || fa.ApprovedBy[1].ReviewerKind != core.ReviewerAgent ||
		fa.ApprovedBy[0].Comment != "person ok" || fa.ApprovedBy[1].Comment != "agent ok" {
		t.Fatalf("marks %+v", fa.ApprovedBy)
	}

	// Another session of bob is a third reviewer.
	r.approve(bs2, 1, core.DecisionApprove, "", "/hum/a.go")
	if got := whoS(r.status(r.bob)["/hum/a.go"].ApprovedBy); !slices.Equal(got, []string{"user:bob/s_b2", "user:bob", "user:bob/s_b1"}) {
		t.Fatalf("three reviewers %v", got)
	}

	// The same session (another key of it) asks for changes: its approval
	// is withdrawn, the other two stay.
	r.approve(bs1b, 1, core.DecisionRequestChanges, "wait", "/hum/a.go")
	fa = r.status(r.bob)["/hum/a.go"]
	if got := whoS(fa.ApprovedBy); !slices.Equal(got, []string{"user:bob/s_b2", "user:bob"}) {
		t.Fatalf("after request_changes approved_by %v", got)
	}
	if got := whoS(fa.ChangesRequested); !slices.Equal(got, []string{"user:bob/s_b1"}) || fa.ChangesRequested[0].Comment != "wait" {
		t.Fatalf("changes_requested %v", fa.ChangesRequested)
	}

	// bob's other person key is the same reviewer as his first: its
	// request replaces his approval, and leaves the sessions alone.
	r.approve(bob2, 1, core.DecisionRequestChanges, "me too", "/hum/a.go")
	fa = r.status(r.bob)["/hum/a.go"]
	if got := whoS(fa.ApprovedBy); !slices.Equal(got, []string{"user:bob/s_b2"}) {
		t.Fatalf("after person request approved_by %v", got)
	}
	if got := whoS(fa.ChangesRequested); !slices.Equal(got, []string{"user:bob", "user:bob/s_b1"}) {
		t.Fatalf("changes_requested %v", got)
	}

	// The session approves again: its request closes, bob's stays open.
	r.approve(bs1, 1, core.DecisionApprove, "", "/hum/a.go")
	fa = r.status(r.bob)["/hum/a.go"]
	if got := whoS(fa.ApprovedBy); !slices.Equal(got, []string{"user:bob/s_b1", "user:bob/s_b2"}) {
		t.Fatalf("re-approved %v", got)
	}
	if got := whoS(fa.ChangesRequested); !slices.Equal(got, []string{"user:bob"}) {
		t.Fatalf("bob's request %v", got)
	}

	// Stale is per reviewer too: rev 2 changes a.go; the person and the
	// session that approved rev 1 are two stale entries.
	r.approve(r.bob, 1, core.DecisionApprove, "", "/hum/a.go")
	r.write(r.alice, r.draft, 1, modify("/hum/a.go", h("a1\n"), "a2\n"))
	fa = r.status(r.bob)["/hum/a.go"]
	if got := whoS(fa.Stale); !slices.Equal(got, []string{"user:bob", "user:bob/s_b1", "user:bob/s_b2"}) || len(fa.ApprovedBy) != 0 {
		t.Fatalf("stale %v approved %v", got, whoS(fa.ApprovedBy))
	}
	r.approve(bs1, 2, core.DecisionApprove, "", "/hum/a.go")
	fa = r.status(r.bob)["/hum/a.go"]
	if !slices.Equal(whoS(fa.ApprovedBy), []string{"user:bob/s_b1"}) || !slices.Equal(whoS(fa.Stale), []string{"user:bob", "user:bob/s_b2"}) {
		t.Fatalf("after session re-approve: approved %v stale %v", whoS(fa.ApprovedBy), whoS(fa.Stale))
	}

	// The list keeps every decision, one row each.
	page, err := r.svc.ListApprovals(r.ctx, r.bob, core.ListApprovalsRequest{DraftID: r.draft})
	must(t, err)
	if len(page.Approvals) != 8 {
		t.Fatalf("list has %d decisions, want 8", len(page.Approvals))
	}
}

// Self-review stays by principal: alice's own key and every session key
// of hers are refused, even with review on all of the draft (D52).
func TestSelfReviewByPrincipalWithSessions(t *testing.T) {
	r := newReviewEnv(t)
	for i, c := range []core.Caller{
		r.reviewKey(core.IssueKeyRequest{Principal: "user:alice", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}}),
		r.reviewKey(core.IssueKeyRequest{Principal: "user:alice", Kind: core.KeySession, AgentSession: "s_alice_codex",
			ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}}),
	} {
		_, err := r.svc.Approve(r.ctx, c, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionApprove})
		if d := wantCode(t, err, apierr.OpForbidden).Details.(*core.PathForbiddenDetails); d.Need != core.OpReview {
			t.Fatalf("key %d details %+v", i, d)
		}
	}
}
