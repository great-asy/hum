package pgcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// More review approval cases (14.3, D52): races with new revisions,
// conflicted, merged and stacked drafts, and paging over filtered rows.

// A decision races a stream of new revisions. Each one either lands on the
// revision it names, with that revision's content, or is refused with
// REV_MISMATCH; none binds a revision's number to another one's content.
func TestApproveRacesNewRevisions(t *testing.T) {
	r := newReviewEnv(t)
	const revs = 12
	content := func(rev int) string { return fmt.Sprintf("a%d\n", rev) } // a.go at rev; rev 1 is "a1\n"

	var wg sync.WaitGroup
	var writeErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		for rev := 1; rev < revs; rev++ {
			if _, err := r.svc.WriteChanges(r.ctx, r.alice, core.WriteChangesRequest{DraftID: r.draft, ExpectedRev: rev,
				Changes: []core.Change{modify("/hum/a.go", h(content(rev)), content(rev+1))}}); err != nil {
				writeErr = err
				return
			}
		}
	}()

	type result struct {
		asked int
		a     core.Approval
		err   error
	}
	var results []result
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		d, err := r.svc.GetDraft(r.ctx, r.bob, r.draft)
		if err != nil {
			t.Fatalf("get draft: %v", err)
		}
		a, err := r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: r.draft, Rev: d.Rev, Decision: core.DecisionApprove})
		results = append(results, result{asked: d.Rev, a: a, err: err})
	}
	if writeErr != nil {
		t.Fatalf("write: %v", writeErr)
	}

	ok, stale := 0, 0
	for _, res := range results {
		if res.err != nil {
			var ce *core.Error
			if !errors.As(res.err, &ce) || ce.Code != apierr.RevMismatch {
				t.Fatalf("approve rev %d: %v", res.asked, res.err)
			}
			if d := ce.Details.(*core.RevMismatchDetails); d.Expected != res.asked || d.Current <= res.asked {
				t.Fatalf("rev mismatch details %+v for rev %d", d, res.asked)
			}
			stale++
			continue
		}
		ok++
		f := map[string]core.ApprovedFile{}
		for _, x := range res.a.Files {
			f[x.Path] = x
		}
		if res.a.Rev != res.asked || len(f) != 2 || *f["/hum/a.go"].Blob != h(content(res.asked)) || *f["/hum/b.go"].Blob != h("b1\n") {
			t.Fatalf("approval at rev %d bound to other content: %+v", res.asked, res.a)
		}
	}
	if ok == 0 {
		t.Fatal("no approval landed")
	}
	t.Logf("%d approvals landed, %d refused with REV_MISMATCH", ok, stale)

	// The stored rows agree: each binds a.go to its revision's content.
	rows, err := r.pool.Query(r.ctx, `SELECT rev, files::text FROM approvals WHERE draft_id = $1`, r.draft)
	must(t, err)
	n := 0
	for rows.Next() {
		var rev int
		var files string
		must(t, rows.Scan(&rev, &files))
		var m map[string]string
		must(t, json.Unmarshal([]byte(files), &m))
		if m["/hum/a.go"] != hashStr(h(content(rev))) || m["/hum/b.go"] != hashStr(h("b1\n")) {
			t.Fatalf("row at rev %d: %s", rev, files)
		}
		n++
	}
	must(t, rows.Err())
	if n != ok {
		t.Fatalf("rows %d, approvals that landed %d", n, ok)
	}

	// At the end bob approved b.go (never changed) and a.go only if his
	// last decision saw the last revision.
	last := 0
	for _, res := range results {
		if res.err == nil {
			last = res.a.Rev
		}
	}
	st := r.status(r.bob)
	if fb := st["/hum/b.go"]; !slices.Equal(who(fb.ApprovedBy), []string{"user:bob"}) || len(fb.Stale) != 0 {
		t.Fatalf("b.go %+v", fb)
	}
	fa := st["/hum/a.go"]
	if last == revs {
		if !slices.Equal(who(fa.ApprovedBy), []string{"user:bob"}) || len(fa.Stale) != 0 {
			t.Fatalf("a.go approved at the last rev %+v", fa)
		}
	} else if len(fa.ApprovedBy) != 0 || !slices.Equal(who(fa.Stale), []string{"user:bob"}) || fa.Stale[0].Rev != last {
		t.Fatalf("a.go approved at rev %d of %d %+v", last, revs, fa)
	}
}

// A conflicted draft is still live: it can be reviewed, and resolving the
// conflict is a new revision that drops the approval of the resolved file
// only.
func TestApproveConflictedDraft(t *testing.T) {
	r := newReviewEnv(t)
	// alice also edits old.go; main moves old.go under her.
	w := r.write(r.alice, r.draft, 1, modify("/hum/old.go", h("old\n"), "alice\n"))
	r.commit(r.admin, modify("/hum/old.go", h("old\n"), "main\n"))
	_, err := r.svc.Merge(r.ctx, r.alice, core.MergeRequest{DraftID: r.draft, Rev: w.Rev})
	wantCode(t, err, apierr.MergeConflict)
	d, err := r.svc.GetDraft(r.ctx, r.bob, r.draft)
	must(t, err)
	if d.State != core.DraftConflicted {
		t.Fatalf("draft %+v", d)
	}

	a := r.approve(r.bob, d.Rev, core.DecisionApprove, "", "/hum/a.go", "/hum/old.go")
	if a.Rev != d.Rev || len(a.Files) != 2 || *a.Files[1].Blob != h("alice\n") {
		t.Fatalf("approval on a conflicted draft %+v", a)
	}
	r.approve(r.carol, d.Rev, core.DecisionRequestChanges, "keep main's line", "/hum/old.go")
	st := r.status(r.bob)
	if fo := st["/hum/old.go"]; !slices.Equal(who(fo.ApprovedBy), []string{"user:bob"}) || !slices.Equal(who(fo.ChangesRequested), []string{"user:carol"}) {
		t.Fatalf("old.go while conflicted %+v", fo)
	}

	res, err := r.svc.Resolve(r.ctx, r.alice, core.ResolveRequest{DraftID: r.draft, ExpectedRev: d.Rev,
		Resolutions: []core.Resolution{{Path: "/hum/old.go", Take: core.TakeContent, Content: []byte("main\nalice\n")}}})
	must(t, err)
	if res.State != core.DraftOpen || res.Rev != d.Rev+1 {
		t.Fatalf("resolve %+v", res)
	}
	st = r.status(r.bob)
	fo := st["/hum/old.go"]
	if *fo.Blob != h("main\nalice\n") || len(fo.ApprovedBy) != 0 || !slices.Equal(who(fo.Stale), []string{"user:bob"}) ||
		!slices.Equal(who(fo.ChangesRequested), []string{"user:carol"}) {
		t.Fatalf("old.go after resolve %+v", fo)
	}
	if fa := st["/hum/a.go"]; !slices.Equal(who(fa.ApprovedBy), []string{"user:bob"}) {
		t.Fatalf("a.go after resolve %+v", fa)
	}
	// The decision before the resolve is refused now.
	_, err = r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: r.draft, Rev: d.Rev, Decision: core.DecisionApprove})
	wantCode(t, err, apierr.RevMismatch)
}

// After the draft merges, its review status and history still read (the
// files of its last revision, approvals current), and new decisions are
// refused as on any closed draft.
func TestReviewStatusAfterMerge(t *testing.T) {
	r := newReviewEnv(t)
	r.approve(r.bob, 1, core.DecisionApprove, "lgtm")
	r.approve(r.carol, 1, core.DecisionRequestChanges, "nit", "/hum/b.go")
	if _, err := r.svc.Merge(r.ctx, r.alice, core.MergeRequest{DraftID: r.draft, Rev: 1}); err != nil {
		t.Fatal(err)
	}
	d, err := r.svc.GetDraft(r.ctx, r.bob, r.draft)
	must(t, err)
	if d.State != core.DraftMerged {
		t.Fatalf("draft %+v", d)
	}
	st, err := r.svc.ReviewStatus(r.ctx, r.bob, r.draft)
	must(t, err)
	if st.Rev != 1 || len(st.Files) != 2 {
		t.Fatalf("status after merge %+v", st)
	}
	byPath := r.status(r.bob)
	if fa := byPath["/hum/a.go"]; !slices.Equal(who(fa.ApprovedBy), []string{"user:bob"}) || len(fa.Stale) != 0 || *fa.Blob != h("a1\n") {
		t.Fatalf("a.go after merge %+v", fa)
	}
	if fb := byPath["/hum/b.go"]; !slices.Equal(who(fb.ApprovedBy), []string{"user:bob"}) || !slices.Equal(who(fb.ChangesRequested), []string{"user:carol"}) {
		t.Fatalf("b.go after merge %+v", fb)
	}
	page, err := r.svc.ListApprovals(r.ctx, r.bob, core.ListApprovalsRequest{DraftID: r.draft})
	must(t, err)
	if len(page.Approvals) != 2 {
		t.Fatalf("history after merge %+v", page)
	}
	for _, a := range page.Approvals {
		for _, f := range a.Files {
			if !f.Current {
				t.Fatalf("approval %s file %s not current after merge", a.ID, f.Path)
			}
		}
	}
	_, err = r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: r.draft, Rev: 1, Decision: core.DecisionApprove})
	wantCode(t, err, apierr.DraftClosed)
}

// A stacked draft (7.6) is reviewed on its own changes against the draft
// below: files only the lower draft changes are not its to review, and
// following the lower draft drops approvals only where the content moved.
func TestApproveStackedDraft(t *testing.T) {
	r := newReviewEnv(t)
	A := r.draft
	// A at rev 2: a.go is a5, which B and later A both append to.
	const a5 = "1\n2\n3\n4\n5\n"
	r.write(r.alice, A, 1, modify("/hum/a.go", h("a1\n"), a5))
	b := r.stack(r.alice, A)
	B := b.Draft.ID
	r.write(r.alice, B, 0, modify("/hum/a.go", h(a5), a5+"B\n"), put("/hum/c.go", "c\n"))

	_, err := r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: B, Rev: 1, Decision: core.DecisionApprove, Paths: []string{"/hum/b.go"}})
	if ce := wantCode(t, err, apierr.InvalidArgument); ce.Details.(map[string]any)["path"] != "/hum/b.go" {
		t.Fatalf("details %+v", ce.Details)
	}
	a, err := r.svc.Approve(r.ctx, r.bob, core.ApproveRequest{DraftID: B, Rev: 1, Decision: core.DecisionApprove})
	must(t, err)
	if len(a.Files) != 2 || a.Files[0].Path != "/hum/a.go" || *a.Files[0].Blob != h(a5+"B\n") || a.Files[1].Path != "/hum/c.go" {
		t.Fatalf("stacked approval files %+v", a.Files)
	}
	// Approving the lower draft is a separate thing: B's status is B's.
	r.approve(r.carol, 2, core.DecisionApprove, "", "/hum/b.go")
	st, err := r.svc.ReviewStatus(r.ctx, r.bob, B)
	must(t, err)
	if len(st.Files) != 2 || st.Files[0].Path != "/hum/a.go" || st.Files[1].Path != "/hum/c.go" {
		t.Fatalf("stacked status lists only its own files %+v", st.Files)
	}
	for _, f := range st.Files {
		if !slices.Equal(who(f.ApprovedBy), []string{"user:bob"}) {
			t.Fatalf("stacked %s %+v", f.Path, f)
		}
	}

	// A moves a.go on; B follows (auto-merged; the test merger joins two
	// appends to the same base): a.go's content in B moves, c.go's does not.
	r.write(r.alice, A, 2, modify("/hum/a.go", h(a5), a5+"A\n"))
	fr, err := r.svc.Rebase(r.ctx, r.alice, core.RebaseRequest{DraftID: B, ExpectedRev: 1})
	must(t, err)
	if fr.Rev != 2 || len(fr.AutoMerged) != 1 {
		t.Fatalf("follow %+v", fr)
	}
	st, err = r.svc.ReviewStatus(r.ctx, r.bob, B)
	must(t, err)
	byPath := map[string]core.FileReview{}
	for _, f := range st.Files {
		byPath[f.Path] = f
	}
	if fa := byPath["/hum/a.go"]; *fa.Blob != h(a5+"A\nB\n") || len(fa.ApprovedBy) != 0 || !slices.Equal(who(fa.Stale), []string{"user:bob"}) {
		t.Fatalf("a.go after follow %+v", fa)
	}
	if fc := byPath["/hum/c.go"]; !slices.Equal(who(fc.ApprovedBy), []string{"user:bob"}) {
		t.Fatalf("c.go after follow %+v", fc)
	}
	// A's own decisions are untouched by B's.
	stA := r.status(r.bob)
	if fb := stA["/hum/b.go"]; !slices.Equal(who(fb.ApprovedBy), []string{"user:carol"}) {
		t.Fatalf("A's b.go %+v", fb)
	}
	if fa := stA["/hum/a.go"]; len(fa.ApprovedBy)+len(fa.Stale) != 0 {
		t.Fatalf("A's a.go got B's approval %+v", fa)
	}
}

// Pages over decisions the caller cannot read: they are skipped, never
// counted against the limit, and the cursor resumes after the last one
// returned. All decisions share one timestamp, so the cursor's tie-break on
// the id is what orders them.
func TestListApprovalsPagesSkipFiltered(t *testing.T) {
	r := newReviewEnv(t)
	r.clock.t = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	r.svc.clock = r.clock
	narrow := r.reviewKey(core.IssueKeyRequest{Principal: "user:gus", Paths: []string{"/hum/a.go"}, Ops: []core.Op{core.OpRead, core.OpAdmin}})
	// a, b, a, b, b: gus reads only the decisions on a.go.
	for _, p := range []string{"/hum/a.go", "/hum/b.go", "/hum/a.go", "/hum/b.go", "/hum/b.go"} {
		r.approve(r.bob, 1, core.DecisionApprove, "", p)
	}
	// The order the API promises: created_at desc, then id desc.
	var all []string
	rows, err := r.pool.Query(r.ctx, `SELECT approval_id, files ? '/hum/a.go' FROM approvals WHERE draft_id = $1 ORDER BY created_at DESC, approval_id DESC`, r.draft)
	must(t, err)
	var visible []string
	for rows.Next() {
		var id string
		var onA bool
		must(t, rows.Scan(&id, &onA))
		all = append(all, id)
		if onA {
			visible = append(visible, id)
		}
	}
	must(t, rows.Err())
	if len(all) != 5 || len(visible) != 2 {
		t.Fatalf("rows %v visible %v", all, visible)
	}

	walk := func(c core.Caller, limit int) [][]string {
		t.Helper()
		var pages [][]string
		cursor := ""
		for i := 0; ; i++ {
			if i > 10 {
				t.Fatal("cursor does not end")
			}
			p, err := r.svc.ListApprovals(r.ctx, c, core.ListApprovalsRequest{DraftID: r.draft, Page: core.Page{Limit: limit, Cursor: cursor}})
			must(t, err)
			var ids []string
			for _, a := range p.Approvals {
				ids = append(ids, a.ID)
			}
			pages = append(pages, ids)
			if p.NextCursor == "" {
				return pages
			}
			cursor = p.NextCursor
		}
	}
	eq := func(got [][]string, want ...[]string) bool {
		return slices.EqualFunc(got, want, func(a, b []string) bool { return slices.Equal(a, b) })
	}
	if got := walk(narrow, 1); !eq(got, visible[:1], visible[1:]) {
		t.Fatalf("gus limit 1: %v, want %v", got, visible)
	}
	// Two readable rows fill the page exactly; the unreadable rows after
	// them do not make an empty next page.
	if got := walk(narrow, 2); !eq(got, visible) {
		t.Fatalf("gus limit 2: %v, want %v", got, visible)
	}
	if got := walk(r.bob, 2); !eq(got, all[:2], all[2:4], all[4:]) {
		t.Fatalf("bob limit 2: %v, want %v", got, all)
	}
}
