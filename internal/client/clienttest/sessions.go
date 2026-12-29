package clienttest

import (
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
)

// Activity and agent sessions (v0.3, D51): GET /activity reads the fake's
// events newest first; GET /sessions groups the keys issued through the
// fake by agent_session (all of them are user:tester's). The fake keeps no
// per-session audit, so a session's counts are zero and its timeline is
// empty.

// sessionIDRE is the SessionId schema of api/openapi.yaml.
var sessionIDRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,200}$`)

var actorKindValues = map[string]bool{"human": true, "agent": true, "service": true, "import": true}

// listActivity serves GET /activity.
func (s *Server) listActivity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, ok1 := intQuery(q, "after", 0)
	limit, ok2 := intQuery(q, "limit", 100)
	before, ok3 := intQuery(q, "cursor", 0)
	if !ok1 || !ok2 || !ok3 || limit < 1 || limit > 1000 {
		s.writeError(w, 400, apierr.InvalidArgument, "bad after, cursor or limit", nil)
		return
	}
	types := map[string]bool{}
	if raw := q.Get("types"); raw != "" {
		for _, t := range strings.Split(raw, ",") {
			if !eventTypes[t] {
				s.writeError(w, 400, apierr.InvalidArgument, "types: "+t+" is not an event type", nil)
				return
			}
			types[t] = true
		}
	}
	kinds := map[string]bool{}
	if raw := q.Get("actor_kind"); raw != "" {
		for _, k := range strings.Split(raw, ",") {
			if !actorKindValues[k] {
				s.writeError(w, 400, apierr.InvalidArgument, "actor_kind: "+k+" is not an actor kind", nil)
				return
			}
			kinds[k] = true
		}
	}
	if sid := q.Get("session"); sid != "" && !sessionIDRE.MatchString(sid) {
		s.writeError(w, 400, apierr.InvalidArgument, "bad session", nil)
		return
	}
	items := []any{}
	var next any
	for i := len(s.events) - 1; i >= 0; i-- {
		e := s.events[i]
		id := e["id"].(int64)
		if id <= after || (before > 0 && id >= before) {
			continue
		}
		if int64(len(items)) == limit {
			next = strconv.FormatInt(id+1, 10)
			break
		}
		if !eventMatches(e, types, q.Get("prefix")) || !s.eventReadable(e) || !activityMatches(e, q, kinds) {
			continue
		}
		paths := eventPaths(e)
		var repo any
		if len(paths) > 0 {
			seg, _, _ := strings.Cut(strings.TrimPrefix(paths[0], "/"), "/")
			repo = seg
		}
		if want := q.Get("repo"); want != "" && repo != want {
			continue
		}
		item := map[string]any{"repo": repo, "title": nil}
		for k, v := range e {
			item[k] = v
		}
		items = append(items, item)
	}
	writeJSON(w, 200, map[string]any{"items": items, "next_cursor": next})
}

// activityMatches applies principal, session, actor_kind and draft_id. The
// fake's actor is user:tester without a session: a human.
func activityMatches(e map[string]any, q url.Values, kinds map[string]bool) bool {
	actor, _ := e["actor"].(map[string]any)
	if p := q.Get("principal"); p != "" && actor["principal"] != p {
		return false
	}
	if sid := q.Get("session"); sid != "" && actor["session"] != sid {
		return false
	}
	if len(kinds) > 0 {
		kind := "human"
		if sess, _ := actor["session"].(string); sess != "" {
			kind = "agent"
		}
		if !kinds[kind] {
			return false
		}
	}
	if d := q.Get("draft_id"); d != "" && e["data"].(map[string]any)["draft_id"] != d {
		return false
	}
	return true
}

// fakeSessions groups the issued keys by agent_session, newest key first.
func (s *Server) fakeSessions() map[string][]*issuedKey {
	out := map[string][]*issuedKey{}
	for i := len(s.keyOrder) - 1; i >= 0; i-- {
		k := s.keys[s.keyOrder[i]]
		if sid, _ := k.body["agent_session"].(string); sid != "" {
			out[sid] = append(out[sid], k)
		}
	}
	return out
}

func sessionJSON(sid string, keys []*issuedKey, full bool) map[string]any {
	state := "ended"
	var bodies []any
	for _, k := range keys {
		if !k.revoked {
			state = "active"
		}
		bodies = append(bodies, k.body)
	}
	m := map[string]any{"session_id": sid, "principal": "user:tester", "on_behalf_of": nil, "runtime": nil,
		"model": nil, "ticket": keys[0].body["ticket"], "state": state, "keys": bodies,
		"counts":        map[string]any{"drafts": 0, "revisions": 0, "merges": 0, "conflicts": 0, "comments": 0, "denied": 0},
		"first_seen_at": "2026-12-18T00:00:00Z", "last_used_at": nil, "expires_at": keys[0].body["expires_at"]}
	if full {
		m["drafts"], m["merges"] = []string{}, []string{}
	}
	return m
}

// sessionsRoute serves GET /sessions, GET /sessions/{id} and GET
// /sessions/{id}/timeline.
func (s *Server) sessionsRoute(w http.ResponseWriter, r *http.Request, path string) {
	all := s.fakeSessions()
	if path == "/sessions" {
		q := r.URL.Query()
		if st := q.Get("state"); st != "" && st != "active" && st != "ended" {
			s.writeError(w, 400, apierr.InvalidArgument, "state must be active or ended", nil)
			return
		}
		ids := make([]string, 0, len(all))
		for id := range all {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		out := []any{}
		for _, id := range ids {
			m := sessionJSON(id, all[id], false)
			if (q.Get("state") == "" || m["state"] == q.Get("state")) && (q.Get("principal") == "" || q.Get("principal") == "user:tester") {
				out = append(out, m)
			}
		}
		writeJSON(w, 200, map[string]any{"sessions": out, "next_cursor": nil})
		return
	}
	rest := strings.TrimPrefix(path, "/sessions/")
	id, sub, _ := strings.Cut(rest, "/")
	keys, ok := all[id]
	if !ok || !sessionIDRE.MatchString(id) || (sub != "" && sub != "timeline") {
		s.writeError(w, 404, apierr.NotFound, "no session "+id, nil)
		return
	}
	if sub == "timeline" {
		writeJSON(w, 200, map[string]any{"session_id": id, "entries": []any{}, "next_cursor": nil})
		return
	}
	writeJSON(w, 200, sessionJSON(id, keys, true))
}
