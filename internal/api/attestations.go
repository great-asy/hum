package api

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Verification evidence and the green line (9.2, 14.6, 14.7, D44). Who may
// report, the one-repo rule of watch, view_hash and `current` are core's
// (core.Attestations, core.Pointers); the HTTP layer checks x-hum-ops and
// the shapes of api/openapi.yaml.

// mainSeqParamRE is the version pattern of the attestation routes.
var mainSeqParamRE = regexp.MustCompile(`^main@[0-9]+$`)

func fieldArg(field, msg string) error {
	return &core.Error{Code: apierr.InvalidArgument, Message: msg, Details: map[string]any{"field": field}}
}

func parseAttestStatus(s *string) (core.AttestStatus, error) {
	if s == nil {
		return 0, fieldArg("status", "status is required")
	}
	switch *s {
	case "pass":
		return core.AttestPass, nil
	case "fail":
		return core.AttestFail, nil
	case "error":
		return core.AttestError, nil
	case "skipped":
		return core.AttestSkipped, nil
	}
	return 0, fieldArg("status", "status must be pass, fail, error or skipped")
}

func attestStatusStr(s core.AttestStatus) string {
	switch s {
	case core.AttestPass:
		return "pass"
	case core.AttestFail:
		return "fail"
	case core.AttestError:
		return "error"
	case core.AttestSkipped:
		return "skipped"
	}
	return ""
}

func attestSubjectStr(s core.AttestSubject) string {
	switch s {
	case core.AttestDraftRev:
		return "draft_rev"
	case core.AttestRefSeq:
		return "ref_seq"
	case core.AttestMergeView:
		return "merge_view"
	}
	return ""
}

func pointerKindStr(k core.PointerKind) string {
	switch k {
	case core.PointerGreen:
		return "green"
	case core.PointerTag:
		return "tag"
	}
	return ""
}

// attestBody is the part shared by AttestDraftRequest and
// AttestVersionRequest.
type attestBody struct {
	Check    *string  `json:"check"`
	Status   *string  `json:"status"`
	Watch    []string `json:"watch"`
	ViewHash *string  `json:"view_hash"`
	URL      string   `json:"url"`
	Summary  string   `json:"summary"`
}

type attestFields struct {
	check    string
	status   core.AttestStatus
	watch    []string
	viewHash *core.Hash
}

func (b attestBody) parse() (attestFields, error) {
	var f attestFields
	if b.Check == nil || *b.Check == "" || len(*b.Check) > core.AttestCheckNameMax {
		return f, fieldArg("check", "check is required, 1 to 100 bytes")
	}
	st, err := parseAttestStatus(b.Status)
	if err != nil {
		return f, err
	}
	if len(b.Watch) == 0 || len(b.Watch) > core.AttestWatchMax {
		return f, fieldArg("watch", "watch must have 1 to 100 entries")
	}
	vh, err := optHash("view_hash", b.ViewHash)
	if err != nil {
		return f, fieldArg("view_hash", err.Error())
	}
	if len(b.URL) > core.AttestURLMax {
		return f, fieldArg("url", "url is longer than 2048 bytes")
	}
	if b.URL != "" {
		if u, err := url.Parse(b.URL); err != nil || u.Scheme == "" {
			return f, fieldArg("url", "url must be an absolute URI")
		}
	}
	if utf8.RuneCountInString(b.Summary) > core.AttestSummaryMax {
		return f, fieldArg("summary", "summary is longer than 200 characters")
	}
	return attestFields{check: *b.Check, status: st, watch: b.Watch, viewHash: vh}, nil
}

type attestDraftReq struct {
	Rev *int `json:"rev"`
	attestBody
}

func (rc *reqCtx) attestDraft() (writeOp, error) {
	var req attestDraftReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Rev == nil || *req.Rev < 1 {
		return writeOp{}, fieldArg("rev", "rev is required, 1 or more")
	}
	f, err := req.parse()
	if err != nil {
		return writeOp{}, err
	}
	in := core.AttestDraftRequest{DraftID: rc.r.PathValue("draft_id"), Rev: *req.Rev, Check: f.check, Status: f.status,
		Watch: f.watch, ViewHash: f.viewHash, URL: req.URL, Summary: req.Summary}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.AttestDraft(ctx, rc.caller, in)
		},
		wire: wireAs(func(a core.Attestation) any { return toAttestation(a) }),
	}, nil
}

type attestVersionReq struct {
	Version *string `json:"version"`
	attestBody
}

func (rc *reqCtx) attestVersion() (writeOp, error) {
	var req attestVersionReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Version == nil || !mainSeqParamRE.MatchString(*req.Version) {
		return writeOp{}, fieldArg("version", "version is required and must be main@N")
	}
	f, err := req.parse()
	if err != nil {
		return writeOp{}, err
	}
	in := core.AttestVersionRequest{Version: *req.Version, Check: f.check, Status: f.status,
		Watch: f.watch, ViewHash: f.viewHash, URL: req.URL, Summary: req.Summary}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.AttestVersion(ctx, rc.caller, in)
		},
		wire: wireAs(func(a core.Attestation) any { return toAttestation(a) }),
	}, nil
}

func (rc *reqCtx) listDraftAttestations() (int, any, error) {
	q := rc.r.URL.Query()
	rev, err := intParam(q, "rev", 0, 1, 1<<31-1)
	if err != nil {
		return 0, nil, err
	}
	all, err := boolParam(q, "all", false)
	if err != nil {
		return 0, nil, err
	}
	as, err := rc.s.core.DraftAttestations(rc.r.Context(), rc.caller, core.DraftAttestationsRequest{DraftID: rc.r.PathValue("draft_id"), Rev: rev, All: all})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toAttestationList(as), nil
}

func (rc *reqCtx) listVersionAttestations() (int, any, error) {
	q := rc.r.URL.Query()
	v, err := required(q, "version")
	if err != nil {
		return 0, nil, err
	}
	if !mainSeqParamRE.MatchString(v) {
		return 0, nil, badArg("query parameter version must be main@N")
	}
	check := q.Get("check")
	if _, set := q["check"]; set && (check == "" || len(check) > core.AttestCheckNameMax) {
		return 0, nil, badArg("query parameter check must be 1 to 100 bytes")
	}
	as, err := rc.s.core.VersionAttestations(rc.r.Context(), rc.caller, core.VersionAttestationsRequest{Version: v, Check: check})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toAttestationList(as), nil
}

func (rc *reqCtx) listPointers() (int, any, error) {
	q := rc.r.URL.Query()
	repo := q.Get("repo")
	if _, set := q["repo"]; set {
		if err := validRepoName("repo", repo); err != nil {
			return 0, nil, err
		}
	}
	ps, err := rc.s.core.ListPointers(rc.r.Context(), rc.caller, repo)
	if err != nil {
		return 0, nil, err
	}
	out := wirePointerList{Pointers: make([]wirePointer, 0, len(ps))}
	for _, p := range ps {
		out.Pointers = append(out.Pointers, wirePointer{Repo: p.Repo, Name: p.Name, Kind: pointerKindStr(p.Kind), Ref: p.Ref, Seq: p.Seq,
			MovedBy: p.MovedBy, Attestations: nonNil(p.Attestations), MovedAt: timeStr(p.MovedAt)})
	}
	return http.StatusOK, out, nil
}

// wireAttestation is openapi Attestation.
type wireAttestation struct {
	ID           string   `json:"attestation_id"`
	Subject      string   `json:"subject"`
	Repo         string   `json:"repo"`
	DraftID      *string  `json:"draft_id"`
	Rev          *int     `json:"rev"`
	Ref          string   `json:"ref"`
	BaseSeq      int64    `json:"base_seq"`
	Check        string   `json:"check"`
	Status       string   `json:"status"`
	Watch        []string `json:"watch"`
	ViewHash     *string  `json:"view_hash"`
	Reporter     string   `json:"reporter"`
	KeyID        string   `json:"key_id"`
	SelfReported bool     `json:"self_reported"`
	URL          *string  `json:"url"`
	Summary      *string  `json:"summary"`
	Current      bool     `json:"current"`
	CreatedAt    string   `json:"created_at"`
}

type wireAttestationList struct {
	Attestations []wireAttestation `json:"attestations"`
}

// wirePointer is openapi Pointer.
type wirePointer struct {
	Repo         string   `json:"repo"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Ref          string   `json:"ref"`
	Seq          int64    `json:"seq"`
	MovedBy      string   `json:"moved_by"`
	Attestations []string `json:"attestations"`
	MovedAt      string   `json:"moved_at"`
}

type wirePointerList struct {
	Pointers []wirePointer `json:"pointers"`
}

func toAttestation(a core.Attestation) wireAttestation {
	return wireAttestation{
		ID: a.ID, Subject: attestSubjectStr(a.Subject), Repo: a.Repo, DraftID: strPtr(a.DraftID), Rev: intPtr(a.DraftRev),
		Ref: a.Ref, BaseSeq: a.BaseSeq, Check: a.Check, Status: attestStatusStr(a.Status), Watch: nonNil(a.Watch),
		ViewHash: hashPtr(a.ViewHash), Reporter: a.Reporter, KeyID: a.KeyID, SelfReported: a.SelfReported,
		URL: strPtr(a.URL), Summary: strPtr(a.Summary), Current: a.Current, CreatedAt: timeStr(a.CreatedAt),
	}
}

func toAttestationList(as []core.Attestation) wireAttestationList {
	out := wireAttestationList{Attestations: make([]wireAttestation, 0, len(as))}
	for _, a := range as {
		out.Attestations = append(out.Attestations, toAttestation(a))
	}
	return out
}
