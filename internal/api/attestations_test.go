package api

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

var secretAttest = "hum_" + strings.Repeat("T", 42) + "A"

func init() {
	callers[secretAttest] = core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B5G", Principal: "app:ci", Kind: core.KeyService,
		Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpAttest}}
}

// fakeAttest is core.Attestations and core.Pointers for the handler
// tests; it records calls on the harness's fakeCore.
type fakeAttest struct {
	f          *fakeCore
	draft      func(core.Caller, core.AttestDraftRequest) (core.Attestation, error)
	version    func(core.Caller, core.AttestVersionRequest) (core.Attestation, error)
	listDraft  func(core.Caller, core.DraftAttestationsRequest) ([]core.Attestation, error)
	listVer    func(core.Caller, core.VersionAttestationsRequest) ([]core.Attestation, error)
	listPoints func(core.Caller, string) ([]core.Pointer, error)
}

func (a *fakeAttest) AttestDraft(_ context.Context, c core.Caller, req core.AttestDraftRequest) (core.Attestation, error) {
	a.f.record("AttestDraft", req.Idem)
	return a.draft(c, req)
}

func (a *fakeAttest) AttestVersion(_ context.Context, c core.Caller, req core.AttestVersionRequest) (core.Attestation, error) {
	a.f.record("AttestVersion", req.Idem)
	return a.version(c, req)
}

func (a *fakeAttest) DraftAttestations(_ context.Context, c core.Caller, req core.DraftAttestationsRequest) ([]core.Attestation, error) {
	a.f.record("DraftAttestations", nil)
	return a.listDraft(c, req)
}

func (a *fakeAttest) VersionAttestations(_ context.Context, c core.Caller, req core.VersionAttestationsRequest) ([]core.Attestation, error) {
	a.f.record("VersionAttestations", nil)
	return a.listVer(c, req)
}

func (a *fakeAttest) ListPointers(_ context.Context, c core.Caller, repo string) ([]core.Pointer, error) {
	a.f.record("ListPointers", nil)
	return a.listPoints(c, repo)
}

func newAttestHarness(t *testing.T) (*harness, *fakeAttest) {
	h := newHarness(t)
	fa := &fakeAttest{f: h.core}
	h.core.Attestations, h.core.Pointers = fa, fa
	return h, fa
}

var sampleAttestation = core.Attestation{ID: "at_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", Subject: core.AttestDraftRev, Repo: "hum", DraftID: "d_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C",
	DraftRev: 2, Ref: "main", BaseSeq: 7, Check: "ci:unit", Watch: []string{"/hum/src/"}, Status: core.AttestPass,
	Reporter: "app:ci", KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B5G", CreatedAt: t0, Current: true}

func TestAttestDraftHandler(t *testing.T) {
	h, fa := newAttestHarness(t)
	vh := hashOf(7)
	fa.draft = func(c core.Caller, req core.AttestDraftRequest) (core.Attestation, error) {
		if req.DraftID == "d_gone" {
			return core.Attestation{}, &core.Error{Code: apierr.NotFound, Message: "draft d_gone not found"}
		}
		if req.Watch[0] == "/other/" {
			return core.Attestation{}, &core.Error{Code: apierr.PathForbidden, Message: "key cannot attest /other/",
				Details: &core.PathForbiddenDetails{Path: "/other/", Need: core.OpAttest, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops}}
		}
		if req.DraftID != "d_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C" || req.Rev != 2 || req.Check != "ci:unit" || req.Status != core.AttestPass ||
			req.ViewHash == nil || *req.ViewHash != vh || req.URL != "https://ci.example/1" || req.Summary != "ok" {
			t.Errorf("request %+v", req)
		}
		a := sampleAttestation
		a.ViewHash, a.URL, a.Summary, a.SelfReported = req.ViewHash, req.URL, req.Summary, c.Kind != core.KeyService
		return a, nil
	}
	path := "/api/v1/drafts/d_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C/attestations"
	body := map[string]any{"rev": 2, "check": "ci:unit", "status": "pass", "watch": []string{"/hum/src/"},
		"view_hash": hashStr(vh), "url": "https://ci.example/1", "summary": "ok"}

	// Bad input and missing ops never reach core.
	for _, b := range []map[string]any{
		{"check": "ci:unit", "status": "pass", "watch": []string{"/hum/"}},
		{"rev": 0, "check": "ci:unit", "status": "pass", "watch": []string{"/hum/"}},
		{"rev": 1, "status": "pass", "watch": []string{"/hum/"}},
		{"rev": 1, "check": strings.Repeat("c", 101), "status": "pass", "watch": []string{"/hum/"}},
		{"rev": 1, "check": "c", "status": "green", "watch": []string{"/hum/"}},
		{"rev": 1, "check": "c", "status": "pass"},
		{"rev": 1, "check": "c", "status": "pass", "watch": []string{"/hum/"}, "view_hash": "sha256:xyz"},
		{"rev": 1, "check": "c", "status": "pass", "watch": []string{"/hum/"}, "url": "nope"},
		{"rev": 1, "check": "c", "status": "pass", "watch": []string{"/hum/"}, "summary": strings.Repeat("s", 201)},
		{"rev": "1", "check": "c", "status": "pass", "watch": []string{"/hum/"}},
	} {
		h.do("POST", path, secretAttest, "a0", b).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("POST", path, secretWriter, "a0", body).errObj(t, 403, apierr.OpForbidden)
	h.do("POST", path, secretAttest, "", body).errObj(t, 400, apierr.IdemKeyRequired)
	noCall(t, h, "AttestDraft")

	r := writeTwice(t, h, "AttestDraft", "POST", path, secretAttest, "a1", body, 201)
	m := r.json(t)
	if m["attestation_id"] != sampleAttestation.ID || m["subject"] != "draft_rev" || m["repo"] != "hum" || m["draft_id"] != sampleAttestation.DraftID ||
		m["rev"] != float64(2) || m["ref"] != "main" || m["base_seq"] != float64(7) || m["status"] != "pass" || m["view_hash"] != hashStr(vh) ||
		m["self_reported"] != false || m["current"] != true || m["url"] != "https://ci.example/1" || m["summary"] != "ok" ||
		m["created_at"] != "2026-12-19T10:00:00Z" || m["reporter"] != "app:ci" {
		t.Fatalf("attestation: %s", r.body)
	}
	// Core's refusals pass through and, being final, are stored.
	gone := writeTwice(t, h, "AttestDraft", "POST", "/api/v1/drafts/d_gone/attestations", secretAttest, "a2", body, 404)
	gone.errObj(t, 404, apierr.NotFound)
	other := map[string]any{"rev": 2, "check": "ci:unit", "status": "pass", "watch": []string{"/other/"}}
	forb := writeTwice(t, h, "AttestDraft", "POST", path, secretAttest, "a3", other, 403)
	if d := forb.errObj(t, 403, apierr.PathForbidden)["details"].(map[string]any); d["path"] != "/other/" || d["need"] != "attest" {
		t.Fatalf("details %v", d)
	}
}

func TestAttestVersionHandler(t *testing.T) {
	h, fa := newAttestHarness(t)
	fa.version = func(c core.Caller, req core.AttestVersionRequest) (core.Attestation, error) {
		if req.Version == "main@99" {
			return core.Attestation{}, &core.Error{Code: apierr.NotFound, Message: "version main@99 does not exist"}
		}
		if req.ViewHash != nil {
			return core.Attestation{}, &core.Error{Code: apierr.InvalidArgument, Message: "view_hash differs", Details: map[string]any{"field": "view_hash"}}
		}
		return core.Attestation{ID: "at_01JFR3ZB8W1V2Q6X7Y8Z9A0B1D", Subject: core.AttestRefSeq, Repo: "hum", Ref: "main", BaseSeq: 12,
			Check: req.Check, Watch: req.Watch, Status: req.Status, Reporter: c.Principal, KeyID: c.KeyID, CreatedAt: t0, Current: true}, nil
	}
	body := map[string]any{"version": "main@12", "check": "ci:build", "status": "fail", "watch": []string{"/hum/"}}
	for _, b := range []map[string]any{
		{"check": "c", "status": "pass", "watch": []string{"/hum/"}},
		{"version": "main", "check": "c", "status": "pass", "watch": []string{"/hum/"}},
		{"version": "draft/d_x", "check": "c", "status": "pass", "watch": []string{"/hum/"}},
		{"version": "main@1", "check": "c", "status": "pass", "watch": []string{}},
	} {
		h.do("POST", "/api/v1/attestations", secretAttest, "v0", b).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("POST", "/api/v1/attestations", secretReadOnly, "v0", body).errObj(t, 403, apierr.OpForbidden)
	noCall(t, h, "AttestVersion")

	r := writeTwice(t, h, "AttestVersion", "POST", "/api/v1/attestations", secretAttest, "v1", body, 201)
	m := r.json(t)
	if m["subject"] != "ref_seq" || m["draft_id"] != nil || m["rev"] != nil || m["base_seq"] != float64(12) || m["status"] != "fail" ||
		m["view_hash"] != nil || m["url"] != nil || m["summary"] != nil {
		t.Fatalf("attestation: %s", r.body)
	}
	h.do("POST", "/api/v1/attestations", secretAttest, "v2", map[string]any{"version": "main@99", "check": "c", "status": "pass", "watch": []string{"/hum/"}}).
		errObj(t, 404, apierr.NotFound)
	d := h.do("POST", "/api/v1/attestations", secretAttest, "v3", map[string]any{"version": "main@1", "check": "c", "status": "pass",
		"watch": []string{"/hum/"}, "view_hash": hashStr(hashOf(1))}).errObj(t, 400, apierr.InvalidArgument)["details"].(map[string]any)
	if d["field"] != "view_hash" {
		t.Fatalf("details %v", d)
	}
}

func TestListAttestationsHandlers(t *testing.T) {
	h, fa := newAttestHarness(t)
	fa.listDraft = func(c core.Caller, req core.DraftAttestationsRequest) ([]core.Attestation, error) {
		if req.DraftID == "d_gone" {
			return nil, &core.Error{Code: apierr.NotFound, Message: "draft d_gone not found"}
		}
		if req.Rev == 1 {
			return nil, nil
		}
		old := sampleAttestation
		old.Current = false
		return []core.Attestation{sampleAttestation, old}, nil
	}
	fa.listVer = func(c core.Caller, req core.VersionAttestationsRequest) ([]core.Attestation, error) {
		if req.Version == "main@99" {
			return nil, &core.Error{Code: apierr.NotFound, Message: "version main@99 does not exist"}
		}
		if req.Check != "ci:unit" {
			t.Errorf("check %q", req.Check)
		}
		return []core.Attestation{{ID: "at_01JFR3ZB8W1V2Q6X7Y8Z9A0B1D", Subject: core.AttestRefSeq, Repo: "hum", Ref: "main", BaseSeq: 3,
			Check: "ci:unit", Watch: []string{"/hum/"}, Status: core.AttestPass, CreatedAt: t0, Current: true}}, nil
	}

	r := h.do("GET", "/api/v1/drafts/d_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C/attestations?all=true", secretReadOnly, "", nil)
	list := r.json(t)["attestations"].([]any)
	if r.status != 200 || len(list) != 2 || list[0].(map[string]any)["current"] != true || list[1].(map[string]any)["current"] != false {
		t.Fatalf("draft list: %d %s", r.status, r.body)
	}
	if r := h.do("GET", "/api/v1/drafts/d_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C/attestations?rev=1", secretReadOnly, "", nil); r.status != 200 || string(r.body) != `{"attestations":[]}` {
		t.Fatalf("empty: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/drafts/d_x/attestations?rev=0", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/drafts/d_x/attestations?all=maybe", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/drafts/d_gone/attestations", secretReadOnly, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", "/api/v1/drafts/d_x/attestations", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)

	r = h.do("GET", "/api/v1/attestations?version=main@3&check=ci:unit", secretReadOnly, "", nil)
	if list := r.json(t)["attestations"].([]any); r.status != 200 || len(list) != 1 || list[0].(map[string]any)["subject"] != "ref_seq" {
		t.Fatalf("version list: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/attestations", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/attestations?version=main", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/attestations?version=main@3&check=", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/attestations?version=main@99&check=ci:unit", secretReadOnly, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", "/api/v1/attestations?version=main@3", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
}

func TestListPointersHandler(t *testing.T) {
	h, fa := newAttestHarness(t)
	fa.listPoints = func(c core.Caller, repo string) ([]core.Pointer, error) {
		if repo == "gone" {
			return nil, &core.Error{Code: apierr.NotFound, Message: "repo gone not found"}
		}
		if repo == "empty" {
			return nil, nil
		}
		return []core.Pointer{{Repo: "hum", Name: "main-green", Kind: core.PointerGreen, Ref: "main", Seq: 41, MovedBy: "app:humd",
			Attestations: []string{"at_01JFR3ZB8W1V2Q6X7Y8Z9A0B1D"}, MovedAt: t0}}, nil
	}
	r := h.do("GET", "/api/v1/pointers", secretReadOnly, "", nil)
	if r.status != 200 || string(r.body) != `{"pointers":[{"repo":"hum","name":"main-green","kind":"green","ref":"main","seq":41,"moved_by":"app:humd","attestations":["at_01JFR3ZB8W1V2Q6X7Y8Z9A0B1D"],"moved_at":"2026-12-19T10:00:00Z"}]}` {
		t.Fatalf("pointers: %d %s", r.status, r.body)
	}
	if r := h.do("GET", "/api/v1/pointers?repo=empty", secretReadOnly, "", nil); r.status != 200 || string(r.body) != `{"pointers":[]}` {
		t.Fatalf("empty: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/pointers?repo=gone", secretReadOnly, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", "/api/v1/pointers?repo=Bad!", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/pointers", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
}
