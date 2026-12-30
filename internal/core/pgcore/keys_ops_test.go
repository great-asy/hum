package pgcore

import (
	"slices"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// allCoreOps is every core.Op constant; auth.KnownOps must list the same.
var allCoreOps = []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin, core.OpIssue,
	core.OpReview, core.OpAttest, core.OpActFor}

func TestKnownOpsMatchCore(t *testing.T) {
	var want []string
	for _, o := range allCoreOps {
		want = append(want, string(o))
	}
	if got := auth.KnownOps(); !slices.Equal(got, want) {
		t.Fatalf("auth.KnownOps %v, core ops %v", got, want)
	}
}

// #291: a new deployment's bootstrap key holds every known op, in the table
// as well as on the authenticated caller.
func TestBootstrapHasEveryOp(t *testing.T) {
	e := newEnv(t)
	if !slices.Equal(e.admin.Ops, allCoreOps) {
		t.Fatalf("bootstrap caller ops %v", e.admin.Ops)
	}
	var ops []string
	must(t, e.pool.QueryRow(e.ctx, `SELECT ops FROM access_keys WHERE key_id = $1`, e.admin.KeyID).Scan(&ops))
	if !slices.Equal(ops, auth.KnownOps()) {
		t.Fatalf("bootstrap row ops %v", ops)
	}
	// It can issue attest and review straight away.
	c, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpAttest, core.OpReview}})
	if !hasOp(c, core.OpAttest) || !hasOp(c, core.OpReview) {
		t.Fatalf("child ops %v", c.Ops)
	}
}

// #291, plan 2: a deployment bootstrapped before attest and review has an
// admin key holding only the five v0.1 ops and no way to change that; admin
// may grant any known op anyway. Paths, expiry and the non-admin rule stay.
func TestAdminIssuesOpsItLacks(t *testing.T) {
	e := newEnv(t)
	v01 := []string{"read", "write", "merge", "admin", "issue"}
	_, err := e.pool.Exec(e.ctx, `UPDATE access_keys SET ops = $2 WHERE key_id = $1`, e.admin.KeyID, v01)
	must(t, err)
	e.admin.Ops = []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin, core.OpIssue}

	att, k := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpAttest}})
	if !slices.Equal(k.Info.Ops, []core.Op{core.OpRead, core.OpAttest}) || !hasOp(att, core.OpAttest) {
		t.Fatalf("attest key %v / %v", k.Info.Ops, att.Ops)
	}
	rev, _ := e.key(core.IssueKeyRequest{Principal: "user:rev", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpReview}})
	if !hasOp(rev, core.OpReview) {
		t.Fatalf("review key %v", rev.Ops)
	}
	// Every known op at once.
	all, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: allCoreOps})
	if !slices.Equal(all.Ops, allCoreOps) {
		t.Fatalf("all-ops key %v", all.Ops)
	}

	// An admin key scoped to /kb/ still can't issue wider paths...
	kbAdmin, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpAdmin, core.OpIssue}})
	_, err = e.svc.IssueKey(e.ctx, kbAdmin, core.IssueKeyRequest{Name: "x", Kind: core.KeyService, Paths: []string{"/other/"}, Ops: []core.Op{core.OpAttest}})
	if d := wantCode(t, err, apierr.PathForbidden).Details.(*core.PathForbiddenDetails); d.Path != "/other/" || d.Need != core.OpIssue {
		t.Fatalf("wider path details %+v", d)
	}
	_, err = e.svc.IssueKey(e.ctx, kbAdmin, core.IssueKeyRequest{Name: "x", Kind: core.KeyService, Paths: []string{"/"}, Ops: []core.Op{core.OpReview}})
	wantCode(t, err, apierr.PathForbidden)
	// ...but grants attest, which it lacks, within its paths.
	sub, _ := e.keyFrom(kbAdmin, core.IssueKeyRequest{Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpAttest}})
	if !slices.Equal(sub.Ops, []core.Op{core.OpAttest}) {
		t.Fatalf("sub ops %v", sub.Ops)
	}

	// A key with issue but not admin can't grant ops it lacks, attest and
	// review included.
	issuer, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpIssue}})
	for _, op := range []core.Op{core.OpAttest, core.OpReview, core.OpMerge, core.OpAdmin} {
		_, err = e.svc.IssueKey(e.ctx, issuer, core.IssueKeyRequest{Name: "x", Kind: core.KeyService, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, op}})
		if d := wantCode(t, err, apierr.OpForbidden).Details.(*core.PathForbiddenDetails); d.Need != op {
			t.Fatalf("%s: details %+v", op, d)
		}
	}
	// An unknown op is refused even for admin.
	_, err = e.svc.IssueKey(e.ctx, e.admin, core.IssueKeyRequest{Name: "x", Kind: core.KeyService, Paths: []string{"/kb/"}, Ops: []core.Op{"sudo"}})
	wantCode(t, err, apierr.OpForbidden)
}
