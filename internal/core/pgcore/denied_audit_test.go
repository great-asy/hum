package pgcore

import (
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// TestDeniedWritesAudited refuses one write per path from an agent session
// and checks each leaves one result=denied audit entry under the session,
// so GET /audit shows it and SessionCounts.Denied (D51) counts it.
func TestDeniedWritesAudited(t *testing.T) {
	e := newEnv(t)
	w := e.sessionWorld()
	sess := func(id string, ops ...core.Op) core.Caller {
		c, _ := e.keyFrom(w.alice, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: id, AgentRuntime: "codex",
			ExpiresIn: 30 * time.Minute, Paths: []string{"/kb/docs/"}, Ops: ops})
		return c
	}
	// s: read and write on /kb/docs/, no merge, no attest.
	s := sess("s_deny", core.OpRead, core.OpWrite)
	// peer has merge, so it can see bob's drafts: abandon and restore get
	// past the visibility check (NOT_FOUND) to the ownership one.
	peer := sess("s_peer", core.OpRead, core.OpWrite, core.OpMerge)

	own := e.open(s, "mine", "/kb/docs/")
	ownRev := e.write(s, own.Draft.ID, 0, put("/kb/docs/a.md", "a\n")).Rev
	bobs := e.open(w.bob, "bob", "/kb/docs/")
	bobRev := e.write(w.bob, bobs.Draft.ID, 0, put("/kb/docs/b.md", "b\n")).Rev
	gone := e.open(w.bob, "bob gone", "/kb/docs/")
	if _, err := e.svc.Abandon(e.ctx, w.bob, gone.Draft.ID, nil); err != nil {
		t.Fatalf("abandon: %v", err)
	}

	denied := func(sid string) int {
		t.Helper()
		g, err := e.svc.GetSession(e.ctx, w.alice, sid, "")
		must(t, err)
		return g.Counts.Denied
	}
	lastDenied := func() core.AuditEntry {
		t.Helper()
		var last core.AuditEntry
		var after int64
		for {
			p, err := e.svc.ListAudit(e.ctx, e.admin, core.AuditQuery{After: after, Limit: 100})
			must(t, err)
			for _, a := range p.Entries {
				if a.Result == core.AuditDenied {
					last = a
				}
				after = a.ID
			}
			if len(p.Entries) == 0 || p.NextAfter == 0 {
				return last
			}
		}
	}

	type deniedCase struct {
		name, action, target string
		code                 apierr.Code
		who                  core.Caller
		run                  func() error
	}
	cases := []deniedCase{
		{"merge", "draft.merge", "draft/" + own.Draft.ID, apierr.MergeNotAllowed, s, func() error {
			_, err := e.svc.Merge(e.ctx, s, core.MergeRequest{DraftID: own.Draft.ID, Rev: ownRev})
			return err
		}},
		{"scope", "draft.scope", "draft/" + own.Draft.ID, apierr.PathForbidden, s, func() error {
			_, err := e.svc.SetScope(e.ctx, s, core.ScopeRequest{DraftID: own.Draft.ID, ExpectedRev: ownRev, Add: []string{"/kb/other/"}})
			return err
		}},
		{"resolve", "draft.resolve", "draft/" + own.Draft.ID, apierr.PathForbidden, s, func() error {
			_, err := e.svc.Resolve(e.ctx, s, core.ResolveRequest{DraftID: own.Draft.ID, ExpectedRev: ownRev,
				Resolutions: []core.Resolution{{Path: "/kb/other/x.md", Take: core.TakeDraft}}})
			return err
		}},
		{"rebase", "draft.rebase", "draft/" + bobs.Draft.ID, apierr.OpForbidden, s, func() error {
			_, err := e.svc.Rebase(e.ctx, s, core.RebaseRequest{DraftID: bobs.Draft.ID, ExpectedRev: bobRev})
			return err
		}},
		{"abandon", "draft.abandon", "draft/" + bobs.Draft.ID, apierr.OpForbidden, peer, func() error {
			_, err := e.svc.Abandon(e.ctx, peer, bobs.Draft.ID, nil)
			return err
		}},
		{"restore", "draft.restore", "draft/" + gone.Draft.ID, apierr.OpForbidden, peer, func() error {
			_, err := e.svc.Restore(e.ctx, peer, gone.Draft.ID, nil)
			return err
		}},
		{"attest draft", "attestation.add", "draft/" + own.Draft.ID + "@r1", apierr.OpForbidden, s, func() error {
			_, err := e.svc.AttestDraft(e.ctx, s, core.AttestDraftRequest{DraftID: own.Draft.ID, Rev: 1, Check: "ci",
				Status: core.AttestPass, Watch: []string{"/kb/docs/"}})
			return err
		}},
		{"attest version", "attestation.add", "main@1", apierr.OpForbidden, s, func() error {
			_, err := e.svc.AttestVersion(e.ctx, s, core.AttestVersionRequest{Version: "main@1", Check: "ci",
				Status: core.AttestPass, Watch: []string{"/kb/docs/"}})
			return err
		}},
	}
	want := map[string]int{"s_deny": 0, "s_peer": 0}
	for _, tc := range cases {
		wantCode(t, tc.run(), tc.code)
		want[tc.who.AgentSession]++
		for sid, n := range want {
			if got := denied(sid); got != n {
				t.Fatalf("%s: %s SessionCounts.Denied = %d, want %d", tc.name, sid, got, n)
			}
		}
		a := lastDenied()
		if a.Action != tc.action || a.Target != tc.target || a.ErrorCode != string(tc.code) ||
			a.AgentSession != tc.who.AgentSession || a.KeyID != tc.who.KeyID {
			t.Fatalf("%s: audit entry %+v", tc.name, a)
		}
	}

	// Refusals that are not about permission are not audited as denied.
	_, err := e.svc.Rebase(e.ctx, s, core.RebaseRequest{DraftID: "d_nosuch", ExpectedRev: 1})
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.Abandon(e.ctx, s, bobs.Draft.ID, nil) // s cannot see it
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.SetScope(e.ctx, s, core.ScopeRequest{DraftID: own.Draft.ID, ExpectedRev: ownRev, Add: []string{"no-slash"}})
	if err == nil {
		t.Fatal("bad scope accepted")
	}
	if n := denied("s_deny"); n != want["s_deny"] {
		t.Fatalf("non-permission errors counted: %d, want %d", n, want["s_deny"])
	}

	// AuditDenied is how the API records a write its route op check
	// refused before core ran (hum submit without merge): same row, and
	// only for permission refusals.
	refused := cerrf(apierr.MergeNotAllowed, "key %s does not have the merge operation", s.KeyID)
	e.svc.AuditDenied(e.ctx, s, "draft.merge", "draft/"+own.Draft.ID, refused)
	want["s_deny"]++
	if n := denied("s_deny"); n != want["s_deny"] {
		t.Fatalf("AuditDenied: SessionCounts.Denied = %d, want %d", n, want["s_deny"])
	}
	if a := lastDenied(); a.Action != "draft.merge" || a.ErrorCode != string(apierr.MergeNotAllowed) || a.AgentSession != "s_deny" {
		t.Fatalf("AuditDenied entry %+v", a)
	}
	e.svc.AuditDenied(e.ctx, s, "draft.merge", "draft/"+own.Draft.ID, cerr(apierr.InvalidArgument, "rev is required"))
	if n := denied("s_deny"); n != want["s_deny"] {
		t.Fatalf("AuditDenied logged a non-permission error: %d", n)
	}
}
