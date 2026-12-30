package pgcore

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// The review queue per reviewer (GET /review-queue, DECISIONS D53). It is
// computed from the same approvals rows as ReviewStatus: per file, the
// reviewer's latest decision on it holds only while the file's content is
// the one decided on.

var _ core.ReviewQueuer = (*Service)(nil)

// queueFile is one file the draft's current revision changes.
type queueFile struct {
	path string
	blob *core.Hash // nil: the revision deletes it
}

// queueDecision is one of the reviewer's decisions on a draft.
type queueDecision struct {
	decision  core.ReviewDecision
	files     map[string]*core.Hash
	createdAt time.Time
}

// ReviewQueue lists the drafts that wait for the caller's review (D53).
//
// Candidates are read newest activity first in batches of limit+1, as
// ListDrafts does; for each batch the changed files and the reviewer's
// decisions of every draft are read in one query each, so a page costs a
// fixed number of queries whatever its size. Drafts the key may not review
// or see are skipped while the page is filled; with state needs_me, so are
// drafts with nothing left to review. At most maxDraftScanBatches batches
// are read per call; past that the page returns what it has with a cursor
// after the last draft read.
func (s *Service) ReviewQueue(ctx context.Context, c core.Caller, req core.ReviewQueueRequest) (core.ReviewQueuePage, error) {
	page := core.ReviewQueuePage{Items: []core.ReviewQueueItem{}}
	if err := denied(auth.CheckOp(scopeOf(c), string(core.OpReview))); err != nil {
		return page, err
	}
	if req.State != core.QueueNeedsMe && req.State != core.QueueAll {
		return page, cerrf(apierr.InvalidArgument, "unknown review queue state %d", req.State)
	}
	limit := clampLimit(req.Page.Limit)
	var afterAt *time.Time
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
		t := time.UnixMicro(us).UTC()
		afterAt, afterID = &t, parts[1]
	}

	// D52: no key of the owner's principal reviews a draft, so the queue
	// leaves out every draft of the caller's principal, its sessions' too.
	sql := `SELECT ` + draftColumns + ` FROM drafts d WHERE d.owner <> $1 AND d.state = ANY($2)` +
		fmt.Sprintf(` AND d.kind = %d`, core.DraftNormal)
	args := []any{c.Principal, []int16{int16(core.DraftOpen), int16(core.DraftConflicted)}, limit + 1}
	if req.Prefix != "" && req.Prefix != "/" {
		args = append(args, likePrefix(req.Prefix))
		sql += ` AND (EXISTS (SELECT 1 FROM draft_scopes s WHERE s.draft_id = d.draft_id AND s.prefix LIKE $4)
		   OR EXISTS (SELECT 1 FROM draft_files f JOIN paths p ON p.path_id = f.path_id WHERE f.draft_id = d.draft_id AND p.path LIKE $4))`
	}
	n := len(args) + 2
	sql += fmt.Sprintf(` AND ($%d::timestamptz IS NULL OR (d.last_active_at, d.draft_id) < ($%d, $%d::text))`, n-1, n-1, n)
	sql += ` ORDER BY d.last_active_at DESC, d.draft_id DESC LIMIT $3`

	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return page, err
	}
	type kept struct {
		d    draftRow
		item core.ReviewQueueItem
	}
	var items []kept
	var scanned *draftRow
	for batch := 1; len(items) <= limit; batch++ {
		ds, err := s.queueCandidates(ctx, sql, append(args, afterAt, afterID))
		if err != nil {
			return page, err
		}
		ids := make([]string, len(ds))
		for i, d := range ds {
			ids[i] = d.id
		}
		files, err := queueFiles(ctx, s.pool, ids)
		if err != nil {
			return page, err
		}
		decs, err := queueDecisions(ctx, s.pool, ids, c)
		if err != nil {
			return page, err
		}
		for _, d := range ds {
			fs := files[d.id]
			if !reviewerMaySee(c, ra, d, fs) {
				continue
			}
			it := queueItem(ra, fs, decs[d.id])
			if req.State == core.QueueNeedsMe && len(it.ToReview) == 0 {
				continue
			}
			if items = append(items, kept{d: d, item: it}); len(items) > limit {
				break
			}
		}
		if len(ds) <= limit {
			break // the list is exhausted
		}
		last := ds[len(ds)-1]
		t := last.lastActive
		afterAt, afterID = &t, last.id
		if batch >= maxDraftScanBatches && len(items) <= limit {
			scanned = &last
			break
		}
	}
	cursor := func(d draftRow) string {
		return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(d.lastActive.UnixMicro(), 10) + "|" + d.id))
	}
	switch {
	case len(items) > limit:
		items = items[:limit]
		page.NextCursor = cursor(items[limit-1].d)
	case scanned != nil:
		page.NextCursor = cursor(*scanned)
	}
	names, err := refNames(ctx, s.pool, items, func(k kept) int16 { return k.d.refID })
	if err != nil {
		return page, err
	}
	for _, k := range items {
		// toDraft reads nothing for main; the ref names were read above in
		// one query, so the page costs no query per draft.
		d := k.d
		d.refID = mainRefID
		cd, err := s.toDraft(ctx, s.pool, d, false)
		if err != nil {
			return page, err
		}
		cd.Ref = names[k.d.refID]
		k.item.Draft = cd
		page.Items = append(page.Items, k.item)
	}
	return page, nil
}

// refNames reads the names of the refs of items in one query.
func refNames[T any](ctx context.Context, tx q, items []T, refOf func(T) int16) (map[int16]string, error) {
	out := map[int16]string{mainRefID: "main"}
	var ids []int16
	for _, it := range items {
		if id := refOf(it); id != mainRefID && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT ref_id, name FROM refs WHERE ref_id = ANY($1)`, ids)
	if err != nil {
		return nil, internal(err, "read ref names")
	}
	defer rows.Close()
	for rows.Next() {
		var id int16
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, internal(err, "scan ref name")
		}
		out[id] = name
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read ref names")
	}
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			return nil, internal(fmt.Errorf("ref %d not found", id), "read ref names")
		}
	}
	return out, nil
}

func (s *Service) queueCandidates(ctx context.Context, sql string, args []any) ([]draftRow, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, internal(err, "list review queue")
	}
	defer rows.Close()
	var ds []draftRow
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, internal(err, "scan draft")
		}
		ds = append(ds, d)
	}
	return ds, internal(rows.Err(), "list review queue")
}

// queueFiles reads the files the current revision of each draft changes,
// sorted by path per draft.
func queueFiles(ctx context.Context, tx q, ids []string) (map[string][]queueFile, error) {
	out := make(map[string][]queueFile, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT f.draft_id, p.path, f.new_blob
	  FROM draft_files f JOIN paths p ON p.path_id = f.path_id WHERE f.draft_id = ANY($1) ORDER BY f.draft_id, p.path`, ids)
	if err != nil {
		return nil, internal(err, "read draft files")
	}
	defer rows.Close()
	for rows.Next() {
		var id, p string
		var nb []byte
		if err := rows.Scan(&id, &p, &nb); err != nil {
			return nil, internal(err, "scan draft file")
		}
		out[id] = append(out[id], queueFile{path: p, blob: toHash(nb)})
	}
	return out, internal(rows.Err(), "read draft files")
}

// queueDecisions reads the caller's decisions as one reviewer (principal
// and session, reviewerID) on each draft, oldest first.
func queueDecisions(ctx context.Context, tx q, ids []string, c core.Caller) (map[string][]queueDecision, error) {
	out := make(map[string][]queueDecision, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT draft_id, decision, files, created_at FROM approvals
	  WHERE draft_id = ANY($1) AND reviewer = $2 AND COALESCE(agent_session, '') = $3
	  ORDER BY draft_id, created_at, approval_id`, ids, c.Principal, c.AgentSession)
	if err != nil {
		return nil, internal(err, "read approvals")
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var dec int16
		var files []byte
		var at time.Time
		if err := rows.Scan(&id, &dec, &files, &at); err != nil {
			return nil, internal(err, "scan approval")
		}
		fm, err := decodeApprovalFiles(files)
		if err != nil {
			return nil, internal(err, "decode approval files")
		}
		out[id] = append(out[id], queueDecision{decision: core.ReviewDecision(dec), files: fm, createdAt: at.UTC()})
	}
	return out, internal(rows.Err(), "read approvals")
}

// reviewerMaySee is the queue's admission rule for a draft of another
// principal: review on every path of it (declared scope and changed
// files), which under D52 also makes it visible to a non-owner, and every
// one of those paths readable by level and agent condition (canSeeDraft).
// An admin key qualifies by the same rule: admin makes a draft visible but
// does not make its holder a reviewer of paths it lacks review on.
func reviewerMaySee(c core.Caller, ra readAuth, d draftRow, fs []queueFile) bool {
	all := slices.Clone(d.scope)
	for _, f := range fs {
		all = append(all, f.path)
	}
	if auth.CheckPaths(scopeOf(c), string(core.OpReview), all...) != nil {
		return false
	}
	for _, p := range all {
		if !ra.levelOnly(p) {
			return false
		}
	}
	return true
}

// queueItem folds the reviewer's decisions (oldest first) into the item's
// counts, by the rules of fileReview restricted to one reviewer, so the
// queue and ReviewStatus agree:
//   - an approval of the current content makes the file approved (a later
//     approval of other content does not undo it, as in ApprovedBy);
//   - a request for changes withdraws the reviewer's approval and opens a
//     request on the content it saw; a later approval closes it.
//
// A file is changes requested when the open request was made on the
// current content, and waits in ToReview otherwise. Files the key may not
// read are left out of everything, and so are decisions naming none.
func queueItem(ra readAuth, fs []queueFile, decs []queueDecision) core.ReviewQueueItem {
	it := core.ReviewQueueItem{ToReview: []string{}}
	for _, f := range fs {
		if !ra.file(f.path).OK {
			continue
		}
		it.Files++
		approved := false
		var open *core.Hash
		requested := false
		for _, d := range decs {
			seen, ok := d.files[f.path]
			if !ok {
				continue
			}
			switch d.decision {
			case core.DecisionApprove:
				requested, open = false, nil
				if hashEq(seen, f.blob) {
					approved = true
				}
			case core.DecisionRequestChanges:
				approved = false
				requested, open = true, seen
			}
		}
		switch {
		case approved:
			it.ApprovedByMe++
		case requested && hashEq(open, f.blob):
			it.ChangesRequestedByMe++
		default:
			it.ToReview = append(it.ToReview, f.path)
		}
	}
	for _, d := range decs {
		for p := range d.files {
			if ra.file(p).OK {
				t := d.createdAt
				it.LastDecisionAt = &t
				break
			}
		}
	}
	return it
}
