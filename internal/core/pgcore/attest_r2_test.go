package pgcore

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Review fixes for #278 (L82r2): AttestDraft visibility, concealed writes,
// main@0, which evidence counts for the green line, review.yaml errors,
// stacked drafts' view_hash, reading and opening drafts on main-green, and
// retention keeping the green version.

// withAttest is c with op attest added (the bootstrap key cannot issue it).
func withAttest(c core.Caller) core.Caller {
	c.Ops = append(slices.Clone(c.Ops), core.OpAttest)
	return c
}

func wantPointerNotFound(t *testing.T, err error, id string) {
	t.Helper()
	ce := wantCode(t, err, apierr.NotFound)
	m, ok := ce.Details.(map[string]any)
	if !ok || m["kind"] != "pointer" || m["id"] != id {
		t.Fatalf("details %#v, want {kind: pointer, id: %s}", ce.Details, id)
	}
}

// Suggestion 9: main@0 is the empty line, never a subject.
func TestAttestMainZero(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.commit(e.admin, put("/kb/a.md", "a\n"))
	ci := e.attester(core.KeyService, "/kb/")
	_, err := e.svc.AttestVersion(e.ctx, ci, core.AttestVersionRequest{Version: "main@0", Check: "ci:unit", Status: core.AttestPass, Watch: []string{"/kb/"}})
	wantField(t, err, "version")
	_, err = e.svc.AttestVersion(e.ctx, ci, core.AttestVersionRequest{Version: "main@00", Check: "ci:unit", Status: core.AttestPass, Watch: []string{"/kb/"}})
	wantField(t, err, "version")
	_, err = e.svc.VersionAttestations(e.ctx, ci, core.VersionAttestationsRequest{Version: "main@0"})
	wantField(t, err, "version")
	if n := e.attestationCount(); n != 0 {
		t.Fatalf("%d rows stored", n)
	}
	// main@1 is fine.
	e.attestMain(ci, 1, "ci:unit", core.AttestPass, "/kb/")
}

// Suggestion 6: "Writes are never concealed": a watch entry on a concealed
// level is 403 PATH_FORBIDDEN (need attest) without levels, like any
// write; off a concealed level the levels are given.
func TestAttestConcealedIsForbidden(t *testing.T) {
	f := newMaskFix(t)
	e := f.env
	r1, r0, sess := withAttest(f.r1), withAttest(f.r0), withAttest(f.sess)
	for _, w := range []string{"/kb/secret/s.md", "/kb/secret/", "/kb/secret/missing.md"} {
		_, err := e.svc.AttestVersion(e.ctx, r1, core.AttestVersionRequest{Version: "main@1", Check: "ci", Status: core.AttestPass, Watch: []string{w}})
		ce := wantCode(t, err, apierr.PathForbidden)
		det, ok := ce.Details.(*core.PathForbiddenDetails)
		if !ok || det.Need != core.OpAttest || det.NeedLevel != nil || det.PathLevel != nil || det.Path != w {
			t.Fatalf("%s: details %#v", w, ce.Details)
		}
		if strings.Contains(ce.Message, "level") {
			t.Fatalf("%s: message tells the level: %s", w, ce.Message)
		}
		_, err = e.svc.AttestDraft(e.ctx, r1, core.AttestDraftRequest{DraftID: f.pubD, Rev: 1, Check: "ci", Status: core.AttestPass, Watch: []string{w}})
		wantCode(t, err, apierr.PathForbidden)
	}
	// Internal (level 1, not concealed) for a level-0 key: the levels show.
	_, err := e.svc.AttestVersion(e.ctx, r0, core.AttestVersionRequest{Version: "main@1", Check: "ci", Status: core.AttestPass, Watch: []string{"/kb/int/b.md"}})
	ce := wantCode(t, err, apierr.PathForbidden)
	if det := ce.Details.(*core.PathForbiddenDetails); det.Need != core.OpAttest || det.NeedLevel == nil || *det.NeedLevel != 1 {
		t.Fatalf("details %#v", ce.Details)
	}
	// Agent condition: 403 as well.
	_, err = e.svc.AttestVersion(e.ctx, sess, core.AttestVersionRequest{Version: "main@1", Check: "ci", Status: core.AttestPass, Watch: []string{"/kb/agent/x.md"}})
	wantCode(t, err, apierr.PathForbidden)
	if n := e.attestationCount(); n != 0 {
		t.Fatalf("%d rows stored", n)
	}
}

// Suggestion 2: attesting a draft needs paths and level over its scope and
// changed files; anyone else gets NOT_FOUND (also for a closed draft), as
// GET /drafts/{id}/attestations. The event carries the draft's paths so
// the event filter can hold it back from the same keys.
func TestAttestDraftVisibility(t *testing.T) {
	f := newMaskFix(t)
	e := f.env
	r1, r2 := withAttest(f.r1), withAttest(f.r2)
	pubOnly := withAttest(e.leveled(2, core.IssueKeyRequest{Paths: []string{"/kb/pub/"}, Ops: []core.Op{core.OpRead}}))
	intOnly := withAttest(e.leveled(2, core.IssueKeyRequest{Paths: []string{"/kb/int/"}, Ops: []core.Op{core.OpRead}}))
	req := func(id, watch string) core.AttestDraftRequest {
		return core.AttestDraftRequest{DraftID: id, Rev: 1, Check: "ci:unit", Status: core.AttestPass, Watch: []string{watch}}
	}

	// The secret draft (scope /kb/secret/, level 2): a level-1 key, and a
	// key on /kb/pub/ only, cannot see it, whatever watch they name.
	_, err := e.svc.AttestDraft(e.ctx, r1, req(f.secretD, "/kb/pub/"))
	ce := wantCode(t, err, apierr.NotFound)
	if ce.Details != nil {
		t.Fatalf("details %#v", ce.Details)
	}
	_, err = e.svc.AttestDraft(e.ctx, pubOnly, req(f.secretD, "/kb/pub/a.md"))
	wantCode(t, err, apierr.NotFound)
	// Same answer as a draft that does not exist.
	_, err = e.svc.AttestDraft(e.ctx, r1, req("d_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", "/kb/pub/"))
	wantCode(t, err, apierr.NotFound)
	// The public draft: a key on another directory cannot see it either.
	_, err = e.svc.AttestDraft(e.ctx, intOnly, req(f.pubD, "/kb/int/b.md"))
	wantCode(t, err, apierr.NotFound)
	if n := e.attestationCount(); n != 0 {
		t.Fatalf("%d rows stored", n)
	}

	got, err := e.svc.AttestDraft(e.ctx, r2, req(f.secretD, "/kb/secret/"))
	must(t, err)
	_, err = e.svc.AttestDraft(e.ctx, pubOnly, req(f.pubD, "/kb/pub/"))
	must(t, err)
	// The event's paths: watch, then the draft's scope and changed files.
	var paths []string
	must(t, e.pool.QueryRow(e.ctx, `SELECT paths FROM outbox WHERE type = 'attestation.added' AND payload->>'attestation_id' = $1`, got.ID).Scan(&paths))
	if !slices.Equal(paths, []string{"/kb/secret/", "/kb/secret/n.md"}) {
		t.Fatalf("event paths %v", paths)
	}

	// Closed: still NOT_FOUND for who cannot see it, DRAFT_CLOSED for who can.
	_, err = e.svc.Abandon(e.ctx, e.admin, f.pubD, nil)
	must(t, err)
	_, err = e.svc.AttestDraft(e.ctx, intOnly, req(f.pubD, "/kb/int/b.md"))
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.AttestDraft(e.ctx, pubOnly, req(f.pubD, "/kb/pub/"))
	wantCode(t, err, apierr.DraftClosed)
}

// Suggestion 3: only evidence whose watch covers the check's configured
// watch counts. A narrow key's pass does not pass a wider check, and its
// fail does not fail it; on a check configured on the narrow directory the
// same key's evidence counts.
func TestGreenNarrowEvidenceIgnored(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.commit(e.admin, put("/kb/.hum/review.yaml", "green_checks:\n  - ci:unit\n  - name: ci:docs\n    watch: [docs/]\n")) // 1
	e.commit(e.admin, put("/kb/docs/a.md", "a1\n"))                                                                       // 2
	wide := e.attester(core.KeyService, "/kb/")
	narrow := e.attester(core.KeyService, "/kb/docs/")
	e.greenLease()

	e.attestMain(narrow, 2, "ci:unit", core.AttestPass, "/kb/docs/")     // narrower than /kb/: ignored
	e.attestMain(narrow, 2, "ci:docs", core.AttestPass, "/kb/docs/a.md") // one file of docs/: ignored
	r := e.advanceGreen()
	if len(r.Repos) != 1 || r.Repos[0].Moved || !slices.Equal(r.Repos[0].Blocking, []string{"ci:unit", "ci:docs"}) {
		t.Fatalf("report %+v", r)
	}
	pass := e.attestMain(wide, 2, "ci:unit", core.AttestPass, "/kb/")
	docs := e.attestMain(narrow, 2, "ci:docs", core.AttestPass, "/kb/docs/")
	r = e.advanceGreen()
	if !r.Repos[0].Moved || r.Repos[0].To != 2 {
		t.Fatalf("report %+v", r)
	}
	ps, err := e.svc.ListPointers(e.ctx, e.admin, "kb")
	must(t, err)
	if !slices.Equal(ps[0].Attestations, []string{pass.ID, docs.ID}) {
		t.Fatalf("reason %v, want [%s %s]", ps[0].Attestations, pass.ID, docs.ID)
	}

	e.commit(e.admin, put("/kb/docs/b.md", "b1\n")) // 3
	e.attestMain(wide, 3, "ci:unit", core.AttestPass, "/kb/")
	e.attestMain(narrow, 3, "ci:docs", core.AttestPass, "/kb/docs/")
	// Newer than the passes, but narrower than the checks: no effect.
	e.attestMain(narrow, 3, "ci:unit", core.AttestFail, "/kb/docs/")
	e.attestMain(narrow, 3, "ci:docs", core.AttestFail, "/kb/docs/b.md")
	r = e.advanceGreen()
	if !r.Repos[0].Moved || r.Repos[0].From != 2 || r.Repos[0].To != 3 {
		t.Fatalf("narrow fails held the green line back: %+v", r)
	}
	// A wide fail does count: nothing moves past main@4 while it stands.
	e.commit(e.admin, put("/kb/c.md", "c\n")) // 4
	e.attestMain(wide, 4, "ci:unit", core.AttestPass, "/kb/")
	e.attestMain(wide, 4, "ci:unit", core.AttestFail, "/kb/")
	if r = e.advanceGreen(); r.Repos[0].Moved {
		t.Fatalf("moved past a fail: %+v", r)
	}
}

// Suggestion 7: results before the green line are not read, but the newest
// decisive one at or before it still is: a pass on the green version keeps
// moving it over versions that do not touch the watch, and an old fail
// below the green line changes nothing.
func TestGreenLowerBound(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.repo("other")
	e.commit(e.admin, put("/kb/.hum/review.yaml", "green_checks: [ci:unit]\n")) // 1
	e.commit(e.admin, put("/kb/a.md", "a\n"))                                   // 2
	ci := e.attester(core.KeyService, "/kb/")
	e.greenLease()
	e.attestMain(ci, 2, "ci:unit", core.AttestPass, "/kb/")
	if r := e.advanceGreen(); r.Repos[0].To != 2 {
		t.Fatalf("report %+v", r)
	}
	e.commit(e.admin, put("/other/o.md", "o\n")) // 3: not under /kb/
	if r := e.advanceGreen(); !r.Repos[0].Moved || r.Repos[0].To != 3 {
		t.Fatalf("the pass on main@2 (= green) did not carry over main@3: %+v", r)
	}
	e.attestMain(ci, 1, "ci:unit", core.AttestFail, "/kb/") // below the green line
	e.commit(e.admin, put("/other/p.md", "p\n"))            // 4
	if r := e.advanceGreen(); !r.Repos[0].Moved || r.Repos[0].To != 4 {
		t.Fatalf("report %+v", r)
	}
	// A pass below the green line (main@2) and a fail on it (main@4): the
	// fail decides; nothing moves while main@5 is untested.
	e.attestMain(ci, 4, "ci:unit", core.AttestFail, "/kb/")
	e.commit(e.admin, put("/other/q.md", "q\n")) // 5
	if r := e.advanceGreen(); r.Repos[0].Moved || !slices.Equal(r.Repos[0].Blocking, []string{"ci:unit"}) {
		t.Fatalf("report %+v", r)
	}
}

// Suggestion 5: a review.yaml that does not parse is reported, the repo's
// green line holds still, and the other repos go on.
func TestGreenConfigInvalid(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.repo("other")
	e.commit(e.admin, put("/kb/.hum/review.yaml", "green_checks: [ci:unit\n"), put("/other/.hum/review.yaml", "green_checks: [ci:unit]\n")) // 1
	ci := e.attester(core.KeyService, "/")
	e.attestMain(ci, 1, "ci:unit", core.AttestPass, "/kb/")
	e.attestMain(ci, 1, "ci:unit", core.AttestPass, "/other/")
	e.greenLease()
	r := e.advanceGreen()
	if len(r.Repos) != 2 {
		t.Fatalf("report %+v", r)
	}
	kb, other := r.Repos[0], r.Repos[1]
	if kb.Repo != "kb" || !kb.ConfigInvalid || kb.ConfigError == "" || kb.Moved || kb.Checks != 0 {
		t.Fatalf("kb %+v", kb)
	}
	if !strings.Contains(kb.ConfigError, "/kb/.hum/review.yaml") {
		t.Fatalf("error does not name the file: %s", kb.ConfigError)
	}
	if other.Repo != "other" || other.ConfigInvalid || !other.Moved || other.To != 1 {
		t.Fatalf("other %+v", other)
	}
	// Fixed: kb moves.
	f := e.read(e.admin, "main", "/kb/.hum/review.yaml")
	e.commit(e.admin, modify("/kb/.hum/review.yaml", f.Blob, "green_checks: [ci:unit]\n")) // 2
	e.attestMain(ci, 2, "ci:unit", core.AttestPass, "/kb/")
	r = e.advanceGreen()
	if r.Repos[0].ConfigInvalid || !r.Repos[0].Moved || r.Repos[0].To != 2 {
		t.Fatalf("after the fix %+v", r)
	}
}

// Suggestion 8: a stacked draft's revision is hashed with the draft below
// as it is now, which is also what reads of draft/<id>@rN return. Once
// the draft below changed a file under watch, a hash of what the old
// revision looked like then no longer matches (the limitation recorded in
// the report: revisions do not record the revision of the draft below).
func TestAttestStackedDraftViewHash(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/x.md", "x1\n"))
	below := e.open(a, "below", "/kb/")
	wa := e.write(a, below.Draft.ID, 0, put("/kb/a.md", "a1\n"))
	up, err := e.svc.OpenDraft(e.ctx, a, core.OpenDraftRequest{Title: "up", Paths: []string{"/kb/"}, StackedOn: below.Draft.ID})
	must(t, err)
	w1 := e.write(a, up.Draft.ID, 0, put("/kb/b.md", "b1\n"))
	w2 := e.write(a, up.Draft.ID, w1.Rev, modify("/kb/b.md", h("b1\n"), "b2\n"))
	ci := e.attester(core.KeyService, "/kb/")
	attest := func(rev int, files ...core.ViewFile) error {
		vh := core.ViewHashOf(files)
		_, err := e.svc.AttestDraft(e.ctx, ci, core.AttestDraftRequest{DraftID: up.Draft.ID, Rev: rev, Check: "ci:unit",
			Status: core.AttestPass, Watch: []string{"/kb/"}, ViewHash: &vh})
		return err
	}
	x1, a1, b1, b2 := core.ViewFile{Path: "/kb/x.md", Blob: h("x1\n")}, core.ViewFile{Path: "/kb/a.md", Blob: h("a1\n")},
		core.ViewFile{Path: "/kb/b.md", Blob: h("b1\n")}, core.ViewFile{Path: "/kb/b.md", Blob: h("b2\n")}
	// Old and current revision, the draft below unchanged: both match.
	must(t, attest(w1.Rev, x1, a1, b1))
	must(t, attest(w2.Rev, x1, a1, b2))
	// The draft below changes a.md.
	e.write(a, below.Draft.ID, wa.Rev, modify("/kb/a.md", h("a1\n"), "a2\n"))
	a2 := core.ViewFile{Path: "/kb/a.md", Blob: h("a2\n")}
	wantField(t, attest(w1.Rev, x1, a1, b1), "view_hash")
	must(t, attest(w1.Rev, x1, a2, b1))
	// It agrees with what a read of that revision returns.
	if f := e.read(a, fmt.Sprintf("draft/%s@r%d", up.Draft.ID, w1.Rev), "/kb/a.md"); !f.Exists || f.Blob != h("a2\n") {
		t.Fatalf("read of the old revision: %+v", f)
	}
}

// Blocker 1, D44 decision 2: main-green/<repo> as a version for reads and
// as a draft base; plain main-green on calls that carry a path.
func TestGreenVersionReadsAndBase(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.repo("other")
	a := e.agent("/kb/")
	e.commit(e.admin, put("/kb/.hum/review.yaml", "green_checks: [ci:unit]\n")) // 1
	e.commit(a, put("/kb/a.md", "a1\n"))                                        // 2
	e.commit(e.admin, put("/other/o.md", "o\n"))                                // 3

	// Before the first move: NOT_FOUND {kind: pointer}, never main.
	_, err := e.svc.ResolveVersion(e.ctx, a, "main-green/kb")
	wantPointerNotFound(t, err, "main-green/kb")
	_, err = e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Version: "main-green", Files: []core.FileReadSpec{{Path: "/kb/a.md"}}})
	wantPointerNotFound(t, err, "main-green/kb")
	_, err = e.svc.OpenDraft(e.ctx, a, core.OpenDraftRequest{Paths: []string{"/kb/"}, Base: "main-green"})
	wantPointerNotFound(t, err, "main-green/kb")

	ci := e.attester(core.KeyService, "/kb/")
	e.attestMain(ci, 2, "ci:unit", core.AttestPass, "/kb/")
	e.greenLease()
	if r := e.advanceGreen(); r.Repos[0].To != 3 {
		t.Fatalf("report %+v", r)
	}
	f := e.read(a, "main", "/kb/a.md")
	e.commit(a, modify("/kb/a.md", f.Blob, "a2\n")) // 4

	rv, err := e.svc.ResolveVersion(e.ctx, a, "main-green/kb")
	must(t, err)
	if rv.Seq != 3 || rv.Ref != "main" || rv.Kind != core.VersionRefHead || rv.Requested != "main-green/kb" {
		t.Fatalf("resolved %+v", rv)
	}
	for _, v := range []string{"main-green/kb", "main-green"} {
		res, err := e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Version: v, Files: []core.FileReadSpec{{Path: "/kb/a.md"}}})
		must(t, err)
		if res.Version.Seq != 3 || res.Version.Requested != v || !res.Files[0].Exists || res.Files[0].Blob != h("a1\n") {
			t.Fatalf("%s: %+v %+v", v, res.Version, res.Files[0])
		}
	}
	tree, err := e.svc.ListTree(e.ctx, a, core.ListTreeRequest{Path: "/kb/", Version: "main-green"})
	must(t, err)
	if tree.Version.Seq != 3 {
		t.Fatalf("tree at %+v", tree.Version)
	}
	hist, err := e.svc.History(e.ctx, a, core.HistoryRequest{Path: "/kb/a.md", Version: "main-green/kb"})
	must(t, err)
	if len(hist.Entries) != 1 || hist.Entries[0].Seq != 2 {
		t.Fatalf("history %+v", hist.Entries)
	}
	diff, err := e.svc.Diff(e.ctx, a, core.DiffRequest{From: "main-green", To: "main", Prefix: "/kb/"})
	must(t, err)
	if len(diff.Entries) != 1 || diff.Entries[0].Path != "/kb/a.md" || diff.Entries[0].Op != core.OpModify {
		t.Fatalf("diff %+v", diff.Entries)
	}

	// INVALID_ARGUMENT {field: version}: plain main-green with no path, or
	// paths in two repos; main-green/<repo> with a path outside it.
	_, err = e.svc.ResolveVersion(e.ctx, a, "main-green")
	wantField(t, err, "version")
	_, err = e.svc.ReadFiles(e.ctx, e.admin, core.ReadFilesRequest{Version: "main-green",
		Files: []core.FileReadSpec{{Path: "/kb/a.md"}, {Path: "/other/o.md"}}})
	wantField(t, err, "version")
	_, err = e.svc.ReadFiles(e.ctx, e.admin, core.ReadFilesRequest{Version: "main-green/kb", Files: []core.FileReadSpec{{Path: "/other/o.md"}}})
	wantField(t, err, "version")
	_, err = e.svc.Diff(e.ctx, e.admin, core.DiffRequest{From: "main-green/kb", To: "main"})
	wantField(t, err, "version")

	// A repo the key cannot see answers like one that does not exist, and
	// a repo with no green line yet like before its first move.
	otherKey, _ := e.key(core.IssueKeyRequest{Paths: []string{"/other/"}, Ops: []core.Op{core.OpRead}})
	_, err = e.svc.ResolveVersion(e.ctx, otherKey, "main-green/kb")
	wantPointerNotFound(t, err, "main-green/kb")
	_, err = e.svc.ResolveVersion(e.ctx, otherKey, "main-green/nope")
	wantPointerNotFound(t, err, "main-green/nope")
	_, err = e.svc.ResolveVersion(e.ctx, otherKey, "main-green/other")
	wantPointerNotFound(t, err, "main-green/other")

	// Draft bases.
	for _, base := range []string{"main-green", "main-green/kb"} {
		d, err := e.svc.OpenDraft(e.ctx, a, core.OpenDraftRequest{Title: base, Paths: []string{"/kb/docs/"}, Base: base})
		must(t, err)
		if d.Draft.BaseSeq != 3 || d.Draft.BaseFrom != core.BaseGreen {
			t.Fatalf("%s: draft %+v", base, d.Draft)
		}
		got, err := e.svc.GetDraft(e.ctx, a, d.Draft.ID)
		must(t, err)
		if got.BaseSeq != 3 || got.BaseFrom != core.BaseGreen {
			t.Fatalf("%s: stored %+v", base, got)
		}
	}
	_, err = e.svc.OpenDraft(e.ctx, a, core.OpenDraftRequest{Paths: []string{"/kb/"}, Base: "main-green/other"})
	wantField(t, err, "base")
	_, err = e.svc.OpenDraft(e.ctx, e.admin, core.OpenDraftRequest{Paths: []string{"/kb/", "/other/"}, Base: "main-green"})
	wantField(t, err, "base")
	_, err = e.svc.OpenDraft(e.ctx, a, core.OpenDraftRequest{Title: "no paths", Base: "main-green"})
	wantField(t, err, "base")
	_, err = e.svc.OpenDraft(e.ctx, e.admin, core.OpenDraftRequest{Paths: []string{"/other/"}, Base: "main-green"})
	wantPointerNotFound(t, err, "main-green/other")
}

// Blocker 1, D44 decision 7: the prune job keeps the rows that hold each
// repo's green version, and the green line never moves onto a version a
// prune batch already took a file of.
func TestRetentionKeepsGreenVersion(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	e.upsert("/kb/.hum/review.yaml", "green_checks: [ci:unit]\n")
	seqs := e.versions("/kb/state/a.json", 2, time.Hour)
	ci := e.attester(core.KeyService, "/kb/")
	e.attestMain(ci, seqs[1], "ci:unit", core.AttestPass, "/kb/")
	e.greenLease()
	if r := e.advanceGreen(); r.Repos[0].To != seqs[1] {
		t.Fatalf("report %+v", r)
	}
	seqs = append(seqs, e.versions("/kb/state/a.json", 3, time.Hour)...)
	e.advance(2 * day)
	e.enqueue()
	rep := e.prune()
	// rows: [s0,s1) [s1,s2)* [s2,s3) [s3,s4) [s4,-) ; * holds main-green
	if rep.Rows != 3 || rep.Deferred != 1 {
		t.Fatalf("prune %+v", rep)
	}
	if got := e.intervals("/kb/state/a.json"); len(got) != 2 || got[0] != [2]int64{seqs[1], seqs[2]} {
		t.Fatalf("intervals %v", got)
	}
	if f := e.read(e.admin, "main-green/kb", "/kb/state/a.json"); !f.Exists || f.Pruned != nil || f.Blob != h("/kb/state/a.json v1\n") {
		t.Fatalf("read at the green line: %+v", f)
	}
	e.checkInvariants()

	// A pass on main@s2, whose a.json is pruned now: the green line stays.
	e.attestMain(ci, seqs[2], "ci:unit", core.AttestPass, "/kb/")
	if r := e.advanceGreen(); r.Repos[0].Moved {
		t.Fatalf("moved onto a pruned version: %+v", r)
	}
	// The head is not pruned: it moves there.
	e.attestMain(ci, seqs[4], "ci:unit", core.AttestPass, "/kb/")
	if r := e.advanceGreen(); !r.Repos[0].Moved || r.Repos[0].To != seqs[4] {
		t.Fatalf("report %+v", r)
	}
	// The old green version is no longer kept: the next batch prunes it.
	e.advance(core.RetentionDeferRecheck)
	if rep = e.prune(); rep.Rows != 1 || rep.Deferred != 0 {
		t.Fatalf("prune after the move %+v", rep)
	}
	e.checkInvariants()
}
