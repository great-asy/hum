package api

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// fakeRevertCore is fakeCore plus core.Reverter.
type fakeRevertCore struct {
	*fakeCore
	revert func(core.Caller, core.RevertRequest) (core.Draft, error)
}

var _ core.Reverter = (*fakeRevertCore)(nil)

func (f *fakeRevertCore) Revert(_ context.Context, c core.Caller, req core.RevertRequest) (core.Draft, error) {
	f.record("Revert", req.Idem)
	return f.revert(c, req)
}

func newRevertHarness(t *testing.T) (*harness, *fakeRevertCore) {
	h := newHarness(t)
	rc := &fakeRevertCore{fakeCore: h.core}
	h.srv = New(Config{Core: rc, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet})
	return h, rc
}

func TestRevertRoute(t *testing.T) {
	h, rc := newRevertHarness(t)
	rc.revert = func(c core.Caller, req core.RevertRequest) (core.Draft, error) {
		if req.Version != "main@12" || len(req.Paths) != 1 || req.Paths[0] != "/hum/a.md" || req.Title != "" || req.Ticket != "HUM-212" || req.Idem == nil {
			t.Errorf("request %+v", req)
		}
		return core.Draft{ID: "d_01JFR2K9Q8AB3CD4EF5GH6JK7M", Kind: core.DraftNormal, Ref: "main", State: core.DraftConflicted, Rev: 2, BaseSeq: 14,
			BaseFrom: core.BaseExplicit, Title: `Revert "x"`, Owner: c.Principal, Paths: []string{"/hum/a.md"}, Conflicts: 1, Reverts: 12,
			ExpiresAt: t0, CreatedAt: t0, UpdatedAt: t0}, nil
	}
	body := map[string]any{"version": "main@12", "paths": []string{"/hum/a.md"}, "ticket": "HUM-212"}
	r := writeTwice(t, h, "Revert", "POST", "/api/v1/revert", secretWriter, "rv-1", body, 201)
	m := r.json(t)
	if m["reverts"] != "main@12" || m["state"] != "conflicted" || m["draft_id"] != "d_01JFR2K9Q8AB3CD4EF5GH6JK7M" || m["files"] == nil {
		t.Fatalf("draft %s", r.body)
	}

	// Shape errors are the HTTP layer's and never reach core.
	before := h.core.count("Revert")
	for _, c := range []struct {
		name string
		body map[string]any
	}{
		{"no version", map[string]any{}},
		{"empty paths", map[string]any{"version": "main@1", "paths": []string{}}},
		{"long title", map[string]any{"version": "main@1", "title": strings.Repeat("x", 201)}},
		{"empty title", map[string]any{"version": "main@1", "title": ""}},
	} {
		if r := h.do("POST", "/api/v1/revert", secretWriter, "rv-"+c.name, c.body); r.status != 400 {
			t.Errorf("%s: %d %s", c.name, r.status, r.body)
		} else {
			r.errObj(t, 400, apierr.InvalidArgument)
		}
	}
	if r := h.do("POST", "/api/v1/revert", secretWriter, "", body); r.status != 400 {
		t.Fatalf("no idempotency key: %d %s", r.status, r.body)
	}
	// No write op: 403 before core.
	if r := h.do("POST", "/api/v1/revert", secretReadOnly, "rv-ro", body); r.status != 403 {
		t.Fatalf("read-only: %d %s", r.status, r.body)
	}
	if n := h.core.count("Revert") - before; n != 0 {
		t.Fatalf("core called %d times for refused requests", n)
	}

	// Core's errors go through as they are.
	rc.revert = func(core.Caller, core.RevertRequest) (core.Draft, error) {
		return core.Draft{}, &core.Error{Code: apierr.VersionPruned, Message: "pruned"}
	}
	h.do("POST", "/api/v1/revert", secretWriter, "rv-2", map[string]any{"version": "main@3"}).errObj(t, 410, apierr.VersionPruned)

	// A file of N the key cannot read: core leaves the path out of the 403
	// (D54) and the wire has no "path" key and no "<path>" left in next.
	rc.revert = func(c core.Caller, _ core.RevertRequest) (core.Draft, error) {
		return core.Draft{}, &core.Error{Code: apierr.PathForbidden, Message: "key cannot read every file the revert selects",
			Details: &core.PathForbiddenDetails{Need: core.OpRead, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops}}
	}
	r = h.do("POST", "/api/v1/revert", secretWriter, "rv-3", map[string]any{"version": "main@3"})
	e := r.errObj(t, 403, apierr.PathForbidden)
	det, _ := e["details"].(map[string]any)
	if _, ok := det["path"]; ok || det["need"] != "read" {
		t.Fatalf("details %v", det)
	}
	if strings.Contains(string(r.body), "<path>") {
		t.Fatalf("next keeps a <path> placeholder: %s", r.body)
	}
}

// Without core.Reverter the route answers 503 UNAVAILABLE, and a draft or
// changeset without reverts carries no reverts field.
func TestRevertRouteOff(t *testing.T) {
	h := newHarness(t)
	h.do("POST", "/api/v1/revert", secretWriter, "rv-off", map[string]any{"version": "main@1"}).errObj(t, 503, apierr.Unavailable)
	if w := toDraft(core.Draft{ID: "d_x"}, false); w.Reverts != nil {
		t.Fatalf("reverts %v", *w.Reverts)
	}
	if w := toChangeset(core.Changeset{Kind: core.ChangesetRevert, Reverts: 7}).(wireChangeset); w.Reverts == nil || *w.Reverts != "main@7" || w.Kind != "revert" {
		t.Fatalf("changeset %+v", w)
	}
}
