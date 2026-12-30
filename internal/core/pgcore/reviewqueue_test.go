package pgcore

import (
	"slices"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// GET /review-queue (D53), computed from the approvals of D52.

func (r *reviewEnv) queue(c core.Caller, state core.ReviewQueueState) []core.ReviewQueueItem {
	r.t.Helper()
	p, err := r.svc.ReviewQueue(r.ctx, c, core.ReviewQueueRequest{State: state})
	if err != nil {
		r.t.Fatalf("review queue: %v", err)
	}
	if p.NextCursor != "" {
		r.t.Fatalf("unexpected next cursor on a short queue: %+v", p)
	}
	return p.Items
}

// one is the queue's only item for r.draft; it fails on anything else.
func (r *reviewEnv) one(c core.Caller, state core.ReviewQueueState) core.ReviewQueueItem {
	r.t.Helper()
	items := r.queue(c, state)
	if len(items) != 1 || items[0].Draft.ID != r.draft {
		r.t.Fatalf("queue %+v, want only %s", items, r.draft)
	}
	return items[0]
}

func wantItem(t *testing.T, it core.ReviewQueueItem, files int, toReview []string, approved, changes int, decided bool) {
	t.Helper()
	if it.Files != files || !slices.Equal(it.ToReview, toReview) || it.ApprovedByMe != approved || it.ChangesRequestedByMe != changes ||
		(it.LastDecisionAt != nil) != decided {
		t.Fatalf("item files=%d to_review=%v approved=%d changes=%d last=%v; want %d %v %d %d decided=%v",
			it.Files, it.ToReview, it.ApprovedByMe, it.ChangesRequestedByMe, it.LastDecisionAt, files, toReview, approved, changes, decided)
	}
}

// A key with review on all of a draft sees it with every file to review; a
// key without review is refused; one with review on part of the draft, or
// on none of it, does not see it.
func TestReviewQueueWhoMayReview(t *testing.T) {
	r := newReviewEnv(t)
	it := r.one(r.bob, core.QueueNeedsMe)
	wantItem(t, it, 2, []string{"/hum/a.go", "/hum/b.go"}, 0, 0, false)
	if it.Draft.Title != "review me" || it.Draft.Owner != "user:alice" || it.Draft.Ref != "main" || it.Draft.Rev != 1 || it.Draft.Files != nil {
		t.Fatalf("draft %+v", it.Draft)
	}
	wantItem(t, r.one(r.carol, core.QueueNeedsMe), 2, []string{"/hum/a.go", "/hum/b.go"}, 0, 0, false)

	// review only (no merge) is enough (D52).
	rae := r.reviewKey(core.IssueKeyRequest{Principal: "user:rae", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	r.one(rae, core.QueueNeedsMe)

	// No review: OP_FORBIDDEN, merge or not.
	merger, _ := r.key(core.IssueKeyRequest{Principal: "user:mo", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	_, err := r.svc.ReviewQueue(r.ctx, merger, core.ReviewQueueRequest{})
	wantCode(t, err, apierr.OpForbidden)
	_, err = r.svc.ReviewQueue(r.ctx, r.admin, core.ReviewQueueRequest{})
	if !hasOp(r.admin, core.OpReview) {
		wantCode(t, err, apierr.OpForbidden)
	}

	// review on one file of the draft only, or elsewhere: not listed.
	part := r.reviewKey(core.IssueKeyRequest{Principal: "user:sam", Paths: []string{"/hum/a.go"}, Ops: []core.Op{core.OpRead}})
	other := r.reviewKey(core.IssueKeyRequest{Principal: "user:oz", Paths: []string{"/elsewhere/"}, Ops: []core.Op{core.OpRead}})
	for name, c := range map[string]core.Caller{"part": part, "other": other} {
		for _, st := range []core.ReviewQueueState{core.QueueNeedsMe, core.QueueAll} {
			if items := r.queue(c, st); len(items) != 0 {
				t.Fatalf("%s state %d: %+v", name, st, items)
			}
		}
	}

	// prefix keeps drafts with a path under it.
	p, err := r.svc.ReviewQueue(r.ctx, r.bob, core.ReviewQueueRequest{Prefix: "/hum/a.go"})
	if err != nil || len(p.Items) != 1 {
		t.Fatalf("prefix /hum/a.go: %+v %v", p, err)
	}
	p, err = r.svc.ReviewQueue(r.ctx, r.bob, core.ReviewQueueRequest{Prefix: "/hum/zzz/"})
	if err != nil || len(p.Items) != 0 {
		t.Fatalf("prefix /hum/zzz/: %+v %v", p, err)
	}

	_, err = r.svc.ReviewQueue(r.ctx, r.bob, core.ReviewQueueRequest{Page: core.Page{Cursor: "!!"}})
	wantCode(t, err, apierr.InvalidArgument)
	_, err = r.svc.ReviewQueue(r.ctx, r.bob, core.ReviewQueueRequest{State: 9})
	wantCode(t, err, apierr.InvalidArgument)
}

// The caller's principal never sees its own drafts, from any of its keys
// and sessions, even with review on them.
func TestReviewQueueLeavesOutOwnDrafts(t *testing.T) {
	r := newReviewEnv(t)
	ar := r.reviewKey(core.IssueKeyRequest{Principal: "user:alice", Kind: core.KeyPerson, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	as := r.reviewKey(core.IssueKeyRequest{Principal: "user:alice", Kind: core.KeySession, AgentSession: "s_alice",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpWrite}})
	// alice's session opens a draft of its own; still alice's principal.
	sd := r.open(as, "session work", "/hum/").Draft.ID
	r.write(as, sd, 0, put("/hum/s.go", "s\n"))
	for name, c := range map[string]core.Caller{"person": ar, "session": as} {
		if items := r.queue(c, core.QueueAll); len(items) != 0 {
			t.Fatalf("%s sees its own principal's drafts: %+v", name, items)
		}
	}
	// bob sees both of alice's drafts.
	if items := r.queue(r.bob, core.QueueNeedsMe); len(items) != 2 {
		t.Fatalf("bob: %+v", items)
	}
}

// needs_me drops a draft once every file has this reviewer's decision on
// its current content; all keeps it with the counts.
func TestReviewQueueStates(t *testing.T) {
	r := newReviewEnv(t)
	r.approve(r.bob, 1, core.DecisionApprove, "", "/hum/a.go")
	it := r.one(r.bob, core.QueueNeedsMe)
	wantItem(t, it, 2, []string{"/hum/b.go"}, 1, 0, true)
	first := *it.LastDecisionAt

	r.approve(r.bob, 1, core.DecisionRequestChanges, "fix b", "/hum/b.go")
	if items := r.queue(r.bob, core.QueueNeedsMe); len(items) != 0 {
		t.Fatalf("needs_me after deciding every file: %+v", items)
	}
	it = r.one(r.bob, core.QueueAll)
	wantItem(t, it, 2, []string{}, 1, 1, true)
	if it.LastDecisionAt.Before(first) {
		t.Fatalf("last_decision_at %v before the first decision %v", it.LastDecisionAt, first)
	}

	// A later approval of b replaces bob's request on it.
	r.approve(r.bob, 1, core.DecisionApprove, "")
	wantItem(t, r.one(r.bob, core.QueueAll), 2, []string{}, 2, 0, true)
	// A request for changes after an approval replaces it too.
	r.approve(r.bob, 1, core.DecisionRequestChanges, "", "/hum/a.go")
	wantItem(t, r.one(r.bob, core.QueueAll), 2, []string{}, 1, 1, true)

	// Other reviewers' decisions do not count for carol.
	wantItem(t, r.one(r.carol, core.QueueNeedsMe), 2, []string{"/hum/a.go", "/hum/b.go"}, 0, 0, false)

	// A closed draft leaves the queue.
	if _, err := r.svc.Abandon(r.ctx, r.alice, r.draft, nil); err != nil {
		t.Fatal(err)
	}
	if items := r.queue(r.carol, core.QueueAll); len(items) != 0 {
		t.Fatalf("abandoned draft listed: %+v", items)
	}
}

// A person and each of their agent sessions are separate reviewers, each
// with their own queue; two keys of one session share one.
func TestReviewQueuePerSession(t *testing.T) {
	r := newReviewEnv(t)
	bob2 := r.reviewKey(core.IssueKeyRequest{Principal: "user:bob", Kind: core.KeyPerson, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	bs1 := r.reviewKey(core.IssueKeyRequest{Principal: "user:bob", Kind: core.KeySession, AgentSession: "s_b1",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	bs1b := r.reviewKey(core.IssueKeyRequest{Principal: "user:bob", Kind: core.KeySession, AgentSession: "s_b1",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	bs2 := r.reviewKey(core.IssueKeyRequest{Principal: "user:bob", Kind: core.KeySession, AgentSession: "s_b2",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})

	r.approve(r.bob, 1, core.DecisionApprove, "")
	r.approve(bs1, 1, core.DecisionApprove, "", "/hum/a.go")

	// bob's person keys: done.
	for name, c := range map[string]core.Caller{"bob": r.bob, "bob2": bob2} {
		if items := r.queue(c, core.QueueNeedsMe); len(items) != 0 {
			t.Fatalf("%s needs_me: %+v", name, items)
		}
		wantItem(t, r.one(c, core.QueueAll), 2, []string{}, 2, 0, true)
	}
	// session s_b1, from either key: b.go left.
	for _, c := range map[string]core.Caller{"bs1": bs1, "bs1b": bs1b} {
		wantItem(t, r.one(c, core.QueueNeedsMe), 2, []string{"/hum/b.go"}, 1, 0, true)
	}
	// session s_b2: nothing decided.
	wantItem(t, r.one(bs2, core.QueueNeedsMe), 2, []string{"/hum/a.go", "/hum/b.go"}, 0, 0, false)
}

// A new revision that changes a file's content sends it back to review:
// the reviewer's decision on the old content no longer counts, whether it
// was an approval or a request for changes. Unchanged files keep theirs.
func TestReviewQueueNewRevision(t *testing.T) {
	r := newReviewEnv(t)
	r.approve(r.bob, 1, core.DecisionApprove, "", "/hum/a.go")
	r.approve(r.bob, 1, core.DecisionRequestChanges, "", "/hum/b.go")
	wantItem(t, r.one(r.bob, core.QueueAll), 2, []string{}, 1, 1, true)

	r.write(r.alice, r.draft, 1, modify("/hum/a.go", h("a1\n"), "a2\n"))
	wantItem(t, r.one(r.bob, core.QueueNeedsMe), 2, []string{"/hum/a.go"}, 0, 1, true)

	r.write(r.alice, r.draft, 2, modify("/hum/b.go", h("b1\n"), "b2\n"), put("/hum/c.go", "c\n"))
	wantItem(t, r.one(r.bob, core.QueueNeedsMe), 3, []string{"/hum/a.go", "/hum/b.go", "/hum/c.go"}, 0, 0, true)

	r.approve(r.bob, 3, core.DecisionApprove, "")
	if items := r.queue(r.bob, core.QueueNeedsMe); len(items) != 0 {
		t.Fatalf("needs_me after approving rev 3: %+v", items)
	}
	// Writing back content bob approved at rev 1: that approval holds
	// again, as ReviewStatus shows it (decisions bind content, not
	// revisions).
	r.write(r.alice, r.draft, 3, modify("/hum/a.go", h("a2\n"), "a1\n"))
	if items := r.queue(r.bob, core.QueueNeedsMe); len(items) != 0 {
		t.Fatalf("needs_me after writing back approved content: %+v", items)
	}
	wantItem(t, r.one(r.bob, core.QueueAll), 3, []string{}, 3, 0, true)
	if got := whoS(r.status(r.bob)["/hum/a.go"].ApprovedBy); !slices.Equal(got, []string{"user:bob"}) {
		t.Fatalf("review status approved_by %v", got)
	}

	// A new content after a request for changes: back to review, the
	// request still open in ReviewStatus but not on the current content.
	r.approve(r.bob, 4, core.DecisionRequestChanges, "", "/hum/c.go")
	wantItem(t, r.one(r.bob, core.QueueAll), 3, []string{}, 2, 1, true)
	r.write(r.alice, r.draft, 4, modify("/hum/c.go", h("c\n"), "c2\n"))
	wantItem(t, r.one(r.bob, core.QueueNeedsMe), 3, []string{"/hum/c.go"}, 2, 0, true)
	if got := whoS(r.status(r.bob)["/hum/c.go"].ChangesRequested); !slices.Equal(got, []string{"user:bob"}) {
		t.Fatalf("review status changes_requested %v", got)
	}
}

// A draft whose path is above the key's level does not show, though the key
// holds review on its paths (canSeeDraft, D43).
func TestReviewQueueHidesInvisibleDrafts(t *testing.T) {
	e := newEnv(t)
	e.repo("hum")
	m := e.commit(e.admin, put("/hum/old.go", "old\n"))
	e.setPolicy("hum", m.Seq, true, nil, core.PolicyRule{Prefix: "/hum/secret/", Level: lv(2)})
	alice := e.leveled(2, core.IssueKeyRequest{Principal: "user:alice", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpWrite}})
	// The visible draft keeps its scope and files outside /hum/secret/.
	open := e.open(alice, "open work", "/hum/pub/").Draft.ID
	e.write(alice, open, 0, put("/hum/pub/p.go", "p\n"))
	secret := e.open(alice, "secret work", "/hum/").Draft.ID
	e.write(alice, secret, 0, put("/hum/secret/s.go", "s\n"))

	low := e.reviewLeveled(1, core.IssueKeyRequest{Principal: "user:lo", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	high := e.reviewLeveled(2, core.IssueKeyRequest{Principal: "user:hi", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead}})
	// The queue shows what GetDraft shows.
	if _, err := e.svc.GetDraft(e.ctx, low, open); err != nil {
		t.Fatalf("low GetDraft open: %v", err)
	}
	_, err := e.svc.GetDraft(e.ctx, low, secret)
	wantCode(t, err, apierr.NotFound)
	ids := func(c core.Caller) []string {
		p, err := e.svc.ReviewQueue(e.ctx, c, core.ReviewQueueRequest{State: core.QueueAll})
		must(t, err)
		out := []string{}
		for _, it := range p.Items {
			out = append(out, it.Draft.ID)
		}
		slices.Sort(out)
		return out
	}
	if got := ids(low); !slices.Equal(got, []string{open}) {
		t.Fatalf("low sees %v, want only %s", got, open)
	}
	want := []string{open, secret}
	slices.Sort(want)
	if got := ids(high); !slices.Equal(got, want) {
		t.Fatalf("high sees %v, want %v", got, want)
	}
}

// Pages follow draft activity newest first with a cursor, skip drafts with
// nothing to review under needs_me, and list each draft once.
func TestReviewQueuePaging(t *testing.T) {
	r := newReviewEnv(t)
	var all []string
	all = append(all, r.draft)
	for _, title := range []string{"d2", "d3", "d4", "d5"} {
		id := r.open(r.alice, title, "/hum/").Draft.ID
		r.write(r.alice, id, 0, put("/hum/"+title+".go", title+"\n"))
		all = append(all, id)
	}
	// Expected order: last_active_at DESC, draft_id DESC.
	rows, err := r.pool.Query(r.ctx, `SELECT draft_id FROM drafts WHERE draft_id = ANY($1) ORDER BY last_active_at DESC, draft_id DESC`, all)
	must(t, err)
	var order []string
	for rows.Next() {
		var id string
		must(t, rows.Scan(&id))
		order = append(order, id)
	}
	rows.Close()
	must(t, rows.Err())

	walk := func(state core.ReviewQueueState, limit int) []string {
		t.Helper()
		var got []string
		cur := ""
		for i := 0; i < 20; i++ {
			p, err := r.svc.ReviewQueue(r.ctx, r.bob, core.ReviewQueueRequest{State: state, Page: core.Page{Cursor: cur, Limit: limit}})
			must(t, err)
			if len(p.Items) > limit {
				t.Fatalf("page of %d with limit %d", len(p.Items), limit)
			}
			for _, it := range p.Items {
				got = append(got, it.Draft.ID)
			}
			if p.NextCursor == "" {
				return got
			}
			cur = p.NextCursor
		}
		t.Fatal("paging does not end")
		return nil
	}
	for _, limit := range []int{1, 2, 5, 10} {
		if got := walk(core.QueueNeedsMe, limit); !slices.Equal(got, order) {
			t.Fatalf("limit %d: %v, want %v", limit, got, order)
		}
	}

	// bob approves the second and fourth drafts: needs_me skips them,
	// all keeps them.
	for _, i := range []int{1, 3} {
		_, err := r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: order[i], Rev: 1, Decision: core.DecisionApprove})
		must(t, err)
	}
	want := []string{order[0], order[2], order[4]}
	for _, limit := range []int{1, 2, 10} {
		if got := walk(core.QueueNeedsMe, limit); !slices.Equal(got, want) {
			t.Fatalf("needs_me limit %d: %v, want %v", limit, got, want)
		}
		if got := walk(core.QueueAll, limit); !slices.Equal(got, order) {
			t.Fatalf("all limit %d: %v, want %v", limit, got, order)
		}
	}
}
