package pgcore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/airingursb/hum/internal/core"
)

// Review fixes for #278 (L82r3): plain main-green on a hidden repo, the
// advance job locking only the repos it moves, and its interleaving with
// the prune job.

// Item 1: plain main-green is decided on the repos the key can see. A
// repo on a concealed level, with a green line, answers exactly like a
// repo that does not exist, on every read that takes main-green with a
// path, and the answer names no repo. With main both read as empty.
func TestGreenPlainHiddenRepo(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.repo("vault")
	e.commit(e.admin, put("/kb/.hum/review.yaml", "green_checks: [ci:unit]\n"), put("/kb/a.md", "a\n"),
		put("/vault/.hum/review.yaml", "green_checks: [ci:unit]\n"), put("/vault/v.md", "v\n")) // 1
	ci := e.attester(core.KeyService, "/")
	e.attestMain(ci, 1, "ci:unit", core.AttestPass, "/kb/")
	e.attestMain(ci, 1, "ci:unit", core.AttestPass, "/vault/")
	e.greenLease()
	if r := e.advanceGreen(); len(r.Repos) != 2 || !r.Repos[0].Moved || !r.Repos[1].Moved {
		t.Fatalf("report %+v", r)
	}
	// The whole vault repo on level 2 (restricted, concealed); the key
	// is on level 1, which paths outside any repo are on by default.
	e.setPolicy("vault", 1, true, lv(2))
	k := e.leveled(1, core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})

	// main: both are empty answers.
	for _, p := range []string{"/vault/v.md", "/nope/v.md"} {
		res, err := e.svc.ReadFiles(e.ctx, k, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: p}}})
		must(t, err)
		if res.Files[0].Exists {
			t.Fatalf("main %s: %+v", p, res.Files[0])
		}
	}
	for _, d := range []string{"/vault/", "/nope/"} {
		tree, err := e.svc.ListTree(e.ctx, k, core.ListTreeRequest{Path: d, Version: "main"})
		must(t, err)
		if len(tree.Entries) != 0 {
			t.Fatalf("main %s: %+v", d, tree.Entries)
		}
	}

	// main-green: one answer for both, NOT_FOUND {kind: pointer, id:
	// main-green}, not naming vault.
	type call struct {
		name string
		do   func(repo string) error
	}
	calls := []call{
		{"ReadFiles", func(repo string) error {
			_, err := e.svc.ReadFiles(e.ctx, k, core.ReadFilesRequest{Version: "main-green", Files: []core.FileReadSpec{{Path: "/" + repo + "/v.md"}}})
			return err
		}},
		{"ListTree", func(repo string) error {
			_, err := e.svc.ListTree(e.ctx, k, core.ListTreeRequest{Path: "/" + repo + "/", Version: "main-green"})
			return err
		}},
		{"History", func(repo string) error {
			_, err := e.svc.History(e.ctx, k, core.HistoryRequest{Path: "/" + repo + "/", Version: "main-green"})
			return err
		}},
		{"Diff", func(repo string) error {
			_, err := e.svc.Diff(e.ctx, k, core.DiffRequest{From: "main-green", To: "main", Prefix: "/" + repo + "/"})
			return err
		}},
	}
	for _, c := range calls {
		hidden, missing := c.do("vault"), c.do("nope")
		wantPointerNotFound(t, hidden, core.PointerMainGreen)
		wantPointerNotFound(t, missing, core.PointerMainGreen)
		if hidden.Error() != missing.Error() {
			t.Fatalf("%s: hidden %q, missing %q", c.name, hidden, missing)
		}
		if strings.Contains(hidden.Error(), "vault") {
			t.Fatalf("%s: answer names the hidden repo: %q", c.name, hidden)
		}
	}
	// Together with a visible repo's path: still the same answer.
	for _, repo := range []string{"vault", "nope"} {
		_, err := e.svc.ReadFiles(e.ctx, k, core.ReadFilesRequest{Version: "main-green",
			Files: []core.FileReadSpec{{Path: "/kb/a.md"}, {Path: "/" + repo + "/v.md"}}})
		wantPointerNotFound(t, err, core.PointerMainGreen)
	}
	// The visible repo reads on its green line; the root is no repo.
	res, err := e.svc.ReadFiles(e.ctx, k, core.ReadFilesRequest{Version: "main-green", Files: []core.FileReadSpec{{Path: "/kb/a.md"}}})
	must(t, err)
	if res.Version.Seq != 1 || !res.Files[0].Exists {
		t.Fatalf("kb on main-green %+v %+v", res.Version, res.Files[0])
	}
	_, err = e.svc.ListTree(e.ctx, k, core.ListTreeRequest{Path: "/", Version: "main-green"})
	wantField(t, err, "version")
	// A key at level 2 sees vault and reads it on its green line.
	k2 := e.leveled(2, core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	res, err = e.svc.ReadFiles(e.ctx, k2, core.ReadFilesRequest{Version: "main-green", Files: []core.FileReadSpec{{Path: "/vault/v.md"}}})
	must(t, err)
	if res.Version.Seq != 1 || !res.Files[0].Exists {
		t.Fatalf("vault on main-green at level 2 %+v %+v", res.Version, res.Files[0])
	}
}

// Item 2: a round locks the repos rows of the repos it moves and no
// other; a round that moves nothing takes no repos row lock.
func TestGreenLocksOnlyMovers(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.repo("wiki")
	e.commit(e.admin, put("/kb/.hum/review.yaml", "green_checks: [ci:unit]\n"), put("/wiki/.hum/review.yaml", "green_checks: [ci:wiki]\n")) // 1
	ci := e.attester(core.KeyService, "/")
	e.attestMain(ci, 1, "ci:unit", core.AttestPass, "/kb/")
	e.greenLease()
	locked := func(repo string) bool {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		tx, err := e.pool.Begin(ctx)
		must(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck
		_, err = tx.Exec(ctx, `SELECT 1 FROM repos WHERE name = $1 FOR SHARE NOWAIT`, repo)
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "55P03" {
			return true
		}
		must(t, err)
		return false
	}
	var stages []string
	var kbLocked, wikiLocked bool
	e.svc.greenHook = func(s string) {
		stages = append(stages, s)
		kbLocked, wikiLocked = locked("kb"), locked("wiki")
	}
	defer func() { e.svc.greenHook = nil }()
	r := e.advanceGreen()
	if !r.Repos[0].Moved || r.Repos[1].Moved {
		t.Fatalf("report %+v", r)
	}
	if strings.Join(stages, ",") != "green:locked" || !kbLocked || wikiLocked {
		t.Fatalf("stages %v, kb locked %t, wiki locked %t", stages, kbLocked, wikiLocked)
	}
	// Nothing to move: no lock taken.
	stages = nil
	if r := e.advanceGreen(); r.Repos[0].Moved || r.Repos[1].Moved || len(stages) != 0 {
		t.Fatalf("report %+v, stages %v", r, stages)
	}
}

// waitLockWaiter waits until some backend of the test database waits on a
// lock.
func (e *env) waitLockWaiter(what string) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New(what + " never waited on a lock")
}

// greenPruneFix: kb keeps one version of state/**; a.json has versions
// s0..s4 an hour apart, ci:unit passes on s2 (valid on s2 only: s3 changes
// a.json), and the rows are due for pruning.
func greenPruneFix(t *testing.T) (*env, []int64) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	e.upsert("/kb/.hum/review.yaml", "green_checks: [ci:unit]\n")
	seqs := e.versions("/kb/state/a.json", 5, time.Hour)
	ci := e.attester(core.KeyService, "/kb/")
	e.attestMain(ci, seqs[2], "ci:unit", core.AttestPass, "/kb/")
	e.greenLease()
	e.advance(2 * day)
	e.enqueue()
	return e, seqs
}

// Item 5: the advance job runs while a prune batch holds kb's row. It
// plans a move onto s2 without a lock, waits for the batch on the repos
// row, plans again under the lock, sees s2 pruned and does not move.
func TestGreenAdvanceWaitsForPrune(t *testing.T) {
	e, seqs := greenPruneFix(t)
	type result struct {
		rep core.GreenReport
		err error
	}
	done := make(chan result, 1)
	var waitErr error
	e.svc.retentionHook = func(s string) {
		if s != "prune:locked" {
			return
		}
		e.svc.retentionHook = nil
		go func() {
			r, err := e.svc.AdvanceGreen(e.ctx, core.GreenRun{Holder: "test", Now: time.Now(), LeaseTTL: time.Minute})
			done <- result{r, err}
		}()
		waitErr = e.waitLockWaiter("AdvanceGreen")
	}
	rep := e.prune()
	must(t, waitErr)
	// No green line yet: every closed row goes.
	if rep.Rows != 4 || rep.Deferred != 0 {
		t.Fatalf("prune %+v", rep)
	}
	var res result
	select {
	case res = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("AdvanceGreen did not return")
	}
	must(t, res.err)
	if len(res.rep.Repos) != 1 || res.rep.Repos[0].Moved || res.rep.Repos[0].To != 0 {
		t.Fatalf("moved onto a version pruned under it: %+v", res.rep)
	}
	if n := e.count(`SELECT count(*) FROM pointers`); n != 0 {
		t.Fatalf("%d pointers", n)
	}
	// The head is not pruned: a pass there moves it.
	ci := e.attester(core.KeyService, "/kb/")
	e.attestMain(ci, seqs[4], "ci:unit", core.AttestPass, "/kb/")
	if r := e.advanceGreen(); !r.Repos[0].Moved || r.Repos[0].To != seqs[4] {
		t.Fatalf("report %+v", r)
	}
	e.checkInvariants()
}

// Item 5, the other order: a prune batch starts while the advance job
// holds kb's row to move it onto s2. The batch waits, then reads the new
// pointer and keeps the row that holds s2.
func TestPruneWaitsForGreenMove(t *testing.T) {
	e, seqs := greenPruneFix(t)
	type result struct {
		rep core.PruneReport
		err error
	}
	done := make(chan result, 1)
	var waitErr error
	e.svc.greenHook = func(s string) {
		if s != "green:locked" {
			return
		}
		e.svc.greenHook = nil
		go func() {
			r, err := e.svc.PruneBatch(e.ctx, e.run(), "kb", 0)
			done <- result{r, err}
		}()
		waitErr = e.waitLockWaiter("PruneBatch")
	}
	gr := e.advanceGreen()
	must(t, waitErr)
	if !gr.Repos[0].Moved || gr.Repos[0].To != seqs[2] {
		t.Fatalf("report %+v", gr)
	}
	var res result
	select {
	case res = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("PruneBatch did not return")
	}
	must(t, res.err)
	// rows: [s0,s1) [s1,s2) [s2,s3)* [s3,s4) [s4,-) ; * holds main-green
	if res.rep.Rows != 3 || res.rep.Deferred != 1 {
		t.Fatalf("prune %+v", res.rep)
	}
	if got := e.intervals("/kb/state/a.json"); len(got) != 2 || got[0] != [2]int64{seqs[2], seqs[3]} {
		t.Fatalf("intervals %v", got)
	}
	if f := e.read(e.admin, "main-green/kb", "/kb/state/a.json"); !f.Exists || f.Pruned != nil || f.Blob != h("/kb/state/a.json v2\n") {
		t.Fatalf("read at the green line: %+v", f)
	}
	e.checkInvariants()
}

// Item 5: repo A's green line protects A's paths only. kb's main-green
// sits on a version at which wiki's state file has a closed row; pruning
// wiki takes that row all the same.
func TestGreenProtectsOwnRepoOnly(t *testing.T) {
	e := newRetEnv(t) // repo kb
	e.repo("wiki")
	e.upsert("/kb/.hum/review.yaml", "green_checks: [ci:unit]\n")
	e.upsert("/wiki/.hum/merge.yaml", "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	seqs := e.versions("/wiki/state/a.json", 5, time.Hour) // w0..w4, kb untouched
	ci := e.attester(core.KeyService, "/kb/")
	// ci:unit passes on w2 and fails on w3: kb's green line stops at w2.
	e.attestMain(ci, seqs[2], "ci:unit", core.AttestPass, "/kb/")
	e.attestMain(ci, seqs[3], "ci:unit", core.AttestFail, "/kb/")
	e.greenLease()
	if r := e.advanceGreen(); len(r.Repos) != 1 || r.Repos[0].Repo != "kb" || r.Repos[0].To != seqs[2] {
		t.Fatalf("report %+v", r)
	}
	e.advance(2 * day)
	e.enqueue()
	rep, err := e.svc.PruneBatch(e.ctx, e.run(), "wiki", 0)
	must(t, err)
	// rows: [w0,w1) [w1,w2) [w2,w3) [w3,w4) [w4,-): kb's green on w2 keeps none.
	if rep.Rows != 4 || rep.Deferred != 0 {
		t.Fatalf("prune wiki %+v", rep)
	}
	if got := e.intervals("/wiki/state/a.json"); len(got) != 1 || got[0] != [2]int64{seqs[4], 0} {
		t.Fatalf("intervals %v", got)
	}
	// kb's green version still reads kb; wiki's file there is pruned.
	if f := e.read(e.admin, "main-green/kb", "/kb/.hum/review.yaml"); !f.Exists || f.Pruned != nil {
		t.Fatalf("kb at its green line: %+v", f)
	}
	if f := e.read(e.admin, "main@"+itoa64(seqs[2]), "/wiki/state/a.json"); f.Pruned == nil {
		t.Fatalf("wiki at kb's green version not pruned: %+v", f)
	}
	e.checkInvariants()
}

// Item 3: a review.yaml that does not parse is reported with its content
// hash, so humd can log each broken file once.
func TestGreenConfigInvalidBlob(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.commit(e.admin, put("/kb/.hum/review.yaml", "green_checks: [ci:unit\n"))
	e.greenLease()
	r := e.advanceGreen()
	if len(r.Repos) != 1 || !r.Repos[0].ConfigInvalid || r.Repos[0].ConfigBlob != h("green_checks: [ci:unit\n") {
		t.Fatalf("report %+v", r)
	}
}
