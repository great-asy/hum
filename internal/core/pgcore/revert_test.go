package pgcore

import (
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// POST /revert (D54): a draft that takes back main@N, built as if opened at
// main@N with N's files written back to main@N-1 and synced to the head.

func del(path string, base core.Hash) core.Change {
	return core.Change{Path: path, Op: core.OpDelete, BaseBlob: &base}
}

func (e *env) revert(c core.Caller, req core.RevertRequest) core.Draft {
	e.t.Helper()
	d, err := e.svc.Revert(e.ctx, c, req)
	if err != nil {
		e.t.Fatalf("revert %s: %v", req.Version, err)
	}
	return d
}

func (e *env) mergeDraft(c core.Caller, d core.Draft) core.MergeResult {
	e.t.Helper()
	m, err := e.svc.Merge(e.ctx, c, core.MergeRequest{DraftID: d.ID, Rev: d.Rev})
	if err != nil {
		e.t.Fatalf("merge %s: %v", d.ID, err)
	}
	return m
}

// revertIdem reserves an idempotency placeholder for POST /revert the way
// the HTTP layer does; its Encode stores the draft id with 201.
func revertIdem(e *env, key string) *core.Idempotency {
	e.t.Helper()
	scope := sha256.Sum256([]byte("app:bot\nPOST\n/api/v1/revert\n" + key))
	_, err := e.pool.Exec(e.ctx, `INSERT INTO idempotency_keys (scope_hash, principal, method, route, idem_key, request_sha256, state, locked_until, created_at)
	  VALUES ($1, 'app:bot', 'POST', '/api/v1/revert', $2, $1, 1, now() + interval '1 minute', now())`, scope[:], key)
	must(e.t, err)
	return &core.Idempotency{Key: key, ScopeHash: scope[:], Encode: func(result any, err error) (int, []byte, error) {
		if err != nil {
			return apierr.HTTPStatus(coreCode(err)), []byte(`{"error":"` + string(coreCode(err)) + `"}`), nil
		}
		b, _ := json.Marshal(map[string]any{"draft_id": result.(core.Draft).ID})
		return 201, b, nil
	}}
}

type auditEntry struct {
	action, target, result, code string
	detail                       map[string]any
}

// revertAudit lists the changeset.revert rows, oldest first.
func revertAudit(e *env) []auditEntry {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT action, target, result::text, COALESCE(error_code, ''), COALESCE(detail::text, '{}') FROM audit_log WHERE action = 'changeset.revert' ORDER BY id`)
	must(e.t, err)
	defer rows.Close()
	var out []auditEntry
	for rows.Next() {
		var a auditEntry
		var det string
		must(e.t, rows.Scan(&a.action, &a.target, &a.result, &a.code, &det))
		must(e.t, json.Unmarshal([]byte(det), &a.detail))
		out = append(out, a)
	}
	must(e.t, rows.Err())
	return out
}

func changesetKindOf(e *env, seq int64) (int16, int64) {
	e.t.Helper()
	var kind int16
	var reverts *int64
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT kind, reverts_seq FROM changesets WHERE ref_id = 1 AND seq = $1`, seq).Scan(&kind, &reverts))
	if reverts == nil {
		return kind, 0
	}
	return kind, *reverts
}

// mergedEventKind is the kind in the changeset.merged event of seq.
func mergedEventKind(e *env, seq int64) string {
	e.t.Helper()
	var k string
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT payload->>'kind' FROM outbox WHERE type = 'changeset.merged' AND seq = $1`, seq).Scan(&k))
	return k
}

func fileOf(d core.Draft, p string) *core.DraftFile {
	for i := range d.Files {
		if d.Files[i].Path == p {
			return &d.Files[i]
		}
	}
	return nil
}

// A modify is taken back, the merge is a revert changeset, and reverting the
// revert restores the change.
func TestRevertModify(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "v1\n"))
	n := e.commit(a, modify("/kb/a.md", h("v1\n"), "v2\n")).Seq

	idem := revertIdem(e, "r1")
	d, err := e.svc.Revert(e.ctx, a, core.RevertRequest{Version: "main@" + strconv.FormatInt(n, 10), Ticket: "HUM-1", Idem: idem})
	must(t, err)
	if d.Reverts != n || d.State != core.DraftOpen || d.Rev != 1 || d.BaseSeq != n || d.BaseFrom != core.BaseExplicit ||
		d.Owner != a.Principal || d.Kind != core.DraftNormal || d.Title != `Revert "commit"` || d.Ticket != "HUM-1" ||
		!slices.Equal(d.Paths, []string{"/kb/a.md"}) || d.Conflicts != 0 || len(d.Files) != 1 {
		t.Fatalf("draft %+v", d)
	}
	f := d.Files[0]
	if f.Op != core.OpModify || *f.BaseBlob != h("v2\n") || *f.NewBlob != h("v1\n") || f.Rev != 1 {
		t.Fatalf("file %+v", f)
	}
	if got := string(e.read(a, "draft/"+d.ID, "/kb/a.md").Content); got != "v1\n" {
		t.Fatalf("draft content %q", got)
	}
	if got, _ := e.svc.GetDraft(e.ctx, a, d.ID); got.Reverts != n {
		t.Fatalf("GetDraft reverts %d", got.Reverts)
	}
	if st, status, body := idemRow(e, idem); st != 2 || status != 201 || body != `{"draft_id":"`+d.ID+`"}` {
		t.Fatalf("idem %d %d %s", st, status, body)
	}
	// D54: draft.created only; one changeset.revert row naming the draft.
	if got := eventsFor(e, d.ID); !slices.Equal(got, []string{"draft.created"}) {
		t.Fatalf("events %v", got)
	}
	au := revertAudit(e)
	if len(au) != 1 || au[0].target != "main@"+strconv.FormatInt(n, 10) || au[0].result != "1" || au[0].detail["draft"] != d.ID {
		t.Fatalf("audit %+v", au)
	}

	m := e.mergeDraft(a, d)
	if m.Unchanged || m.Seq != n+1 {
		t.Fatalf("merge %+v", m)
	}
	if got := string(e.read(a, "main", "/kb/a.md").Content); got != "v1\n" {
		t.Fatalf("main after revert %q", got)
	}
	if k, r := changesetKindOf(e, m.Seq); k != int16(core.ChangesetRevert) || r != n {
		t.Fatalf("changeset kind %d reverts %d", k, r)
	}
	cs, err := e.svc.Changeset(e.ctx, a, "main", m.Seq)
	must(t, err)
	// The changeset's ticket is the merging key's, as for every draft
	// (mergeInput.ticket); the draft's own ticket does not carry over.
	if cs.Kind != core.ChangesetRevert || cs.Reverts != n || cs.Message != `Revert "commit"` || cs.By.Ticket != "" {
		t.Fatalf("changeset %+v", cs)
	}
	if cs.Hash != changesetHash(cs.ParentHash, cs) {
		t.Fatalf("changeset hash does not verify")
	}
	if k := mergedEventKind(e, m.Seq); k != "revert" {
		t.Fatalf("changeset.merged kind %q", k)
	}
	if k, r := changesetKindOf(e, n); k != int16(core.ChangesetNormal) || r != 0 {
		t.Fatalf("ordinary changeset kind %d reverts %d", k, r)
	}

	// Reverting the revert undoes it.
	d2 := e.revert(a, core.RevertRequest{Version: "main@" + strconv.FormatInt(m.Seq, 10), Title: "again"})
	if d2.Reverts != m.Seq || d2.Title != "again" {
		t.Fatalf("revert of revert %+v", d2)
	}
	m2 := e.mergeDraft(a, d2)
	if got := string(e.read(a, "main", "/kb/a.md").Content); got != "v2\n" {
		t.Fatalf("main after reverting the revert %q", got)
	}
	if k, r := changesetKindOf(e, m2.Seq); k != int16(core.ChangesetRevert) || r != m.Seq {
		t.Fatalf("second revert kind %d reverts %d", k, r)
	}
}

// A file N added is deleted, one it deleted comes back.
func TestRevertAddAndDelete(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "a\n"), put("/kb/b.md", "b\n"))
	n := e.commit(a, put("/kb/c.md", "c\n"), del("/kb/b.md", h("b\n"))).Seq

	d := e.revert(a, core.RevertRequest{Version: "main@" + strconv.FormatInt(n, 10)})
	if len(d.Files) != 2 {
		t.Fatalf("files %+v", d.Files)
	}
	if f := fileOf(d, "/kb/b.md"); f == nil || f.Op != core.OpAdd || f.BaseBlob != nil || *f.NewBlob != h("b\n") || f.NewMode != core.ModeFile {
		t.Fatalf("b.md %+v", f)
	}
	if f := fileOf(d, "/kb/c.md"); f == nil || f.Op != core.OpDelete || *f.BaseBlob != h("c\n") || f.NewBlob != nil {
		t.Fatalf("c.md %+v", f)
	}
	m := e.mergeDraft(a, d)
	if got := string(e.read(a, "main", "/kb/b.md").Content); got != "b\n" {
		t.Fatalf("b.md on main %q", got)
	}
	if r := e.read(a, "main", "/kb/c.md"); r.Exists {
		t.Fatalf("c.md still on main: %+v", r)
	}
	cs, err := e.svc.Changeset(e.ctx, a, "main", m.Seq)
	must(t, err)
	if cs.Kind != core.ChangesetRevert || cs.Reverts != n || len(cs.Files) != 2 {
		t.Fatalf("changeset %+v", cs)
	}
}

// paths limits the revert to some of N's files; anything else in the request
// that does not name N's files is INVALID_ARGUMENT, a missing version
// NOT_FOUND.
func TestRevertSomePathsAndBadRequests(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/x.md", "x1\n"), put("/kb/y.md", "y1\n"), put("/kb/z.md", "z\n"))
	n := e.commit(a, modify("/kb/x.md", h("x1\n"), "x2\n"), modify("/kb/y.md", h("y1\n"), "y2\n")).Seq
	v := "main@" + strconv.FormatInt(n, 10)

	d := e.revert(a, core.RevertRequest{Version: v, Paths: []string{"/kb/y.md", "/kb/y.md"}})
	if len(d.Files) != 1 || d.Files[0].Path != "/kb/y.md" || !slices.Equal(d.Paths, []string{"/kb/y.md"}) {
		t.Fatalf("draft %+v", d)
	}
	e.mergeDraft(a, d)
	if got := string(e.read(a, "main", "/kb/x.md").Content); got != "x2\n" {
		t.Fatalf("x.md %q", got)
	}
	if got := string(e.read(a, "main", "/kb/y.md").Content); got != "y1\n" {
		t.Fatalf("y.md %q", got)
	}

	before := head(e)
	for _, c := range []struct {
		name string
		req  core.RevertRequest
		code apierr.Code
	}{
		{"main@0", core.RevertRequest{Version: "main@0"}, apierr.InvalidArgument},
		{"no version", core.RevertRequest{}, apierr.InvalidArgument},
		{"head name", core.RevertRequest{Version: "main"}, apierr.InvalidArgument},
		{"legacy line", core.RevertRequest{Version: "legacy/x@1"}, apierr.InvalidArgument},
		{"draft", core.RevertRequest{Version: "draft/" + d.ID}, apierr.InvalidArgument},
		{"leading zero", core.RevertRequest{Version: "main@01"}, apierr.InvalidArgument},
		{"path N did not change", core.RevertRequest{Version: v, Paths: []string{"/kb/z.md"}}, apierr.InvalidArgument},
		{"bad path", core.RevertRequest{Version: v, Paths: []string{"kb/x.md"}}, apierr.InvalidPath},
		{"title with a line break", core.RevertRequest{Version: v, Title: "a\nb"}, apierr.InvalidArgument},
		{"past the head", core.RevertRequest{Version: "main@999"}, apierr.NotFound},
	} {
		_, err := e.svc.Revert(e.ctx, a, c.req)
		if coreCode(err) != c.code {
			t.Errorf("%s: %v, want %s", c.name, err, c.code)
		}
	}
	if head(e) != before {
		t.Fatalf("a refused revert moved main")
	}
	var drafts int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM drafts WHERE reverts_seq IS NOT NULL`).Scan(&drafts))
	if drafts != 1 {
		t.Fatalf("%d revert drafts, want 1", drafts)
	}
}

// When the head moved past N the draft is synced: later changes to other
// lines or files merge in (rev 2, base = head); later changes to the same
// lines leave the draft conflicted, still a success.
func TestRevertSyncsAndConflicts(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "1\n"), put("/kb/b.md", "b1\n"), put("/kb/c.md", "c1\n"))
	n := e.commit(a, modify("/kb/a.md", h("1\n"), "1\n2\n"), modify("/kb/b.md", h("b1\n"), "b2\n")).Seq
	// later: a.md rewritten (same lines as N), c.md changed (not N's file)
	h2 := e.commit(a, modify("/kb/a.md", h("1\n2\n"), "X\n"), modify("/kb/c.md", h("c1\n"), "c2\n")).Seq

	d := e.revert(a, core.RevertRequest{Version: "main@" + strconv.FormatInt(n, 10)})
	if d.State != core.DraftConflicted || d.Conflicts != 1 || d.Rev != 2 || d.BaseSeq != h2 || d.Reverts != n {
		t.Fatalf("draft %+v", d)
	}
	cd, err := e.svc.Conflicts(e.ctx, a, d.ID)
	must(t, err)
	if len(cd.Conflicts) != 1 || cd.Conflicts[0].Path != "/kb/a.md" || cd.Against != "main@"+strconv.FormatInt(h2, 10) || cd.Rev != 2 ||
		len(cd.Conflicts[0].TargetChanges) != 1 || cd.Conflicts[0].TargetChanges[0].Seq != h2 {
		t.Fatalf("conflicts %+v", cd)
	}
	if f := fileOf(d, "/kb/b.md"); f == nil || *f.BaseBlob != h("b2\n") || *f.NewBlob != h("b1\n") || f.Rev != 2 {
		t.Fatalf("b.md %+v", f)
	}
	if got := eventsFor(e, d.ID); !slices.Equal(got, []string{"draft.created", "draft.conflict"}) {
		t.Fatalf("events %v", got)
	}
	if _, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.ID, Rev: d.Rev}); coreCode(err) != apierr.ConflictUnresolved {
		t.Fatalf("merge with a conflict: %v", err)
	}
	// Resolved as usual, then merged as a revert.
	r, err := e.svc.Resolve(e.ctx, a, core.ResolveRequest{DraftID: d.ID, ExpectedRev: d.Rev, Resolutions: []core.Resolution{{Path: "/kb/a.md", Take: core.TakeTarget}}})
	must(t, err)
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.ID, Rev: r.Rev})
	must(t, err)
	if k, rv := changesetKindOf(e, m.Seq); k != int16(core.ChangesetRevert) || rv != n {
		t.Fatalf("changeset kind %d reverts %d", k, rv)
	}
	if got := string(e.read(a, "main", "/kb/b.md").Content); got != "b1\n" {
		t.Fatalf("b.md %q", got)
	}
	if got := string(e.read(a, "main", "/kb/a.md").Content); got != "X\n" {
		t.Fatalf("a.md %q", got)
	}

	// A later change elsewhere only: open, rev 2 on the head, clean.
	n2 := e.commit(a, put("/kb/d.md", "d\n")).Seq
	h3 := e.commit(a, modify("/kb/c.md", h("c2\n"), "c3\n")).Seq
	d2 := e.revert(a, core.RevertRequest{Version: "main@" + strconv.FormatInt(n2, 10)})
	if d2.State != core.DraftOpen || d2.Rev != 2 || d2.BaseSeq != h3 || len(d2.Files) != 1 || d2.Files[0].Op != core.OpDelete {
		t.Fatalf("clean sync %+v", d2)
	}
	if got := eventsFor(e, d2.ID); !slices.Equal(got, []string{"draft.created"}) {
		t.Fatalf("events %v", got)
	}

	// The head already holds N-1's content: nothing left to take back.
	n3 := e.commit(a, modify("/kb/c.md", h("c3\n"), "c4\n")).Seq
	e.commit(a, modify("/kb/c.md", h("c4\n"), "c3\n"))
	d3 := e.revert(a, core.RevertRequest{Version: "main@" + strconv.FormatInt(n3, 10)})
	if d3.State != core.DraftOpen || len(d3.Files) != 0 {
		t.Fatalf("already undone %+v", d3)
	}
	if m := e.mergeDraft(a, d3); !m.Unchanged {
		t.Fatalf("merge of an empty revert %+v", m)
	}
}

// Retention pruned the version N-1 of a file N changed: 410 VERSION_PRUNED,
// as is content the reclaim job removed.
func TestRevertPruned(t *testing.T) {
	f := newPruneFixture(t) // [seq[2], seq[4]) pruned
	e := f.e
	_, err := e.svc.Revert(e.ctx, f.a, core.RevertRequest{Version: f.v(3)})
	ce := wantCode(t, err, apierr.VersionPruned)
	if det, ok := ce.Details.(*core.VersionPrunedDetails); !ok || det.Path != prunePath {
		t.Fatalf("details %+v", ce.Details)
	}
	// N-1 kept (seq[4]): fine.
	d := e.revert(f.a, core.RevertRequest{Version: f.v(5)})
	if len(d.Files) != 1 || *d.Files[0].NewBlob != h(content(4)) {
		t.Fatalf("draft %+v", d)
	}

	// Reclaimed content of an earlier version.
	e2 := newEnv(t)
	e2.repo("kb")
	a := e2.agent("/kb/")
	e2.commit(a, put("/kb/x.md", "old\n"))
	n := e2.commit(a, modify("/kb/x.md", h("old\n"), "new\n")).Seq
	gone := h("old\n")
	_, err = e2.pool.Exec(e2.ctx, `UPDATE blobs SET reclaim_after = now(), reclaimed_at = now() WHERE sha256 = $1`, gone[:])
	must(t, err)
	_, err = e2.svc.Revert(e2.ctx, a, core.RevertRequest{Version: "main@" + strconv.FormatInt(n, 10)})
	wantCode(t, err, apierr.VersionPruned)
}

// The content at N-1 was purged: 410 PURGED.
func TestRevertPurged(t *testing.T) {
	e, a := purgeEnv(t) // main@1 holds fakeSecret, main@2 replaces it
	e.purge(e.admin, h(fakeSecret))
	_, err := e.svc.Revert(e.ctx, a, core.RevertRequest{Version: "main@2"})
	ce := wantCode(t, err, apierr.Purged)
	if det, ok := ce.Details.(*core.PurgedDetails); !ok || det.Path != "/kb/conf.txt" {
		t.Fatalf("details %+v", ce.Details)
	}
	// The other way round is fine: undoing main@1 deletes the file.
	d := e.revert(a, core.RevertRequest{Version: "main@1", Paths: []string{"/kb/other.txt"}})
	if len(d.Files) != 1 || d.Files[0].Op != core.OpDelete {
		t.Fatalf("draft %+v", d)
	}
}

// Write on every reverted path; a key that can read none of N is told the
// version is not there; refusals leave a denied changeset.revert row.
func TestRevertPermissions(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	root := e.agent("/kb/")
	e.commit(root, put("/kb/a/x.md", "x1\n"), put("/kb/b/y.md", "y1\n"))
	n := e.commit(root, modify("/kb/a/x.md", h("x1\n"), "x2\n"), modify("/kb/b/y.md", h("y1\n"), "y2\n")).Seq
	v := "main@" + strconv.FormatInt(n, 10)

	onlyA := e.writer("/kb/a/")
	// Every file of N, one outside the key: 403, and the error does not
	// name the file the key cannot read (D54).
	_, err := e.svc.Revert(e.ctx, onlyA, core.RevertRequest{Version: v})
	wantRevertForbidden(t, err, "/kb/b/", nil)
	// Naming it: 403 as well, still without the path.
	_, err = e.svc.Revert(e.ctx, onlyA, core.RevertRequest{Version: v, Paths: []string{"/kb/b/y.md"}})
	wantRevertForbidden(t, err, "/kb/b/", nil)
	// Its own file only: fine, and the draft is the caller's.
	d := e.revert(onlyA, core.RevertRequest{Version: v, Paths: []string{"/kb/a/x.md"}})
	if d.Owner != onlyA.Principal || len(d.Files) != 1 {
		t.Fatalf("draft %+v", d)
	}
	if _, err := e.svc.GetDraft(e.ctx, onlyA, d.ID); err != nil {
		t.Fatalf("owner cannot see the revert draft: %v", err)
	}

	// Nothing of N readable: like a missing version.
	other := e.writer("/other/")
	_, err = e.svc.Revert(e.ctx, other, core.RevertRequest{Version: v})
	wantCode(t, err, apierr.NotFound)

	// Read only: no write op.
	reader, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	_, err = e.svc.Revert(e.ctx, reader, core.RevertRequest{Version: v})
	wantCode(t, err, apierr.OpForbidden)

	var denied []string
	for _, a := range revertAudit(e) {
		if a.result != "1" {
			denied = append(denied, a.code+" "+a.target)
		}
	}
	want := []string{"PATH_FORBIDDEN " + v, "PATH_FORBIDDEN " + v, "OP_FORBIDDEN " + v}
	if !slices.Equal(denied, want) {
		t.Fatalf("denied audit %v, want %v", denied, want)
	}
	for _, a := range revertAudit(e) {
		if _, ok := a.detail["path"]; ok {
			t.Fatalf("audit row names a path: %+v", a)
		}
	}
}

// wantRevertForbidden checks POST /revert's 403 for a file the key cannot
// read: PATH_FORBIDDEN, need read, no path in the details and nothing under
// hidden in the message (D54: the error never names such a path); level !=
// nil also checks need_level and path_level, nil that they are absent.
func wantRevertForbidden(t *testing.T, err error, hidden string, level *core.Level) {
	t.Helper()
	ce := wantCode(t, err, apierr.PathForbidden)
	d, ok := ce.Details.(*core.PathForbiddenDetails)
	if !ok {
		t.Fatalf("details %T, want *PathForbiddenDetails", ce.Details)
	}
	if d.Path != "" || d.Need != core.OpRead {
		t.Fatalf("details path %q need %q, want no path and need read", d.Path, d.Need)
	}
	if strings.Contains(ce.Message, hidden) {
		t.Fatalf("message %q names %s", ce.Message, hidden)
	}
	switch {
	case level == nil && (d.NeedLevel != nil || d.PathLevel != nil):
		t.Fatalf("details carry levels %v/%v, want none", d.NeedLevel, d.PathLevel)
	case level != nil && (d.NeedLevel == nil || d.PathLevel == nil || *d.NeedLevel != *level || *d.PathLevel != *level):
		t.Fatalf("details levels %v/%v, want %d", d.NeedLevel, d.PathLevel, *level)
	}
}

// Reads decide what N is to the key (D54): a file an agent condition or a
// level without conceal keeps from the key is a 403 that does not name it;
// a file on a concealed level is one N did not change.
func TestRevertReadPolicy(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.commit(e.admin, put("/kb/pub/a.md", "a1\n"), put("/kb/int/b.md", "b1\n"), put("/kb/agent/x.md", "x1\n"), put("/kb/secret/s.md", "s1\n"))
	nAgent := e.commit(e.admin, modify("/kb/pub/a.md", h("a1\n"), "a2\n"), modify("/kb/agent/x.md", h("x1\n"), "x2\n")).Seq
	nLevel := e.commit(e.admin, modify("/kb/pub/a.md", h("a2\n"), "a3\n"), modify("/kb/int/b.md", h("b1\n"), "b2\n")).Seq
	nSecret := e.commit(e.admin, modify("/kb/pub/a.md", h("a3\n"), "a4\n"), modify("/kb/secret/s.md", h("s1\n"), "s2\n")).Seq
	e.setPolicy("kb", nSecret, true, lv(0),
		core.PolicyRule{Prefix: "/kb/int/", Level: lv(1)},
		core.PolicyRule{Prefix: "/kb/secret/", Level: lv(2)},
		core.PolicyRule{Prefix: "/kb/agent/", AgentRead: core.AgentDeny},
	)
	rw := []core.Op{core.OpRead, core.OpWrite}
	ver := func(n int64) string { return "main@" + strconv.FormatInt(n, 10) }

	// Agent condition: a session key on /kb/ cannot read /kb/agent/.
	sess := e.leveled(2, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_rv", ExpiresIn: time.Hour,
		Paths: []string{"/kb/"}, Ops: rw})
	_, err := e.svc.Revert(e.ctx, sess, core.RevertRequest{Version: ver(nAgent)})
	wantRevertForbidden(t, err, "/kb/agent/", nil)
	_, err = e.svc.Revert(e.ctx, sess, core.RevertRequest{Version: ver(nAgent), Paths: []string{"/kb/agent/x.md"}})
	wantRevertForbidden(t, err, "/kb/agent/", nil)
	if d := e.revert(sess, core.RevertRequest{Version: ver(nAgent), Paths: []string{"/kb/pub/a.md"}}); len(d.Files) != 1 || d.Files[0].Path != "/kb/pub/a.md" {
		t.Fatalf("session revert of its own file: %+v", d)
	}

	// Level without conceal: a max_level 0 key cannot read /kb/int/ (1);
	// the details say which level it would need, not where.
	w0 := e.leveled(0, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: rw})
	_, err = e.svc.Revert(e.ctx, w0, core.RevertRequest{Version: ver(nLevel)})
	wantRevertForbidden(t, err, "/kb/int/", lv(1))

	// Concealed level: /kb/secret/ (2) is not part of N for a max_level 1
	// key. Reverting all of N takes back the rest; naming the file is a
	// path N did not change.
	w1 := e.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: rw})
	d := e.revert(w1, core.RevertRequest{Version: ver(nSecret)})
	if len(d.Files) != 1 || d.Files[0].Path != "/kb/pub/a.md" {
		t.Fatalf("revert past a concealed file: files %+v", d.Files)
	}
	_, err = e.svc.Revert(e.ctx, w1, core.RevertRequest{Version: ver(nSecret), Paths: []string{"/kb/secret/s.md"}})
	wantCode(t, err, apierr.InvalidArgument)

	for _, a := range revertAudit(e) {
		if _, ok := a.detail["path"]; ok {
			t.Fatalf("audit row names a path: %+v", a)
		}
	}
}
