package pgcore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// Line origins (GET /blame, D55).
//
// The walk starts from the content at the requested version and goes back
// over the file's changeset_files rows on that line, newest first, a batch
// at a time. Each step reads one more version (the content before the row)
// and compares it with the one after, as GET /diff format=unified does
// (merge.SplitLines and merge.DiffLines, the whole file as one replaced
// hunk when the edit distance is too large). Lines the row's change
// touched belong to the row's version; the others carry on to the older
// version under their line number there. The walk ends when every line has
// an owner, at an add (also what a copy or rename writes at the new path)
// or an import changeset (which owns what is left), at content it cannot
// read (pruned), or after Depth versions.

// blameBatch is how many changeset_files rows one query of the walk reads,
// and so how many older contents are fetched together (readMany): at most
// blameBatch x InlineContentLimit bytes in memory at once.
const blameBatch = 32

type blameRow struct {
	seq      int64
	op       core.FileOp
	kind     core.ChangesetKind
	old, new *core.Hash
}

// Blame implements core.Reader.Blame.
func (s *Service) Blame(ctx context.Context, c core.Caller, req core.BlameRequest) (core.BlameResult, error) {
	var res core.BlameResult
	depth := req.Depth
	if depth == 0 {
		depth = core.DefaultBlameDepth
	}
	if depth < 1 || depth > core.MaxBlameDepth {
		return res, badField("depth", "depth must be between 1 and 5000")
	}
	p, err := normPath(req.Path, false)
	if err != nil {
		return res, err
	}
	if strings.HasPrefix(req.Version, "draft/") {
		return res, badField("ref", "blame reads a line (main, main@N, main-green/<repo>, legacy/<repo>@N), not a draft")
	}
	rr, err := s.ReadFiles(ctx, c, core.ReadFilesRequest{Version: req.Version, Files: []core.FileReadSpec{{Path: p}}})
	if err != nil {
		return res, err
	}
	rv := rr.Version
	if rv.Kind == core.VersionDraft || rv.Kind == core.VersionDraftRev {
		return res, badField("ref", "blame reads a line, not a draft")
	}
	if len(rr.Files) != 1 {
		return res, internal(errors.New("unexpected read result"), "blame read")
	}
	f := rr.Files[0]
	switch {
	case f.Purged != nil:
		return res, withDetails(cerrf(apierr.Purged, "%s at %s was purged; its content is gone", p, f.Purged.Version), f.Purged)
	case f.Pruned != nil:
		return res, withDetails(cerrf(apierr.VersionPruned, "%s at %s was pruned by retention", p, f.Pruned.Version), f.Pruned)
	case !f.Exists:
		isDir, err := s.blameIsDir(ctx, c, rv, p)
		if err != nil {
			return res, err
		}
		if isDir {
			return res, withDetails(cerr(apierr.InvalidPath, p+" is a directory; blame takes a file"), &core.InvalidPathDetails{Path: p})
		}
		return res, cerrf(apierr.NotFound, "%s does not exist at %s", p, versionName(rv))
	case f.Size > core.InlineContentLimit || f.DownloadURL != "":
		return res, cerrf(apierr.TooLarge, "%s is %d bytes; blame takes files up to 1 MiB", p, f.Size)
	case !f.IsText || !utf8.Valid(f.Content):
		return res, cerrf(apierr.NotText, "%s is not a text file", p)
	}
	res.Version, res.Path, res.Blob = rv, p, f.Blob
	lines := merge.SplitLines(f.Content)
	res.LineCount = len(lines)
	res.Ranges, res.Changesets = []core.BlameRange{}, []core.Changeset{}
	if len(lines) == 0 {
		return res, nil
	}
	ids, err := s.pathIDsOf(ctx, s.pool, []string{p})
	if err != nil {
		return res, err
	}
	id, ok := ids[p]
	if !ok {
		return res, internal(errors.New("no path id for a file that exists"), "blame path id")
	}
	_, spans, err := prunedRangesOf(ctx, s.pool, rv.RefID, rv.Ref, id, rv.Seq)
	if err != nil {
		return res, err
	}
	w := &blameWalk{owner: make([]int64, len(lines)), pend: make([]int, len(lines)), left: len(lines), cur: lines, read: 1}
	for i := range w.pend {
		w.pend[i] = i
	}
	if err := s.blameWalkRows(ctx, w, rv, id, f.Level, spans, depth); err != nil {
		return res, err
	}
	res.StoppedAt, res.StoppedBecause = w.stoppedAt, w.stop
	res.Ranges = blameRanges(w.owner)
	if res.Changesets, err = s.blameChangesets(ctx, rv, w.owner); err != nil {
		return res, err
	}
	return res, nil
}

// blameWalk is the state of one walk: owner[i] is the version that owns
// line i of the file read (0 while unknown); cur is the version being
// compared, and pend[j] the file line that line j of cur stands for (-1
// once owned). read counts the versions read, left the lines without an
// owner.
type blameWalk struct {
	owner     []int64
	pend      []int
	cur       [][]byte
	left      int
	read      int
	stoppedAt int64
	stop      core.BlameStop
}

// ownAll gives every line still pending to seq and ends the walk.
func (w *blameWalk) ownAll(seq int64) {
	for _, i := range w.pend {
		if i >= 0 {
			w.owner[i] = seq
		}
	}
	w.left = 0
}

func (w *blameWalk) halt(seq int64, why core.BlameStop) {
	w.stoppedAt, w.stop = seq, why
}

// blameWalkRows walks the path's changes on rv's line back from rv.Seq.
func (s *Service) blameWalkRows(ctx context.Context, w *blameWalk, rv core.ResolvedVersion, id int64, lv core.Level, spans [][2]int64, depth int) error {
	upTo := rv.Seq
	legacy := strings.HasPrefix(rv.Ref, "legacy/")
	last := int64(0) // the oldest version whose content was compared
	for w.left > 0 {
		rows, err := s.blameRows(ctx, rv.RefID, id, upTo)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			// No add found below the content: the rows that would explain
			// it are gone, as for reclaimed content.
			w.halt(last, core.BlameStopPruned)
			return nil
		}
		upTo = rows[len(rows)-1].seq - 1
		// One meta lookup and one concurrent fetch for the batch's older
		// contents; a walk that ends inside the batch wastes the rest.
		var ats []blobAt
		for _, r := range rows {
			if r.old != nil {
				ats = append(ats, blobAt{*r.old, lv})
			}
		}
		metas, err := blobMetasAt(ctx, s.pool, ats)
		if err != nil {
			return err
		}
		var want []readWant
		for _, at := range ats {
			if m, ok := metas[at]; ok && !m.reclaimed && !m.purged && m.size <= core.InlineContentLimit {
				want = append(want, readWant{at, m})
			}
		}
		fetched := s.readMany(ctx, want)
		for _, r := range rows {
			if r.new == nil {
				continue // a delete: never above the add the walk ends at
			}
			if last == 0 {
				last = r.seq
			}
			if r.old != nil && *r.old == *r.new {
				continue // mode only: the lines did not change
			}
			// On main an import changeset (the snapshot) owns what is left;
			// on a legacy line every changeset is an imported commit.
			if r.op == core.OpAdd || r.old == nil || (r.kind == core.ChangesetImport && !legacy) {
				w.ownAll(r.seq)
				return nil
			}
			last = r.seq
			if w.read >= depth {
				w.halt(r.seq, core.BlameStopDepth)
				return nil
			}
			// The content before r is the version at r.seq-1; inside a
			// pruned range it is gone even if the bytes are still stored
			// for another version.
			if slices.ContainsFunc(spans, func(sp [2]int64) bool { return sp[0] <= r.seq-1 && r.seq-1 < sp[1] }) {
				w.halt(r.seq, core.BlameStopPruned)
				return nil
			}
			at := blobAt{*r.old, lv}
			m, ok := metas[at]
			if !ok || m.reclaimed || m.purged {
				w.halt(r.seq, core.BlameStopPruned)
				return nil
			}
			if m.size > core.InlineContentLimit {
				// Too large to compare (GET /diff renders no unified text
				// for it either): r replaced the whole file.
				w.ownAll(r.seq)
				return nil
			}
			b, err := fetched.get(ctx, s, at, m)
			if err != nil {
				if gone(err) || isReclaimed(err) || isPurged(err) {
					w.halt(r.seq, core.BlameStopPruned)
					return nil
				}
				return err
			}
			w.read++
			w.step(r.seq, merge.SplitLines(b))
			if w.left == 0 {
				return nil
			}
		}
	}
	return nil
}

// step compares older (the version before seq) with w.cur (the version at
// seq): lines of cur inside a changed hunk belong to seq, the others move
// to their line in older.
func (w *blameWalk) step(seq int64, older [][]byte) {
	hunks, ok := merge.DiffLines(older, w.cur)
	if !ok {
		hunks = []merge.DiffHunk{{Base: merge.Range{End: len(older)}, New: merge.Range{End: len(w.cur)}}}
	}
	next := make([]int, len(older))
	for i := range next {
		next[i] = -1
	}
	b := 0
	carry := func(end, off int) {
		for ; b < end; b++ {
			next[b+off] = w.pend[b]
		}
	}
	for _, h := range hunks {
		carry(h.New.Start, h.Base.Start-h.New.Start)
		for ; b < h.New.End; b++ {
			if i := w.pend[b]; i >= 0 {
				w.owner[i] = seq
				w.left--
			}
		}
	}
	carry(len(w.cur), len(older)-len(w.cur))
	w.pend, w.cur = next, older
}

// blameRows reads up to blameBatch changes of path id on a line at or
// before upTo, newest first, with their changeset's kind.
func (s *Service) blameRows(ctx context.Context, refID int16, id, upTo int64) ([]blameRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT f.seq, f.op, c.kind, f.old_blob, f.new_blob
	  FROM changeset_files f JOIN changesets c ON c.ref_id = f.ref_id AND c.seq = f.seq
	 WHERE f.path_id = $1 AND f.ref_id = $2 AND f.seq <= $3 ORDER BY f.seq DESC LIMIT $4`, id, refID, upTo, blameBatch)
	if err != nil {
		return nil, internal(err, "read blame history")
	}
	defer rows.Close()
	var out []blameRow
	for rows.Next() {
		var r blameRow
		var op, kind int16
		var oldB, newB []byte
		if err := rows.Scan(&r.seq, &op, &kind, &oldB, &newB); err != nil {
			return nil, internal(err, "scan blame history")
		}
		r.op, r.kind, r.old, r.new = core.FileOp(op), core.ChangesetKind(kind), toHash(oldB), toHash(newB)
		out = append(out, r)
	}
	return out, internal(rows.Err(), "read blame history")
}

// blameRanges folds owners into runs of the same version.
func blameRanges(owner []int64) []core.BlameRange {
	out := []core.BlameRange{}
	for i, seq := range owner {
		if n := len(out); n > 0 && out[n-1].Seq == seq {
			out[n-1].Count++
			continue
		}
		out = append(out, core.BlameRange{Start: i + 1, Count: 1, Seq: seq})
	}
	return out
}

// blameChangesets reads the changesets that own lines, newest first, with
// their messages cut to the first line.
func (s *Service) blameChangesets(ctx context.Context, rv core.ResolvedVersion, owner []int64) ([]core.Changeset, error) {
	seen := map[int64]bool{}
	var seqs []int64
	for _, seq := range owner {
		if seq != 0 && !seen[seq] {
			seen[seq] = true
			seqs = append(seqs, seq)
		}
	}
	out := []core.Changeset{}
	if len(seqs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+changesetColumns+` FROM changesets c
	 WHERE c.ref_id = $1 AND c.seq = ANY($2) ORDER BY c.seq DESC`, rv.RefID, seqs)
	if err != nil {
		return nil, internal(err, "read blame changesets")
	}
	defer rows.Close()
	for rows.Next() {
		cs, err := scanChangeset(rows, rv.Ref)
		if err != nil {
			return nil, internal(err, "scan blame changeset")
		}
		cs.Message, _, _ = strings.Cut(cs.Message, "\n")
		cs.Message = strings.TrimSuffix(cs.Message, "\r")
		out = append(out, cs)
	}
	return out, internal(rows.Err(), "read blame changesets")
}

// blameIsDir tells whether p is a directory at rv, for a path ReadFiles
// found no file at. A path the caller may not read (a concealed level)
// says nothing: it stays a missing file.
func (s *Service) blameIsDir(ctx context.Context, c core.Caller, rv core.ResolvedVersion, p string) (bool, error) {
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return false, err
	}
	if d := ra.file(p); !d.OK {
		return false, nil
	}
	var ok bool
	err = s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM paths p JOIN dir_versions d ON d.dir_id = p.path_id
	  WHERE p.is_dir AND p.path = $1 AND d.ref_id = $2 AND d.from_seq <= $3 AND (d.to_seq IS NULL OR d.to_seq > $3))`, p, rv.RefID, rv.Seq).Scan(&ok)
	return ok, internal(err, "look up directory")
}
