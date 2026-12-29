package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

// Review approvals (14.3, D52): POST and GET /drafts/{id}/approvals and GET
// /drafts/{id}/review-status.

// ApproveRequest is the body of POST /drafts/{id}/approvals. Paths empty
// (nil) means every file the revision changes against its base.
type ApproveRequest struct {
	Rev      int      `json:"rev"`
	Decision string   `json:"decision"` // "approve" or "request_changes"
	Paths    []string `json:"paths,omitempty"`
	Comment  string   `json:"comment,omitempty"`
}

// EventActor is openapi EventActor: who made a decision or an event.
type EventActor struct {
	Principal string            `json:"principal"`
	OnBehalf  *string           `json:"on_behalf,omitempty"`
	KeyID     *string           `json:"key_id,omitempty"`
	Session   *string           `json:"session,omitempty"`
	Runtime   *string           `json:"runtime,omitempty"`
	Model     *string           `json:"model,omitempty"`
	Ticket    *string           `json:"ticket,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// ApprovedFile is one file of a decision. Blob is nil for a deletion;
// Current says the draft's file has that content now.
type ApprovedFile struct {
	Path    string  `json:"path"`
	Blob    *string `json:"blob"`
	Current bool    `json:"current"`
}

// Approval is one review decision (openapi Approval).
type Approval struct {
	ApprovalID   string         `json:"approval_id"`
	DraftID      string         `json:"draft_id"`
	Rev          int            `json:"rev"`
	Decision     string         `json:"decision"`
	Reviewer     EventActor     `json:"reviewer"`
	ReviewerKind string         `json:"reviewer_kind"` // "person" or "agent"
	Files        []ApprovedFile `json:"files"`
	Comment      *string        `json:"comment"`
	CreatedAt    string         `json:"created_at"`

	Raw json.RawMessage `json:"-"`
}

// ApprovalList is the body of GET /drafts/{id}/approvals, newest first.
type ApprovalList struct {
	Approvals  []Approval `json:"approvals"`
	NextCursor *string    `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// ReviewMark is one reviewer's decision on one file.
type ReviewMark struct {
	ApprovalID   string     `json:"approval_id"`
	Reviewer     EventActor `json:"reviewer"`
	ReviewerKind string     `json:"reviewer_kind"`
	Rev          int        `json:"rev"`
	Comment      *string    `json:"comment"`
	CreatedAt    string     `json:"created_at"`
}

// FileReview is one file of GET /drafts/{id}/review-status.
type FileReview struct {
	Path             string       `json:"path"`
	Blob             *string      `json:"blob"`
	ApprovedBy       []ReviewMark `json:"approved_by"`
	Stale            []ReviewMark `json:"stale"`
	ChangesRequested []ReviewMark `json:"changes_requested"`
}

// ReviewStatus is the body of GET /drafts/{id}/review-status. Rules is
// always null in v0.3.
type ReviewStatus struct {
	DraftID string          `json:"draft_id"`
	Rev     int             `json:"rev"`
	Files   []FileReview    `json:"files"`
	Rules   json.RawMessage `json:"rules"`

	Raw json.RawMessage `json:"-"`
}

// Approve records a review decision on files of the draft's current
// revision: POST /drafts/{id}/approvals (201).
func (c *Client) Approve(ctx context.Context, draftID string, r ApproveRequest, idemKey string) (*Approval, error) {
	var out Approval
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/approvals",
		body: r, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ListApprovals lists a draft's decisions, newest first: GET
// /drafts/{id}/approvals. limit 0 is the server default.
func (c *Client) ListApprovals(ctx context.Context, draftID, cursor string, limit int) (*ApprovalList, error) {
	q := url.Values{}
	setIf(q, "cursor", cursor)
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out ApprovalList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/drafts/" + url.PathEscape(draftID) + "/approvals", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ReviewStatus reports per file who approved the current content, whose
// approvals went stale and who asked for changes: GET
// /drafts/{id}/review-status.
func (c *Client) ReviewStatus(ctx context.Context, draftID string) (*ReviewStatus, error) {
	var out ReviewStatus
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/drafts/" + url.PathEscape(draftID) + "/review-status"}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}
