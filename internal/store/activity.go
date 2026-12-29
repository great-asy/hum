package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
)

// GET /activity (v0.3, D51): the outbox read newest first, filtered and
// redacted for the caller exactly as GET /events (visibleTo), with the
// feed's filters and two display fields. Not a store of its own.

var _ api.Activity = (*EventsAPI)(nil)

// OutboxBefore returns outbox rows with after < event_id < before (before
// 0: no upper bound), newest first, at most limit.
func (s *EventStore) OutboxBefore(ctx context.Context, before, after int64, limit int) ([]events.OutboxEvent, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+outboxCols+` FROM outbox
	   WHERE event_id > $1 AND ($2 = 0 OR event_id < $2) ORDER BY event_id DESC LIMIT $3`, after, before, limit)
	if err != nil {
		return nil, fmt.Errorf("store: outbox read: %w", err)
	}
	return collectOutbox(rows)
}

// MaxActivityTitle caps ActivityItem.title (openapi: at most 200
// characters).
const MaxActivityTitle = 200

// ListActivity: see api.Activity. The cursor is the decimal event id to
// read below. One call reads at most maxScanFactor*limit rows; when they
// run out before the page is full, the page is short and the cursor goes on
// from the last row read.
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
	r, err := readerFor(ctx, a.cfg.Policy, c, a.cfg.Logger)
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
		rows, err := a.cfg.Store.OutboxBefore(ctx, before, q.After, n)
		if err != nil {
			return api.ActivityPage{}, err
		}
		budget -= len(rows)
		for i, ev := range rows {
			before = ev.EventID
			if !events.Matches(filter, ev) || !actorMatches(q, ev.Actor) || (q.DraftID != "" && ev.DraftID != q.DraftID) {
				continue
			}
			v, ok := visibleTo(r, ev)
			if !ok || (q.Repo != "" && !slices.Contains(eventRepos(v), q.Repo)) {
				continue
			}
			vis = append(vis, v)
			if len(vis) == limit {
				if i+1 < len(rows) || len(rows) == n {
					page.NextCursor = strconv.FormatInt(before, 10)
				}
				return a.activityPage(ctx, page, vis)
			}
		}
		if len(rows) < n {
			return a.activityPage(ctx, page, vis) // the end of the log
		}
	}
	page.NextCursor = strconv.FormatInt(before, 10)
	return a.activityPage(ctx, page, vis)
}

// activityPage turns the visible events into items with repo and title.
func (a *EventsAPI) activityPage(ctx context.Context, page api.ActivityPage, vis []events.OutboxEvent) (api.ActivityPage, error) {
	titles, err := a.activityTitles(ctx, vis)
	if err != nil {
		return api.ActivityPage{}, err
	}
	for i, v := range vis {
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
// first line of the changeset message for changeset.merged, the draft's
// title for draft events. "" (null) when there is none.
func (a *EventsAPI) activityTitles(ctx context.Context, vis []events.OutboxEvent) ([]string, error) {
	out := make([]string, len(vis))
	var refIDs []int16
	var seqs []int64
	var draftIDs []string
	for _, v := range vis {
		switch {
		case v.Type == core.EventChangesetMerged && v.RefID != nil && v.Seq != nil:
			refIDs, seqs = append(refIDs, *v.RefID), append(seqs, *v.Seq)
		case strings.HasPrefix(string(v.Type), "draft.") && v.DraftID != "":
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
	if len(draftIDs) > 0 {
		rows, err := a.cfg.Store.pool.Query(ctx, `SELECT draft_id, coalesce(title, '') FROM drafts WHERE draft_id = ANY($1)`, draftIDs)
		if err != nil {
			return nil, fmt.Errorf("store: activity titles: %w", err)
		}
		m, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
			var kv [2]string
			err := r.Scan(&kv[0], &kv[1])
			return kv, err
		})
		if err != nil {
			return nil, fmt.Errorf("store: activity titles: %w", err)
		}
		for _, kv := range m {
			drafts[kv[0]] = kv[1]
		}
	}
	for i, v := range vis {
		switch {
		case v.Type == core.EventChangesetMerged && v.RefID != nil && v.Seq != nil:
			out[i] = oneLine(messages[rs{*v.RefID, *v.Seq}])
		case strings.HasPrefix(string(v.Type), "draft.") && v.DraftID != "":
			out[i] = oneLine(drafts[v.DraftID])
		}
	}
	return out, nil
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
