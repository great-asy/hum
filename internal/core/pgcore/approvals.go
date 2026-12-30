package pgcore

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// Review approvals per file (14.3, 6.6, DECISIONS D52). A decision is one
// approvals row binding each decided file to its content hash at the
// revision the reviewer saw; whether it still holds is decided on read by
// comparing that hash with the draft's file now, so a new revision never
// touches the table.

var _ core.Approvals = (*Service)(nil)

// approvalRow is one approvals row as read back.
type approvalRow struct {
	id        string
	draftID   string
	rev       int
	decision  core.ReviewDecision
	kind      core.ReviewerKind
	reviewer  core.EventActor
	files     map[string]*core.Hash // path -> content (nil: deletion)
	comment   string
	createdAt time.Time
}

func wDecision(d core.ReviewDecision) string {
	if d == core.DecisionRequestChanges {
		return "request_changes"
	}
	return "approve"
}

func wReviewerKind(k core.ReviewerKind) string {
	if k == core.ReviewerAgent {
		return "agent"
	}
	return "person"
}

func reviewerKindOf(c core.Caller) core.ReviewerKind {
	if c.Kind == core.KeySession {
		return core.ReviewerAgent
	}
	return core.ReviewerPerson
}

// encodeApprovalFiles renders approvals.files: {path: "sha256:<hex>" | null}.
func encodeApprovalFiles(files []core.ApprovedFile) ([]byte, error) {
	m := make(map[string]*string, len(files))
	for _, f := range files {
		if f.Blob == nil {
			m[f.Path] = nil
			continue
		}
		s := "sha256:" + hex.EncodeToString(f.Blob[:])
		m[f.Path] = &s
	}
	return json.Marshal(m)
}

func decodeApprovalFiles(b []byte) (map[string]*core.Hash, error) {
	var m map[string]*string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	out := make(map[string]*core.Hash, len(m))
	for p, s := range m {
		if s == nil {
			out[p] = nil
			continue
		}
		raw, ok := strings.CutPrefix(*s, "sha256:")
		var h core.Hash
		if n, err := hex.Decode(h[:], []byte(raw)); !ok || err != nil || n != len(h) || len(raw) != 2*len(h) {
			return nil, fmt.Errorf("approvals.files[%q] = %q is not sha256:<hex>", p, *s)
		}
		out[p] = &h
	}
	return out, nil
}

func reviewDenied(c core.Caller, d draftRow) error {
	return withDetails(cerrf(apierr.OpForbidden, "draft %s belongs to %s; its owner cannot review it", d.id, d.owner),
		&core.PathForbiddenDetails{Need: core.OpReview, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops})
}

// Approve records one review decision (POST /drafts/{id}/approvals).
func (s *Service) Approve(ctx context.Context, c core.Caller, req core.ApproveRequest) (core.Approval, error) {
	action := "draft.approve"
	if req.Decision == core.DecisionRequestChanges {
		action = "draft.request_changes"
	}
	a, err := s.approve(ctx, c, req, action)
	if err != nil {
		s.auditDenied(ctx, c, action, "draft/"+req.DraftID, req.Idem, err)
	}
	return a, err
}

func (s *Service) approve(ctx context.Context, c core.Caller, req core.ApproveRequest, action string) (core.Approval, error) {
	var out core.Approval
	if err := denied(auth.CheckOp(scopeOf(c), string(core.OpReview))); err != nil {
		return out, err
	}
	if req.Decision != core.DecisionApprove && req.Decision != core.DecisionRequestChanges {
		return out, cerrf(apierr.InvalidArgument, "unknown review decision %d", req.Decision)
	}
	if req.Rev < 1 {
		return out, cerr(apierr.InvalidArgument, "rev must be 1 or more")
	}
	if len(req.Paths) > core.ApprovalPathsMax {
		return out, cerrf(apierr.InvalidArgument, "at most %d paths", core.ApprovalPathsMax)
	}
	if utf8.RuneCountInString(req.Comment) > core.ApprovalCommentMax {
		return out, cerrf(apierr.InvalidArgument, "comment is longer than %d characters", core.ApprovalCommentMax)
	}
	asked := make([]string, 0, len(req.Paths))
	for _, p := range req.Paths {
		n, err := normPath(p, false)
		if err != nil {
			return out, err
		}
		if !slices.Contains(asked, n) {
			asked = append(asked, n)
		}
	}
	now := s.now()
	err := s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		// Locked so the revision cannot move between the check and the
		// insert: the decision is on exactly the content of req.Rev.
		d, err := s.loadDraft(ctx, tx, req.DraftID, true)
		if err != nil {
			return err
		}
		if ok, err := s.canSeeDraft(ctx, tx, c, d); err != nil {
			return err
		} else if !ok {
			return cerrf(apierr.NotFound, "draft %s not found", req.DraftID)
		}
		// D52: no key of the owner's principal reviews the draft, its
		// session keys included (they carry the owner's principal).
		if c.Principal == d.owner {
			return reviewDenied(c, d)
		}
		if !live(d.state) {
			return closedErr(d)
		}
		if req.Rev != d.rev {
			return withDetails(cerrf(apierr.RevMismatch, "draft %s is at rev %d, not %d", d.id, d.rev, req.Rev),
				&core.RevMismatchDetails{DraftID: d.id, Expected: req.Rev, Current: d.rev})
		}
		ov, err := s.draftOverlay(ctx, tx, d, 0, "")
		if err != nil {
			return err
		}
		changed := make(map[string]*core.Hash, len(ov))
		for _, o := range ov {
			changed[o.path] = o.newBlob
		}
		paths := asked
		if len(paths) == 0 {
			if len(ov) == 0 {
				return cerrf(apierr.InvalidArgument, "draft %s rev %d changes no file; there is nothing to review", d.id, d.rev)
			}
			for _, o := range ov {
				paths = append(paths, o.path)
			}
		}
		ra, err := s.readAuthOn(ctx, tx, c)
		if err != nil {
			return err
		}
		// Read first, so a path the key may not read is refused as a read
		// would be, before anything about it (changed or not) is told.
		for _, p := range paths {
			if err := ra.deny(p, ra.file(p)); err != nil {
				return err
			}
		}
		files := make([]core.ApprovedFile, 0, len(paths))
		for _, p := range paths {
			blob, ok := changed[p]
			if !ok {
				return withDetails(cerrf(apierr.InvalidArgument, "draft %s rev %d does not change %s", d.id, d.rev, p),
					map[string]any{"field": "paths", "path": p})
			}
			files = append(files, core.ApprovedFile{Path: p, Blob: blob, Current: true})
		}
		slices.SortFunc(files, func(a, b core.ApprovedFile) int { return strings.Compare(a.Path, b.Path) })
		fj, err := encodeApprovalFiles(files)
		if err != nil {
			return internal(err, "encode approval files")
		}
		var labels []byte
		if len(c.Labels) > 0 {
			if labels, err = json.Marshal(c.Labels); err != nil {
				return internal(err, "encode reviewer labels")
			}
		}
		id := s.ids.New("ap")
		kind := reviewerKindOf(c)
		if _, err := tx.Exec(ctx, `INSERT INTO approvals (approval_id, draft_id, rev, reviewer, key_id, reviewer_kind, decision, files,
		    comment, agent_session, agent_runtime, agent_model, ticket, labels, created_at)
		  VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12, $13, $14::jsonb, $15)`,
			id, d.id, d.rev, c.Principal, c.KeyID, int16(kind), int16(req.Decision), string(fj),
			nullStr(req.Comment), nullStr(c.AgentSession), nullStr(c.AgentRuntime), nullStr(c.AgentModel), nullStr(c.Ticket),
			nullJSON(labels), now); err != nil {
			return internal(err, "insert approval")
		}
		out = core.Approval{ID: id, DraftID: d.id, Rev: d.rev, Decision: req.Decision, Reviewer: eventActorOf(c),
			ReviewerKind: kind, Files: files, Comment: req.Comment, CreatedAt: now}
		decided := make([]string, len(files))
		for i, f := range files {
			decided[i] = f.Path
		}
		// The event names the decided files, not the whole draft: a key
		// that can read none of them does not hear of the decision, and
		// the filter (D38) cuts data.paths to what the key may read.
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventApprovalAdded, refID: d.refID, draftID: d.id, paths: decided,
			payload: map[string]any{"approval_id": id, "draft_id": d.id, "rev": d.rev, "decision": wDecision(req.Decision),
				"reviewer_kind": wReviewerKind(kind), "paths": decided}}); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		a := auditFor(c, now, action, "draft/"+d.id, req.Idem)
		a.Detail = map[string]any{"approval_id": id, "rev": d.rev, "paths": decided}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	return out, err
}

func nullJSON(b []byte) *string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	return &s
}

func eventActorOf(c core.Caller) core.EventActor {
	return core.EventActor{Principal: c.Principal, KeyID: c.KeyID, Session: c.AgentSession, Runtime: c.AgentRuntime,
		Model: c.AgentModel, Ticket: c.Ticket, Labels: c.Labels}
}

// draftApprovals reads every decision on a draft, newest first.
func draftApprovals(ctx context.Context, tx q, draftID string) ([]approvalRow, error) {
	rows, err := tx.Query(ctx, `SELECT approval_id, draft_id, rev, reviewer, key_id, reviewer_kind, decision, files, comment,
	    agent_session, agent_runtime, agent_model, ticket, labels, created_at
	  FROM approvals WHERE draft_id = $1 ORDER BY created_at DESC, approval_id DESC`, draftID)
	if err != nil {
		return nil, internal(err, "read approvals")
	}
	defer rows.Close()
	var out []approvalRow
	for rows.Next() {
		var r approvalRow
		var kind, decision int16
		var files, labels []byte
		var comment, session, runtime, model, ticket *string
		if err := rows.Scan(&r.id, &r.draftID, &r.rev, &r.reviewer.Principal, &r.reviewer.KeyID, &kind, &decision, &files, &comment,
			&session, &runtime, &model, &ticket, &labels, &r.createdAt); err != nil {
			return nil, internal(err, "scan approval")
		}
		r.kind, r.decision = core.ReviewerKind(kind), core.ReviewDecision(decision)
		r.comment = strOr(comment)
		r.reviewer.Session, r.reviewer.Runtime, r.reviewer.Model, r.reviewer.Ticket = strOr(session), strOr(runtime), strOr(model), strOr(ticket)
		if len(labels) > 0 {
			if err := json.Unmarshal(labels, &r.reviewer.Labels); err != nil {
				return nil, internal(err, "decode reviewer labels")
			}
		}
		if r.files, err = decodeApprovalFiles(files); err != nil {
			return nil, internal(err, "decode approval files")
		}
		r.createdAt = r.createdAt.UTC()
		out = append(out, r)
	}
	return out, internal(rows.Err(), "read approvals")
}

// currentFiles maps each file the draft's current revision changes to its
// content now (nil: deleted).
func (s *Service) currentFiles(ctx context.Context, tx q, d draftRow) ([]overlayRow, map[string]*core.Hash, error) {
	ov, err := s.draftOverlay(ctx, tx, d, 0, "")
	if err != nil {
		return nil, nil, err
	}
	cur := make(map[string]*core.Hash, len(ov))
	for _, o := range ov {
		cur[o.path] = o.newBlob
	}
	return ov, cur, nil
}

// holds reports whether an approval of blob on path still holds: the draft
// changes path and has exactly that content now. A file the draft no
// longer changes has the base's content, which is not what was reviewed.
func holds(cur map[string]*core.Hash, path string, blob *core.Hash) bool {
	now, ok := cur[path]
	return ok && hashEq(now, blob)
}

// ListApprovals lists a draft's decisions, newest first (GET
// /drafts/{id}/approvals). A draft has few decisions (a few per revision),
// so they are read whole and paged here; the cursor is the last decision
// returned.
func (s *Service) ListApprovals(ctx context.Context, c core.Caller, req core.ListApprovalsRequest) (core.ApprovalPage, error) {
	page := core.ApprovalPage{Approvals: []core.Approval{}}
	if err := needRead(c); err != nil {
		return page, err
	}
	var afterAt time.Time
	var afterID string
	if req.Page.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(req.Page.Cursor)
		parts := strings.SplitN(string(raw), "|", 2)
		if err != nil || len(parts) != 2 || parts[1] == "" {
			return page, cerr(apierr.InvalidArgument, "bad cursor")
		}
		us, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return page, cerr(apierr.InvalidArgument, "bad cursor")
		}
		afterAt, afterID = time.UnixMicro(us).UTC(), parts[1]
	}
	limit := clampLimit(req.Page.Limit)
	d, err := s.visibleDraft(ctx, s.pool, c, req.DraftID)
	if err != nil {
		return page, err
	}
	_, cur, err := s.currentFiles(ctx, s.pool, d)
	if err != nil {
		return page, err
	}
	rows, err := draftApprovals(ctx, s.pool, d.id)
	if err != nil {
		return page, err
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return page, err
	}
	for _, r := range rows {
		if afterID != "" {
			// newest first: skip up to and including the cursor's row
			if r.createdAt.After(afterAt) || (r.createdAt.Equal(afterAt) && r.id >= afterID) {
				continue
			}
		}
		a := core.Approval{ID: r.id, DraftID: r.draftID, Rev: r.rev, Decision: r.decision, Reviewer: r.reviewer,
			ReviewerKind: r.kind, Files: []core.ApprovedFile{}, Comment: r.comment, CreatedAt: r.createdAt}
		for p, blob := range r.files {
			if !ra.file(p).OK {
				continue
			}
			a.Files = append(a.Files, core.ApprovedFile{Path: p, Blob: blob, Current: holds(cur, p, blob)})
		}
		if len(a.Files) == 0 {
			continue // nothing in it the caller may read
		}
		slices.SortFunc(a.Files, func(x, y core.ApprovedFile) int { return strings.Compare(x.Path, y.Path) })
		if len(page.Approvals) == limit {
			last := page.Approvals[limit-1]
			page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(last.CreatedAt.UnixMicro(), 10) + "|" + last.ID))
			break
		}
		page.Approvals = append(page.Approvals, a)
	}
	return page, nil
}

// ReviewStatus reports the review state of each file of the draft's
// current revision (GET /drafts/{id}/review-status).
//
// Per file and reviewer (principal and session, reviewerID), decisions are taken oldest first:
//   - an approval of the current content makes the reviewer an approver;
//     an approval of other content makes it a stale approval; either
//     closes the reviewer's open request for changes on the file;
//   - a request for changes opens (or renews) the reviewer's request and
//     withdraws the reviewer's earlier approval of the file, current or
//     stale: their latest word on the file is "change it".
//
// Each list keeps the reviewer's newest decision of its kind and is sorted
// newest first; a reviewer listed in ApprovedBy is left out of Stale.
func (s *Service) ReviewStatus(ctx context.Context, c core.Caller, draftID string) (core.ReviewStatus, error) {
	var out core.ReviewStatus
	if err := needRead(c); err != nil {
		return out, err
	}
	d, err := s.visibleDraft(ctx, s.pool, c, draftID)
	if err != nil {
		return out, err
	}
	ov, cur, err := s.currentFiles(ctx, s.pool, d)
	if err != nil {
		return out, err
	}
	rows, err := draftApprovals(ctx, s.pool, d.id)
	if err != nil {
		return out, err
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return out, err
	}
	out = core.ReviewStatus{DraftID: d.id, Rev: d.rev, Files: []core.FileReview{}}
	for _, o := range ov {
		if !ra.file(o.path).OK {
			continue
		}
		out.Files = append(out.Files, fileReview(o.path, cur[o.path], rows))
	}
	return out, nil
}

// fileReview folds a draft's decisions (newest first, as draftApprovals
// returns them) into one file's review state.
func fileReview(path string, blob *core.Hash, rows []approvalRow) core.FileReview {
	fr := core.FileReview{Path: path, Blob: blob, ApprovedBy: []core.ReviewMark{}, Stale: []core.ReviewMark{}, ChangesRequested: []core.ReviewMark{}}
	approved := map[string]core.ReviewMark{}
	stale := map[string]core.ReviewMark{}
	open := map[string]core.ReviewMark{}
	for i := len(rows) - 1; i >= 0; i-- { // oldest first
		r := rows[i]
		seen, ok := r.files[path]
		if !ok {
			continue
		}
		who := reviewerID(r.reviewer)
		m := core.ReviewMark{ApprovalID: r.id, Reviewer: r.reviewer, ReviewerKind: r.kind, Rev: r.rev, Comment: r.comment, CreatedAt: r.createdAt}
		switch r.decision {
		case core.DecisionApprove:
			delete(open, who)
			if hashEq(seen, blob) {
				approved[who] = m
			} else {
				stale[who] = m
			}
		case core.DecisionRequestChanges:
			delete(approved, who)
			delete(stale, who)
			open[who] = m
		}
	}
	for who := range approved {
		delete(stale, who)
	}
	fr.ApprovedBy = newestFirst(approved)
	fr.Stale = newestFirst(stale)
	fr.ChangesRequested = newestFirst(open)
	return fr
}

// reviewerID is who counts as one reviewer (D52): a principal and a
// session. A person's keys without agent_session are one reviewer; each
// agent session of the same principal is another, so a person's approval
// and their agent's both count and both show. Self-review is still judged
// by principal alone (approve).
func reviewerID(a core.EventActor) string {
	return a.Principal + "\x00" + a.Session
}

func newestFirst(m map[string]core.ReviewMark) []core.ReviewMark {
	out := make([]core.ReviewMark, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b core.ReviewMark) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ApprovalID, a.ApprovalID)
	})
	return out
}
