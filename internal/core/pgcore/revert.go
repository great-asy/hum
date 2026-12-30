package pgcore

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// Revert is POST /revert (v0.3, DECISIONS D54): a draft owned by the caller
// that takes back main@N on top of the head. It is built the way the three
// calls it stands for would build it, in one transaction:
//
//  1. a draft opened at main@N (base_from explicit, scope = the selected
//     files, reverts_seq = N);
//  2. revision 1 (changes) writes each selected file back to its state at
//     main@N-1, from changeset_files of N: a file N added is deleted, one it
//     deleted or changed comes back with its old content and mode;
//  3. when the head moved past N, revision 2 (rebase) syncs the draft to the
//     head exactly as POST /drafts/{id}/rebase would (decide per file);
//     files whose later changes overlap come back as conflicts and the draft
//     is conflicted. That is still a 201: the caller resolves as usual.
//
// One transaction means one Idempotency-Key result, no half-built draft
// after a crash, and none of POST /commit's in-flight bookkeeping. Events:
// draft.created and, on a conflict, draft.conflict (D54: no draft.revised).
// One audit row, action changeset.revert, target main@N.
func (s *Service) Revert(ctx context.Context, c core.Caller, req core.RevertRequest) (core.Draft, error) {
	d, err := s.revert(ctx, c, req)
	if err != nil {
		target := "main@-"
		if n, ok := revertSeq(req.Version); ok {
			target = "main@" + strconv.FormatInt(n, 10)
		}
		s.auditDenied(ctx, c, "changeset.revert", target, req.Idem, err)
	}
	return d, err
}

var revertVersionRE = regexp.MustCompile(`^main@([1-9][0-9]*)$`)

// revertSeq parses "main@N" with N >= 1.
func revertSeq(v string) (int64, bool) {
	m := revertVersionRE.FindStringSubmatch(v)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return n, err == nil
}

// nullSeq is a version for a nullable bigint column: 0 is NULL.
func nullSeq(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

// revertFile is one file of main@N as the revert sees it.
type revertFile struct {
	path   string
	pathID int64
	atN    fileState // the file after N (the draft's base at main@N)
	before fileState // the file at main@N-1 (what revision 1 writes)
}

// revertTitle is the default title: Revert "<first line of the message>",
// cut to a draft title's 200 characters.
func revertTitle(message string) string {
	first := normMessage(message)
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	t := `Revert "` + first + `"`
	if r := []rune(t); len(r) > 200 {
		t = string(r[:199]) + `"`
	}
	return t
}

// revertReadDenied is the 403 for a file of N the key cannot read (key
// paths, agent condition, a level without conceal). Unlike readAuth.deny it
// names no path, in the message, the details or the audit row: D54 never
// names a path the key cannot read, and doing so would tell the key which
// files N changed outside its reach.
func revertReadDenied(ra readAuth, d core.Decision) error {
	c := ra.c
	det := &core.PathForbiddenDetails{Need: core.OpRead, KeyID: c.KeyID,
		KeyPaths: append([]string(nil), c.Paths...), KeyOps: append([]core.Op(nil), c.Ops...)}
	msg := fmt.Sprintf("key %s cannot read every file the revert selects", c.KeyID)
	switch d.Reason {
	case core.DenyLevel:
		need, at := d.PathLevel, d.PathLevel
		det.NeedLevel, det.PathLevel = &need, &at
		msg = fmt.Sprintf("key %s cannot read every file the revert selects: one is at level %d, above the key's max_level %d", c.KeyID, d.PathLevel, c.MaxLevel)
	case core.DenyAgent:
		msg = fmt.Sprintf("key %s cannot read every file the revert selects: a directory's agent_read condition does not admit this session key", c.KeyID)
	}
	return withDetails(cerr(apierr.PathForbidden, msg), det)
}

func (s *Service) revert(ctx context.Context, c core.Caller, req core.RevertRequest) (core.Draft, error) {
	var res core.Draft
	if err := denied(auth.CheckOp(scopeOf(c), auth.OpWrite)); err != nil {
		return res, err
	}
	n, ok := revertSeq(req.Version)
	if !ok {
		return res, badField("version", "version "+strconv.Quote(req.Version)+" is not a version of main to revert (use main@N with N >= 1)")
	}
	if len(req.Paths) > core.MaxRevertPaths {
		return res, badField("paths", "at most 1000 paths")
	}
	if err := noNewline("title", req.Title); err != nil {
		return res, err
	}
	if len([]rune(req.Title)) > 200 {
		return res, badField("title", "title is longer than 200 characters")
	}
	_, head, err := s.refByName(ctx, s.pool, "main")
	if err != nil {
		return res, err
	}
	notFound := cerrf(apierr.NotFound, "changeset main@%d not found", n)
	if n > head.HeadSeq {
		return res, notFound
	}
	var message string
	if err := s.pool.QueryRow(ctx, `SELECT message FROM changesets WHERE ref_id = 1 AND seq = $1`, n).Scan(&message); err != nil {
		if isNoRows(err) {
			return res, notFound
		}
		return res, internal(err, "read changeset")
	}
	all, err := revertFilesOf(ctx, s.pool, n)
	if err != nil {
		return res, err
	}

	// What the key may read of N decides what N is to it, as GET
	// /changesets shows it: files on a concealed level are not there at all;
	// files denied otherwise (key paths, agent condition) are there but not
	// the key's to revert.
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return res, err
	}
	var visible []revertFile
	denials := map[string]core.Decision{}
	for _, f := range all {
		switch dec := ra.file(f.path); {
		case dec.OK:
			visible = append(visible, f)
		case !dec.Conceal:
			denials[f.path] = dec
		}
	}
	if len(visible) == 0 {
		return res, notFound // nothing of N the key can read: like a missing version
	}
	var sel []revertFile
	if len(req.Paths) == 0 {
		// Every file of N; one the key cannot read is a 403 like any path
		// outside the key, without naming it (D54).
		for _, f := range all {
			if dec, ok := denials[f.path]; ok {
				return res, revertReadDenied(ra, dec)
			}
		}
		sel = visible
	} else {
		byPath := map[string]revertFile{}
		for _, f := range visible {
			byPath[f.path] = f
		}
		seen := map[string]bool{}
		for _, raw := range req.Paths {
			p, err := normPath(raw, false)
			if err != nil {
				return res, err
			}
			if seen[p] {
				continue
			}
			seen[p] = true
			if dec, ok := denials[p]; ok {
				return res, revertReadDenied(ra, dec)
			}
			f, ok := byPath[p]
			if !ok {
				return res, withDetails(cerrf(apierr.InvalidArgument, "main@%d did not change %s", n, p), map[string]any{"field": "paths", "path": p})
			}
			sel = append(sel, f)
		}
		sort.Slice(sel, func(i, j int) bool { return sel[i].path < sel[j].path })
	}
	paths := make([]string, len(sel))
	for i, f := range sel {
		paths[i] = f.path
	}
	if err := needWrite(c, paths...); err != nil {
		return res, err
	}
	snap, err := s.Policy(ctx)
	if err != nil {
		return res, err
	}
	if err := s.checkWrites(c, snap, paths...); err != nil {
		return res, err
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return res, err
	}
	if err := requireRepos(repos, paths); err != nil {
		return res, err
	}

	// The content at main@N-1 must still be there: read like a copy_from
	// main@N-1 (VERSION_PRUNED when retention pruned the version or
	// reclaimed the content, PURGED when it was purged). The reuses back the
	// draft's references in the transaction (reviveBlobs).
	prev := "main@" + strconv.FormatInt(n-1, 10)
	var reused []reuse
	for _, f := range sel {
		if !f.before.exists {
			continue
		}
		st, r, err := s.copySource(ctx, s.pool, c, core.CopySource{Path: f.path, Version: prev})
		if err != nil {
			return res, err
		}
		if st.blob != f.before.blob {
			return res, internal(fmt.Errorf("main@%d %s: changeset_files disagrees with %s", n, f.path, prev), "read revert source")
		}
		r.at.lv = snap.LevelOf(f.path)
		reused = append(reused, r)
	}

	// The sync to the head, decided before the transaction as Rebase does
	// (three-way results are archived by decide).
	h := head.HeadSeq
	id := s.ids.New("d")
	var ds []decision
	if h > n {
		rules, err := s.rulesFor(ctx, s.pool)
		if err != nil {
			return res, err
		}
		ids := make([]int64, len(sel))
		for i, f := range sel {
			ids[i] = f.pathID
		}
		cur, err := lineStates(ctx, s.pool, mainRefID, h, ids)
		if err == nil {
			err = failIfPruned(cur, "line head")
		}
		if err != nil {
			return res, err
		}
		versions := [3]string{"main@" + strconv.FormatInt(n, 10), "main@" + strconv.FormatInt(h, 10), draftVersion(id, 1)}
		for _, f := range sel {
			x, err := s.decide(ctx, ruleOf(repos, rules, f.path), decision{path: f.path, pathID: f.pathID, base: f.atN, cur: cur[f.pathID],
				mine: f.before, versions: versions})
			if err != nil {
				return res, err
			}
			ds = append(ds, x)
		}
	}

	title := req.Title
	if title == "" {
		title = revertTitle(message)
	}
	ticket := c.Ticket
	if ticket == "" {
		ticket = req.Ticket
	}
	scope, err := normScope(paths)
	if err != nil {
		return res, err
	}
	now := s.now()
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		// Content first: the transaction locks the blobs rows it reuses
		// before it writes anything that references them (reuse.go).
		if err := s.reviveBlobs(ctx, tx, append(slices.Clone(reused), mergedReuses(ds)...)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, rev, state, title, owner, key_id,
		    agent_session, agent_runtime, agent_model, ticket, last_active_at, expires_at, created_at, updated_at, reverts_seq)
		  VALUES ($1, 1, $2, $3, 0, 1, $4, $5, $6, $7, $8, $9, $10, $11, $12, $11, $11, $2)`,
			id, n, int16(core.BaseExplicit), nullStr(title), c.Principal, c.KeyID, nullStr(c.AgentSession), nullStr(c.AgentRuntime),
			nullStr(c.AgentModel), nullStr(ticket), now, now.Add(core.DraftTTL)); err != nil {
			return internal(err, "insert draft")
		}
		for _, p := range scope {
			if _, err := tx.Exec(ctx, `INSERT INTO draft_scopes (draft_id, prefix) VALUES ($1, $2)`, id, p); err != nil {
				return internal(err, "insert draft scope")
			}
		}
		d, err := s.loadDraft(ctx, tx, id, true)
		if err != nil {
			return err
		}
		// Revision 1: N's files as they were at main@N-1, on base main@N.
		ov := make([]overlayRow, len(sel))
		for i, f := range sel {
			o := overlayRow{pathID: f.pathID, path: f.path, baseBlob: f.atN.blobPtr(), newBlob: f.before.blobPtr(), rev: 1}
			if f.atN.exists {
				o.baseMode = f.atN.mode
			}
			if f.before.exists {
				o.newMode = f.before.mode
			}
			ov[i] = o
		}
		if err := putDraftFiles(ctx, tx, id, ov, nil); err != nil {
			return err
		}
		msg := "revert main@" + strconv.FormatInt(n, 10)
		if err := s.addRevision(ctx, tx, d, 1, core.RevChanges, c, n, msg, req.Idem, now); err != nil {
			return err
		}
		rev, state, base := 1, core.DraftOpen, n
		var det *core.ConflictDetails
		var next []string
		if h > n {
			// Revision 2: the sync to the head, as rebase writes it.
			rev, base = 2, h
			against := "main@" + strconv.FormatInt(h, 10)
			var cs []core.Conflict
			cids := map[string]int64{}
			modes := map[string]core.Mode{}
			var rows []overlayRow
			var drops []bool
			for _, x := range ds {
				if x.conflict != nil {
					cf := *x.conflict
					if cf.TargetChanges, err = targetChanges(ctx, tx, mainRefID, x.pathID, n, h); err != nil {
						return err
					}
					cs = append(cs, cf)
					cids[x.path] = x.pathID
					if x.cur.exists {
						modes[x.path] = x.cur.mode
					}
					continue
				}
				o := overlayRow{pathID: x.pathID, path: x.path, baseBlob: x.cur.blobPtr(), newBlob: x.out.blobPtr(), rev: 2}
				if x.cur.exists {
					o.baseMode = x.cur.mode
				}
				if x.out.exists {
					o.newMode = x.out.mode
				}
				rows, drops = append(rows, o), append(drops, x.drop)
			}
			if err := putDraftFiles(ctx, tx, id, rows, drops); err != nil {
				return err
			}
			if err := writeConflicts(ctx, tx, id, 2, against, cs, cids, modes, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE drafts SET base_seq = $2 WHERE draft_id = $1`, id, h); err != nil {
				return internal(err, "move base")
			}
			d.baseSeq = h
			if err := s.addRevision(ctx, tx, d, 2, core.RevRebase, c, h, "", req.Idem, now); err != nil {
				return err
			}
			if len(cs) > 0 {
				state = core.DraftConflicted
				sort.Slice(cs, func(i, j int) bool { return cs[i].Path < cs[j].Path })
				det = &core.ConflictDetails{DraftID: id, Rev: 2, BaseSeq: h, Against: against, Conflicts: cs}
				next = []string{"hum conflicts " + id, "hum resolve " + id}
			}
		}
		if err := s.touchDraft(ctx, tx, id, rev, state, now); err != nil {
			return err
		}
		if d, err = s.loadDraft(ctx, tx, id, false); err != nil {
			return err
		}
		if res, err = s.toDraft(ctx, tx, d, true); err != nil {
			return err
		}
		active, err := s.activeChanges(ctx, tx, c, scope, id)
		if err != nil {
			return err
		}
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftCreated, refID: mainRefID, draftID: id, paths: scope,
			payload: map[string]any{"draft_id": id, "base_seq": base, "stacked_on": nil, "paths": nonNilStrings(scope), "active_changes": wActiveList(active)}}); err != nil {
			return err
		}
		if det != nil {
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftConflict, refID: mainRefID, seq: h, draftID: id, paths: scope,
				payload: map[string]any{"conflict": wConflicts(*det), "next": next}}); err != nil {
				return err
			}
		}
		if err := saveIdem(ctx, tx, req.Idem, res, nil); err != nil {
			return err
		}
		a := auditFor(c, now, "changeset.revert", "main@"+strconv.FormatInt(n, 10), req.Idem)
		a.Detail = map[string]any{"draft": id, "rev": rev, "base_seq": base, "paths": nonNilStrings(paths), "conflicts": res.Conflicts}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	if err != nil {
		return core.Draft{}, err
	}
	return res, nil
}

// revertFilesOf reads the files main@n changed, sorted by path: their state
// after n and at n-1, from changeset_files (never pruned, 8.6).
func revertFilesOf(ctx context.Context, tx q, n int64) ([]revertFile, error) {
	rows, err := tx.Query(ctx, `SELECT p.path, f.path_id, f.old_blob, f.old_mode, f.new_blob, f.new_mode
	  FROM changeset_files f JOIN paths p ON p.path_id = f.path_id
	 WHERE f.ref_id = 1 AND f.seq = $1 ORDER BY p.path`, n)
	if err != nil {
		return nil, internal(err, "read changeset files")
	}
	defer rows.Close()
	var out []revertFile
	for rows.Next() {
		var f revertFile
		var oldB, newB []byte
		var oldM, newM *int16
		if err := rows.Scan(&f.path, &f.pathID, &oldB, &oldM, &newB, &newM); err != nil {
			return nil, internal(err, "scan changeset file")
		}
		f.before, f.atN = stateOf(oldB, oldM), stateOf(newB, newM)
		out = append(out, f)
	}
	return out, internal(rows.Err(), "read changeset files")
}

func stateOf(b []byte, m *int16) fileState {
	if b == nil {
		return fileState{}
	}
	st := fileState{exists: true, blob: mustHash(b)}
	if m != nil {
		st.mode = core.Mode(*m)
	}
	return st
}
