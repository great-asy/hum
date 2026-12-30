package clienttest

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
)

// Review approvals (14.3, D52): POST and GET /drafts/{id}/approvals and GET
// /drafts/{id}/review-status, in the shapes internal/api renders them.
//
// The fake key owns every draft it opens, and D52 forbids reviewing one's
// own draft, so POST answers 403 OP_FORBIDDEN (need review) until
// ReviewAs names another principal to review as.

type approval struct {
	id       string
	rev      int
	decision string
	reviewer string
	files    map[string]string // path -> blob, "" for a deletion
	comment  string
	at       string
}

// SetReviewAs makes the fake key review drafts as principal (D52: not the
// draft's owner, "user:tester"); "" restores the default, under which every
// review is refused as self-review.
func (s *Server) SetReviewAs(principal string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reviewAs = principal
}

func (s *Server) approvalsRoute(w http.ResponseWriter, r *http.Request, d *draft, action string, body []byte) {
	switch {
	case r.Method == http.MethodPost && action == "approvals":
		s.approve(w, d, body)
	case r.Method == http.MethodGet && action == "approvals":
		list := make([]any, 0, len(s.approvals[d.id]))
		for i := len(s.approvals[d.id]) - 1; i >= 0; i-- {
			list = append(list, s.approvalJSON(d, s.approvals[d.id][i]))
		}
		writeJSON(w, 200, map[string]any{"approvals": list, "next_cursor": nil})
	case r.Method == http.MethodGet && action == "review-status":
		writeJSON(w, 200, s.reviewStatus(d))
	default:
		s.writeError(w, 404, apierr.NotFound, "no route", nil)
	}
}

func (s *Server) approve(w http.ResponseWriter, d *draft, body []byte) {
	var req struct {
		Rev      *int     `json:"rev"`
		Decision string   `json:"decision"`
		Paths    []string `json:"paths"`
		Comment  string   `json:"comment"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Rev == nil || *req.Rev < 1 ||
		(req.Decision != "approve" && req.Decision != "request_changes") || (req.Paths != nil && len(req.Paths) == 0) {
		s.writeError(w, 400, apierr.InvalidArgument, "bad approval request", nil)
		return
	}
	if s.reviewAs == "" || s.reviewAs == "user:tester" {
		s.writeErrorDetails(w, 403, apierr.OpForbidden, "the draft's owner cannot review it", nil,
			map[string]any{"need": "review", "key_ops": append(s.ops(), "review")})
		return
	}
	if !d.live() {
		s.writeError(w, 409, apierr.DraftClosed, "draft is "+d.state, nil)
		return
	}
	if *req.Rev != d.rev {
		s.writeErrorDetails(w, 412, apierr.RevMismatch, "draft moved on", nil,
			map[string]any{"draft_id": d.id, "expected": *req.Rev, "current": d.rev})
		return
	}
	paths := req.Paths
	if len(paths) == 0 {
		for p := range d.changed {
			paths = append(paths, p)
		}
		if len(paths) == 0 {
			s.writeError(w, 400, apierr.InvalidArgument, "the revision changes no file", nil)
			return
		}
	}
	files := map[string]string{}
	for _, p := range paths {
		f, ok := d.changed[p]
		if !ok {
			s.writeError(w, 400, apierr.InvalidArgument, "the revision does not change "+p, nil)
			return
		}
		files[p] = f.newBlob
	}
	s.nextID++
	a := approval{id: fakeID("ap_", s.nextID), rev: d.rev, decision: req.Decision, reviewer: s.reviewAs,
		files: files, comment: req.Comment, at: "2026-12-18T01:00:00Z"}
	if s.approvals == nil {
		s.approvals = map[string][]approval{}
	}
	s.approvals[d.id] = append(s.approvals[d.id], a)
	writeJSON(w, 201, s.approvalJSON(d, a))
}

func (s *Server) reviewerJSON(a approval) map[string]any {
	return map[string]any{"principal": a.reviewer, "on_behalf": nil, "key_id": fakeKeyID, "session": nil,
		"runtime": nil, "model": nil, "ticket": nil}
}

func (s *Server) approvalJSON(d *draft, a approval) map[string]any {
	paths := make([]string, 0, len(a.files))
	for p := range a.files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	files := make([]any, 0, len(paths))
	for _, p := range paths {
		f, ok := d.changed[p]
		files = append(files, map[string]any{"path": p, "blob": nullable(a.files[p]), "current": ok && f.newBlob == a.files[p]})
	}
	return map[string]any{"approval_id": a.id, "draft_id": d.id, "rev": a.rev, "decision": a.decision,
		"reviewer": s.reviewerJSON(a), "reviewer_kind": "person", "files": files, "comment": nullable(a.comment), "created_at": a.at}
}

func (s *Server) mark(a approval) map[string]any {
	return map[string]any{"approval_id": a.id, "reviewer": s.reviewerJSON(a), "reviewer_kind": "person",
		"rev": a.rev, "comment": nullable(a.comment), "created_at": a.at}
}

// reviewStatus folds the decisions as pgcore does: oldest first, an
// approval closes the reviewer's request for changes, a request withdraws
// the reviewer's approval.
func (s *Server) reviewStatus(d *draft) map[string]any {
	paths := make([]string, 0, len(d.changed))
	for p := range d.changed {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	files := make([]any, 0, len(paths))
	for _, p := range paths {
		blob := d.changed[p].newBlob
		approved, stale, open := map[string]approval{}, map[string]approval{}, map[string]approval{}
		for _, a := range s.approvals[d.id] {
			seen, ok := a.files[p]
			if !ok {
				continue
			}
			if a.decision == "approve" {
				delete(open, a.reviewer)
				if seen == blob {
					approved[a.reviewer] = a
				} else {
					stale[a.reviewer] = a
				}
				continue
			}
			delete(approved, a.reviewer)
			delete(stale, a.reviewer)
			open[a.reviewer] = a
		}
		for who := range approved {
			delete(stale, who)
		}
		files = append(files, map[string]any{"path": p, "blob": nullable(blob),
			"approved_by": s.marks(approved), "stale": s.marks(stale), "changes_requested": s.marks(open)})
	}
	return map[string]any{"draft_id": d.id, "rev": d.rev, "files": files, "rules": nil}
}

func (s *Server) marks(m map[string]approval) []any {
	list := make([]approval, 0, len(m))
	for _, a := range m {
		list = append(list, a)
	}
	// ids grow with time in the fake: newest first is largest id first.
	sort.Slice(list, func(i, j int) bool { return strings.Compare(list[i].id, list[j].id) > 0 })
	out := make([]any, 0, len(list))
	for _, a := range list {
		out = append(out, s.mark(a))
	}
	return out
}
