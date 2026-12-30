package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
)

// GET /activity (v0.3, D51): the outbox read newest first, filtered and
// redacted for the caller exactly as GET /events (visibleTo), with the
// feed's filters and two display fields. Not a store of its own.

var _ api.Activity = (*EventsAPI)(nil)

// OutboxFilter narrows OutboxBefore in SQL; empty fields do not filter.
type OutboxFilter struct {
	// DraftID matches outbox.draft_id (index outbox_draft).
	DraftID string
	// Principal matches the actor's principal or on_behalf.
	Principal string
	// Session matches the actor's session.
	Session string
}

// OutboxBefore returns outbox rows with after < event_id < before (before
// 0: no upper bound) that pass f, newest first, at most limit. Only the
// conditions f sets go into the query, so a draft_id one can use the
// outbox_draft index.
func (s *EventStore) OutboxBefore(ctx context.Context, before, after int64, limit int, f OutboxFilter) ([]events.OutboxEvent, error) {
	sql := `SELECT ` + outboxCols + ` FROM outbox WHERE event_id > $1`
	args := []any{after}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if before > 0 {
		sql += ` AND event_id < ` + arg(before)
	}
	if f.DraftID != "" {
		sql += ` AND draft_id = ` + arg(f.DraftID)
	}
	if f.Principal != "" {
		p := arg(f.Principal)
		sql += ` AND (actor->>'principal' = ` + p + ` OR actor->>'on_behalf' = ` + p + `)`
	}
	if f.Session != "" {
		sql += ` AND actor->>'session' = ` + arg(f.Session)
	}
	sql += ` ORDER BY event_id DESC LIMIT ` + arg(limit)
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("store: outbox read: %w", err)
	}
	return collectOutbox(rows)
}

// DraftTitles gives the titles of the drafts a caller may read as
// GET /drafts/{id} (the owner, or merge on every path, and the level of
// each; pgcore.Service.DraftTitles); the others are absent. GET /activity
// shows a draft event's title only for those: a key hears a draft's events
// when it may read any one of its paths (D38), which is not enough to read
// the draft (#173).
type DraftTitles interface {
	DraftTitles(ctx context.Context, c core.Caller, ids []string) (map[string]string, error)
}

// DraftTitles is the target's when it has them (humd sets core there);
// otherwise, and before Set, no draft has a title for anyone.
func (l *LatePolicy) DraftTitles(ctx context.Context, c core.Caller, ids []string) (map[string]string, error) {
	if dt, ok := l.get().(DraftTitles); ok {
		return dt.DraftTitles(ctx, c, ids)
	}
	return map[string]string{}, nil
}

// MaxActivityTitle caps ActivityItem.title (openapi: at most 200
// characters).
const MaxActivityTitle = 200

// ListActivity: see api.Activity. The cursor is the decimal event id to
// read below. One call reads at most maxScanFactor*limit rows; when they
// run out before the page is full, the page is short and the cursor goes on
// from the last row read. draft_id, principal and session are filtered in
// the query (OutboxFilter), so they do not count against that bound; types,
// prefix, actor_kind (inferred for old events) and repo are judged per row.
func (a *EventsAPI) ListActivity(ctx context.Context, c core.Caller, q api.ActivityQuery) (api.ActivityPage, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = core.DefaultPageLimit
	}
	var before int64
	if q.Cursor != "" {
		n, err := strconv.ParseInt(q.Cursor, 10, 64)
		if err != nil || n < 1 {
			return api.ActivityPage{}, &core.Error{Code: apierr.InvalidArgument, Message: "bad cursor"}
		}
		before = n
	}
	r, err := a.reader(ctx, c)
	if err != nil {
		return api.ActivityPage{}, err
	}
	filter := events.Webhook{Types: q.Types}
	if q.Prefix != "" {
		filter.Prefixes = []string{q.Prefix}
	}
	page := api.ActivityPage{Items: []api.ActivityItem{}}
	var vis []events.OutboxEvent
	budget := maxScanFactor * limit
	for budget > 0 {
		n := min(limit+1, budget)
		rows, err := a.cfg.Store.OutboxBefore(ctx, before, q.After, n,
			OutboxFilter{DraftID: q.DraftID, Principal: q.Principal, Session: q.Session})
		if err != nil {
			return api.ActivityPage{}, err
		}
		budget -= len(rows)
		match := func(ev events.OutboxEvent) bool {
			return events.Matches(filter, ev) && actorMatches(q, ev.Actor) && (q.DraftID == "" || ev.DraftID == q.DraftID)
		}
		var cand []events.OutboxEvent
		for _, ev := range rows {
			if match(ev) {
				cand = append(cand, ev)
			}
		}
		if err := r.prefetchDrafts(ctx, cand); err != nil {
			return api.ActivityPage{}, err
		}
		for i, ev := range rows {
			before = ev.EventID
			if !match(ev) {
				continue
			}
			v, ok, err := r.visible(ctx, ev)
			if err != nil {
				return api.ActivityPage{}, err
			}
			if !ok || (q.Repo != "" && !slices.Contains(eventRepos(v), q.Repo)) {
				continue
			}
			vis = append(vis, v)
			if len(vis) == limit {
				if i+1 < len(rows) || len(rows) == n {
					page.NextCursor = strconv.FormatInt(before, 10)
				}
				return a.activityPage(ctx, c, page, vis)
			}
		}
		if len(rows) < n {
			return a.activityPage(ctx, c, page, vis) // the end of the log
		}
	}
	page.NextCursor = strconv.FormatInt(before, 10)
	return a.activityPage(ctx, c, page, vis)
}

// activityPage turns the visible events into items with repo and title.
func (a *EventsAPI) activityPage(ctx context.Context, c core.Caller, page api.ActivityPage, vis []events.OutboxEvent) (api.ActivityPage, error) {
	texts, err := a.discussionTexts(ctx, vis)
	if err != nil {
		return api.ActivityPage{}, err
	}
	titles, err := a.activityTitles(ctx, c, vis, texts)
	if err != nil {
		return api.ActivityPage{}, err
	}
	for i, v := range vis {
		v = texts.refresh(v)
		repo := ""
		if rs := eventRepos(v); len(rs) > 0 {
			repo = rs[0]
		}
		page.Items = append(page.Items, api.ActivityItem{
			Event: api.Event{ID: v.EventID, Type: v.Type, Schema: v.Schema, At: v.CreatedAt, Actor: v.Actor, Data: v.Payload},
			Repo:  repo, Title: titles[i]})
	}
	return page, nil
}

// actorMatches applies the actor filters of q to an event's actor JSON. An
// actor without actor_kind (events written before v0.3) is an agent when it
// has a session, a service when its principal is app:..., else a human.
func actorMatches(q api.ActivityQuery, raw json.RawMessage) bool {
	if q.Principal == "" && q.Session == "" && len(q.ActorKinds) == 0 {
		return true
	}
	var a struct {
		Principal string  `json:"principal"`
		OnBehalf  *string `json:"on_behalf"`
		Session   *string `json:"session"`
		ActorKind string  `json:"actor_kind"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return false
	}
	if q.Principal != "" && a.Principal != q.Principal && (a.OnBehalf == nil || *a.OnBehalf != q.Principal) {
		return false
	}
	if q.Session != "" && (a.Session == nil || *a.Session != q.Session) {
		return false
	}
	if len(q.ActorKinds) > 0 {
		kind := a.ActorKind
		switch {
		case kind != "":
		case a.Session != nil && *a.Session != "":
			kind = "agent"
		case strings.HasPrefix(a.Principal, "app:"):
			kind = "service"
		default:
			kind = "human"
		}
		if !slices.Contains(q.ActorKinds, kind) {
			return false
		}
	}
	return true
}

// eventRepos lists the repos an event touches, in the order its paths,
// prefixes and then a "repo" field of its data name them: the first segment
// of each absolute path ("/kb/x" -> kb).
func eventRepos(ev events.OutboxEvent) []string {
	var out []string
	add := func(p string) {
		seg, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
		if strings.HasPrefix(p, "/") && seg != "" && !slices.Contains(out, seg) {
			out = append(out, seg)
		}
	}
	for _, p := range ev.Paths {
		add(p)
	}
	for _, p := range ev.Prefixes {
		add(p)
	}
	var data struct {
		Repo string `json:"repo"`
	}
	if json.Unmarshal(ev.Payload, &data) == nil && data.Repo != "" && !slices.Contains(out, data.Repo) {
		out = append(out, data.Repo)
	}
	return out
}

// activityTitles reads the display title of each event at query time: the
// first line of the changeset message for changeset.merged (the event is
// already filtered for c), the draft's title for draft events when c may
// read the draft (a.cfg.Drafts), the first line of the comment for
// thread.created and comment.added and of the note for note.created (D51;
// texts, so a deleted one has none). "" (null) when there is none, c may
// not see it, or no DraftTitles is configured. thread.state_changed names
// no comment and has no title.
func (a *EventsAPI) activityTitles(ctx context.Context, c core.Caller, vis []events.OutboxEvent, texts discussionTexts) ([]string, error) {
	out := make([]string, len(vis))
	var refIDs []int16
	var seqs []int64
	var draftIDs []string
	for _, v := range vis {
		switch {
		case v.Type == core.EventChangesetMerged && v.RefID != nil && v.Seq != nil:
			refIDs, seqs = append(refIDs, *v.RefID), append(seqs, *v.Seq)
		case strings.HasPrefix(string(v.Type), "draft.") && v.DraftID != "" && !slices.Contains(draftIDs, v.DraftID):
			draftIDs = append(draftIDs, v.DraftID)
		}
	}
	type rs struct {
		ref int16
		seq int64
	}
	messages := map[rs]string{}
	if len(seqs) > 0 {
		rows, err := a.cfg.Store.pool.Query(ctx, `SELECT c.ref_id, c.seq, c.message FROM changesets c
		   JOIN unnest($1::int2[], $2::int8[]) AS k(ref_id, seq) ON c.ref_id = k.ref_id AND c.seq = k.seq`, refIDs, seqs)
		if err != nil {
			return nil, fmt.Errorf("store: activity titles: %w", err)
		}
		for rows.Next() {
			var k rs
			var msg string
			if err := rows.Scan(&k.ref, &k.seq, &msg); err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: activity titles: %w", err)
			}
			messages[k] = msg
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("store: activity titles: %w", err)
		}
	}
	drafts := map[string]string{}
	if len(draftIDs) > 0 && a.cfg.Drafts != nil {
		var err error
		if drafts, err = a.cfg.Drafts.DraftTitles(ctx, c, draftIDs); err != nil {
			return nil, fmt.Errorf("store: activity titles: %w", err)
		}
	}
	for i, v := range vis {
		switch {
		case v.Type == core.EventChangesetMerged && v.RefID != nil && v.Seq != nil:
			out[i] = oneLine(messages[rs{*v.RefID, *v.Seq}])
		case strings.HasPrefix(string(v.Type), "draft.") && v.DraftID != "":
			out[i] = oneLine(drafts[v.DraftID])
		default:
			out[i] = oneLine(texts.text(v))
		}
	}
	return out, nil
}

// discussionTexts are the current bodies of the comments and notes that
// thread.created, comment.added and note.created events name (D51): a
// deleted comment (a tombstone) or note (no row) is absent. Read at query
// (or delivery) time, so deleting or editing one changes the excerpt that
// GET /events, GET /activity and webhooks send (refresh).
type discussionTexts struct {
	comments, notes map[string]string
}

// discussionRef is the comment or note an event's payload names.
type discussionRef struct {
	CommentID string `json:"comment_id"`
	NoteID    string `json:"note_id"`
}

func refOf(v events.OutboxEvent) (discussionRef, bool) {
	var r discussionRef
	switch v.Type {
	case core.EventThreadCreated, core.EventCommentAdded:
		if json.Unmarshal(v.Payload, &r) != nil || r.CommentID == "" {
			return r, false
		}
		r.NoteID = ""
	case core.EventNoteCreated:
		if json.Unmarshal(v.Payload, &r) != nil || r.NoteID == "" {
			return r, false
		}
		r.CommentID = ""
	default:
		return r, false
	}
	return r, true
}

// discussionTexts reads the live comments and notes vis names, in one query
// each (none when vis names none).
func (a *EventsAPI) discussionTexts(ctx context.Context, vis []events.OutboxEvent) (discussionTexts, error) {
	return readDiscussionTexts(ctx, a.cfg.Store.pool, vis)
}

// readDiscussionTexts is discussionTexts on q: GET /events and GET /activity
// read a page at once, webhook delivery (KeyAccess) one event.
func readDiscussionTexts(ctx context.Context, q Querier, vis []events.OutboxEvent) (discussionTexts, error) {
	t := discussionTexts{comments: map[string]string{}, notes: map[string]string{}}
	var cids, nids []string
	for _, v := range vis {
		r, ok := refOf(v)
		switch {
		case !ok:
		case r.CommentID != "":
			cids = append(cids, r.CommentID)
		default:
			nids = append(nids, r.NoteID)
		}
	}
	read := func(sql string, ids []string, into map[string]string) error {
		if len(ids) == 0 {
			return nil
		}
		rows, err := q.Query(ctx, sql, ids)
		if err != nil {
			return fmt.Errorf("store: discussion texts: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, body string
			if err := rows.Scan(&id, &body); err != nil {
				return fmt.Errorf("store: discussion texts: %w", err)
			}
			into[id] = body
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: discussion texts: %w", err)
		}
		return nil
	}
	if err := read(`SELECT comment_id, body FROM comments WHERE comment_id = ANY($1) AND deleted_at IS NULL`, cids, t.comments); err != nil {
		return t, err
	}
	if err := read(`SELECT note_id, body FROM version_notes WHERE note_id = ANY($1)`, nids, t.notes); err != nil {
		return t, err
	}
	return t, nil
}

// text is the live body of the comment or note v names; "" when it names
// none or it was deleted.
func (t discussionTexts) text(v events.OutboxEvent) string {
	r, ok := refOf(v)
	switch {
	case !ok:
		return ""
	case r.CommentID != "":
		return t.comments[r.CommentID]
	default:
		return t.notes[r.NoteID]
	}
}

// refresh sets data.excerpt of a thread.created, comment.added or
// note.created event to what the comment or note says now (D51): its first
// core.ExcerptLength characters, the same cut pgcore makes when writing the
// event, or "" when it was deleted. So deleting or editing a comment takes
// text pasted by mistake out of GET /events, GET /activity and webhook
// deliveries not yet made. An event whose excerpt already matches, and
// every other event, is returned byte for byte.
func (t discussionTexts) refresh(v events.OutboxEvent) events.OutboxEvent {
	r, ok := refOf(v)
	if !ok {
		return v
	}
	want := ""
	if body, live := t.comments[r.CommentID]; live && r.CommentID != "" {
		want = excerptOf(body)
	} else if body, live := t.notes[r.NoteID]; live && r.NoteID != "" {
		want = excerptOf(body)
	}
	var data map[string]any
	if decodeJSON(v.Payload, &data) != nil || data == nil {
		return v
	}
	if e, ok := data["excerpt"].(string); ok && e == want {
		return v
	}
	data["excerpt"] = want
	b, err := json.Marshal(data)
	if err != nil {
		return v
	}
	v.Payload = b
	return v
}

// excerptOf is the first core.ExcerptLength characters of body.
func excerptOf(body string) string {
	if utf8.RuneCountInString(body) <= core.ExcerptLength {
		return body
	}
	return string([]rune(body)[:core.ExcerptLength])
}

// oneLine is the first line of s, trimmed, cut to MaxActivityTitle
// characters.
func oneLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > MaxActivityTitle {
		s = string([]rune(s)[:MaxActivityTitle])
	}
	return s
}
