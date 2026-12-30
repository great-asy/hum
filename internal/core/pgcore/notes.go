package pgcore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// Version notes (v0.3, D51; core.Discussion): a short note on main@N about
// a prefix, read by agents before they branch from main@N. Table
// version_notes (migration 0011). Notes are immutable; DELETE removes the
// row (the audit entry keeps who deleted which note, not its text).
//
// note.created (D51) is written by noteEvent in the transaction that
// inserts the note.

type noteRow struct {
	id        string
	seq       int64
	prefix    string
	body      string
	principal string
	session   *string
	actor     []byte
	createdAt time.Time
}

const noteCols = `n.note_id, n.seq, n.prefix, n.body, n.principal, n.agent_session, n.actor, n.created_at`

func scanNote(row scanner) (noteRow, error) {
	var n noteRow
	err := row.Scan(&n.id, &n.seq, &n.prefix, &n.body, &n.principal, &n.session, &n.actor, &n.createdAt)
	return n, err
}

func (n noteRow) toNote() (core.VersionNote, error) {
	a, err := parseActor(n.actor)
	if err != nil {
		return core.VersionNote{}, err
	}
	return core.VersionNote{ID: n.id, Seq: n.seq, Prefix: n.prefix, Body: n.body, Author: a, CreatedAt: n.createdAt.UTC()}, nil
}

func noteNotFound(id string) error { return cerrf(apierr.NotFound, "note %s not found", id) }

// noteEvent writes note.created (D51): paths = [prefix], so
// internal/store's event filter sends it all or nothing to keys that may
// read the prefix itself as a file there, and the NoteCreatedData payload
// (note_id, version, prefix, excerpt of core.ExcerptLength characters).
func (s *Service) noteEvent(ctx context.Context, tx pgx.Tx, st *txState, c core.Caller, now time.Time, n core.VersionNote) error {
	return s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventNoteCreated, refID: mainRefID, paths: []string{n.Prefix},
		payload: map[string]any{"note_id": n.ID, "version": "main@" + strconv.FormatInt(n.Seq, 10), "prefix": n.Prefix,
			"excerpt": excerpt(n.Body)}})
}

// CreateNote implements core.Discussion.
func (s *Service) CreateNote(ctx context.Context, c core.Caller, req core.CreateNoteRequest) (core.VersionNote, error) {
	out, err := s.createNote(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "note.create", "note", req.Idem, err)
	}
	return out, err
}

func (s *Service) createNote(ctx context.Context, c core.Caller, req core.CreateNoteRequest) (core.VersionNote, error) {
	var out core.VersionNote
	if err := needRead(c); err != nil {
		return out, err
	}
	version := req.Version
	if version == "" {
		return out, cerr(apierr.InvalidArgument, "version is required (main or main@N)")
	}
	if !noteVersionRE.MatchString(version) {
		return out, cerrf(apierr.InvalidArgument, "version %q must be main or main@N", version)
	}
	prefix, err := normPathOrPrefix(req.Prefix)
	if err != nil {
		return out, err
	}
	if err := checkBody("body", req.Body, core.MaxNoteBody); err != nil {
		return out, err
	}
	actor, err := discActorJSON(c)
	if err != nil {
		return out, err
	}
	now := s.now()
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		ra, err := s.readAuthOn(ctx, tx, c)
		if err != nil {
			return err
		}
		// 1. read, as a file at prefix.
		if err := ra.deny(prefix, ra.file(prefix)); err != nil {
			return err
		}
		// 2. exists at main@N: the same answer as a concealed prefix.
		rv, _, err := s.resolve(ctx, tx, c, version)
		if err != nil {
			return err
		}
		ok, err := s.existsOnMain(ctx, tx, prefix, rv.Seq)
		if err != nil {
			return err
		}
		if !ok {
			return cerrf(apierr.NotFound, "%s not found", prefix)
		}
		// 3. write on prefix: op, key paths, level.
		if err := needWrite(c, prefix); err != nil {
			return err
		}
		if err := s.writeDeny(c, prefix, policy.CanWrite(c, ra.snap, s.levels, prefix)); err != nil {
			return err
		}
		out = core.VersionNote{ID: s.ids.New("vn"), Seq: rv.Seq, Prefix: prefix, Body: req.Body, Author: discActorOf(c), CreatedAt: now}
		if _, err := tx.Exec(ctx, `INSERT INTO version_notes (note_id, seq, prefix, body, principal, key_id, agent_session, actor, created_at)
		  VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9)`,
			out.ID, out.Seq, out.Prefix, out.Body, c.Principal, nullStr(c.KeyID), nullStr(c.AgentSession), string(actor), now); err != nil {
			return internal(err, "insert note")
		}
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		au := auditFor(c, now, "note.create", "note/"+out.ID, req.Idem)
		au.Detail = map[string]any{"version": "main@" + strconv.FormatInt(out.Seq, 10), "prefix": prefix}
		if _, err := appendAudit(ctx, tx, au); err != nil {
			return err
		}
		return s.noteEvent(ctx, tx, st, c, now, out)
	})
	if err != nil {
		return core.VersionNote{}, err
	}
	return out, nil
}

// noteCursor is GET /notes's cursor: the last note's (seq, id).
type noteCursor struct {
	Seq int64  `json:"s"`
	ID  string `json:"i"`
}

// ListNotes implements core.Discussion.
func (s *Service) ListNotes(ctx context.Context, c core.Caller, req core.ListNotesRequest) (core.VersionNotePage, error) {
	page := core.VersionNotePage{Notes: []core.VersionNote{}}
	if err := needRead(c); err != nil {
		return page, err
	}
	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if req.Path != "" {
		p, err := normPathOrPrefix(req.Path)
		if err != nil {
			return page, err
		}
		// The note's prefix contains p (equal, or a directory above it),
		// or lies under p.
		x := arg(p)
		cond := "n.prefix = " + x + " OR (right(n.prefix, 1) = '/' AND starts_with(" + x + ", n.prefix))"
		if strings.HasSuffix(p, "/") {
			cond += " OR starts_with(n.prefix, " + x + ")"
		}
		where = append(where, "("+cond+")")
	}
	if req.FromSeq != nil {
		if *req.FromSeq < 0 {
			return page, cerr(apierr.InvalidArgument, "from_seq must be at least 0")
		}
		where = append(where, "n.seq >= "+arg(*req.FromSeq))
	}
	if req.ToSeq != nil {
		if *req.ToSeq < 0 {
			return page, cerr(apierr.InvalidArgument, "to_seq must be at least 0")
		}
		where = append(where, "n.seq <= "+arg(*req.ToSeq))
	}
	if req.Author != "" {
		where = append(where, "n.principal = "+arg(req.Author))
	}
	var after *noteCursor
	if req.Page.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(req.Page.Cursor)
		var nc noteCursor
		if err != nil || json.Unmarshal(raw, &nc) != nil || checkID("vn", nc.ID) != nil {
			return page, cerr(apierr.InvalidArgument, "bad cursor")
		}
		after = &nc
	}
	limit := clampLimit(req.Page.Limit)
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return page, err
	}
	var notes []noteRow
	scanned := 0
	more := false
	var last *noteCursor
	for len(notes) <= limit && scanned < listScanCap {
		cond := append([]string(nil), where...)
		cargs := append([]any(nil), args...)
		if after != nil {
			cargs = append(cargs, after.Seq, after.ID)
			cond = append(cond, "(n.seq, n.note_id) < ($"+strconv.Itoa(len(cargs)-1)+", $"+strconv.Itoa(len(cargs))+")")
		}
		sql := `SELECT ` + noteCols + ` FROM version_notes n`
		if len(cond) > 0 {
			sql += ` WHERE ` + strings.Join(cond, " AND ")
		}
		batch := max(limit+1, listScanBatch)
		cargs = append(cargs, batch)
		sql += ` ORDER BY n.seq DESC, n.note_id DESC LIMIT $` + strconv.Itoa(len(cargs))
		rows, err := s.pool.Query(ctx, sql, cargs...)
		if err != nil {
			return page, internal(err, "read notes")
		}
		var got []noteRow
		for rows.Next() {
			n, err := scanNote(rows)
			if err != nil {
				rows.Close()
				return page, internal(err, "scan note")
			}
			got = append(got, n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return page, internal(err, "read notes")
		}
		for _, n := range got {
			scanned++
			after = &noteCursor{Seq: n.seq, ID: n.id}
			if !ra.file(n.prefix).OK {
				continue
			}
			notes = append(notes, n)
			if len(notes) > limit {
				break
			}
		}
		if len(got) < batch {
			break
		}
		if scanned >= listScanCap && len(notes) <= limit {
			more, last = true, after
		}
	}
	if len(notes) > limit {
		notes = notes[:limit]
		more = true
		last = &noteCursor{Seq: notes[limit-1].seq, ID: notes[limit-1].id}
	}
	for _, n := range notes {
		v, err := n.toNote()
		if err != nil {
			return page, err
		}
		page.Notes = append(page.Notes, v)
	}
	if more && last != nil {
		b, _ := json.Marshal(last)
		page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	return page, nil
}

// DeleteNote implements core.Discussion.
func (s *Service) DeleteNote(ctx context.Context, c core.Caller, req core.DeleteNoteRequest) error {
	err := s.deleteNote(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "note.delete", "note/"+req.NoteID, req.Idem, err)
	}
	return err
}

func (s *Service) deleteNote(ctx context.Context, c core.Caller, req core.DeleteNoteRequest) error {
	if err := needRead(c); err != nil {
		return err
	}
	if err := checkID("vn", req.NoteID); err != nil {
		return err
	}
	now := s.now()
	return s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		n, err := scanNote(tx.QueryRow(ctx, `SELECT `+noteCols+` FROM version_notes n WHERE n.note_id = $1 FOR UPDATE`, req.NoteID))
		if isNoRows(err) {
			return noteNotFound(req.NoteID)
		}
		if err != nil {
			return internal(err, "read note")
		}
		ra, err := s.readAuthOn(ctx, tx, c)
		if err != nil {
			return err
		}
		if !ra.file(n.prefix).OK {
			return noteNotFound(req.NoteID)
		}
		if !isAuthor(c, n.principal, strOr(n.session)) && !hasOp(c, core.OpAdmin) {
			return withDetails(cerrf(apierr.OpForbidden, "only the author or a key with admin may delete note %s", n.id),
				&core.PathForbiddenDetails{Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops})
		}
		if _, err := tx.Exec(ctx, `DELETE FROM version_notes WHERE note_id = $1`, n.id); err != nil {
			return internal(err, "delete note")
		}
		if err := saveIdem(ctx, tx, req.Idem, struct{}{}, nil); err != nil {
			return err
		}
		au := auditFor(c, now, "note.delete", "note/"+n.id, req.Idem)
		au.Detail = map[string]any{"version": "main@" + strconv.FormatInt(n.seq, 10), "prefix": n.prefix, "author": n.principal}
		_, err = appendAudit(ctx, tx, au)
		return err
	})
}
