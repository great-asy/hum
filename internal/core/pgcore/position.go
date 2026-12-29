package pgcore

import (
	"context"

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

// linePosition is linePositionOn on the pool.
func (s *Service) linePosition(ctx context.Context, c core.Caller, t *threadRow, at string, a *discAuth) (*core.LinePosition, error) {
	return s.linePositionOn(ctx, s.pool, c, t, at, a)
}

// linePositionOn computes t's position at at; "" is the default: the head
// of main for main anchors, the draft's current revision for draft
// anchors. a (may be nil) caches views across the threads of one request.
func (s *Service) linePositionOn(ctx context.Context, tx q, c core.Caller, t *threadRow, at string, a *discAuth) (*core.LinePosition, error) {
	if at == "" {
		at = "main"
		if t.draftID != nil {
			at = "draft/" + *t.draftID
		}
	}
	var v *view
	if a != nil && a.views != nil {
		v = a.views[at]
	}
	if v == nil {
		var err error
		if v, err = s.openView(ctx, tx, c, at); err != nil {
			return nil, err
		}
		if a != nil {
			if a.views == nil {
				a.views = map[string]*view{}
			}
			a.views[at] = v
		}
	}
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
	metas, err := blobMetas(ctx, tx, []core.Hash{origin, st.blob})
	if err != nil {
		return nil, err
	}
	mo, okO := metas[origin]
	mn, okN := metas[st.blob]
	if !okO || !okN || mo.reclaimed || mo.purged || mn.reclaimed || mn.purged {
		return outdated(core.OutdatedPruned)
	}
	if !mn.isText {
		return outdated(core.OutdatedNotText)
	}
	before, err := s.readBlob(ctx, origin, mo)
	if err != nil {
		if gone(err) {
			return outdated(core.OutdatedPruned)
		}
		return nil, err
	}
	after, err := s.readBlob(ctx, st.blob, mn)
	if err != nil {
		if gone(err) {
			return outdated(core.OutdatedPruned)
		}
		return nil, err
	}
	nf, nt, ok := mapLines(before, after, from, to)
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

func gone(err error) bool {
	switch coreCode(err) {
	case apierr.VersionPruned, apierr.Purged:
		return true
	}
	return false
}

// mapLines maps lines from-to (1-based, inclusive) of before onto after:
// every line must sit in an unchanged run of the diff, all at the same
// offset (nothing inserted between them). ok is false otherwise, or when
// the diff is too large to compute.
func mapLines(before, after []byte, from, to int) (int, int, bool) {
	edits, ok := merge.Myers(merge.SplitLines(before), merge.SplitLines(after))
	if !ok {
		return 0, 0, false
	}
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
