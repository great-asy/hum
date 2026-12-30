package api

import (
	"net/http"

	"github.com/airingursb/hum/internal/core"
)

// GET /review-queue (DECISIONS D53): the drafts that wait for the caller's
// review. The HTTP layer checks x-hum-ops and the parameters; which drafts
// the key may review, the reviewer's identity and the counts are core's
// (core.ReviewQueuer). A core without it answers 503 UNAVAILABLE.

func (rc *reqCtx) listReviewQueue() (int, any, error) {
	rq, ok := rc.s.core.(core.ReviewQueuer)
	if !ok {
		return rc.approvalsOff()
	}
	q := rc.r.URL.Query()
	var state core.ReviewQueueState
	switch raw := q.Get("state"); raw {
	case "", "needs_me":
		state = core.QueueNeedsMe
	case "all":
		state = core.QueueAll
	default:
		return 0, nil, badArg("state " + raw + " must be needs_me or all")
	}
	prefix := q.Get("prefix")
	if err := prefixParam("prefix", prefix); err != nil {
		return 0, nil, err
	}
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	res, err := rq.ReviewQueue(rc.r.Context(), rc.caller, core.ReviewQueueRequest{State: state, Prefix: prefix, Page: page})
	if err != nil {
		return 0, nil, err
	}
	out := wireReviewQueue{Items: make([]wireReviewQueueItem, 0, len(res.Items)), NextCursor: cursor(res.NextCursor)}
	for _, it := range res.Items {
		toReview := it.ToReview
		if toReview == nil {
			toReview = []string{}
		}
		out.Items = append(out.Items, wireReviewQueueItem{Draft: toDraft(it.Draft, false), Files: it.Files, ToReview: toReview,
			ApprovedByMe: it.ApprovedByMe, ChangesRequestedByMe: it.ChangesRequestedByMe, LastDecisionAt: timePtr(it.LastDecisionAt)})
	}
	return http.StatusOK, out, nil
}

// wireReviewQueueItem is openapi ReviewQueueItem.
type wireReviewQueueItem struct {
	Draft                wireDraft `json:"draft"`
	Files                int       `json:"files"`
	ToReview             []string  `json:"to_review"`
	ApprovedByMe         int       `json:"approved_by_me"`
	ChangesRequestedByMe int       `json:"changes_requested_by_me"`
	LastDecisionAt       *string   `json:"last_decision_at"`
}

// wireReviewQueue is openapi ReviewQueue.
type wireReviewQueue struct {
	Items      []wireReviewQueueItem `json:"items"`
	NextCursor *string               `json:"next_cursor"`
}
