package pgcore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// Agent sessions as a resource (v0.3, DECISIONS D51): core.Sessions.

var _ core.Sessions = (*Service)(nil)

// sessionLockSpace keys the advisory locks claimSession takes, one of 256
// stripes per session id ("humsess\x00"; clear of outboxLock and the purge
// locks).
const sessionLockSpace int64 = 0x68756d7365737300

// claimSession makes sure a key for agent_session sid may be issued to
// principal (D51: new keys may not add another principal to a session id):
// when keys of another principal carry sid and none of principal's does,
// 409 ALREADY_EXISTS with {kind: agent_session, id} and nothing about the
// other principal. A principal that already holds sid may go on issuing
// keys for it (per-turn keys), also on an id several principals came to
// share before v0.3. The stripe lock serializes two issues of the same new
// id to different principals; it is held until tx ends. An empty sid is not
// a session and passes.
func claimSession(ctx context.Context, tx pgx.Tx, sid, principal string) error {
	if sid == "" {
		return nil
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(sid))
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, sessionLockSpace+int64(h.Sum32()&0xff)); err != nil {
		return internal(err, "lock agent session")
	}
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM access_keys WHERE agent_session = $1 AND principal <> $2)
	   AND NOT EXISTS (SELECT 1 FROM access_keys WHERE agent_session = $1 AND principal = $2)`,
		sid, principal).Scan(&taken); err != nil {
		return internal(err, "check agent session")
	}
	if taken {
		return withDetails(cerrf(apierr.AlreadyExists, "agent_session %s is already used by another principal's keys; pick another session id", sid),
			&core.AlreadyExistsDetails{Kind: "agent_session", ID: sid})
	}
	return nil
}

// sessionVis is the start of every sessions query: sub is the keys below
// the caller's key (the caller is on their issuer chain), vis the (principal,
// agent_session) pairs the caller may see. Parameters: $1 the caller's key
// id ("" for an admin, who sees everything without walking the chain), $2
// admin, $3 the caller's principal, $4 the caller's agent_session ("" for a
// key without one, which sees every session of its principal).
const sessionVis = `WITH RECURSIVE sub(key_id, depth) AS (
    SELECT key_id, 1 FROM access_keys WHERE parent_key_id = $1
  UNION ALL
    SELECT k.key_id, s.depth + 1 FROM access_keys k JOIN sub s ON k.parent_key_id = s.key_id WHERE s.depth < 64),
vis AS (
  SELECT DISTINCT principal, agent_session FROM access_keys
   WHERE agent_session IS NOT NULL
     AND ($2 OR key_id IN (SELECT key_id FROM sub)
          OR (principal = $3 AND ($4 = '' OR agent_session = $4))))`

func sessionVisArgs(c core.Caller) []any {
	admin := hasOp(c, core.OpAdmin)
	me := c.KeyID
	if admin {
		me = ""
	}
	return []any{me, admin, c.Principal, c.AgentSession}
}

// sessionGroups aggregates the visible sessions; $5 is "now" for the state.
// sort_at orders lists: last used, else the newest key's creation.
const sessionGroups = sessionVis + `,
grp AS (
  SELECT k.principal, k.agent_session AS sid,
         min(k.created_at) AS first_seen,
         max(k.last_used_at) AS last_used,
         CASE WHEN bool_or(k.expires_at IS NULL) THEN NULL ELSE max(k.expires_at) END AS expires,
         bool_or(k.revoked_at IS NULL AND (k.expires_at IS NULL OR k.expires_at > $5)) AS active,
         (array_agg(k.agent_runtime ORDER BY k.created_at DESC, k.key_id DESC))[1] AS runtime,
         (array_agg(k.agent_model ORDER BY k.created_at DESC, k.key_id DESC))[1] AS model,
         (array_agg(k.ticket ORDER BY k.created_at DESC, k.key_id DESC))[1] AS ticket,
         array_agg(DISTINCT k.agent_runtime) FILTER (WHERE k.agent_runtime IS NOT NULL) AS runtimes,
         array_agg(DISTINCT k.agent_model) FILTER (WHERE k.agent_model IS NOT NULL) AS models,
         coalesce(max(k.last_used_at), max(k.created_at)) AS sort_at
    FROM access_keys k JOIN vis v ON v.principal = k.principal AND v.agent_session = k.agent_session
   GROUP BY k.principal, k.agent_session)`

const sessionGroupCols = `principal, sid, first_seen, last_used, expires, active, runtime, model, ticket, sort_at`

func scanSessionGroup(row pgx.Row) (core.AgentSession, time.Time, error) {
	var s core.AgentSession
	var runtime, model, ticket *string
	var active bool
	var sortAt time.Time
	if err := row.Scan(&s.Principal, &s.SessionID, &s.FirstSeenAt, &s.LastUsedAt, &s.ExpiresAt, &active,
		&runtime, &model, &ticket, &sortAt); err != nil {
		return s, sortAt, err
	}
	s.Runtime, s.Model, s.Ticket = strOr(runtime), strOr(model), strOr(ticket)
	s.State = core.SessionEnded
	if active {
		s.State = core.SessionActive
	}
	s.FirstSeenAt = s.FirstSeenAt.UTC()
	for _, t := range []**time.Time{&s.LastUsedAt, &s.ExpiresAt} {
		if *t != nil {
			u := (*t).UTC()
			*t = &u
		}
	}
	return s, sortAt, nil
}

// sessionCursor is the opaque cursor of ListSessions: the last row's sort
// key.
type sessionCursor struct {
	At        int64  `json:"t"` // sort_at, Unix microseconds
	Principal string `json:"p"`
	Session   string `json:"s"`
}

func encodeSessionCursor(at time.Time, principal, sid string) string {
	b, _ := json.Marshal(sessionCursor{At: at.UnixMicro(), Principal: principal, Session: sid})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeSessionCursor(s string) (*sessionCursor, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	var cur sessionCursor
	if err != nil || json.Unmarshal(b, &cur) != nil || cur.Principal == "" || cur.Session == "" {
		return nil, cerr(apierr.InvalidArgument, "bad cursor")
	}
	return &cur, nil
}

// ListSessions: see core.Sessions.
func (s *Service) ListSessions(ctx context.Context, c core.Caller, req core.ListSessionsRequest) (core.SessionPage, error) {
	if err := needRead(c); err != nil {
		return core.SessionPage{}, err
	}
	switch req.State {
	case 0, core.SessionActive, core.SessionEnded:
	default:
		return core.SessionPage{}, cerr(apierr.InvalidArgument, "state must be active or ended")
	}
	cur, err := decodeSessionCursor(req.Page.Cursor)
	if err != nil {
		return core.SessionPage{}, err
	}
	limit := clampLimit(req.Page.Limit)
	args := append(sessionVisArgs(c), s.now(), req.Principal, req.Runtime, req.Model, int16(req.State), limit+1)
	where := `($6 = '' OR principal = $6) AND ($7 = '' OR $7 = ANY(runtimes)) AND ($8 = '' OR $8 = ANY(models))
	   AND ($9 = 0 OR active = ($9 = 1))`
	if cur != nil {
		args = append(args, time.UnixMicro(cur.At).UTC(), cur.Principal, cur.Session)
		where += ` AND (sort_at, principal, sid) < ($11, $12, $13)`
	}
	rows, err := s.pool.Query(ctx, sessionGroups+` SELECT `+sessionGroupCols+` FROM grp WHERE `+where+`
	  ORDER BY sort_at DESC, principal DESC, sid DESC LIMIT $10`, args...)
	if err != nil {
		return core.SessionPage{}, internal(err, "list sessions")
	}
	defer rows.Close()
	var page core.SessionPage
	var sortAts []time.Time
	for rows.Next() {
		g, at, err := scanSessionGroup(rows)
		if err != nil {
			return core.SessionPage{}, internal(err, "scan session")
		}
		page.Sessions = append(page.Sessions, g)
		sortAts = append(sortAts, at)
	}
	if err := rows.Err(); err != nil {
		return core.SessionPage{}, internal(err, "list sessions")
	}
	rows.Close()
	if len(page.Sessions) > limit {
		page.Sessions = page.Sessions[:limit]
		last := page.Sessions[limit-1]
		page.NextCursor = encodeSessionCursor(sortAts[limit-1], last.Principal, last.SessionID)
	}
	for i := range page.Sessions {
		if err := s.fillSession(ctx, c, &page.Sessions[i], false); err != nil {
			return core.SessionPage{}, err
		}
	}
	return page, nil
}

// findSession resolves (sid, principal) to the one session the caller may
// see: NOT_FOUND when there is none (or sid is outside the pattern), and
// INVALID_ARGUMENT naming the principals when principal is "" and the
// caller may see sid under several (an id shared before v0.3, D51).
func (s *Service) findSession(ctx context.Context, c core.Caller, sid, principal string) (core.AgentSession, error) {
	notFound := cerrf(apierr.NotFound, "no session %s", sid)
	if !core.ValidSessionID(sid) {
		return core.AgentSession{}, notFound
	}
	args := append(sessionVisArgs(c), s.now(), sid, principal)
	rows, err := s.pool.Query(ctx, sessionGroups+` SELECT `+sessionGroupCols+` FROM grp
	   WHERE sid = $6 AND ($7 = '' OR principal = $7) ORDER BY principal`, args...)
	if err != nil {
		return core.AgentSession{}, internal(err, "read session")
	}
	defer rows.Close()
	var found []core.AgentSession
	for rows.Next() {
		g, _, err := scanSessionGroup(rows)
		if err != nil {
			return core.AgentSession{}, internal(err, "scan session")
		}
		found = append(found, g)
	}
	if err := rows.Err(); err != nil {
		return core.AgentSession{}, internal(err, "read session")
	}
	switch len(found) {
	case 0:
		return core.AgentSession{}, notFound
	case 1:
		return found[0], nil
	}
	names := make([]string, len(found))
	for i, g := range found {
		names[i] = g.Principal
	}
	return core.AgentSession{}, cerrf(apierr.InvalidArgument,
		"session %s is shared by keys of several principals (%s); pass principal to pick one", sid, strings.Join(names, ", "))
}

// GetSession: see core.Sessions.
func (s *Service) GetSession(ctx context.Context, c core.Caller, sessionID, principal string) (core.AgentSession, error) {
	if err := needRead(c); err != nil {
		return core.AgentSession{}, err
	}
	g, err := s.findSession(ctx, c, sessionID, principal)
	if err != nil {
		return core.AgentSession{}, err
	}
	if err := s.fillSession(ctx, c, &g, true); err != nil {
		return core.AgentSession{}, err
	}
	return g, nil
}

// fillSession adds the keys the caller may see and the counts; with full,
// also the drafts and merges the caller may read.
func (s *Service) fillSession(ctx context.Context, c core.Caller, g *core.AgentSession, full bool) error {
	var err error
	if g.Keys, err = s.sessionKeys(ctx, c, g.Principal, g.SessionID); err != nil {
		return err
	}
	if g.Counts, err = s.sessionCounts(ctx, g.Principal, g.SessionID); err != nil {
		return err
	}
	if !full {
		return nil
	}
	if g.Drafts, err = s.sessionDrafts(ctx, c, g.Principal, g.SessionID); err != nil {
		return err
	}
	g.Merges, err = s.sessionMerges(ctx, c, g.Principal, g.SessionID)
	return err
}

// sessionKeys lists the session's keys the caller may see as GetKey (the key
// itself, a key below the caller's, or any key for an admin), newest first.
func (s *Service) sessionKeys(ctx context.Context, c core.Caller, principal, sid string) ([]core.KeyInfo, error) {
	admin := hasOp(c, core.OpAdmin)
	me := c.KeyID
	if admin {
		me = ""
	}
	rows, err := s.pool.Query(ctx, `WITH RECURSIVE sub(key_id, depth) AS (
	    SELECT key_id, 1 FROM access_keys WHERE parent_key_id = $1
	  UNION ALL
	    SELECT k.key_id, s.depth + 1 FROM access_keys k JOIN sub s ON k.parent_key_id = s.key_id WHERE s.depth < 64)
	  SELECT `+keyColumns+` FROM access_keys
	   WHERE principal = $3 AND agent_session = $4
	     AND ($2 OR key_id = $5 OR key_id IN (SELECT key_id FROM sub))
	   ORDER BY created_at DESC, key_id DESC`, me, admin, principal, sid, c.KeyID)
	if err != nil {
		return nil, internal(err, "list session keys")
	}
	defer rows.Close()
	out := []core.KeyInfo{}
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, internal(err, "scan session key")
		}
		out = append(out, k)
	}
	return out, internal(rows.Err(), "list session keys")
}

// sessionCounts counts what the whole session did (SessionCounts).
func (s *Service) sessionCounts(ctx context.Context, principal, sid string) (core.SessionCounts, error) {
	var n core.SessionCounts
	err := s.pool.QueryRow(ctx, `SELECT
	   (SELECT count(*) FROM drafts WHERE owner = $1 AND agent_session = $2 AND kind = 1),
	   (SELECT count(*) FROM draft_revisions WHERE author = $1 AND agent_session = $2 AND kind IN ($3, $4, $5)),
	   (SELECT count(*) FROM changesets WHERE author = $1 AND agent_session = $2 AND kind <> $6),
	   (SELECT count(*) FROM outbox WHERE type = $7 AND draft_id IN
	      (SELECT draft_id FROM drafts WHERE owner = $1 AND agent_session = $2)),
	   (SELECT count(*) FROM audit_log WHERE principal = $1 AND agent_session = $2
	      AND action IN ('thread.create', 'comment.add') AND result = $8),
	   (SELECT count(*) FROM audit_log WHERE principal = $1 AND agent_session = $2 AND result = $9)`,
		principal, sid, int16(core.RevChanges), int16(core.RevRebase), int16(core.RevResolve),
		int16(core.ChangesetImport), string(core.EventDraftConflict), int16(core.AuditOK), int16(core.AuditDenied)).
		Scan(&n.Drafts, &n.Revisions, &n.Merges, &n.Conflicts, &n.Comments, &n.Denied)
	return n, internal(err, "count session")
}

// sessionScan bounds how many candidate drafts or changesets GetSession
// looks at to fill its lists of at most core.MaxSessionItems visible ones.
// Both lists are judged in batches (draftsVisible, sessionMerges), not one
// read per candidate.
const sessionScan = 5 * core.MaxSessionItems

// sessionDrafts lists drafts the session opened or wrote (kind draft),
// newest first, that the caller may read now (as GetDraft).
func (s *Service) sessionDrafts(ctx context.Context, c core.Caller, principal, sid string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT draft_id FROM drafts
	   WHERE kind = 1 AND ((owner = $1 AND agent_session = $2)
	         OR draft_id IN (SELECT draft_id FROM draft_revisions WHERE author = $1 AND agent_session = $2))
	   ORDER BY created_at DESC, draft_id DESC LIMIT $3`, principal, sid, sessionScan)
	if err != nil {
		return nil, internal(err, "list session drafts")
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, internal(err, "list session drafts")
	}
	vis, err := s.draftsVisible(ctx, c, ids)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, id := range ids {
		if _, ok := vis[id]; !ok {
			continue
		}
		if out = append(out, id); len(out) == core.MaxSessionItems {
			break
		}
	}
	return out, nil
}

// draftsVisible loads the drafts named in ids and keeps the ones the caller
// may read now, by the rule of visibleDraft (canSeeDraft: admin, the owner,
// or merge on every path; then the level of every path), in three reads
// whatever the number of ids: the drafts, their files, the policy. Missing
// ids are left out like hidden ones.
func (s *Service) draftsVisible(ctx context.Context, c core.Caller, ids []string) (map[string]draftRow, error) {
	out := map[string]draftRow{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+draftColumns+` FROM drafts d WHERE d.draft_id = ANY($1)`, ids)
	if err != nil {
		return nil, internal(err, "read drafts")
	}
	ds, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (draftRow, error) { return scanDraft(r) })
	if err != nil {
		return nil, internal(err, "read drafts")
	}
	if len(ds) == 0 {
		return out, nil
	}
	frows, err := s.pool.Query(ctx, `SELECT f.draft_id, p.path FROM draft_files f JOIN paths p ON p.path_id = f.path_id
	   WHERE f.draft_id = ANY($1)`, ids)
	if err != nil {
		return nil, internal(err, "read draft files")
	}
	files := map[string][]string{}
	for frows.Next() {
		var id, p string
		if err := frows.Scan(&id, &p); err != nil {
			frows.Close()
			return nil, internal(err, "scan draft file")
		}
		files[id] = append(files[id], p)
	}
	frows.Close()
	if err := frows.Err(); err != nil {
		return nil, internal(err, "read draft files")
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return nil, err
	}
	for _, d := range ds {
		if draftVisibleWith(c, d, files[d.id], ra) {
			out[d.id] = d
		}
	}
	return out, nil
}

// draftVisibleWith is canSeeDraftAuth on a draft whose changed files are
// already read: ops and key paths (canSeeDraftPaths, ownsDraftFiles), then
// the level and agent condition of every path. TestDraftsVisibleMatches
// keeps the two in step.
func draftVisibleWith(c core.Caller, d draftRow, files []string, ra readAuth) bool {
	all := append(slices.Clone(d.scope), files...)
	ok := hasOp(c, core.OpAdmin)
	if !ok && c.Principal == d.owner && (c.Kind != core.KeySession || d.session == c.AgentSession) {
		ok = true
		for _, p := range all {
			if !auth.Covers(c.Paths, p) {
				ok = false
				break
			}
		}
	}
	if !ok && hasOp(c, core.OpMerge) {
		ok = auth.CheckPaths(scopeOf(c), auth.OpMerge, all...) == nil
	}
	if !ok {
		return false
	}
	for _, p := range all {
		if !ra.levelOnly(p) {
			return false
		}
	}
	return true
}

// DraftTitles returns the titles of the drafts in ids the caller may read
// as GET /drafts/{id} (draftsVisible); the others are absent. GET /activity
// uses it for its title field: a key hears a draft's events when it may
// read any one of the draft's paths (D38), which does not let it read the
// draft. A caller without read gets none.
func (s *Service) DraftTitles(ctx context.Context, c core.Caller, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if needRead(c) != nil {
		return out, nil
	}
	vis, err := s.draftsVisible(ctx, c, ids)
	if err != nil {
		return nil, err
	}
	for id, d := range vis {
		out[id] = d.title
	}
	return out, nil
}

// sessionMerges lists the changesets the session produced ("main@1840"),
// newest first, leaving out the ones the caller would get as hidden (13.4)
// from GET /changesets: a changeset with files none of which the caller may
// read. Candidates are judged MaxSessionItems at a time, each batch one read
// of their files, until the list is full.
func (s *Service) sessionMerges(ctx context.Context, c core.Caller, principal, sid string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT r.name, cs.ref_id, cs.seq, cs.file_count FROM changesets cs JOIN refs r ON r.ref_id = cs.ref_id
	   WHERE cs.author = $1 AND cs.agent_session = $2 AND cs.kind <> $3
	   ORDER BY cs.created_at DESC, cs.ref_id, cs.seq DESC LIMIT $4`, principal, sid, int16(core.ChangesetImport), sessionScan)
	if err != nil {
		return nil, internal(err, "list session merges")
	}
	type ver struct {
		ref   string
		refID int16
		seq   int64
		files int
	}
	var vers []ver
	for rows.Next() {
		var v ver
		if err := rows.Scan(&v.ref, &v.refID, &v.seq, &v.files); err != nil {
			rows.Close()
			return nil, internal(err, "scan session merge")
		}
		vers = append(vers, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, internal(err, "list session merges")
	}
	out := []string{}
	if len(vers) == 0 {
		return out, nil
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return nil, err
	}
	type rs struct {
		ref int16
		seq int64
	}
	for start := 0; start < len(vers); start += core.MaxSessionItems {
		batch := vers[start:min(start+core.MaxSessionItems, len(vers))]
		refIDs, seqs := make([]int16, len(batch)), make([]int64, len(batch))
		for i, v := range batch {
			refIDs[i], seqs[i] = v.refID, v.seq
		}
		frows, err := s.pool.Query(ctx, `SELECT f.ref_id, f.seq, p.path FROM changeset_files f
		   JOIN unnest($1::int2[], $2::int8[]) AS k(ref_id, seq) ON f.ref_id = k.ref_id AND f.seq = k.seq
		   JOIN paths p ON p.path_id = f.path_id`, refIDs, seqs)
		if err != nil {
			return nil, internal(err, "read session merge files")
		}
		readable := map[rs]bool{}
		for frows.Next() {
			var k rs
			var p string
			if err := frows.Scan(&k.ref, &k.seq, &p); err != nil {
				frows.Close()
				return nil, internal(err, "scan session merge file")
			}
			if !readable[k] && ra.file(p).OK {
				readable[k] = true
			}
		}
		frows.Close()
		if err := frows.Err(); err != nil {
			return nil, internal(err, "read session merge files")
		}
		for _, v := range batch {
			// As Changeset: no file readable while it has files is Hidden.
			if v.files > 0 && !readable[rs{v.refID, v.seq}] {
				continue
			}
			if out = append(out, v.ref+"@"+strconv.FormatInt(v.seq, 10)); len(out) == core.MaxSessionItems {
				return out, nil
			}
		}
	}
	return out, nil
}

// timelineScanBatches caps the batches of limit+1 entries SessionTimeline
// reads to fill one page past entries the caller may not see.
const timelineScanBatches = 10

// SessionTimeline: see core.Sessions. The cursor is the audit id to read
// below (decimal).
func (s *Service) SessionTimeline(ctx context.Context, c core.Caller, req core.SessionTimelineRequest) (core.SessionTimelinePage, error) {
	if err := needRead(c); err != nil {
		return core.SessionTimelinePage{}, err
	}
	var before int64
	if req.Page.Cursor != "" {
		n, err := strconv.ParseInt(req.Page.Cursor, 10, 64)
		if err != nil || n < 1 {
			return core.SessionTimelinePage{}, cerr(apierr.InvalidArgument, "bad cursor")
		}
		before = n
	}
	g, err := s.findSession(ctx, c, req.SessionID, req.Principal)
	if err != nil {
		return core.SessionTimelinePage{}, err
	}
	limit := clampLimit(req.Page.Limit)
	admin := hasOp(c, core.OpAdmin)
	tv := &targetVis{s: s, c: c, seen: map[string]bool{}}
	page := core.SessionTimelinePage{SessionID: g.SessionID, Entries: []core.SessionTimelineEntry{}}
	for batch := 0; batch < timelineScanBatches; batch++ {
		rows, err := s.pool.Query(ctx, `SELECT id, at, key_id, action, target, result, error_code, idem_key, detail::text
		  FROM audit_log
		 WHERE principal = $1 AND agent_session = $2 AND ($3 = '' OR action = $3) AND ($4 = 0 OR id < $4)
		 ORDER BY id DESC LIMIT $5`, g.Principal, g.SessionID, req.Action, before, limit+1)
		if err != nil {
			return core.SessionTimelinePage{}, internal(err, "read session timeline")
		}
		var got []core.SessionTimelineEntry
		for rows.Next() {
			var e core.SessionTimelineEntry
			var keyID, errCode, idem, detail *string
			var result int16
			if err := rows.Scan(&e.AuditID, &e.At, &keyID, &e.Action, &e.Target, &result, &errCode, &idem, &detail); err != nil {
				rows.Close()
				return core.SessionTimelinePage{}, internal(err, "scan session timeline")
			}
			e.At, e.KeyID, e.ErrorCode, e.IdemKey = e.At.UTC(), strOr(keyID), strOr(errCode), strOr(idem)
			e.Result = core.AuditResult(result)
			if admin && detail != nil {
				dec := json.NewDecoder(strings.NewReader(*detail))
				dec.UseNumber()
				_ = dec.Decode(&e.Detail)
			}
			got = append(got, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return core.SessionTimelinePage{}, internal(err, "read session timeline")
		}
		// got[limit], when there, only says that more rows follow.
		for i, e := range got[:min(len(got), limit)] {
			before = e.AuditID
			if !admin {
				ok, err := tv.visible(ctx, e.Target)
				if err != nil {
					return core.SessionTimelinePage{}, err
				}
				if !ok {
					continue
				}
				// The key that acted, as in GET /keys/{id}: only a key
				// the caller may see is named (the same memo as
				// "key/<id>" targets).
				if e.KeyID != "" {
					if ok, err := tv.visible(ctx, "key/"+e.KeyID); err != nil {
						return core.SessionTimelinePage{}, err
					} else if !ok {
						e.KeyID = ""
					}
				}
			}
			page.Entries = append(page.Entries, e)
			if len(page.Entries) == limit {
				if i+1 < len(got) {
					page.NextCursor = strconv.FormatInt(before, 10)
				}
				return page, nil
			}
		}
		if len(got) <= limit {
			return page, nil // the end of the session's entries
		}
	}
	// Scanned enough rows the caller may not see: let it go on from here.
	page.NextCursor = strconv.FormatInt(before, 10)
	return page, nil
}

// targetVis decides, for a caller without admin, whether it may read an
// audit entry's target now (SessionTimeline): a draft it may read
// (GetDraft), a version GET /changesets shows it, a key it may see
// (GetKey), a repo it may list, a path it may read. Targets naming nothing
// ("key/-" of a refused issue) are shown; any other kind (blobs, webhooks,
// admin jobs) is left out.
type targetVis struct {
	s    *Service
	c    core.Caller
	ra   *readAuth
	seen map[string]bool
}

func (t *targetVis) auth(ctx context.Context) (readAuth, error) {
	if t.ra == nil {
		ra, err := t.s.readAuth(ctx, t.c)
		if err != nil {
			return readAuth{}, err
		}
		t.ra = &ra
	}
	return *t.ra, nil
}

func (t *targetVis) visible(ctx context.Context, target string) (bool, error) {
	if ok, seen := t.seen[target]; seen {
		return ok, nil
	}
	ok, err := t.decide(ctx, target)
	if err != nil {
		return false, err
	}
	t.seen[target] = ok
	return ok, nil
}

func (t *targetVis) decide(ctx context.Context, target string) (bool, error) {
	if strings.HasPrefix(target, "/") {
		ra, err := t.auth(ctx)
		if err != nil {
			return false, err
		}
		return ra.path(target).OK, nil
	}
	kind, id, ok := strings.Cut(target, "/")
	if ok {
		if id == "-" || id == "" {
			return slices.Contains([]string{"draft", "key", "repo"}, kind), nil
		}
		switch kind {
		case "draft":
			_, err := t.s.visibleDraft(ctx, t.s.pool, t.c, id)
			return visibleOrHidden(err)
		case "key":
			return t.s.keyVisible(ctx, t.c, id)
		case "repo":
			ra, err := t.auth(ctx)
			if err != nil {
				return false, err
			}
			return ra.repoVisible("/" + id + "/"), nil
		}
		return false, nil
	}
	if ref, seqStr, ok := strings.Cut(target, "@"); ok {
		seq, err := strconv.ParseInt(seqStr, 10, 64)
		if err != nil {
			return false, nil
		}
		cs, err := t.s.Changeset(ctx, t.c, ref, seq)
		if ok, err := visibleOrHidden(err); !ok || err != nil {
			return ok, err
		}
		return !cs.Hidden, nil
	}
	return false, nil
}

// visibleOrHidden maps a read's error to "visible": nil is, a 4xx a caller
// gets for something it may not see (or that is gone) is not; anything
// else is returned.
func visibleOrHidden(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	switch coreCode(err) {
	case apierr.NotFound, apierr.PathForbidden, apierr.OpForbidden, apierr.VersionPruned, apierr.InvalidArgument:
		return false, nil
	}
	return false, err
}
