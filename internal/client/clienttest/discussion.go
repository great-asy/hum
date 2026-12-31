package clienttest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/apierr"
)

// Discussion threads, comments and version notes (v0.3, D51): /threads,
// /comments and /notes, in the shapes internal/api renders them. Every
// thread, comment and note is user:tester's (the fake has one key), so the
// author and resolve rules always pass. Line anchors keep their origin and
// are placed at "at" by comparing the anchored lines' text, which is
// enough to tell current from outdated; the fake never answers moved.

type fakeComment struct {
	id, threadID, body, postedOn, editedAt, at string
	deleted                                    bool
}

type fakeThread struct {
	id       string
	anchor   map[string]any
	paths    []string
	state    string
	resolved string // resolved_at, "" while open
	comments []*fakeComment
	at, last string
	// lineText is the anchored lines' text, for line anchors.
	lineText string
}

type fakeNote struct {
	id, prefix, body, at string
	seq                  int64
}

type discussion struct {
	threads  map[string]*fakeThread
	order    []string // thread ids, oldest first
	comments map[string]*fakeComment
	notes    map[string]*fakeNote
	clock    int
}

var mainSeqRE = regexp.MustCompile(`^main@([0-9]+)$`)

func (s *Server) disc() *discussion {
	if s.discussion == nil {
		s.discussion = &discussion{threads: map[string]*fakeThread{}, comments: map[string]*fakeComment{}, notes: map[string]*fakeNote{}}
	}
	return s.discussion
}

// tick is the next timestamp, one second after the last, so
// updated_after can tell writes apart.
func (d *discussion) tick() string {
	d.clock++
	return time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC).Add(time.Duration(d.clock) * time.Second).Format(time.RFC3339)
}

func (s *Server) actorJSON() map[string]any {
	return map[string]any{"principal": "user:tester", "on_behalf": nil, "key_id": fakeKeyID, "session": nil,
		"runtime": nil, "model": nil, "ticket": nil, "actor_kind": "human"}
}

func (s *Server) discussionRoute(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	switch {
	case path == "/threads" && r.Method == http.MethodPost:
		s.createThread(w, body)
	case path == "/threads" && r.Method == http.MethodGet:
		s.listThreads(w, r)
	case strings.HasPrefix(path, "/threads/"):
		id, verb, _ := strings.Cut(strings.TrimPrefix(path, "/threads/"), "/")
		t, ok := s.disc().threads[id]
		if !ok || !s.threadVisible(t) {
			s.writeError(w, 404, apierr.NotFound, "no thread "+id, nil)
			return
		}
		switch {
		case verb == "" && r.Method == http.MethodGet:
			s.getThread(w, r, t)
		case verb == "comments" && r.Method == http.MethodPost:
			text, ok := s.commentBody(w, body, 20000)
			if !ok {
				return
			}
			c := s.addComment(t, text)
			writeJSON(w, 201, s.commentJSON(c))
		case (verb == "resolve" || verb == "reopen") && r.Method == http.MethodPost:
			d := s.disc()
			if verb == "resolve" && t.state == "open" {
				t.state, t.resolved = "resolved", d.tick()
				t.last = t.resolved
			} else if verb == "reopen" && t.state == "resolved" {
				t.state, t.resolved = "open", ""
				t.last = d.tick()
			}
			writeJSON(w, 200, s.threadJSON(t, ""))
		default:
			s.writeError(w, 404, apierr.NotFound, "no route", nil)
		}
	case strings.HasPrefix(path, "/comments/"):
		id := strings.TrimPrefix(path, "/comments/")
		c, ok := s.disc().comments[id]
		if !ok || !s.threadVisible(s.disc().threads[c.threadID]) {
			s.writeError(w, 404, apierr.NotFound, "no comment "+id, nil)
			return
		}
		switch r.Method {
		case http.MethodPatch:
			text, ok := s.commentBody(w, body, 20000)
			if !ok {
				return
			}
			if c.deleted {
				s.writeError(w, 404, apierr.NotFound, "comment "+id+" is deleted", nil)
				return
			}
			c.body, c.editedAt = text, s.disc().tick()
			writeJSON(w, 200, s.commentJSON(c))
		case http.MethodDelete:
			if !c.deleted {
				c.deleted, c.body = true, ""
			}
			writeJSON(w, 200, s.commentJSON(c))
		default:
			s.writeError(w, 404, apierr.NotFound, "no route", nil)
		}
	case path == "/notes" && r.Method == http.MethodPost:
		s.createNote(w, body)
	case path == "/notes" && r.Method == http.MethodGet:
		s.listNotes(w, r)
	case strings.HasPrefix(path, "/notes/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, "/notes/")
		n, ok := s.disc().notes[id]
		if !ok || !s.canSee(n.prefix) {
			s.writeError(w, 404, apierr.NotFound, "no note "+id, nil)
			return
		}
		delete(s.disc().notes, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		s.writeError(w, 404, apierr.NotFound, "no route", nil)
	}
}

// canSee is the D51 visibility of one thread or note path: covered by the
// key's /hum/ and readable at its level.
func (s *Server) canSee(p string) bool { return strings.HasPrefix(p, "/hum/") && s.canRead(p) }

func (s *Server) threadVisible(t *fakeThread) bool {
	if t == nil {
		return false
	}
	for _, p := range t.paths {
		if !s.canSee(p) {
			return false
		}
	}
	return true
}

// checkAnchorPath answers like a read of p: outside the key 403, concealed
// 404, above the level 403. It reports whether p may be used.
func (s *Server) checkAnchorPath(w http.ResponseWriter, p string) bool {
	switch {
	case !strings.HasPrefix(p, "/") || strings.Contains(p, "//"):
		s.writeError(w, 400, apierr.InvalidPath, "bad path "+p, nil)
	case !strings.HasPrefix(p, "/hum/"):
		s.writeErrorDetails(w, 403, apierr.PathForbidden, p+" is outside the key's paths", nil,
			map[string]any{"path": p, "need": "read", "key_id": fakeKeyID, "key_paths": []string{"/hum/"}, "key_ops": s.ops()})
	case s.hidden(p):
		s.writeError(w, 404, apierr.NotFound, p+" not found", nil)
	case !s.canRead(p):
		s.levelForbidden(w, p, "read")
	default:
		return true
	}
	return false
}

// exists reports whether p is a file of view, or, ending in "/", a
// directory with a file under it.
func exists(view map[string]string, p string) bool {
	if !strings.HasSuffix(p, "/") {
		_, ok := view[p]
		return ok
	}
	for f := range view {
		if strings.HasPrefix(f, p) {
			return true
		}
	}
	return false
}

func (s *Server) commentBody(w http.ResponseWriter, body []byte, max int) (string, bool) {
	var req struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Body == "" {
		s.writeError(w, 400, apierr.InvalidArgument, "body is required", nil)
		return "", false
	}
	if utf8.RuneCountInString(req.Body) > max {
		s.writeError(w, 413, apierr.TooLarge, fmt.Sprintf("body is over %d characters", max), nil)
		return "", false
	}
	return req.Body, true
}

func (s *Server) createThread(w http.ResponseWriter, body []byte) {
	var req struct {
		Anchor struct {
			Kind    string `json:"kind"`
			DraftID string `json:"draft_id"`
			Rev     *int   `json:"rev"`
			Path    string `json:"path"`
			Version string `json:"version"`
			Prefix  string `json:"prefix"`
			Lines   *struct {
				From int `json:"from"`
				To   int `json:"to"`
			} `json:"lines"`
		} `json:"anchor"`
		Body string `json:"body"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		s.writeError(w, 400, apierr.InvalidArgument, "bad JSON", nil)
		return
	}
	text, ok := s.commentBody(w, body, 20000)
	if !ok {
		return
	}
	a := req.Anchor
	t := &fakeThread{state: "open"}
	switch a.Kind {
	case "draft":
		d, ok := s.drafts[a.DraftID]
		if !ok {
			s.writeError(w, 404, apierr.NotFound, "no draft "+a.DraftID, nil)
			return
		}
		if a.Rev != nil && (*a.Rev < 1 || *a.Rev > d.rev) {
			s.writeError(w, 404, apierr.NotFound, fmt.Sprintf("draft %s has no revision %d", d.id, *a.Rev), nil)
			return
		}
		t.anchor = map[string]any{"kind": "draft", "draft_id": d.id, "rev": nil}
		if a.Rev != nil {
			t.anchor["rev"] = *a.Rev
		}
		t.paths = append([]string(nil), d.paths...)
	case "line":
		if a.Path == "" || a.Version == "" || a.Lines == nil || a.Lines.From < 1 || a.Lines.To < a.Lines.From {
			s.writeError(w, 400, apierr.InvalidArgument, "a line anchor needs path, version and lines from <= to", nil)
			return
		}
		if !s.checkAnchorPath(w, a.Path) {
			return
		}
		pinned, view, d, ok := s.pin(w, a.Version)
		if !ok {
			return
		}
		content, found := view[a.Path]
		if !found {
			s.writeError(w, 404, apierr.NotFound, a.Path+" not found at "+pinned, nil)
			return
		}
		if strings.ContainsRune(content, 0) {
			s.writeError(w, 422, apierr.NotText, a.Path+" is not text", nil)
			return
		}
		lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
		if a.Lines.To > len(lines) {
			s.writeError(w, 400, apierr.InvalidArgument, fmt.Sprintf("%s has %d lines", a.Path, len(lines)), nil)
			return
		}
		t.lineText = strings.Join(lines[a.Lines.From-1:a.Lines.To], "\n")
		t.anchor = map[string]any{"kind": "line", "path": a.Path, "version": pinned,
			"lines": map[string]any{"from": a.Lines.From, "to": a.Lines.To}, "blob": Blob(content)}
		if d != nil {
			t.anchor["draft_id"] = d.id
		}
		t.paths = []string{a.Path}
	case "version":
		m := mainSeqRE.FindStringSubmatch(a.Version)
		if m == nil || a.Prefix == "" {
			s.writeError(w, 400, apierr.InvalidArgument, "a version anchor needs version main@N and prefix", nil)
			return
		}
		if !s.checkAnchorPath(w, a.Prefix) {
			return
		}
		view, _, err := s.view(a.Version)
		if err != nil || !exists(view, a.Prefix) {
			s.writeError(w, 404, apierr.NotFound, a.Prefix+" not found at "+a.Version, nil)
			return
		}
		t.anchor = map[string]any{"kind": "version", "version": a.Version, "prefix": a.Prefix}
		t.paths = []string{a.Prefix}
	case "path":
		if a.Path == "" {
			s.writeError(w, 400, apierr.InvalidArgument, "a path anchor needs path", nil)
			return
		}
		if !s.checkAnchorPath(w, a.Path) {
			return
		}
		if !exists(s.main, a.Path) {
			s.writeError(w, 404, apierr.NotFound, a.Path+" not found on main", nil)
			return
		}
		t.anchor = map[string]any{"kind": "path", "path": a.Path}
		t.paths = []string{a.Path}
	default:
		s.writeError(w, 400, apierr.InvalidArgument, "anchor.kind is draft, line, version or path", nil)
		return
	}
	dd := s.disc()
	s.nextID++
	t.id = fakeID("th_", s.nextID)
	t.at = dd.tick()
	t.last = t.at
	dd.threads[t.id] = t
	dd.order = append(dd.order, t.id)
	s.addComment(t, text)
	t.last = t.at
	writeJSON(w, 201, map[string]any{"thread": s.threadJSON(t, ""), "comments": s.commentsJSON(t.comments), "next_cursor": nil})
}

// pin resolves a line anchor's version to its pinned form and view.
func (s *Server) pin(w http.ResponseWriter, v string) (string, map[string]string, *draft, bool) {
	switch {
	case v == "main":
		return "main@" + strconv.FormatInt(s.seq, 10), s.main, nil, true
	case mainSeqRE.MatchString(v):
		view, _, err := s.view(v)
		if err != nil {
			s.writeError(w, 404, apierr.NotFound, "no version "+v, nil)
			return "", nil, nil, false
		}
		return v, view, nil, true
	case strings.HasPrefix(v, "draft/"):
		id, rev, hasRev := strings.Cut(strings.TrimPrefix(v, "draft/"), "@r")
		d, ok := s.drafts[id]
		if !ok {
			s.writeError(w, 404, apierr.NotFound, "no draft "+id, nil)
			return "", nil, nil, false
		}
		if hasRev && rev != strconv.Itoa(d.rev) {
			s.writeError(w, 404, apierr.NotFound, "the fake keeps only the current revision of "+id, nil)
			return "", nil, nil, false
		}
		view, _, _ := s.view("draft/" + id)
		return fmt.Sprintf("draft/%s@r%d", id, d.rev), view, d, true
	}
	s.writeError(w, 400, apierr.InvalidArgument, "version is main, main@N, draft/d_... or draft/d_...@rN", nil)
	return "", nil, nil, false
}

func (s *Server) addComment(t *fakeThread, text string) *fakeComment {
	d := s.disc()
	s.nextID++
	c := &fakeComment{id: fakeID("cm_", s.nextID), threadID: t.id, body: text, at: d.tick()}
	if dr, ok := t.anchor["draft_id"].(string); ok {
		if x := s.drafts[dr]; x != nil {
			c.postedOn = fmt.Sprintf("draft/%s@r%d", dr, x.rev)
		}
	} else {
		c.postedOn = "main@" + strconv.FormatInt(s.seq, 10)
	}
	t.comments = append(t.comments, c)
	t.last = c.at
	d.comments[c.id] = c
	return c
}

func (s *Server) commentJSON(c *fakeComment) map[string]any {
	return map[string]any{"comment_id": c.id, "thread_id": c.threadID, "author": s.actorJSON(), "body": c.body,
		"deleted": c.deleted, "posted_on": nullable(c.postedOn), "edited_at": nullable(c.editedAt), "created_at": c.at}
}

func (s *Server) commentsJSON(cs []*fakeComment) []any {
	out := make([]any, 0, len(cs))
	for _, c := range cs {
		out = append(out, s.commentJSON(c))
	}
	return out
}

// threadJSON renders t; at places a line anchor ("" = its default).
func (s *Server) threadJSON(t *fakeThread, at string) map[string]any {
	n := 0
	for _, c := range t.comments {
		if !c.deleted {
			n++
		}
	}
	out := map[string]any{"thread_id": t.id, "anchor": t.anchor, "paths": t.paths, "state": t.state,
		"created_by": s.actorJSON(), "resolved_by": nil, "resolved_at": nullable(t.resolved), "comment_count": n,
		"created_at": t.at, "last_activity_at": t.last}
	if t.resolved != "" {
		out["resolved_by"] = s.actorJSON()
	}
	if len(t.comments) > 0 {
		out["first_comment"] = s.commentJSON(t.comments[0])
		out["last_comment"] = s.commentJSON(t.comments[len(t.comments)-1])
	}
	if t.anchor["kind"] == "line" {
		out["position"] = s.position(t, at)
	}
	return out
}

func (s *Server) position(t *fakeThread, at string) map[string]any {
	if at == "" {
		at = "main"
		if dr, ok := t.anchor["draft_id"].(string); ok {
			at = "draft/" + dr
		}
	}
	pinned := at
	if at == "main" {
		pinned = "main@" + strconv.FormatInt(s.seq, 10)
	}
	if id, ok := strings.CutPrefix(at, "draft/"); ok {
		id, _, _ = strings.Cut(id, "@")
		if d := s.drafts[id]; d != nil {
			pinned = fmt.Sprintf("draft/%s@r%d", id, d.rev)
		}
	}
	lines := t.anchor["lines"]
	view, _, err := s.view(at)
	content, found := view[t.anchor["path"].(string)]
	switch {
	case err != nil || !found:
		return map[string]any{"at": pinned, "state": "outdated", "lines": nil, "reason": "deleted"}
	case !strings.Contains(content, t.lineText):
		return map[string]any{"at": pinned, "state": "outdated", "lines": nil, "reason": "changed"}
	}
	return map[string]any{"at": pinned, "state": "current", "lines": lines, "reason": nil}
}

func (s *Server) listThreads(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := intQuery(q, "limit", 100)
	if !ok || limit < 1 || limit > 1000 {
		s.writeError(w, 400, apierr.InvalidArgument, "bad limit", nil)
		return
	}
	kinds := map[string]bool{}
	if raw := q.Get("kind"); raw != "" {
		for _, k := range strings.Split(raw, ",") {
			if k != "draft" && k != "line" && k != "version" && k != "path" {
				s.writeError(w, 400, apierr.InvalidArgument, "kind: "+k+" is not an anchor kind", nil)
				return
			}
			kinds[k] = true
		}
	}
	if st := q.Get("state"); st != "" && st != "open" && st != "resolved" {
		s.writeError(w, 400, apierr.InvalidArgument, "state is open or resolved", nil)
		return
	}
	if v := q.Get("version"); v != "" && !mainSeqRE.MatchString(v) {
		s.writeError(w, 400, apierr.InvalidArgument, "version is main@N", nil)
		return
	}
	if p := q.Get("path"); p != "" && !strings.HasPrefix(p, "/") {
		s.writeError(w, 400, apierr.InvalidPath, "bad path "+p, nil)
		return
	}
	var after time.Time
	if raw := q.Get("updated_after"); raw != "" {
		var err error
		if after, err = time.Parse(time.RFC3339, raw); err != nil {
			s.writeError(w, 400, apierr.InvalidArgument, "updated_after is an RFC 3339 time", nil)
			return
		}
	}
	cursor := q.Get("cursor")
	d := s.disc()
	list := []any{}
	var next any
	for i := len(d.order) - 1; i >= 0; i-- {
		t := d.threads[d.order[i]]
		if cursor != "" && t.id >= cursor {
			continue
		}
		if !s.threadVisible(t) || !threadMatches(t, q, kinds, after) {
			continue
		}
		if int64(len(list)) == limit {
			next = list[len(list)-1].(map[string]any)["thread_id"]
			break
		}
		list = append(list, s.threadJSON(t, q.Get("at")))
	}
	writeJSON(w, 200, map[string]any{"threads": list, "next_cursor": next})
}

func threadMatches(t *fakeThread, q map[string][]string, kinds map[string]bool, after time.Time) bool {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	kind := t.anchor["kind"].(string)
	if len(kinds) > 0 && !kinds[kind] {
		return false
	}
	if st := get("state"); st != "" && t.state != st {
		return false
	}
	if a := get("author"); a != "" && a != "user:tester" {
		return false
	}
	if get("session") != "" {
		return false // the fake key has no session
	}
	if dr := get("draft_id"); dr != "" && t.anchor["draft_id"] != dr {
		return false
	}
	if p := get("path"); p != "" {
		ap, _ := t.anchor["path"].(string)
		if ap == "" {
			ap, _ = t.anchor["prefix"].(string)
		}
		if ap == "" || !(ap == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(ap, p))) {
			return false
		}
	}
	if v := get("version"); v != "" && (kind == "draft" || kind == "path" || t.anchor["version"] != v) {
		return false
	}
	if !after.IsZero() {
		last, _ := time.Parse(time.RFC3339, t.last)
		if !last.After(after) {
			return false
		}
	}
	return true
}

func (s *Server) getThread(w http.ResponseWriter, r *http.Request, t *fakeThread) {
	q := r.URL.Query()
	limit, ok := intQuery(q, "limit", 100)
	if !ok || limit < 1 || limit > 1000 {
		s.writeError(w, 400, apierr.InvalidArgument, "bad limit", nil)
		return
	}
	cursor := q.Get("cursor")
	page := []*fakeComment{}
	var next any
	for _, c := range t.comments {
		if cursor != "" && c.id <= cursor {
			continue
		}
		if int64(len(page)) == limit {
			next = page[len(page)-1].id
			break
		}
		page = append(page, c)
	}
	writeJSON(w, 200, map[string]any{"thread": s.threadJSON(t, q.Get("at")), "comments": s.commentsJSON(page), "next_cursor": next})
}

func (s *Server) createNote(w http.ResponseWriter, body []byte) {
	var req struct {
		Version string `json:"version"`
		Prefix  string `json:"prefix"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Prefix == "" || (req.Version != "main" && !mainSeqRE.MatchString(req.Version)) {
		s.writeError(w, 400, apierr.InvalidArgument, "a note needs version main or main@N and prefix", nil)
		return
	}
	text, ok := s.commentBody(w, body, 4000)
	if !ok {
		return
	}
	if !s.checkAnchorPath(w, req.Prefix) {
		return
	}
	seq := s.seq
	if m := mainSeqRE.FindStringSubmatch(req.Version); m != nil {
		seq, _ = strconv.ParseInt(m[1], 10, 64)
	}
	view, _, err := s.view("main@" + strconv.FormatInt(seq, 10))
	if err != nil || !exists(view, req.Prefix) {
		s.writeError(w, 404, apierr.NotFound, req.Prefix+" not found at main@"+strconv.FormatInt(seq, 10), nil)
		return
	}
	d := s.disc()
	s.nextID++
	n := &fakeNote{id: fakeID("vn_", s.nextID), prefix: req.Prefix, body: text, seq: seq, at: d.tick()}
	d.notes[n.id] = n
	writeJSON(w, 201, s.noteJSON(n))
}

func (s *Server) noteJSON(n *fakeNote) map[string]any {
	return map[string]any{"note_id": n.id, "version": "main@" + strconv.FormatInt(n.seq, 10), "seq": n.seq,
		"prefix": n.prefix, "body": n.body, "author": s.actorJSON(), "created_at": n.at}
}

func (s *Server) listNotes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok1 := intQuery(q, "limit", 100)
	from, ok2 := intQuery(q, "from_seq", 0)
	to, ok3 := intQuery(q, "to_seq", -1)
	if !ok1 || !ok2 || !ok3 || limit < 1 || limit > 1000 {
		s.writeError(w, 400, apierr.InvalidArgument, "bad limit, from_seq or to_seq", nil)
		return
	}
	p := q.Get("path")
	if p != "" && !strings.HasPrefix(p, "/") {
		s.writeError(w, 400, apierr.InvalidPath, "bad path "+p, nil)
		return
	}
	d := s.disc()
	all := make([]*fakeNote, 0, len(d.notes))
	for _, n := range d.notes {
		all = append(all, n)
	}
	// Newest version first, then newest note; the cursor is the last note
	// id of the page.
	sort.Slice(all, func(i, j int) bool {
		if all[i].seq != all[j].seq {
			return all[i].seq > all[j].seq
		}
		return all[i].id > all[j].id
	})
	cursor := q.Get("cursor")
	skipping := cursor != ""
	list := []any{}
	var next any
	for _, n := range all {
		if skipping {
			skipping = n.id != cursor
			continue
		}
		if !s.canSee(n.prefix) || n.seq < from || (to >= 0 && n.seq > to) {
			continue
		}
		if a := q.Get("author"); a != "" && a != "user:tester" {
			continue
		}
		// The note's prefix contains path, or lies under it.
		if p != "" && !strings.HasPrefix(p, n.prefix) && !(strings.HasSuffix(p, "/") && strings.HasPrefix(n.prefix, p)) {
			continue
		}
		if int64(len(list)) == limit {
			next = list[len(list)-1].(map[string]any)["note_id"]
			break
		}
		list = append(list, s.noteJSON(n))
	}
	writeJSON(w, 200, map[string]any{"notes": list, "next_cursor": next})
}
