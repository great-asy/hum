package pgcore

import (
	"context"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// Line positions (D51): a line anchor keeps its origin (pinned version,
// path, blob, lines) for ever; where those lines are at another version is
// computed per request from a line diff of the origin blob and the blob of
// the path at that version. current: the lines are unchanged at the same
// numbers; moved: unchanged at other numbers; outdated: a line of the range
// was changed or removed, or something was inserted inside it (changed),
// the file is gone (deleted), one side's content was reclaimed (pruned) or
// the file is no longer text (not_text). Renames are not followed (v0.5).

// posView is a view opened for line positions, or the error that kept it
// from opening.
type posView struct {
	v   *view
	err error
}

// posDiff is what the line diff of an (origin, at) blob pair says: the
// edits, or the outdated reason when there is no diff to map through
// (reason set), or that the diff is too large to compute (ok false).
type posDiff struct {
	edits  []merge.Edit
	ok     bool
	reason string
}

// checkAtSyntax rejects an at that no request could resolve, with what
// resolve answers for it (INVALID_ARGUMENT). Whether the version exists or
// the key sees it is left to each thread's position: a thread whose
// position cannot be computed at at is outdated (pruned), the list is not
// refused (openapi listThreads answers neither 404 nor 410).
func checkAtSyntax(at string) error {
	switch {
	case at == "":
		return nil
	case at == "main-green" || strings.HasPrefix(at, "tag:") || strings.HasPrefix(at, "release/") || strings.HasPrefix(at, "tags/"):
		return cerrf(apierr.InvalidArgument, "at %q is not supported (use main, main@N, draft/<id> or git:<sha>)", at)
	case refSeqRE.MatchString(at), draftSpecRE.MatchString(at), gitSpecRE.MatchString(at):
		return nil
	}
	return cerrf(apierr.InvalidArgument, "cannot parse at %q (use main, main@N, draft/<id>, draft/<id>@rN or git:<sha>)", at)
}

// unplaceable reports whether a failure to open at means "this thread
// cannot be placed there" (outdated, pruned) rather than an error of the
// request: the version or draft does not exist or is not visible to the
// key, or its content was reclaimed or purged.
func unplaceable(err error) bool {
	switch coreCode(err) {
	case apierr.NotFound, apierr.VersionPruned, apierr.Purged, apierr.DraftClosed:
		return true
	}
	return false
}

// linePosition is linePositionOn on the pool.
func (s *Service) linePosition(ctx context.Context, c core.Caller, t *threadRow, at string, a *discAuth) (*core.LinePosition, error) {
	return s.linePositionOn(ctx, s.pool, c, t, at, a)
}

// linePositionOn computes t's position at at; "" is the default: the head
// of main for main anchors, the draft's current revision for draft
// anchors. a (may be nil) caches views and line diffs across the threads
// of one request.
func (s *Service) linePositionOn(ctx context.Context, tx q, c core.Caller, t *threadRow, at string, a *discAuth) (*core.LinePosition, error) {
	if at == "" {
		at = "main"
		if t.draftID != nil {
			at = "draft/" + *t.draftID
		}
	}
	if err := checkAtSyntax(at); err != nil {
		return nil, err
	}
	pv, cached := posView{}, false
	if a != nil {
		pv, cached = a.views[at]
	}
	if !cached {
		pv.v, pv.err = s.openView(ctx, tx, c, at)
		if pv.err != nil && !unplaceable(pv.err) {
			return nil, pv.err
		}
		if a != nil {
			if a.views == nil {
				a.views = map[string]posView{}
			}
			a.views[at] = pv
		}
	}
	if pv.err != nil {
		// The version is gone or not visible: this thread cannot be placed
		// there; the other threads of the page still are.
		return &core.LinePosition{At: at, State: core.PositionOutdated, Reason: core.OutdatedPruned}, nil
	}
	v := pv.v
	pos := &core.LinePosition{At: versionName(v.rv)}
	outdated := func(reason string) (*core.LinePosition, error) {
		pos.State, pos.Reason = core.PositionOutdated, reason
		return pos, nil
	}
	origin := mustHash(t.blob)
	from, to := int(*t.lineFrom), int(*t.lineTo)
	ids, err := s.pathIDsOf(ctx, tx, []string{*t.path})
	if err != nil {
		return nil, err
	}
	id, ok := ids[*t.path]
	if !ok {
		return outdated(core.OutdatedDeleted)
	}
	sts, err := v.states(ctx, tx, []int64{id})
	if err != nil {
		return nil, err
	}
	st := sts[id].asOf()
	if !st.exists {
		if sts[id].pruned != nil {
			return outdated(core.OutdatedPruned)
		}
		return outdated(core.OutdatedDeleted)
	}
	if st.blob == origin {
		pos.State, pos.Lines = core.PositionCurrent, core.LineRange{From: from, To: to}
		return pos, nil
	}
	key := [2]core.Hash{origin, st.blob}
	d, cached := posDiff{}, false
	if a != nil {
		d, cached = a.diffs[key]
	}
	if !cached {
		if d, err = s.lineDiff(ctx, tx, origin, st.blob); err != nil {
			return nil, err
		}
		if a != nil {
			if a.diffs == nil {
				a.diffs = map[[2]core.Hash]posDiff{}
			}
			a.diffs[key] = d
		}
	}
	if d.reason != "" {
		return outdated(d.reason)
	}
	if !d.ok {
		return outdated(core.OutdatedChanged)
	}
	nf, nt, ok := mapEdits(d.edits, from, to)
	if !ok {
		return outdated(core.OutdatedChanged)
	}
	pos.Lines = core.LineRange{From: nf, To: nt}
	pos.State = core.PositionCurrent
	if nf != from {
		pos.State = core.PositionMoved
	}
	return pos, nil
}

// lineDiff reads both blobs and diffs them by lines. A blob whose content
// was reclaimed or purged makes it pruned, a binary one not_text.
func (s *Service) lineDiff(ctx context.Context, tx q, origin, now core.Hash) (posDiff, error) {
	metas, err := blobMetas(ctx, tx, []core.Hash{origin, now})
	if err != nil {
		return posDiff{}, err
	}
	mo, okO := metas[origin]
	mn, okN := metas[now]
	if !okO || !okN || mo.reclaimed || mo.purged || mn.reclaimed || mn.purged {
		return posDiff{reason: core.OutdatedPruned}, nil
	}
	if !mn.isText {
		return posDiff{reason: core.OutdatedNotText}, nil
	}
	before, err := s.readBlob(ctx, origin, mo)
	if err != nil {
		if gone(err) {
			return posDiff{reason: core.OutdatedPruned}, nil
		}
		return posDiff{}, err
	}
	after, err := s.readBlob(ctx, now, mn)
	if err != nil {
		if gone(err) {
			return posDiff{reason: core.OutdatedPruned}, nil
		}
		return posDiff{}, err
	}
	edits, ok := merge.Myers(merge.SplitLines(before), merge.SplitLines(after))
	return posDiff{edits: edits, ok: ok}, nil
}

func gone(err error) bool {
	switch coreCode(err) {
	case apierr.VersionPruned, apierr.Purged:
		return true
	}
	return false
}

// mapLines maps lines from-to (1-based, inclusive) of before onto after
// (mapEdits on their line diff); ok is false when the diff is too large to
// compute.
func mapLines(before, after []byte, from, to int) (int, int, bool) {
	edits, ok := merge.Myers(merge.SplitLines(before), merge.SplitLines(after))
	if !ok {
		return 0, 0, false
	}
	return mapEdits(edits, from, to)
}

// mapEdits maps lines from-to (1-based, inclusive) through a line diff:
// every line must sit in an unchanged run of the diff, all at the same
// offset (nothing inserted between them). ok is false otherwise.
func mapEdits(edits []merge.Edit, from, to int) (int, int, bool) {
	f0, t0 := from-1, to-1
	covered := 0
	offset, seen := 0, false
	for _, e := range edits {
		if e.Op != merge.OpEqual {
			continue
		}
		lo, hi := max(e.A, f0), min(e.A+e.Len-1, t0)
		if lo > hi {
			continue
		}
		off := e.B - e.A
		if seen && off != offset {
			return 0, 0, false
		}
		offset, seen = off, true
		covered += hi - lo + 1
	}
	if covered != t0-f0+1 {
		return 0, 0, false
	}
	return from + offset, to + offset, true
}
