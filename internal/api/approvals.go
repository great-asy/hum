package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
)

// Review approvals (14.3, DECISIONS D52): POST and GET
// /drafts/{draft_id}/approvals and GET /drafts/{draft_id}/review-status.
// The HTTP layer checks x-hum-ops and the request's shape; who may review
// or see the draft, self-review, the revision and the files are core's
// (core.Approvals).

// approvalsOf returns c's review surface, or nil when the core was built
// without it; the three routes then answer 503 UNAVAILABLE.
func approvalsOf(c Core) core.Approvals {
	a, _ := c.(core.Approvals)
	return a
}

type approveReq struct {
	Rev      *int     `json:"rev"`
	Decision *string  `json:"decision"`
	Paths    []string `json:"paths"`
	Comment  *string  `json:"comment"`
}

func parseDecision(s string) (core.ReviewDecision, error) {
	switch s {
	case "approve":
		return core.DecisionApprove, nil
	case "request_changes":
		return core.DecisionRequestChanges, nil
	}
	return 0, fmt.Errorf("decision %q must be approve or request_changes", s)
}

func decisionStr(d core.ReviewDecision) string {
	if d == core.DecisionRequestChanges {
		return "request_changes"
	}
	return "approve"
}

func reviewerKindStr(k core.ReviewerKind) string {
	if k == core.ReviewerAgent {
		return "agent"
	}
	return "person"
}

func (rc *reqCtx) approveDraftFiles() (writeOp, error) {
	if rc.s.approvals == nil {
		return rc.approvalsWriteOff()
	}
	var req approveReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Rev == nil || *req.Rev < 1 {
		return writeOp{}, badArg("rev is required (1 or more)")
	}
	if req.Decision == nil {
		return writeOp{}, badArg("decision is required (approve or request_changes)")
	}
	dec, err := parseDecision(*req.Decision)
	if err != nil {
		return writeOp{}, badArg(err.Error())
	}
	if req.Paths != nil && len(req.Paths) == 0 {
		return writeOp{}, badArg("paths must list at least one file when given; leave it out for every file")
	}
	if len(req.Paths) > core.ApprovalPathsMax {
		return writeOp{}, badArg(fmt.Sprintf("at most %d paths", core.ApprovalPathsMax))
	}
	for i, p := range req.Paths {
		if !strings.HasPrefix(p, "/") {
			return writeOp{}, badArg(fmt.Sprintf("paths[%d] must be an absolute path starting with /", i))
		}
	}
	in := core.ApproveRequest{DraftID: rc.r.PathValue("draft_id"), Rev: *req.Rev, Decision: dec, Paths: req.Paths}
	if req.Comment != nil {
		if utf8.RuneCountInString(*req.Comment) > core.ApprovalCommentMax {
			return writeOp{}, badArg(fmt.Sprintf("comment is longer than %d characters", core.ApprovalCommentMax))
		}
		in.Comment = *req.Comment
	}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.approvals.Approve(ctx, rc.caller, in)
		},
		wire: wireAs(func(a core.Approval) any { return toApproval(a) }),
	}, nil
}

func (rc *reqCtx) listDraftApprovals() (int, any, error) {
	if rc.s.approvals == nil {
		return rc.approvalsOff()
	}
	page, err := pageParams(rc.r.URL.Query())
	if err != nil {
		return 0, nil, err
	}
	res, err := rc.s.approvals.ListApprovals(rc.r.Context(), rc.caller, core.ListApprovalsRequest{DraftID: rc.r.PathValue("draft_id"), Page: page})
	if err != nil {
		return 0, nil, err
	}
	out := wireApprovalList{Approvals: make([]wireApproval, 0, len(res.Approvals)), NextCursor: cursor(res.NextCursor)}
	for _, a := range res.Approvals {
		out.Approvals = append(out.Approvals, toApproval(a))
	}
	return http.StatusOK, out, nil
}

func (rc *reqCtx) getReviewStatus() (int, any, error) {
	if rc.s.approvals == nil {
		return rc.approvalsOff()
	}
	st, err := rc.s.approvals.ReviewStatus(rc.r.Context(), rc.caller, rc.r.PathValue("draft_id"))
	if err != nil {
		return 0, nil, err
	}
	out := wireReviewStatus{DraftID: st.DraftID, Rev: st.Rev, Files: make([]wireFileReview, 0, len(st.Files))}
	for _, f := range st.Files {
		out.Files = append(out.Files, wireFileReview{Path: f.Path, Blob: hashPtr(f.Blob),
			ApprovedBy: toMarks(f.ApprovedBy), Stale: toMarks(f.Stale), ChangesRequested: toMarks(f.ChangesRequested)})
	}
	return http.StatusOK, out, nil
}

// wireEventActor is openapi EventActor. actor_kind is left out, as in
// events, until the v0.3 actor fields land (D51).
type wireEventActor struct {
	Principal string            `json:"principal"`
	OnBehalf  *string           `json:"on_behalf"`
	KeyID     *string           `json:"key_id"`
	Session   *string           `json:"session"`
	Runtime   *string           `json:"runtime"`
	Model     *string           `json:"model"`
	Ticket    *string           `json:"ticket"`
	Labels    map[string]string `json:"labels,omitempty"`
}

func toEventActor(a core.EventActor) wireEventActor {
	return wireEventActor{Principal: a.Principal, OnBehalf: strPtr(a.OnBehalfOf), KeyID: strPtr(a.KeyID), Session: strPtr(a.Session),
		Runtime: strPtr(a.Runtime), Model: strPtr(a.Model), Ticket: strPtr(a.Ticket), Labels: a.Labels}
}

type wireApprovedFile struct {
	Path    string  `json:"path"`
	Blob    *string `json:"blob"`
	Current bool    `json:"current"`
}

type wireApproval struct {
	ApprovalID   string             `json:"approval_id"`
	DraftID      string             `json:"draft_id"`
	Rev          int                `json:"rev"`
	Decision     string             `json:"decision"`
	Reviewer     wireEventActor     `json:"reviewer"`
	ReviewerKind string             `json:"reviewer_kind"`
	Files        []wireApprovedFile `json:"files"`
	Comment      *string            `json:"comment"`
	CreatedAt    string             `json:"created_at"`
}

func toApproval(a core.Approval) wireApproval {
	out := wireApproval{ApprovalID: a.ID, DraftID: a.DraftID, Rev: a.Rev, Decision: decisionStr(a.Decision),
		Reviewer: toEventActor(a.Reviewer), ReviewerKind: reviewerKindStr(a.ReviewerKind),
		Files: make([]wireApprovedFile, 0, len(a.Files)), Comment: strPtr(a.Comment), CreatedAt: timeStr(a.CreatedAt)}
	for _, f := range a.Files {
		out.Files = append(out.Files, wireApprovedFile{Path: f.Path, Blob: hashPtr(f.Blob), Current: f.Current})
	}
	return out
}

type wireApprovalList struct {
	Approvals  []wireApproval `json:"approvals"`
	NextCursor *string        `json:"next_cursor"`
}

type wireReviewMark struct {
	ApprovalID   string         `json:"approval_id"`
	Reviewer     wireEventActor `json:"reviewer"`
	ReviewerKind string         `json:"reviewer_kind"`
	Rev          int            `json:"rev"`
	Comment      *string        `json:"comment"`
	CreatedAt    string         `json:"created_at"`
}

func toMarks(in []core.ReviewMark) []wireReviewMark {
	out := make([]wireReviewMark, 0, len(in))
	for _, m := range in {
		out = append(out, wireReviewMark{ApprovalID: m.ApprovalID, Reviewer: toEventActor(m.Reviewer), ReviewerKind: reviewerKindStr(m.ReviewerKind),
			Rev: m.Rev, Comment: strPtr(m.Comment), CreatedAt: timeStr(m.CreatedAt)})
	}
	return out
}

type wireFileReview struct {
	Path             string           `json:"path"`
	Blob             *string          `json:"blob"`
	ApprovedBy       []wireReviewMark `json:"approved_by"`
	Stale            []wireReviewMark `json:"stale"`
	ChangesRequested []wireReviewMark `json:"changes_requested"`
}

// wireReviewStatus is openapi ReviewStatus; rules is always null in v0.3.
type wireReviewStatus struct {
	DraftID string           `json:"draft_id"`
	Rev     int              `json:"rev"`
	Files   []wireFileReview `json:"files"`
	Rules   *struct{}        `json:"rules"`
}
