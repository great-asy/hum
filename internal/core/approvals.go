package core

import (
	"context"
	"time"
)

// Review approvals per file (14.3, 6.6, v0.3, DECISIONS D52). Approvals
// record and report; nothing here gates a merge until review rules land
// (14.1, v0.5). Approvals is not part of Service, like Attestations and
// Purger: a core built without it answers the three routes with 503
// UNAVAILABLE, and adding it does not break the fakes that implement
// Service.

// ReviewDecision mirrors approvals.decision. The API uses the strings
// approve and request_changes.
type ReviewDecision int16

const (
	DecisionApprove        ReviewDecision = 1
	DecisionRequestChanges ReviewDecision = 2
)

// ReviewerKind mirrors approvals.reviewer_kind. The API uses person and
// agent; a session key reviews as an agent, every other key as a person.
// Future human_only rules count only ReviewerPerson (14.1).
type ReviewerKind int16

const (
	ReviewerPerson ReviewerKind = 1
	ReviewerAgent  ReviewerKind = 2
)

// Limits of POST /drafts/{id}/approvals (openapi ApproveRequest).
const (
	ApprovalPathsMax   = 1000 // entries of paths
	ApprovalCommentMax = 4000 // characters of comment
)

// ApprovedFile is one file of a decision: the content the reviewer saw
// (nil for a deletion) and whether the draft's file has that content now.
type ApprovedFile struct {
	Path    string
	Blob    *Hash
	Current bool // computed on read, never stored
}

// Approval is one approvals row as shown to callers.
type Approval struct {
	ID           string // ap_ + ULID
	DraftID      string
	Rev          int
	Decision     ReviewDecision
	Reviewer     EventActor // taken from the key at review time
	ReviewerKind ReviewerKind
	Files        []ApprovedFile // sorted by path; only files the caller may read
	Comment      string         // "" when none
	CreatedAt    time.Time
}

// ApproveRequest is POST /drafts/{id}/approvals.
type ApproveRequest struct {
	DraftID string
	// Rev must be the draft's current revision (REV_MISMATCH otherwise).
	Rev      int
	Decision ReviewDecision
	// Paths are the files to decide on; empty means every file the
	// revision changes against its base. A path outside those is
	// INVALID_ARGUMENT.
	Paths   []string
	Comment string
	Idem    *Idempotency
}

// ListApprovalsRequest is GET /drafts/{id}/approvals.
type ListApprovalsRequest struct {
	DraftID string
	Page    Page
}

// ApprovalPage is one page of a draft's decisions, newest first.
type ApprovalPage struct {
	Approvals  []Approval
	NextCursor string
}

// ReviewMark is one reviewer's decision on one file (openapi ReviewMark).
type ReviewMark struct {
	ApprovalID   string
	Reviewer     EventActor
	ReviewerKind ReviewerKind
	Rev          int // revision the decision was made on
	Comment      string
	CreatedAt    time.Time
}

// FileReview is the review state of one file of the current revision.
type FileReview struct {
	Path string
	Blob *Hash // current content; nil when the revision deletes the file
	// ApprovedBy: approvals of the current content, newest first, one per
	// reviewer.
	ApprovedBy []ReviewMark
	// Stale: approvals of other content of this file, newest first, one
	// per reviewer, without reviewers who also approved the current
	// content.
	Stale []ReviewMark
	// ChangesRequested: open requests for changes, newest first, one per
	// reviewer; a request is open until the same reviewer approves the
	// file in a later decision.
	ChangesRequested []ReviewMark
}

// ReviewStatus is GET /drafts/{id}/review-status. Rules is not modelled:
// it is always null in v0.3.
type ReviewStatus struct {
	DraftID string
	Rev     int
	Files   []FileReview // sorted by path; only files the caller may read
}

// Approvals records and reports review decisions (14.3, D52).
//
// Reads need op read and a draft the caller may see (GetDraft's rule; a
// draft it may not see is NOT_FOUND); files the caller cannot read are
// left out and not counted.
type Approvals interface {
	// Approve records one decision on files of the draft's current
	// revision, each bound to the file's content hash at that revision.
	// Checks, in order: op review (OP_FORBIDDEN), the draft visible
	// (NOT_FOUND), the caller's principal is not the draft's owner
	// (OP_FORBIDDEN, need review), the draft open or conflicted
	// (DRAFT_CLOSED), Rev current (REV_MISMATCH), every selected path
	// readable (PATH_FORBIDDEN, or NOT_FOUND on a concealed level) and
	// changed by the revision (INVALID_ARGUMENT). One transaction writes
	// the row, one approval.added event, the audit entry (draft.approve or
	// draft.request_changes) and the idempotency record.
	Approve(ctx context.Context, c Caller, req ApproveRequest) (Approval, error)

	// ListApprovals lists a draft's decisions on every revision, newest
	// first, with Current computed against the draft's files now.
	// Decisions whose files are all unreadable to the caller are left out.
	ListApprovals(ctx context.Context, c Caller, req ListApprovalsRequest) (ApprovalPage, error)

	// ReviewStatus reports, per file the current revision changes, who
	// approved the current content, whose approvals went stale and who
	// asked for changes.
	ReviewStatus(ctx context.Context, c Caller, draftID string) (ReviewStatus, error)
}

// ApprovalAddedData is the data of approval.added (D52). Delivered like the
// draft's other events (D38) on the decided paths; Paths is cut to what the
// receiving key may read.
type ApprovalAddedData struct {
	ApprovalID   string
	DraftID      string
	Rev          int
	Decision     ReviewDecision
	ReviewerKind ReviewerKind
	Paths        []string
}

// ReviewQueueState is GET /review-queue's state (D53).
type ReviewQueueState int

const (
	// QueueNeedsMe (the default, "needs_me") lists only drafts with at
	// least one file in ToReview.
	QueueNeedsMe ReviewQueueState = iota
	// QueueAll ("all") lists every draft the key may review.
	QueueAll
)

// ReviewQueueRequest is GET /review-queue.
type ReviewQueueRequest struct {
	State ReviewQueueState
	// Prefix keeps drafts with a declared path or a changed file under
	// it; "" for every draft.
	Prefix string
	Page   Page
}

// ReviewQueueItem is one draft of the queue (openapi ReviewQueueItem). The
// reviewer is the caller's principal and session (D52); counts and
// ToReview cover only files the current revision changes that the key may
// read.
type ReviewQueueItem struct {
	Draft Draft // without Files
	Files int
	// ToReview: files on which this reviewer has neither approved the
	// current content nor an open request for changes made on it; sorted.
	ToReview             []string
	ApprovedByMe         int
	ChangesRequestedByMe int
	// LastDecisionAt: this reviewer's newest decision on the draft (one
	// that names a file the key may read); nil when none.
	LastDecisionAt *time.Time
}

// ReviewQueuePage is one page of the queue, newest draft activity first.
type ReviewQueuePage struct {
	Items      []ReviewQueueItem
	NextCursor string
}

// ReviewQueuer lists the drafts that wait for the caller's review (D53).
// Like Approvals it is optional: a core without it answers GET
// /review-queue with 503 UNAVAILABLE.
type ReviewQueuer interface {
	// ReviewQueue lists open or conflicted normal drafts of other
	// principals, on all of whose paths (declared scope and changed files)
	// the key holds review and that the key may see (canSeeDraft: levels,
	// agent conditions). A key without review is OP_FORBIDDEN.
	ReviewQueue(ctx context.Context, c Caller, req ReviewQueueRequest) (ReviewQueuePage, error)
}
