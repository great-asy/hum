package pgcore

import (
	"encoding/hex"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Review approvals per file (14.3, D52).

// reviewKey issues a child of the admin key with ops and then adds review
// to it by hand: the bootstrap key holds only the v0.1 ops, and a key can
// issue only ops it holds, so no key with review can be issued today (see
// the lane report).
func (e *env) reviewKey(req core.IssueKeyRequest) core.Caller {
	e.t.Helper()
	_, k := e.key(req)
	if _, err := e.pool.Exec(e.ctx, `UPDATE access_keys SET ops = array_append(ops, 'review') WHERE key_id = $1`, k.Info.KeyID); err != nil {
		e.t.Fatal(err)
	}
	c, err := e.svc.Authenticate(e.ctx, k.Secret)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

type reviewEnv struct {
	*env
	alice core.Caller // the draft's owner
	bob   core.Caller // person reviewer: read, merge on /hum/, review
	carol core.Caller // agent reviewer: session key with read, merge on /hum/, review
	draft string
}

// newReviewEnv: main has /hum/old.go; alice opens a draft and writes
// /hum/a.go and /hum/b.go (rev 1).
func newReviewEnv(t *testing.T) *reviewEnv {
	e := newEnv(t)
	e.repo("hum")
	e.commit(e.admin, put("/hum/old.go", "old\n"))
	r := &reviewEnv{env: e}
	r.alice, _ = e.key(core.IssueKeyRequest{Principal: "user:alice", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	r.bob = e.reviewKey(core.IssueKeyRequest{Principal: "user:bob", Kind: core.KeyPerson, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	r.carol = e.reviewKey(core.IssueKeyRequest{Principal: "user:carol", Kind: core.KeySession, AgentSession: "s_carol", AgentModel: "m-1",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	d := e.open(r.alice, "review me", "/hum/")
	r.draft = d.Draft.ID
	e.write(r.alice, r.draft, 0, put("/hum/a.go", "a1\n"), put("/hum/b.go", "b1\n"))
	return r
}

func (r *reviewEnv) approve(c core.Caller, rev int, dec core.ReviewDecision, comment string, paths ...string) core.Approval {
	r.t.Helper()
	a, err := r.svc.Approve(r.ctx, c, core.ApproveRequest{DraftID: r.draft, Rev: rev, Decision: dec, Paths: paths, Comment: comment})
	if err != nil {
		r.t.Fatalf("approve: %v", err)
	}
	return a
}

func (r *reviewEnv) status(c core.Caller) map[string]core.FileReview {
	r.t.Helper()
	st, err := r.svc.ReviewStatus(r.ctx, c, r.draft)
	if err != nil {
		r.t.Fatalf("review status: %v", err)
	}
	out := map[string]core.FileReview{}
	for i, f := range st.Files {
		if i > 0 && st.Files[i-1].Path >= f.Path {
			r.t.Fatalf("files not sorted by path: %+v", st.Files)
		}
		out[f.Path] = f
	}
	return out
}

func who(ms []core.ReviewMark) []string {
	out := []string{}
	for _, m := range ms {
		out = append(out, m.Reviewer.Principal)
	}
	return out
}

func filesOf(a core.Approval) map[string]bool {
	out := map[string]bool{}
	for _, f := range a.Files {
		out[f.Path] = f.Current
	}
	return out
}

// An approval binds each file to its content at the revision; a new
// revision drops it only for the files it changed.
func TestApprovalStaysForUnchangedFiles(t *testing.T) {
	r := newReviewEnv(t)
	a := r.approve(r.bob, 1, core.DecisionApprove, "lgtm")
	if a.DraftID != r.draft || a.Rev != 1 || a.Decision != core.DecisionApprove || a.ReviewerKind != core.ReviewerPerson ||
		a.Reviewer.Principal != "user:bob" || a.Reviewer.KeyID != r.bob.KeyID || a.Comment != "lgtm" || len(a.ID) != 29 || a.ID[:3] != "ap_" {
		t.Fatalf("approval %+v", a)
	}
	if len(a.Files) != 2 || a.Files[0].Path != "/hum/a.go" || a.Files[1].Path != "/hum/b.go" ||
		*a.Files[0].Blob != h("a1\n") || !a.Files[0].Current || !a.Files[1].Current {
		t.Fatalf("files %+v", a.Files)
	}
	st := r.status(r.bob)
	if len(st) != 2 || !slices.Equal(who(st["/hum/a.go"].ApprovedBy), []string{"user:bob"}) ||
		!slices.Equal(who(st["/hum/b.go"].ApprovedBy), []string{"user:bob"}) || *st["/hum/a.go"].Blob != h("a1\n") {
		t.Fatalf("status after approve %+v", st)
	}

	// rev 2 changes a.go only.
	r.write(r.alice, r.draft, 1, modify("/hum/a.go", h("a1\n"), "a2\n"))
	st = r.status(r.bob)
	if fa := st["/hum/a.go"]; len(fa.ApprovedBy) != 0 || !slices.Equal(who(fa.Stale), []string{"user:bob"}) || fa.Stale[0].Rev != 1 ||
		fa.Stale[0].Comment != "lgtm" || *fa.Blob != h("a2\n") {
		t.Fatalf("a.go after rev 2 %+v", fa)
	}
	if fb := st["/hum/b.go"]; !slices.Equal(who(fb.ApprovedBy), []string{"user:bob"}) || len(fb.Stale) != 0 {
		t.Fatalf("b.go after rev 2 %+v", fb)
	}
	page, err := r.svc.ListApprovals(r.ctx, r.bob, core.ListApprovalsRequest{DraftID: r.draft})
	must(t, err)
	if len(page.Approvals) != 1 || page.NextCursor != "" {
		t.Fatalf("list %+v", page)
	}
	if f := filesOf(page.Approvals[0]); f["/hum/a.go"] || !f["/hum/b.go"] {
		t.Fatalf("current after rev 2: %v", f)
	}

	// The old revision is refused: nobody approves content it did not see.
	_, err = r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionApprove})
	if ce := wantCode(t, err, apierr.RevMismatch); ce.Details.(*core.RevMismatchDetails).Current != 2 {
		t.Fatalf("details %+v", ce.Details)
	}

	// Approving a.go again on rev 2 makes bob an approver of it and takes
	// him out of stale; the owner can read the status too.
	r.approve(r.bob, 2, core.DecisionApprove, "", "/hum/a.go")
	st = r.status(r.alice)
	if fa := st["/hum/a.go"]; !slices.Equal(who(fa.ApprovedBy), []string{"user:bob"}) || fa.ApprovedBy[0].Rev != 2 || len(fa.Stale) != 0 {
		t.Fatalf("a.go after re-approve %+v", fa)
	}

	// Rows are never rewritten: still two, both with what was seen then.
	if n := r.count(`SELECT count(*) FROM approvals WHERE draft_id = $1`, r.draft); n != 2 {
		t.Fatalf("approvals rows = %d", n)
	}
	var files string
	must(t, r.pool.QueryRow(r.ctx, `SELECT files::text FROM approvals WHERE draft_id = $1 AND rev = 1`, r.draft).Scan(&files))
	var m map[string]string
	must(t, json.Unmarshal([]byte(files), &m))
	if m["/hum/a.go"] != hashStr(h("a1\n")) || m["/hum/b.go"] != hashStr(h("b1\n")) {
		t.Fatalf("stored files %s", files)
	}
}

func hashStr(x core.Hash) string { return "sha256:" + hex.EncodeToString(x[:]) }

// A request for changes stays open across revisions until the same
// reviewer approves the file later; approving another file does not close
// it. A later request withdraws the reviewer's approval (lane choice, see
// ReviewStatus).
func TestRequestChangesStaysUntilApproved(t *testing.T) {
	r := newReviewEnv(t)
	a := r.approve(r.carol, 1, core.DecisionRequestChanges, "rename x", "/hum/a.go")
	if a.ReviewerKind != core.ReviewerAgent || a.Reviewer.Session != "s_carol" || a.Reviewer.Model != "m-1" || len(a.Files) != 1 {
		t.Fatalf("agent decision %+v", a)
	}
	st := r.status(r.bob)
	fa := st["/hum/a.go"]
	if !slices.Equal(who(fa.ChangesRequested), []string{"user:carol"}) || fa.ChangesRequested[0].ReviewerKind != core.ReviewerAgent ||
		fa.ChangesRequested[0].Comment != "rename x" || len(fa.ApprovedBy) != 0 {
		t.Fatalf("a.go %+v", fa)
	}
	if fb := st["/hum/b.go"]; len(fb.ChangesRequested)+len(fb.ApprovedBy)+len(fb.Stale) != 0 {
		t.Fatalf("b.go untouched %+v", fb)
	}

	r.write(r.alice, r.draft, 1, modify("/hum/a.go", h("a1\n"), "a2\n"))
	if fa := r.status(r.bob)["/hum/a.go"]; !slices.Equal(who(fa.ChangesRequested), []string{"user:carol"}) {
		t.Fatalf("request closed by a revision: %+v", fa)
	}
	r.approve(r.carol, 2, core.DecisionApprove, "", "/hum/b.go")
	if fa := r.status(r.bob)["/hum/a.go"]; !slices.Equal(who(fa.ChangesRequested), []string{"user:carol"}) {
		t.Fatalf("request closed by approving another file: %+v", fa)
	}
	r.approve(r.carol, 2, core.DecisionApprove, "", "/hum/a.go")
	fa = r.status(r.bob)["/hum/a.go"]
	if len(fa.ChangesRequested) != 0 || !slices.Equal(who(fa.ApprovedBy), []string{"user:carol"}) {
		t.Fatalf("after approve %+v", fa)
	}

	// bob approves, then asks for changes on the same content: his latest
	// word holds.
	r.approve(r.bob, 2, core.DecisionApprove, "", "/hum/a.go")
	if fa := r.status(r.bob)["/hum/a.go"]; !slices.Equal(who(fa.ApprovedBy), []string{"user:bob", "user:carol"}) {
		t.Fatalf("two approvers newest first: %+v", who(fa.ApprovedBy))
	}
	r.approve(r.bob, 2, core.DecisionRequestChanges, "wait", "/hum/a.go")
	fa = r.status(r.bob)["/hum/a.go"]
	if !slices.Equal(who(fa.ApprovedBy), []string{"user:carol"}) || !slices.Equal(who(fa.ChangesRequested), []string{"user:bob"}) {
		t.Fatalf("withdrawn approval %+v", fa)
	}
}

// Who may decide, and what the refusals look like (D52).
func TestApprovePermissions(t *testing.T) {
	r := newReviewEnv(t)
	req := core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionApprove}

	// The owner, even holding review, and the owner's session key.
	owner := r.reviewKey(core.IssueKeyRequest{Principal: "user:alice", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	_, err := r.svc.Approve(r.ctx, owner, req)
	if d := wantCode(t, err, apierr.OpForbidden).Details.(*core.PathForbiddenDetails); d.Need != core.OpReview {
		t.Fatalf("self-review details %+v", d)
	}
	ownerSession := r.reviewKey(core.IssueKeyRequest{Principal: "user:alice", Kind: core.KeySession, AgentSession: "s_other",
		ExpiresIn: time.Hour, Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	_, err = r.svc.Approve(r.ctx, ownerSession, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionRequestChanges})
	wantCode(t, err, apierr.OpForbidden)

	// No review op.
	noReview, _ := r.key(core.IssueKeyRequest{Principal: "user:dan", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	_, err = r.svc.Approve(r.ctx, noReview, req)
	if d := wantCode(t, err, apierr.OpForbidden).Details.(*core.PathForbiddenDetails); d.Need != core.OpReview {
		t.Fatalf("no review details %+v", d)
	}

	// review on only part of the draft (its scope is /hum/): the draft is
	// not visible (GetDraft's rule), so all three calls say it does not
	// exist, as for a missing draft. Review on all of it without merge does
	// make it visible (D52, TestReviewOnlyKeyReadsDraft).
	blind := r.reviewKey(core.IssueKeyRequest{Principal: "user:erin", Paths: []string{"/hum/a.go", "/hum/b.go"}, Ops: []core.Op{core.OpRead}})
	_, err = r.svc.Approve(r.ctx, blind, req)
	wantCode(t, err, apierr.NotFound)
	_, err = r.svc.ListApprovals(r.ctx, blind, core.ListApprovalsRequest{DraftID: r.draft})
	wantCode(t, err, apierr.NotFound)
	_, err = r.svc.ReviewStatus(r.ctx, blind, r.draft)
	wantCode(t, err, apierr.NotFound)
	_, err = r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: "d_01JFR5ZZZZZZZZZZZZZZZZZZZZ", Rev: 1, Decision: core.DecisionApprove})
	wantCode(t, err, apierr.NotFound)
	// GET needs read.
	noRead := r.reviewKey(core.IssueKeyRequest{Principal: "user:fay", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpMerge}})
	_, err = r.svc.ReviewStatus(r.ctx, noRead, r.draft)
	wantCode(t, err, apierr.OpForbidden)

	// A path the revision does not change, and one outside the repo.
	_, err = r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionApprove, Paths: []string{"/hum/old.go"}})
	wantCode(t, err, apierr.InvalidArgument)
	_, err = r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionApprove, Paths: []string{"/hum/../x"}})
	wantCode(t, err, apierr.InvalidPath)

	// An admin sees every draft but reads only its paths: a decision on a
	// file it cannot read is PATH_FORBIDDEN, with or without paths.
	narrow := r.reviewKey(core.IssueKeyRequest{Principal: "user:gus", Paths: []string{"/hum/a.go"}, Ops: []core.Op{core.OpRead, core.OpAdmin}})
	_, err = r.svc.Approve(r.ctx, narrow, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionApprove, Paths: []string{"/hum/b.go"}})
	if d := wantCode(t, err, apierr.PathForbidden).Details.(*core.PathForbiddenDetails); d.Path != "/hum/b.go" || d.Need != core.OpRead {
		t.Fatalf("path forbidden details %+v", d)
	}
	_, err = r.svc.Approve(r.ctx, narrow, req)
	wantCode(t, err, apierr.PathForbidden)
	// Unreadable files are left out of reads, and so are decisions with
	// nothing readable left.
	r.approve(narrow, 1, core.DecisionApprove, "", "/hum/a.go")
	r.approve(r.bob, 1, core.DecisionApprove, "", "/hum/b.go")
	if st := r.status(narrow); len(st) != 1 || st["/hum/a.go"].Path == "" {
		t.Fatalf("narrow status %+v", st)
	}
	page, err := r.svc.ListApprovals(r.ctx, narrow, core.ListApprovalsRequest{DraftID: r.draft})
	must(t, err)
	if len(page.Approvals) != 1 || page.Approvals[0].Reviewer.Principal != "user:gus" {
		t.Fatalf("narrow list %+v", page.Approvals)
	}
	// Only OP_FORBIDDEN and PATH_FORBIDDEN refusals are audited (auditDenied):
	// draft.approve by the owner, by the key without review, and the two
	// PATH_FORBIDDEN of the narrow admin; draft.request_changes by the
	// owner's session. 404, 400 and INVALID_PATH are not audited.
	if n := r.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.approve' AND result = 2`); n != 4 {
		t.Fatalf("denied draft.approve audited: %d, want 4", n)
	}
	if n := r.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.approve' AND result = 2 AND error_code = 'PATH_FORBIDDEN'
	    AND detail->>'path' = '/hum/b.go' AND detail->>'need' = 'read'`); n != 2 {
		t.Fatalf("denied PATH_FORBIDDEN audited: %d, want 2", n)
	}
	if n := r.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.request_changes' AND result = 2 AND error_code = 'OP_FORBIDDEN'`); n != 1 {
		t.Fatalf("denied draft.request_changes audited: %d, want 1", n)
	}

	// A closed draft.
	_, err = r.svc.Abandon(r.ctx, r.alice, r.draft, nil)
	must(t, err)
	_, err = r.svc.Approve(r.ctx, r.bob, req)
	wantCode(t, err, apierr.DraftClosed)
	// Reads still work on a closed draft.
	if st := r.status(r.bob); len(st) != 2 {
		t.Fatalf("status of a closed draft %+v", st)
	}
}

// A draft with no revision yet, and a bad decision value.
func TestApproveNothingToReview(t *testing.T) {
	r := newReviewEnv(t)
	d := r.open(r.alice, "empty", "/hum/x/")
	_, err := r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: d.Draft.ID, Rev: 1, Decision: core.DecisionApprove})
	wantCode(t, err, apierr.RevMismatch)
	_, err = r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: 9})
	wantCode(t, err, apierr.InvalidArgument)
	st, err := r.svc.ReviewStatus(r.ctx, r.bob, d.Draft.ID)
	must(t, err)
	if st.Rev != 0 || len(st.Files) != 0 || st.Files == nil {
		t.Fatalf("empty status %+v", st)
	}
}

// A deletion is approved as a deletion (blob nil).
func TestApproveDeletion(t *testing.T) {
	r := newReviewEnv(t)
	r.write(r.alice, r.draft, 1, core.Change{Path: "/hum/old.go", Op: core.OpDelete, BaseBlob: ptr(h("old\n"))})
	a := r.approve(r.bob, 2, core.DecisionApprove, "", "/hum/old.go")
	if len(a.Files) != 1 || a.Files[0].Blob != nil || !a.Files[0].Current {
		t.Fatalf("deletion approval %+v", a.Files)
	}
	fo := r.status(r.bob)["/hum/old.go"]
	if fo.Blob != nil || !slices.Equal(who(fo.ApprovedBy), []string{"user:bob"}) {
		t.Fatalf("deletion status %+v", fo)
	}
}

// One approval.added per decision, on the decided paths only, with the
// audit entry of its decision.
func TestApprovalEventAndAudit(t *testing.T) {
	r := newReviewEnv(t)
	a := r.approve(r.bob, 1, core.DecisionApprove, "", "/hum/b.go")
	r.approve(r.carol, 1, core.DecisionRequestChanges, "", "/hum/a.go")
	rows, err := r.pool.Query(r.ctx, `SELECT draft_id, paths, payload::text FROM outbox WHERE type = 'approval.added' ORDER BY event_id`)
	must(t, err)
	type ev struct {
		draft   string
		paths   []string
		payload map[string]any
	}
	var evs []ev
	for rows.Next() {
		var e ev
		var p string
		must(t, rows.Scan(&e.draft, &e.paths, &p))
		must(t, json.Unmarshal([]byte(p), &e.payload))
		evs = append(evs, e)
	}
	must(t, rows.Err())
	if len(evs) != 2 {
		t.Fatalf("events %+v", evs)
	}
	e0 := evs[0]
	if e0.draft != r.draft || !slices.Equal(e0.paths, []string{"/hum/b.go"}) || e0.payload["approval_id"] != a.ID ||
		e0.payload["decision"] != "approve" || e0.payload["reviewer_kind"] != "person" || e0.payload["rev"] != float64(1) {
		t.Fatalf("event 0 %+v", e0)
	}
	if p := evs[1].payload; p["decision"] != "request_changes" || p["reviewer_kind"] != "agent" {
		t.Fatalf("event 1 %+v", p)
	}
	if n := r.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.approve' AND result = 1 AND target = $1`, "draft/"+r.draft); n != 1 {
		t.Fatalf("draft.approve audit = %d", n)
	}
	if n := r.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.request_changes' AND result = 1`); n != 1 {
		t.Fatalf("draft.request_changes audit = %d", n)
	}
}

// The history pages newest first with a cursor.
func TestListApprovalsPages(t *testing.T) {
	r := newReviewEnv(t)
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, r.approve(r.bob, 1, core.DecisionApprove, "", "/hum/a.go").ID)
	}
	p1, err := r.svc.ListApprovals(r.ctx, r.bob, core.ListApprovalsRequest{DraftID: r.draft, Page: core.Page{Limit: 2}})
	must(t, err)
	if len(p1.Approvals) != 2 || p1.Approvals[0].ID != ids[2] || p1.Approvals[1].ID != ids[1] || p1.NextCursor == "" {
		t.Fatalf("page 1 %+v", p1)
	}
	p2, err := r.svc.ListApprovals(r.ctx, r.bob, core.ListApprovalsRequest{DraftID: r.draft, Page: core.Page{Limit: 2, Cursor: p1.NextCursor}})
	must(t, err)
	if len(p2.Approvals) != 1 || p2.Approvals[0].ID != ids[0] || p2.NextCursor != "" {
		t.Fatalf("page 2 %+v", p2)
	}
	_, err = r.svc.ListApprovals(r.ctx, r.bob, core.ListApprovalsRequest{DraftID: r.draft, Page: core.Page{Cursor: "!!"}})
	wantCode(t, err, apierr.InvalidArgument)
	// One reviewer, three approvals of the same content: listed once.
	if fa := r.status(r.bob)["/hum/a.go"]; len(fa.ApprovedBy) != 1 || fa.ApprovedBy[0].ApprovalID != ids[2] {
		t.Fatalf("one entry per reviewer %+v", fa.ApprovedBy)
	}
}

// The decision is stored with the idempotent reply in its transaction.
func TestApproveIdempotencyRecord(t *testing.T) {
	r := newReviewEnv(t)
	idem := commitIdem(r.env, "ap-1")
	idem.Encode = func(result any, err error) (int, []byte, error) {
		a := result.(core.Approval)
		b, _ := json.Marshal(map[string]any{"approval_id": a.ID})
		return 201, b, nil
	}
	a, err := r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionApprove, Idem: idem})
	must(t, err)
	state, status, body := idemRow(r.env, idem)
	if state != 2 || status != 201 || body != `{"approval_id":"`+a.ID+`"}` {
		t.Fatalf("idempotency row %d %d %s", state, status, body)
	}
	if n := r.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.approve' AND idem_key = 'ap-1'`); n != 1 {
		t.Fatalf("audit idem key: %d", n)
	}
}
