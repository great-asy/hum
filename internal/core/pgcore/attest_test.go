package pgcore

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// attester is a key with read and attest on paths, of the given kind. The
// bootstrap key holds no attest (v01Ops), so no child can be issued with
// it; the op is added to the authenticated caller, which is all core reads.
func (e *env) attester(kind core.KeyKind, paths ...string) core.Caller {
	e.t.Helper()
	c, _ := e.key(core.IssueKeyRequest{Paths: paths, Ops: []core.Op{core.OpRead}})
	c.Ops = append(c.Ops, core.OpAttest)
	c.Kind = kind
	return c
}

func (e *env) greenLease() {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, `INSERT INTO leases (name, holder, until) VALUES ($1, 'test', now() + interval '1 hour')`, GreenLeaseName)
	must(e.t, err)
}

func (e *env) advanceGreen() core.GreenReport {
	e.t.Helper()
	r, err := e.svc.AdvanceGreen(e.ctx, core.GreenRun{Holder: "test", Now: time.Now(), LeaseTTL: time.Minute})
	must(e.t, err)
	return r
}

func (e *env) attestMain(c core.Caller, seq int64, check string, st core.AttestStatus, watch ...string) core.Attestation {
	e.t.Helper()
	a, err := e.svc.AttestVersion(e.ctx, c, core.AttestVersionRequest{Version: "main@" + itoa64(seq), Check: check, Status: st, Watch: watch})
	if err != nil {
		e.t.Fatalf("attest main@%d %s: %v", seq, check, err)
	}
	return a
}

func itoa64(n int64) string { b, _ := json.Marshal(n); return string(b) }

func wantField(t *testing.T, err error, field string) {
	t.Helper()
	ce := wantCode(t, err, apierr.InvalidArgument)
	m, ok := ce.Details.(map[string]any)
	if !ok || m["field"] != field {
		t.Fatalf("details %#v, want field %s", ce.Details, field)
	}
}

func (e *env) attestationCount() int {
	return e.count(`SELECT count(*) FROM attestations`)
}

func TestAttestDraft(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.repo("other")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/docs/a.md", "a1\n"), put("/kb/src/x.go", "x1\n"))
	d := e.open(a, "draft", "/kb/docs/")
	w1 := e.write(a, d.Draft.ID, 0, put("/kb/docs/b.md", "b1\n"))
	ci := e.attester(core.KeyService, "/kb/")

	// Success, with a view_hash over the revision's content under watch:
	// a.md from the base, b.md from the overlay; src/ is outside watch.
	vh := core.ViewHashOf([]core.ViewFile{{Path: "/kb/docs/a.md", Blob: h("a1\n")}, {Path: "/kb/docs/b.md", Blob: h("b1\n")}})
	got, err := e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w1.Rev, Check: "ci:unit",
		Status: core.AttestPass, Watch: []string{"/kb/docs/"}, ViewHash: &vh, URL: "https://ci.example/1", Summary: "ok"})
	must(t, err)
	if got.Subject != core.AttestDraftRev || got.Repo != "kb" || got.DraftRev != w1.Rev || got.BaseSeq != 1 || got.SelfReported ||
		!got.Current || got.Ref != "main" || got.ViewHash == nil || *got.ViewHash != vh || got.Reporter != ci.Principal || got.KeyID != ci.KeyID {
		t.Fatalf("attestation %+v", got)
	}
	if ev := eventsFor(e, d.Draft.ID); ev[len(ev)-1] != string(core.EventAttestationAdded) {
		t.Fatalf("events %v", ev)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'attestation.add'`); n != 1 {
		t.Fatalf("%d audit rows", n)
	}

	// A session key's report is self-reported.
	sess := e.attester(core.KeySession, "/kb/docs/")
	got, err = e.svc.AttestDraft(e.ctx, sess, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w1.Rev, Check: "local:test",
		Status: core.AttestFail, Watch: []string{"/kb/docs/a.md"}})
	must(t, err)
	if !got.SelfReported {
		t.Fatalf("session key evidence not self-reported: %+v", got)
	}

	before := e.attestationCount()
	// view_hash that does not match: INVALID_ARGUMENT {field: view_hash}, nothing stored.
	bad := h("nope")
	_, err = e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w1.Rev, Check: "ci:unit",
		Status: core.AttestPass, Watch: []string{"/kb/docs/"}, ViewHash: &bad})
	wantField(t, err, "view_hash")
	// Watch outside the key's paths.
	narrow := e.attester(core.KeyService, "/kb/docs/")
	_, err = e.svc.AttestDraft(e.ctx, narrow, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w1.Rev, Check: "ci:unit",
		Status: core.AttestPass, Watch: []string{"/kb/src/"}})
	wantCode(t, err, apierr.PathForbidden)
	// No attest op.
	_, err = e.svc.AttestDraft(e.ctx, a, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w1.Rev, Check: "ci:unit",
		Status: core.AttestPass, Watch: []string{"/kb/docs/"}})
	wantCode(t, err, apierr.OpForbidden)
	// Watch spanning two repos.
	wide := e.attester(core.KeyService, "/")
	_, err = e.svc.AttestDraft(e.ctx, wide, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w1.Rev, Check: "ci:unit",
		Status: core.AttestPass, Watch: []string{"/kb/docs/", "/other/"}})
	wantField(t, err, "watch")
	// Bad arguments.
	for _, req := range []core.AttestDraftRequest{
		{DraftID: d.Draft.ID, Rev: 0, Check: "c", Status: core.AttestPass, Watch: []string{"/kb/"}},
		{DraftID: d.Draft.ID, Rev: 1, Check: "", Status: core.AttestPass, Watch: []string{"/kb/"}},
		{DraftID: d.Draft.ID, Rev: 1, Check: "c", Status: 9, Watch: []string{"/kb/"}},
		{DraftID: d.Draft.ID, Rev: 1, Check: "c", Status: core.AttestPass},
		{DraftID: d.Draft.ID, Rev: 1, Check: "c", Status: core.AttestPass, Watch: []string{"/kb/"}, URL: "not a url"},
	} {
		_, err = e.svc.AttestDraft(e.ctx, ci, req)
		wantCode(t, err, apierr.InvalidArgument)
	}
	_, err = e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: 1, Check: "c", Status: core.AttestPass, Watch: []string{"kb/x"}})
	wantCode(t, err, apierr.InvalidPath)
	// A revision the draft does not have; a draft that does not exist.
	_, err = e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w1.Rev + 1, Check: "c", Status: core.AttestPass, Watch: []string{"/kb/"}})
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: "d_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", Rev: 1, Check: "c", Status: core.AttestPass, Watch: []string{"/kb/"}})
	wantCode(t, err, apierr.NotFound)
	if n := e.attestationCount(); n != before {
		t.Fatalf("refused reports stored rows: %d -> %d", before, n)
	}

	// A newer revision: evidence on the old one stays, with current false;
	// a late report on the old revision is stored with current false.
	w2 := e.write(a, d.Draft.ID, w1.Rev, put("/kb/docs/c.md", "c1\n"))
	late, err := e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w1.Rev, Check: "ci:lint", Status: core.AttestPass, Watch: []string{"/kb/docs/"}})
	must(t, err)
	if late.Current || late.DraftRev != w1.Rev {
		t.Fatalf("late report %+v", late)
	}
	// The old revision's view_hash still verifies against that revision.
	_, err = e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w1.Rev, Check: "ci:unit", Status: core.AttestPass, Watch: []string{"/kb/docs/"}, ViewHash: &vh})
	must(t, err)
	cur, err := e.svc.DraftAttestations(e.ctx, a, core.DraftAttestationsRequest{DraftID: d.Draft.ID})
	must(t, err)
	if len(cur) != 0 {
		t.Fatalf("current revision %d has %d rows", w2.Rev, len(cur))
	}
	old, err := e.svc.DraftAttestations(e.ctx, a, core.DraftAttestationsRequest{DraftID: d.Draft.ID, Rev: w1.Rev})
	must(t, err)
	if len(old) != 4 || slices.ContainsFunc(old, func(x core.Attestation) bool { return x.Current }) {
		t.Fatalf("old revision rows %+v", old)
	}
	if old[0].Check != "ci:unit" || old[1].Check != "ci:lint" {
		t.Fatalf("not newest first: %s, %s", old[0].Check, old[1].Check)
	}
	n3, err := e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w2.Rev, Check: "ci:unit", Status: core.AttestPass, Watch: []string{"/kb/docs/"}})
	must(t, err)
	if !n3.Current {
		t.Fatalf("report on the current revision %+v", n3)
	}
	all, err := e.svc.DraftAttestations(e.ctx, a, core.DraftAttestationsRequest{DraftID: d.Draft.ID, All: true})
	must(t, err)
	if len(all) != 5 || !all[0].Current || all[1].Current {
		t.Fatalf("all %+v", all)
	}
	// Reading: a key that cannot see the draft; a revision that does not exist.
	stranger, _ := e.key(core.IssueKeyRequest{Paths: []string{"/other/"}, Ops: []core.Op{core.OpRead}})
	_, err = e.svc.DraftAttestations(e.ctx, stranger, core.DraftAttestationsRequest{DraftID: d.Draft.ID})
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.DraftAttestations(e.ctx, a, core.DraftAttestationsRequest{DraftID: d.Draft.ID, Rev: w2.Rev + 1})
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.DraftAttestations(e.ctx, a, core.DraftAttestationsRequest{DraftID: d.Draft.ID, Rev: -1})
	wantCode(t, err, apierr.InvalidArgument)

	// A closed draft takes no evidence, and its evidence no longer counts.
	_, err = e.svc.Abandon(e.ctx, a, d.Draft.ID, nil)
	must(t, err)
	_, err = e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w2.Rev, Check: "c", Status: core.AttestPass, Watch: []string{"/kb/"}})
	wantCode(t, err, apierr.DraftClosed)
	cur, err = e.svc.DraftAttestations(e.ctx, a, core.DraftAttestationsRequest{DraftID: d.Draft.ID})
	must(t, err)
	if len(cur) != 1 || cur[0].Current {
		t.Fatalf("closed draft rows %+v", cur)
	}
}

func TestAttestDraftIdempotency(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	d := e.open(a, "draft", "/kb/")
	w := e.write(a, d.Draft.ID, 0, put("/kb/a.md", "a\n"))
	ci := e.attester(core.KeyService, "/kb/")
	idem := commitIdem(e, "attest-1")
	idem.Encode = func(result any, err error) (int, []byte, error) {
		if err != nil {
			return apierr.HTTPStatus(coreCode(err)), []byte(`{}`), nil
		}
		b, _ := json.Marshal(map[string]string{"id": result.(core.Attestation).ID})
		return 201, b, nil
	}
	got, err := e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: d.Draft.ID, Rev: w.Rev, Check: "ci:unit", Status: core.AttestPass, Watch: []string{"/kb/"}, Idem: idem})
	must(t, err)
	state, status, body := idemRow(e, idem)
	if state != 2 || status != 201 || body != `{"id":"`+got.ID+`"}` {
		t.Fatalf("idempotency row %d %d %s", state, status, body)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'attestation.add' AND idem_key = 'attest-1'`); n != 1 {
		t.Fatalf("%d audit rows with the key", n)
	}
}

func TestAttestVersion(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/docs/a.md", "a1\n"), put("/kb/src/x.go", "x1\n"))
	m2 := e.commit(a, put("/kb/docs/b.md", "b1\n"))
	ci := e.attester(core.KeyService, "/kb/")

	vh := core.ViewHashOf([]core.ViewFile{{Path: "/kb/docs/a.md", Blob: h("a1\n")}, {Path: "/kb/docs/b.md", Blob: h("b1\n")}})
	got, err := e.svc.AttestVersion(e.ctx, ci, core.AttestVersionRequest{Version: "main@2", Check: "ci:unit", Status: core.AttestPass,
		Watch: []string{"/kb/docs/"}, ViewHash: &vh})
	must(t, err)
	if got.Subject != core.AttestRefSeq || got.BaseSeq != m2.Seq || got.DraftID != "" || !got.Current || got.Repo != "kb" || got.SelfReported {
		t.Fatalf("attestation %+v", got)
	}
	// main@1 has no b.md: the same hash does not match there.
	_, err = e.svc.AttestVersion(e.ctx, ci, core.AttestVersionRequest{Version: "main@1", Check: "ci:unit", Status: core.AttestPass,
		Watch: []string{"/kb/docs/"}, ViewHash: &vh})
	wantField(t, err, "view_hash")
	// A single-file watch hashes that file only.
	one := core.ViewHashOf([]core.ViewFile{{Path: "/kb/src/x.go", Blob: h("x1\n")}})
	_, err = e.svc.AttestVersion(e.ctx, ci, core.AttestVersionRequest{Version: "main@1", Check: "ci:build", Status: core.AttestFail,
		Watch: []string{"/kb/src/x.go"}, ViewHash: &one})
	must(t, err)

	_, err = e.svc.AttestVersion(e.ctx, ci, core.AttestVersionRequest{Version: "main@3", Check: "c", Status: core.AttestPass, Watch: []string{"/kb/"}})
	wantCode(t, err, apierr.NotFound)
	for _, v := range []string{"main", "main-green", "draft/d_x", "legacy/kb@1", "main@x"} {
		_, err = e.svc.AttestVersion(e.ctx, ci, core.AttestVersionRequest{Version: v, Check: "c", Status: core.AttestPass, Watch: []string{"/kb/"}})
		wantField(t, err, "version")
	}
	narrow := e.attester(core.KeyService, "/kb/docs/")
	_, err = e.svc.AttestVersion(e.ctx, narrow, core.AttestVersionRequest{Version: "main@1", Check: "c", Status: core.AttestPass, Watch: []string{"/kb/"}})
	wantCode(t, err, apierr.PathForbidden)
	_, err = e.svc.AttestVersion(e.ctx, a, core.AttestVersionRequest{Version: "main@1", Check: "c", Status: core.AttestPass, Watch: []string{"/kb/"}})
	wantCode(t, err, apierr.OpForbidden)

	// Listing: newest first, filtered by check and by what the key reads.
	ci2 := e.attester(core.KeyService, "/kb/")
	e.attestMain(ci2, 2, "ci:build", core.AttestPass, "/kb/src/")
	list, err := e.svc.VersionAttestations(e.ctx, a, core.VersionAttestationsRequest{Version: "main@2"})
	must(t, err)
	if len(list) != 2 || list[0].Check != "ci:build" || list[1].Check != "ci:unit" || !list[0].Current {
		t.Fatalf("list %+v", list)
	}
	list, err = e.svc.VersionAttestations(e.ctx, a, core.VersionAttestationsRequest{Version: "main@2", Check: "ci:unit"})
	must(t, err)
	if len(list) != 1 || list[0].Check != "ci:unit" {
		t.Fatalf("by check %+v", list)
	}
	docs, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead}})
	list, err = e.svc.VersionAttestations(e.ctx, docs, core.VersionAttestationsRequest{Version: "main@2"})
	must(t, err)
	if len(list) != 1 || list[0].Check != "ci:unit" {
		t.Fatalf("rows whose watch the key cannot read were listed: %+v", list)
	}
	_, err = e.svc.VersionAttestations(e.ctx, a, core.VersionAttestationsRequest{Version: "main@9"})
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.VersionAttestations(e.ctx, a, core.VersionAttestationsRequest{Version: "main"})
	wantCode(t, err, apierr.InvalidArgument)
	noRead, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpIssue}})
	_, err = e.svc.VersionAttestations(e.ctx, noRead, core.VersionAttestationsRequest{Version: "main@2"})
	wantCode(t, err, apierr.OpForbidden)
}

func TestGreenLine(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.repo("wiki")
	a := e.agent("/")
	ci := e.attester(core.KeyService, "/")
	e.greenLease()
	// main@1: the config. kb needs ci:unit on src/ and ci:docs on the whole repo.
	e.commit(a, put("/kb/.hum/review.yaml", "green_checks:\n  - name: ci:unit\n    watch: [src/]\n  - ci:docs\n"),
		put("/wiki/.hum/review.yaml", "green_checks: [ci:wiki]\n"))
	e.commit(a, put("/kb/src/a.go", "a1\n"))  // 2
	e.commit(a, put("/kb/docs/r.md", "r1\n")) // 3
	e.commit(a, put("/wiki/page.md", "p1\n")) // 4

	// Nothing reported: no green line, every check blocking.
	rep := e.advanceGreen()
	if len(rep.Repos) != 2 || rep.Repos[0].Repo != "kb" || rep.Repos[0].Moved || len(rep.Repos[0].Blocking) != 2 {
		t.Fatalf("report %+v", rep)
	}
	ps, err := e.svc.ListPointers(e.ctx, a, "")
	must(t, err)
	if len(ps) != 0 {
		t.Fatalf("pointers before any move %+v", ps)
	}

	// ci:unit passes on main@2 and stays valid while src/ is untouched;
	// ci:docs passes on main@3. A self-reported pass on main@4 counts for nothing.
	unit := e.attestMain(ci, 2, "ci:unit", core.AttestPass, "/kb/src/")
	docs := e.attestMain(ci, 3, "ci:docs", core.AttestPass, "/kb/")
	self := e.attester(core.KeySession, "/")
	e.attestMain(self, 4, "ci:docs", core.AttestPass, "/kb/")
	e.attestMain(ci, 4, "ci:wiki", core.AttestFail, "/wiki/")
	rep = e.advanceGreen()
	kb := rep.Repos[0]
	// main@4 only touched wiki, so both passes still hold there.
	if !kb.Moved || kb.From != 0 || kb.To != 4 {
		t.Fatalf("kb %+v", kb)
	}
	if rep.Repos[1].Moved {
		t.Fatalf("wiki moved on a fail: %+v", rep.Repos[1])
	}
	ps, err = e.svc.ListPointers(e.ctx, a, "")
	must(t, err)
	if len(ps) != 1 || ps[0].Repo != "kb" || ps[0].Name != core.PointerMainGreen || ps[0].Kind != core.PointerGreen || ps[0].Seq != 4 ||
		ps[0].Ref != "main" || ps[0].MovedBy != "app:humd" || !slices.Equal(ps[0].Attestations, []string{unit.ID, docs.ID}) {
		t.Fatalf("pointers %+v", ps)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE type = 'ref.green_advanced'`); n != 1 {
		t.Fatalf("%d ref.green_advanced events", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'pointer.move' AND principal = 'app:humd'`); n != 1 {
		t.Fatalf("%d pointer.move audit rows", n)
	}
	// Running again changes nothing.
	if rep = e.advanceGreen(); rep.Repos[0].Moved || rep.Repos[0].To != 4 {
		t.Fatalf("second run %+v", rep.Repos[0])
	}

	// main@5 touches src/: ci:unit's pass on main@2 ends at main@4. ci:docs
	// passes on 5 but ci:unit has nothing valid beyond 4: green stays at 4...
	e.commit(a, put("/kb/src/b.go", "b1\n")) // 5
	e.attestMain(ci, 5, "ci:docs", core.AttestPass, "/kb/")
	if rep = e.advanceGreen(); rep.Repos[0].Moved {
		t.Fatalf("moved past a changeset under src/: %+v", rep.Repos[0])
	}
	// ...until ci:unit passes on 5. Then a fail of ci:docs on main@6 keeps
	// green from reaching 6 although docs did not change.
	e.attestMain(ci, 5, "ci:unit", core.AttestPass, "/kb/src/")
	e.commit(a, put("/wiki/other.md", "o\n")) // 6, outside kb
	e.attestMain(ci, 6, "ci:docs", core.AttestFail, "/kb/")
	rep = e.advanceGreen()
	if !rep.Repos[0].Moved || rep.Repos[0].From != 4 || rep.Repos[0].To != 5 {
		t.Fatalf("kb after fail on 6 %+v", rep.Repos[0])
	}
	// The same check passing again on 6 (newest result decides) moves it on.
	e.attestMain(ci, 6, "ci:docs", core.AttestPass, "/kb/")
	e.attestMain(ci, 6, "ci:docs", core.AttestError, "/kb/") // error neither extends nor ends
	rep = e.advanceGreen()
	if !rep.Repos[0].Moved || rep.Repos[0].To != 6 {
		t.Fatalf("kb after pass on 6 %+v", rep.Repos[0])
	}
	// wiki: a pass on 4 after its fail moves wiki's own line, to the head.
	e.attestMain(ci, 4, "ci:wiki", core.AttestPass, "/wiki/")
	rep = e.advanceGreen()
	if !rep.Repos[1].Moved || rep.Repos[1].To != 5 {
		// main@6 touched /wiki/other.md, inside ci:wiki's watch (the whole repo)
		t.Fatalf("wiki %+v", rep.Repos[1])
	}

	// GET /pointers?repo=: a repo the key cannot read and a missing one get
	// the same NOT_FOUND; a key that reads only wiki sees only wiki.
	wikiOnly, _ := e.key(core.IssueKeyRequest{Paths: []string{"/wiki/"}, Ops: []core.Op{core.OpRead}})
	ps, err = e.svc.ListPointers(e.ctx, wikiOnly, "")
	must(t, err)
	if len(ps) != 1 || ps[0].Repo != "wiki" {
		t.Fatalf("wiki key sees %+v", ps)
	}
	ps, err = e.svc.ListPointers(e.ctx, a, "kb")
	must(t, err)
	if len(ps) != 1 || ps[0].Repo != "kb" || ps[0].Seq != 6 {
		t.Fatalf("kb pointers %+v", ps)
	}
	_, err = e.svc.ListPointers(e.ctx, wikiOnly, "kb")
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.ListPointers(e.ctx, a, "nope")
	wantCode(t, err, apierr.NotFound)
	noRead, _ := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpIssue}})
	_, err = e.svc.ListPointers(e.ctx, noRead, "")
	wantCode(t, err, apierr.OpForbidden)
}

func TestGreenLeaseLost(t *testing.T) {
	e := newEnv(t)
	_, err := e.svc.AdvanceGreen(e.ctx, core.GreenRun{Holder: "test", Now: time.Now()})
	if !errors.Is(err, core.ErrGreenLeaseLost) {
		t.Fatalf("no lease row: %v", err)
	}
	e.greenLease()
	_, err = e.svc.AdvanceGreen(e.ctx, core.GreenRun{Holder: "other", Now: time.Now()})
	if !errors.Is(err, core.ErrGreenLeaseLost) {
		t.Fatalf("another holder: %v", err)
	}
}

func TestReviewParser(t *testing.T) {
	cfg, err := ReviewParser{}.Parse("/kb/", []byte("reviewers: x\ngreen_checks:\n  - ci:unit\n  - name: ci:docs\n    watch: [docs/, /README.md]\n"))
	must(t, err)
	want := []core.GreenCheck{{Name: "ci:unit", Watch: []string{"/kb/"}}, {Name: "ci:docs", Watch: []string{"/kb/docs/", "/kb/README.md"}}}
	if len(cfg.GreenChecks) != 2 || cfg.GreenChecks[0].Name != want[0].Name || !slices.Equal(cfg.GreenChecks[0].Watch, want[0].Watch) ||
		cfg.GreenChecks[1].Name != want[1].Name || !slices.Equal(cfg.GreenChecks[1].Watch, want[1].Watch) {
		t.Fatalf("parsed %+v", cfg)
	}
	if cfg, err = (ReviewParser{}).Parse("/kb/", nil); err != nil || len(cfg.GreenChecks) != 0 {
		t.Fatalf("empty file: %+v %v", cfg, err)
	}
	for name, src := range map[string]string{
		"bad_yaml":      "green_checks: [",
		"not_a_mapping": "- a\n",
		"not_a_list":    "green_checks: ci:unit\n",
		"empty":         "green_checks:\n  - name: ''\n",
		"duplicate":     "green_checks: [a, a]\n",
		"unknown":       "green_checks:\n  - name: a\n    paths: [x]\n",
		"bad_pattern":   "green_checks:\n  - name: a\n    watch: [../x]\n",
	} {
		_, err := ReviewParser{}.Parse("/kb/", []byte(src))
		ce := wantCode(t, err, apierr.InvalidArgument)
		if d, ok := ce.Details.(*core.ConfigInvalidDetails); !ok || d.File != "/kb/.hum/review.yaml" {
			t.Fatalf("%s: details %#v", name, ce.Details)
		}
	}
}

func TestIntervals(t *testing.T) {
	m := mergeIntervals([]interval{{5, 6}, {1, 2}, {3, 3}, {9, 10}})
	if !slices.Equal(m, []interval{{1, 3}, {5, 6}, {9, 10}}) {
		t.Fatalf("merge %v", m)
	}
	x := intersectIntervals(m, []interval{{2, 4}, {6, 9}})
	if !slices.Equal(x, []interval{{2, 3}, {6, 6}, {9, 9}}) {
		t.Fatalf("intersect %v", x)
	}
}
