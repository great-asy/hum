package pgcore

import (
	"flag"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Line origins (GET /blame, D55).

const blamePath = "/kb/src/a.txt"

var blameVersions = flag.Int("blame-versions", 400, "versions TestBlameDeepHistory writes")

// commitMsg merges changes through POST /commit's core call with message
// msg and returns the new version.
func (e *env) commitMsg(c core.Caller, msg string, ch ...core.Change) int64 {
	e.t.Helper()
	r, err := e.svc.Commit(e.ctx, c, core.CommitRequest{Message: msg, Changes: ch})
	if err != nil {
		e.t.Fatalf("commit %q: %v", msg, err)
	}
	return r.Seq
}

func (e *env) blame(c core.Caller, version, path string, depth int) core.BlameResult {
	e.t.Helper()
	r, err := e.svc.Blame(e.ctx, c, core.BlameRequest{Version: version, Path: path, Depth: depth})
	if err != nil {
		e.t.Fatalf("blame %s at %q: %v", path, version, err)
	}
	return r
}

func lines(ls ...string) string {
	if len(ls) == 0 {
		return ""
	}
	return strings.Join(ls, "\n") + "\n"
}

// owners renders the ranges as "start+count:seq" (seq "-" when null).
func owners(r core.BlameResult) string {
	var out []string
	for _, g := range r.Ranges {
		s := "-"
		if g.Seq != 0 {
			s = strconv.FormatInt(g.Seq, 10)
		}
		out = append(out, fmt.Sprintf("%d+%d:%s", g.Start, g.Count, s))
	}
	return strings.Join(out, " ")
}

func csSeqs(r core.BlameResult) string {
	var out []string
	for _, c := range r.Changesets {
		out = append(out, strconv.FormatInt(c.Seq, 10))
	}
	return strings.Join(out, " ")
}

func blameSetup(t *testing.T) (*env, core.Caller) {
	e := newEnv(t)
	e.repo("kb")
	return e, e.agent("/kb/")
}

func TestBlameSingleVersion(t *testing.T) {
	e, a := blameSetup(t)
	body := "one\ntwo\nthree" // no final newline: still three lines
	s1 := e.commitMsg(a, "Add a\n\nlonger body\nhere", put(blamePath, body))
	r := e.blame(a, "", blamePath, 0)
	if r.Path != blamePath || r.Version.Seq != s1 || r.Version.Ref != "main" || r.Blob != h(body) || r.LineCount != 3 {
		t.Fatalf("header %+v", r)
	}
	if got := owners(r); got != fmt.Sprintf("1+3:%d", s1) {
		t.Fatalf("ranges %s", got)
	}
	if len(r.Changesets) != 1 {
		t.Fatalf("changesets %+v", r.Changesets)
	}
	cs := r.Changesets[0]
	if cs.Seq != s1 || cs.Kind != core.ChangesetNormal || cs.Message != "Add a" || cs.By.Author == "" || cs.CreatedAt.IsZero() || cs.DraftID == "" || len(cs.Files) != 0 {
		t.Fatalf("changeset %+v", cs)
	}
	if r.StoppedAt != 0 || r.StoppedBecause != "" {
		t.Fatalf("stopped %d %q", r.StoppedAt, r.StoppedBecause)
	}
	// another file changing later moves the version read, not the owners
	e.commitMsg(a, "other", put("/kb/src/b.txt", "b\n"))
	r = e.blame(a, "main", blamePath, 0)
	if r.Version.Seq != s1+1 || owners(r) != fmt.Sprintf("1+3:%d", s1) {
		t.Fatalf("after b: seq %d %s", r.Version.Seq, owners(r))
	}
	// an empty file has no ranges
	e.commitMsg(a, "empty", put("/kb/src/empty.txt", ""))
	r = e.blame(a, "", "/kb/src/empty.txt", 0)
	if r.LineCount != 0 || len(r.Ranges) != 0 || len(r.Changesets) != 0 || r.StoppedBecause != "" {
		t.Fatalf("empty %+v", r)
	}
}

func TestBlameEdits(t *testing.T) {
	e, a := blameSetup(t)
	v := []string{
		lines("a", "b", "c", "d", "e"),
		lines("a", "X", "b", "c", "d", "e"), // insert X
		lines("a", "X", "c", "d", "e"),      // delete b
		lines("a", "X", "d", "e", "c"),      // move c to the end
		lines("a", "Y", "d", "e", "c"),      // X becomes Y
	}
	var s [5]int64
	s[0] = e.commitMsg(a, "v1", put(blamePath, v[0]))
	for i := 1; i < len(v); i++ {
		s[i] = e.commitMsg(a, "v"+strconv.Itoa(i+1), modify(blamePath, h(v[i-1]), v[i]))
	}
	r := e.blame(a, "", blamePath, 0)
	want := fmt.Sprintf("1+1:%d 2+1:%d 3+2:%d 5+1:%d", s[0], s[4], s[0], s[3])
	if got := owners(r); got != want {
		t.Fatalf("ranges %s, want %s", got, want)
	}
	if got := csSeqs(r); got != fmt.Sprintf("%d %d %d", s[4], s[3], s[0]) {
		t.Fatalf("changesets %s", got)
	}
	if r.StoppedBecause != "" {
		t.Fatalf("stopped %q", r.StoppedBecause)
	}
	// at an older version
	r = e.blame(a, "main@"+strconv.FormatInt(s[2], 10), blamePath, 0)
	want = fmt.Sprintf("1+1:%d 2+1:%d 3+3:%d", s[0], s[1], s[0])
	if got := owners(r); got != want || r.Version.Seq != s[2] || r.Blob != h(v[2]) {
		t.Fatalf("at v3: %s, want %s", got, want)
	}
	// a mode change does not take lines
	cur := h(v[4])
	sm := e.commitMsg(a, "chmod", core.Change{Path: blamePath, Op: core.OpChmod, Mode: core.ModeExec, BaseBlob: &cur})
	r = e.blame(a, "", blamePath, 0)
	if got := owners(r); got != fmt.Sprintf("1+1:%d 2+1:%d 3+2:%d 5+1:%d", s[0], s[4], s[0], s[3]) || r.Version.Seq != sm {
		t.Fatalf("after chmod %s", got)
	}
	// deleted and added again: the history starts at the new add
	last := h(v[4])
	e.commitMsg(a, "rm", core.Change{Path: blamePath, Op: core.OpDelete, BaseBlob: &last})
	s6 := e.commitMsg(a, "again", put(blamePath, v[4]))
	if got := owners(e.blame(a, "", blamePath, 0)); got != fmt.Sprintf("1+5:%d", s6) {
		t.Fatalf("re-added %s", got)
	}
}

// appendFixture writes blamePath n times, version i appending line Li.
func appendFixture(e *env, a core.Caller, n int) []int64 {
	e.t.Helper()
	var ls []string
	seqs := make([]int64, n)
	for i := range n {
		prev := lines(ls...)
		ls = append(ls, "L"+strconv.Itoa(i+1))
		if i == 0 {
			seqs[i] = e.commitMsg(a, "v1", put(blamePath, lines(ls...)))
		} else {
			seqs[i] = e.commitMsg(a, "v"+strconv.Itoa(i+1), modify(blamePath, h(prev), lines(ls...)))
		}
	}
	return seqs
}

func TestBlameDepth(t *testing.T) {
	e, a := blameSetup(t)
	s := appendFixture(e, a, 5)
	full := e.blame(a, "", blamePath, 0)
	want := fmt.Sprintf("1+1:%d 2+1:%d 3+1:%d 4+1:%d 5+1:%d", s[0], s[1], s[2], s[3], s[4])
	if got := owners(full); got != want || full.StoppedBecause != "" || csSeqs(full) != fmt.Sprintf("%d %d %d %d %d", s[4], s[3], s[2], s[1], s[0]) {
		t.Fatalf("full %s (%s) %q", got, csSeqs(full), full.StoppedBecause)
	}
	// depth 3: three versions read (v5, v4, v3), so v5 and v4 own their
	// lines and the rest is not traced; v3 is the oldest compared.
	r := e.blame(a, "", blamePath, 3)
	want = fmt.Sprintf("1+3:- 4+1:%d 5+1:%d", s[3], s[4])
	if got := owners(r); got != want || r.StoppedAt != s[2] || r.StoppedBecause != core.BlameStopDepth || csSeqs(r) != fmt.Sprintf("%d %d", s[4], s[3]) {
		t.Fatalf("depth 3: %s at %d %q (%s)", got, r.StoppedAt, r.StoppedBecause, csSeqs(r))
	}
	// depth 1: only the version read
	r = e.blame(a, "", blamePath, 1)
	if got := owners(r); got != "1+5:-" || r.StoppedAt != s[4] || r.StoppedBecause != core.BlameStopDepth || len(r.Changesets) != 0 {
		t.Fatalf("depth 1: %s at %d %q", got, r.StoppedAt, r.StoppedBecause)
	}
	// depth 5 is enough: the add needs no older content
	if r = e.blame(a, "", blamePath, 5); owners(r) != owners(full) || r.StoppedBecause != "" {
		t.Fatalf("depth 5: %s %q", owners(r), r.StoppedBecause)
	}
	// limits
	for _, d := range []int{-1, core.MaxBlameDepth + 1} {
		_, err := e.svc.Blame(e.ctx, a, core.BlameRequest{Path: blamePath, Depth: d})
		wantCode(t, err, apierr.InvalidArgument)
	}
}

func TestBlamePruned(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	adm, _ := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin}})
	a := e.agent("/kb/")
	ruleSeq := e.commit(adm, put("/kb/.hum/merge.yaml", "retention:\n  - paths: [\"src/**\"]\n    keep_versions: 1\n")).Seq
	s := appendFixture(e, a, 5)
	var id int64
	must(t, e.pool.QueryRow(e.ctx, `SELECT path_id FROM paths WHERE path = $1 AND NOT is_dir`, blamePath).Scan(&id))
	// versions v2 and v3 pruned: [s2, s4)
	pruneRange(e, id, s[1], s[3], 2, ruleSeq)

	r := e.blame(a, "", blamePath, 0)
	// v5 against v4 gives L5; v4's predecessor (v3) is pruned
	want := fmt.Sprintf("1+4:- 5+1:%d", s[4])
	if got := owners(r); got != want || r.StoppedAt != s[3] || r.StoppedBecause != core.BlameStopPruned || csSeqs(r) != strconv.FormatInt(s[4], 10) {
		t.Fatalf("pruned: %s at %d %q", got, r.StoppedAt, r.StoppedBecause)
	}
	// the version asked for is pruned itself: 410 as GET /files
	_, err := e.svc.Blame(e.ctx, a, core.BlameRequest{Version: "main@" + strconv.FormatInt(s[2], 10), Path: blamePath})
	ce := wantCode(t, err, apierr.VersionPruned)
	if d, ok := ce.Details.(*core.VersionPrunedDetails); !ok || d.Path != blamePath {
		t.Fatalf("details %#v", ce.Details)
	}
	// below the range the walk is whole again
	if r = e.blame(a, "main@"+strconv.FormatInt(s[1]-1, 10), "/kb/.hum/merge.yaml", 0); r.StoppedBecause != "" {
		t.Fatalf("merge.yaml %+v", r)
	}

	// content reclaimed without a range (v4's bytes deleted): stops at v5
	v4 := h(lines("L1", "L2", "L3", "L4"))
	_, err = e.pool.Exec(e.ctx, `UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1`, v4[:])
	must(t, err)
	r = e.blame(a, "", blamePath, 0)
	if got := owners(r); got != "1+5:-" || r.StoppedAt != s[4] || r.StoppedBecause != core.BlameStopPruned || len(r.Changesets) != 0 {
		t.Fatalf("reclaimed: %s at %d %q", got, r.StoppedAt, r.StoppedBecause)
	}
}

func TestBlamePurged(t *testing.T) {
	e, a := blameSetup(t)
	s := appendFixture(e, a, 3)
	// an older version purged: the walk stops above it
	e.purge(e.admin, h(lines("L1")))
	r := e.blame(a, "", blamePath, 0)
	// (v3 against v2 gives L3; L2 would need v1)
	if got := owners(r); got != fmt.Sprintf("1+2:- 3+1:%d", s[2]) || r.StoppedAt != s[1] || r.StoppedBecause != core.BlameStopPruned {
		t.Fatalf("older purged: %s at %d %q", got, r.StoppedAt, r.StoppedBecause)
	}
	// the version read purged: 410 PURGED as GET /files (the head itself
	// cannot be purged; v2 can)
	e.purge(e.admin, h(lines("L1", "L2")))
	_, err := e.svc.Blame(e.ctx, a, core.BlameRequest{Version: "main@" + strconv.FormatInt(s[1], 10), Path: blamePath})
	wantCode(t, err, apierr.Purged)
	r = e.blame(a, "", blamePath, 0)
	if got := owners(r); got != "1+3:-" || r.StoppedAt != s[2] || r.StoppedBecause != core.BlameStopPruned {
		t.Fatalf("v2 purged: %s at %d %q", got, r.StoppedAt, r.StoppedBecause)
	}
}

func TestBlameErrors(t *testing.T) {
	e, a := blameSetup(t)
	e.commitMsg(a, "files", put("/kb/src/a.txt", "a\n"), put("/kb/src/bin", "x\x00y\n"))
	// over 1 MiB: through an upload, as inline content stops at 1 MiB
	big := strings.Repeat("0123456789abcde\n", (core.InlineContentLimit/16)+1)
	bh := h(big)
	d := e.open(a, "big", "/kb/src/")
	_, err := e.svc.Upload(e.ctx, a, d.Draft.ID, bh, int64(len(big)), strings.NewReader(big))
	must(t, err)
	w := e.write(a, d.Draft.ID, 0, core.Change{Path: "/kb/src/big.txt", Op: core.OpAdd, NewBlob: &bh})
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	cases := []struct {
		version, path string
		code          apierr.Code
	}{
		{"", "/kb/src/", apierr.InvalidPath},     // directory, with the slash
		{"", "/kb/src", apierr.InvalidPath},      // directory, without
		{"", "/kb/none.txt", apierr.NotFound},    // missing
		{"", "/kb/src/bin", apierr.NotText},      // binary
		{"", "/kb/src/big.txt", apierr.TooLarge}, // over 1 MiB
		{"main@99", "/kb/src/a.txt", apierr.NotFound},
		{"main-green", "/kb/src/a.txt", apierr.NotFound}, // no green pointer yet
		{"", "kb/src/a.txt", apierr.InvalidPath},
	}
	for _, c := range cases {
		_, err := e.svc.Blame(e.ctx, a, core.BlameRequest{Version: c.version, Path: c.path})
		if coreCode(err) != c.code {
			t.Errorf("%s at %q: %v, want %s", c.path, c.version, err, c.code)
		}
	}
	// drafts are not lines
	d = e.open(a, "w", "/kb/src/")
	_, err = e.svc.Blame(e.ctx, a, core.BlameRequest{Version: "draft/" + d.Draft.ID, Path: "/kb/src/a.txt"})
	ce := wantCode(t, err, apierr.InvalidArgument)
	if m, ok := ce.Details.(map[string]any); !ok || m["field"] != "ref" {
		t.Fatalf("draft details %#v", ce.Details)
	}
	// a version before it over 1 MiB is not compared: the change after it
	// replaced the whole file
	s3 := e.commitMsg(a, "shrink", modify("/kb/src/big.txt", bh, "0123456789abcde\nsmall\n"))
	if got := owners(e.blame(a, "", "/kb/src/big.txt", 0)); got != fmt.Sprintf("1+2:%d", s3) {
		t.Fatalf("after a large version %s", got)
	}
	// a key without read
	wo, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpWrite}})
	_, err = e.svc.Blame(e.ctx, wo, core.BlameRequest{Path: "/kb/src/a.txt"})
	wantCode(t, err, apierr.OpForbidden)
	// outside the key's paths
	o := e.agent("/ops/")
	_, err = e.svc.Blame(e.ctx, o, core.BlameRequest{Path: "/kb/src/a.txt"})
	wantCode(t, err, apierr.PathForbidden)
}

func TestBlameByLevel(t *testing.T) {
	f := newMaskFix(t)
	blame := func(c core.Caller, p string) (core.BlameResult, error) {
		return f.svc.Blame(f.ctx, c, core.BlameRequest{Path: p})
	}
	r, err := blame(f.r2, "/kb/secret/s.md")
	must(t, err)
	if owners(r) != "1+1:1" {
		t.Fatalf("level 2 %s", owners(r))
	}
	// concealed: exactly like a missing path, a directory included
	_, err = blame(f.r1, "/kb/secret/s.md")
	wantNotFound(t, err)
	_, err = blame(f.r1, "/kb/secret/none.md")
	wantNotFound(t, err)
	_, err = blame(f.r1, "/kb/secret")
	wantNotFound(t, err)
	_, err = blame(f.r2, "/kb/secret")
	wantCode(t, err, apierr.InvalidPath)
	// not concealed: 403 as GET /files
	_, err = blame(f.r0, "/kb/int/b.md")
	wantForbidden(t, err, "/kb/int/b.md", lv(1))
	_, err = blame(f.sess, "/kb/agent/x.md")
	wantForbidden(t, err, "/kb/agent/x.md", nil)
	_, err = blame(f.other, "/kb/secret/s.md")
	wantForbidden(t, err, "/kb/secret/s.md", nil)
	r, err = blame(f.r1, "/kb/int/b.md")
	must(t, err)
	if owners(r) != "1+1:3" || csSeqs(r) != "3" {
		t.Fatalf("level 1 b.md %s (%s)", owners(r), csSeqs(r))
	}
}

func TestBlameImported(t *testing.T) {
	e := newEnv(t)
	e.importChain()
	snap, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"), core.ImportSource{})
	must(t, err)
	a := e.agent("/kb/")
	s2 := e.commitMsg(a, "more", modify("/kb/a.md", h("a2\n"), "a2\nmore\n"))
	r := e.blame(a, "", "/kb/a.md", 0)
	if got := owners(r); got != fmt.Sprintf("1+1:%d 2+1:%d", snap.Seq, s2) || r.StoppedBecause != "" {
		t.Fatalf("main %s %q", got, r.StoppedBecause)
	}
	if len(r.Changesets) != 2 || r.Changesets[1].Kind != core.ChangesetImport || r.Changesets[1].Seq != snap.Seq {
		t.Fatalf("changesets %+v", r.Changesets)
	}
	// the first version on main is the import itself
	r = e.blame(a, "main@"+strconv.FormatInt(snap.Seq, 10), "/kb/a.md", 0)
	if got := owners(r); got != fmt.Sprintf("1+1:%d", snap.Seq) || r.Changesets[0].Kind != core.ChangesetImport {
		t.Fatalf("at the snapshot %s %+v", got, r.Changesets)
	}
	// on the legacy line the imported commits are walked one by one
	r = e.blame(a, "legacy/kb@3", "/kb/a.md", 0)
	if got := owners(r); got != "1+1:2" || r.Version.Ref != "legacy/kb" {
		t.Fatalf("legacy %s %+v", got, r.Version)
	}
}

// A file of 200 lines changed one line of its first half at a time: every
// line belongs to the last version that wrote it, and the second half to
// the add, so the walk goes through the whole history. -blame-versions
// sets the number of versions (go test -run TestBlameDeepHistory
// ./internal/core/pgcore/ -args -blame-versions=2000 for the timing in
// #314).
func TestBlameDeepHistory(t *testing.T) {
	e, a := blameSetup(t)
	const width = 200
	versions := max(*blameVersions, 2)
	ls := make([]string, width)
	own := make([]int64, width)
	for i := range ls {
		ls[i] = "line " + strconv.Itoa(i) + " v0"
	}
	s1 := e.commitMsg(a, "v0", put(blamePath, lines(ls...)))
	for i := range own {
		own[i] = s1
	}
	start := time.Now()
	for v := 1; v < versions; v++ {
		prev := lines(ls...)
		k := (v * 37) % (width / 2)
		ls[k] = "line " + strconv.Itoa(k) + " v" + strconv.Itoa(v)
		own[k] = e.commitMsg(a, "v"+strconv.Itoa(v), modify(blamePath, h(prev), lines(ls...)))
	}
	t.Logf("wrote %d versions in %v", versions, time.Since(start))
	start = time.Now()
	r := e.blame(a, "", blamePath, core.MaxBlameDepth)
	t.Logf("blame over %d versions of %d lines (depth %d): %v", versions, width, core.MaxBlameDepth, time.Since(start))
	if versions > core.DefaultBlameDepth {
		start = time.Now()
		d := e.blame(a, "", blamePath, 0)
		t.Logf("blame with the default depth %d: %v", core.DefaultBlameDepth, time.Since(start))
		if d.StoppedBecause != core.BlameStopDepth || d.StoppedAt == 0 {
			t.Fatalf("default depth: stopped %q at %d", d.StoppedBecause, d.StoppedAt)
		}
	}
	if r.StoppedBecause != "" || r.LineCount != width {
		t.Fatalf("stopped %q lines %d", r.StoppedBecause, r.LineCount)
	}
	i := 0
	for _, g := range r.Ranges {
		for j := 0; j < g.Count; j++ {
			if g.Seq != own[i] {
				t.Fatalf("line %d owned by %d, want %d", i+1, g.Seq, own[i])
			}
			i++
		}
	}
	if i != width {
		t.Fatalf("ranges cover %d lines", i)
	}
	seen := map[int64]bool{}
	for _, o := range own {
		seen[o] = true
	}
	if len(r.Changesets) != len(seen) {
		t.Fatalf("%d changesets, want %d", len(r.Changesets), len(seen))
	}
	for k := 1; k < len(r.Changesets); k++ {
		if r.Changesets[k-1].Seq <= r.Changesets[k].Seq {
			t.Fatalf("changesets not newest first at %d", k)
		}
	}
}
