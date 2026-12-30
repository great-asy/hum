package pgcore

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// Discussion threads and comments (v0.3, D51; core.Discussion). Version
// notes are in notes.go, line positions in position.go.
//
// Tables (migration 0011): threads, comments. A thread's anchor is pinned
// when it is created and never rewritten; where a line anchor's lines are
// at a later version is computed on read (position.go), so nothing changes
// on merge.
//
// Visibility (sees): a key sees a thread while it may read every entry of
// threads.paths as a file at that path (policy.CanRead on the entry, under
// the current policy), and, when the thread names a draft, the draft
// (canSeeDraft, as GET /drafts/{id}). Everything else answers NOT_FOUND.
//
// Events. D51 adds thread.created, comment.added and thread.state_changed,
// written by discussionEvent in the transaction of the change and sent all
// or nothing by thread visibility (internal/store/eventfilter.go).

var _ core.Discussion = (*Service)(nil)

const (
	anchorKindDraft   int16 = 1
	anchorKindLine    int16 = 2
	anchorKindVersion int16 = 3
	anchorKindPath    int16 = 4

	threadStateOpen     int16 = 1
	threadStateResolved int16 = 2
)

var (
	// lineVersionRE: versions a line anchor may name (D51): main, main@N,
	// draft/d_..., draft/d_...@rN.
	lineVersionRE = regexp.MustCompile(`^main(@[0-9]+)?$|^draft/d_[0-9A-Za-z]+(@r[0-9]+)?$`)
	// noteVersionRE: the version of POST /notes: main (pinned to the head)
	// or main@N (openapi CreateNoteRequest).
	noteVersionRE = regexp.MustCompile(`^main(@[0-9]+)?$`)
	// pinnedMainRE: version anchors (openapi ThreadAnchor, ^main@[0-9]+$)
	// and the version filter of GET /threads.
	pinnedMainRE = regexp.MustCompile(`^main@([0-9]+)$`)
	// idRE: th_, cm_ and vn_ ids (ULID body).
	idRE = regexp.MustCompile(`^(th|cm|vn)_[0-9A-HJKMNP-TV-Z]{26}$`)
)

func anchorKindOf(k core.AnchorKind) (int16, bool) {
	switch k {
	case core.AnchorDraft:
		return anchorKindDraft, true
	case core.AnchorLine:
		return anchorKindLine, true
	case core.AnchorVersion:
		return anchorKindVersion, true
	case core.AnchorPath:
		return anchorKindPath, true
	}
	return 0, false
}

func anchorKindName(k int16) core.AnchorKind {
	return map[int16]core.AnchorKind{anchorKindDraft: core.AnchorDraft, anchorKindLine: core.AnchorLine,
		anchorKindVersion: core.AnchorVersion, anchorKindPath: core.AnchorPath}[k]
}

func threadStateName(s int16) core.ThreadState {
	if s == threadStateResolved {
		return core.ThreadResolved
	}
	return core.ThreadOpen
}

// ---------- actors and authorship ----------

// storedActor is threads.actor, comments.actor, version_notes.actor: the
// openapi EventActor of the key, with actor_kind.
type storedActor struct {
	wActor
	ActorKind string `json:"actor_kind,omitempty"`
}

func actorKindName(k core.ActorKind) string {
	return map[core.ActorKind]string{core.ActorHuman: "human", core.ActorAgent: "agent", core.ActorService: "service", core.ActorImport: "import"}[k]
}

func actorKindNamed(s string) core.ActorKind {
	return map[string]core.ActorKind{"human": core.ActorHuman, "agent": core.ActorAgent, "service": core.ActorService, "import": core.ActorImport}[s]
}

func discActorJSON(c core.Caller) ([]byte, error) {
	b, err := json.Marshal(storedActor{wActor: actorOf(c), ActorKind: actorKindName(c.ActorKind)})
	if err != nil {
		return nil, internal(err, "encode actor")
	}
	return b, nil
}

func discActorOf(c core.Caller) core.DiscussionActor {
	return core.DiscussionActor{EventActor: core.EventActor{Principal: c.Principal, KeyID: c.KeyID, Session: c.AgentSession,
		Runtime: c.AgentRuntime, Model: c.AgentModel, Ticket: c.Ticket, Labels: c.Labels}, Kind: c.ActorKind}
}

func parseActor(b []byte) (core.DiscussionActor, error) {
	var a storedActor
	if err := json.Unmarshal(b, &a); err != nil {
		return core.DiscussionActor{}, internal(err, "decode actor")
	}
	return core.DiscussionActor{EventActor: core.EventActor{Principal: a.Principal, OnBehalfOf: strOr(a.OnBehalf), KeyID: strOr(a.KeyID),
		Session: strOr(a.Session), Runtime: strOr(a.Runtime), Model: strOr(a.Model), Ticket: strOr(a.Ticket), Labels: a.Labels},
		Kind: actorKindNamed(a.ActorKind)}, nil
}

// isAuthor: the caller wrote it (D51). A row written by a session key
// belongs to that session; any key of the same principal without
// agent_session (the person behind the session) counts as its author too.
// Another session of the same principal does not.
func isAuthor(c core.Caller, principal, session string) bool {
	if c.Principal != principal {
		return false
	}
	return c.AgentSession == "" || (session != "" && c.AgentSession == session)
}

// ---------- validation ----------

// checkBody: 1 to max characters of UTF-8.
func checkBody(field, body string, max int) error {
	if !utf8.ValidString(body) {
		return cerrf(apierr.InvalidArgument, "%s must be UTF-8", field)
	}
	n := utf8.RuneCountInString(body)
	if n == 0 {
		return cerrf(apierr.InvalidArgument, "%s is required", field)
	}
	if n > max {
		return cerrf(apierr.InvalidArgument, "%s is longer than %d characters", field, max)
	}
	return nil
}

// normPathOrPrefix normalises a file path or a directory prefix (ending in
// "/"), as openapi PathOrPrefix.
func normPathOrPrefix(p string) (string, error) {
	if p == "" {
		return "", invalidPath(p, "empty_segment", "path is required")
	}
	return normPath(p, strings.HasSuffix(p, "/"))
}

func checkID(kind, id string) error {
	if !idRE.MatchString(id) || !strings.HasPrefix(id, kind+"_") {
		return cerrf(apierr.InvalidArgument, "%q is not a valid %s_ id", id, kind)
	}
	return nil
}

// ---------- visibility ----------

// discAuth decides visibility for one request: the read policy once, and
// each draft once.
type discAuth struct {
	s      *Service
	ra     readAuth
	drafts map[string]*draftRow // nil value: not visible
	// Line positions (position.go), cached for the request: the view of
	// each at, or why it could not be opened, and the line diff of each
	// (origin blob, blob at at) pair.
	views map[string]posView
	diffs map[[2]core.Hash]posDiff
}

func (s *Service) discAuthOn(ctx context.Context, tx q, c core.Caller) (*discAuth, error) {
	ra, err := s.readAuthOn(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	return &discAuth{s: s, ra: ra, drafts: map[string]*draftRow{}}, nil
}

// pathsVisible: the key may read every entry itself, as a file there.
func (a *discAuth) pathsVisible(paths []string) bool {
	for _, p := range paths {
		if !a.ra.file(p).OK {
			return false
		}
	}
	return true
}

// draft returns the draft when the key may see it, else nil.
func (a *discAuth) draft(ctx context.Context, tx q, id string) (*draftRow, error) {
	if d, ok := a.drafts[id]; ok {
		return d, nil
	}
	d, err := a.s.loadDraft(ctx, tx, id, false)
	if err != nil {
		if coreCode(err) == apierr.NotFound {
			a.drafts[id] = nil
			return nil, nil
		}
		return nil, err
	}
	ok, err := a.s.canSeeDraftAuth(ctx, tx, a.ra.c, d, &a.ra)
	if err != nil {
		return nil, err
	}
	if !ok {
		a.drafts[id] = nil
		return nil, nil
	}
	a.drafts[id] = &d
	return &d, nil
}

func (a *discAuth) sees(ctx context.Context, tx q, t *threadRow) (bool, error) {
	if !a.pathsVisible(t.paths) {
		return false, nil
	}
	if t.draftID == nil {
		return true, nil
	}
	d, err := a.draft(ctx, tx, *t.draftID)
	return d != nil, err
}

func threadNotFound(id string) error { return cerrf(apierr.NotFound, "thread %s not found", id) }

// ---------- rows ----------

type threadRow struct {
	id            string
	kind          int16
	draftID       *string
	draftRev      *int32
	refID         *int16
	seq           *int64
	path          *string
	blob          []byte
	lineFrom      *int32
	lineTo        *int32
	paths         []string
	state         int16
	principal     string
	session       *string
	actor         []byte
	resolvedActor []byte
	resolvedAt    *time.Time
	createdAt     time.Time
	lastAt        time.Time
}

const threadCols = `t.thread_id, t.anchor_kind, t.draft_id, t.draft_rev, t.ref_id, t.seq, t.path, t.blob, t.line_from, t.line_to,
	t.paths, t.state, t.principal, t.agent_session, t.actor, t.resolved_actor, t.resolved_at, t.created_at, t.last_activity_at`

func scanThread(row scanner) (threadRow, error) {
	var t threadRow
	err := row.Scan(&t.id, &t.kind, &t.draftID, &t.draftRev, &t.refID, &t.seq, &t.path, &t.blob, &t.lineFrom, &t.lineTo,
		&t.paths, &t.state, &t.principal, &t.session, &t.actor, &t.resolvedActor, &t.resolvedAt, &t.createdAt, &t.lastAt)
	return t, err
}

func (s *Service) loadThread(ctx context.Context, tx q, id string, forUpdate bool) (*threadRow, error) {
	sql := `SELECT ` + threadCols + ` FROM threads t WHERE t.thread_id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	t, err := scanThread(tx.QueryRow(ctx, sql, id))
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, internal(err, "read thread")
	}
	return &t, nil
}

// anchor renders the pinned anchor.
func (t *threadRow) anchor() core.ThreadAnchor {
	a := core.ThreadAnchor{Kind: anchorKindName(t.kind), DraftID: strOr(t.draftID), Path: strOr(t.path)}
	if t.draftRev != nil {
		a.Rev = int(*t.draftRev)
	}
	switch t.kind {
	case anchorKindLine:
		if t.draftID != nil {
			a.Version = "draft/" + *t.draftID + "@r" + strconv.Itoa(a.Rev)
		} else {
			a.Version = "main@" + strconv.FormatInt(*t.seq, 10)
		}
		a.Lines = core.LineRange{From: int(*t.lineFrom), To: int(*t.lineTo)}
		a.Blob = mustHash(t.blob)
		a.Rev = 0
	case anchorKindVersion:
		a.Version = "main@" + strconv.FormatInt(*t.seq, 10)
		a.Prefix, a.Path = a.Path, ""
	}
	return a
}

func (t *threadRow) toThread() (core.Thread, error) {
	out := core.Thread{ID: t.id, Anchor: t.anchor(), Paths: nonNilStrings(t.paths), State: threadStateName(t.state),
		CreatedAt: t.createdAt.UTC(), LastActivityAt: t.lastAt.UTC()}
	var err error
	if out.CreatedBy, err = parseActor(t.actor); err != nil {
		return out, err
	}
	if t.resolvedActor != nil {
		a, err := parseActor(t.resolvedActor)
		if err != nil {
			return out, err
		}
		out.ResolvedBy = &a
	}
	if t.resolvedAt != nil {
		r := t.resolvedAt.UTC()
		out.ResolvedAt = &r
	}
	return out, nil
}

type commentRow struct {
	id        string
	threadID  string
	principal string
	session   *string
	actor     []byte
	body      string
	postedOn  *string
	editedAt  *time.Time
	deletedAt *time.Time
	createdAt time.Time
}

const commentCols = `c.comment_id, c.thread_id, c.principal, c.agent_session, c.actor, c.body, c.posted_on, c.edited_at, c.deleted_at, c.created_at`

func scanComment(row scanner) (commentRow, error) {
	var r commentRow
	err := row.Scan(&r.id, &r.threadID, &r.principal, &r.session, &r.actor, &r.body, &r.postedOn, &r.editedAt, &r.deletedAt, &r.createdAt)
	return r, err
}

func (r commentRow) toComment() (core.Comment, error) {
	a, err := parseActor(r.actor)
	if err != nil {
		return core.Comment{}, err
	}
	out := core.Comment{ID: r.id, ThreadID: r.threadID, Author: a, Body: r.body, Deleted: r.deletedAt != nil,
		PostedOn: strOr(r.postedOn), CreatedAt: r.createdAt.UTC()}
	if r.editedAt != nil {
		e := r.editedAt.UTC()
		out.EditedAt = &e
	}
	if out.Deleted {
		out.Body = ""
	}
	return out, nil
}

func queryComments(ctx context.Context, tx q, sql string, args ...any) ([]core.Comment, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, internal(err, "read comments")
	}
	defer rows.Close()
	var out []core.Comment
	for rows.Next() {
		r, err := scanComment(rows)
		if err != nil {
			return nil, internal(err, "scan comment")
		}
		c, err := r.toComment()
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, internal(rows.Err(), "read comments")
}

// withSummaries fills CommentCount, FirstComment and LastComment of ts
// (three statements for the whole page).
func withSummaries(ctx context.Context, tx q, ts []core.Thread) error {
	if len(ts) == 0 {
		return nil
	}
	ids := make([]string, len(ts))
	byID := make(map[string]*core.Thread, len(ts))
	for i := range ts {
		ids[i] = ts[i].ID
		byID[ts[i].ID] = &ts[i]
	}
	for _, order := range []string{"ASC", "DESC"} {
		cs, err := queryComments(ctx, tx, `SELECT DISTINCT ON (c.thread_id) `+commentCols+` FROM comments c
		  WHERE c.thread_id = ANY($1) ORDER BY c.thread_id, c.comment_id `+order, ids)
		if err != nil {
			return err
		}
		for i := range cs {
			cm := cs[i]
			if order == "ASC" {
				byID[cm.ThreadID].FirstComment = &cm
			} else {
				byID[cm.ThreadID].LastComment = &cm
			}
		}
	}
	rows, err := tx.Query(ctx, `SELECT thread_id, count(*) FROM comments WHERE thread_id = ANY($1) AND deleted_at IS NULL GROUP BY thread_id`, ids)
	if err != nil {
		return internal(err, "count comments")
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return internal(err, "count comments")
		}
		byID[id].CommentCount = n
	}
	return internal(rows.Err(), "count comments")
}

// ---------- anchors ----------

// pinnedAnchor is a request anchor checked and pinned for the threads row.
type pinnedAnchor struct {
	kind     int16
	draftID  string
	draftRev int // 0: NULL
	refID    int16
	seq      int64
	hasSeq   bool
	path     string
	blob     []byte
	from, to int
	paths    []string
	postedOn string
}

func (p pinnedAnchor) threadRow(id string) threadRow {
	t := threadRow{id: id, kind: p.kind, paths: p.paths, blob: p.blob}
	if p.draftID != "" {
		d := p.draftID
		t.draftID = &d
	}
	if p.draftRev != 0 {
		r := int32(p.draftRev)
		t.draftRev = &r
	}
	if p.refID != 0 {
		r := p.refID
		t.refID = &r
	}
	if p.hasSeq {
		n := p.seq
		t.seq = &n
	}
	if p.path != "" {
		x := p.path
		t.path = &x
	}
	if p.kind == anchorKindLine {
		f, l := int32(p.from), int32(p.to)
		t.lineFrom, t.lineTo = &f, &l
	}
	return t
}

// headOfMain is main's head seq.
func (s *Service) headOfMain(ctx context.Context, tx q) (int64, error) {
	var head int64
	if err := tx.QueryRow(ctx, `SELECT head_seq FROM refs WHERE ref_id = $1`, mainRefID).Scan(&head); err != nil {
		return 0, internal(err, "read head of main")
	}
	return head, nil
}

// existsOnMain reports whether p (a file, or a directory ending in "/")
// exists at main@seq: the file, or some file under the directory, has an
// interval or a pruned range there (8.6: a pruned version still existed).
func (s *Service) existsOnMain(ctx context.Context, tx q, p string, seq int64) (bool, error) {
	if !strings.HasSuffix(p, "/") {
		ids, err := s.pathIDsOf(ctx, tx, []string{p})
		if err != nil {
			return false, err
		}
		id, ok := ids[p]
		if !ok {
			return false, nil
		}
		sts, err := lineStates(ctx, tx, mainRefID, seq, []int64{id})
		if err != nil {
			return false, err
		}
		st := sts[id].asOf()
		return st.exists, nil
	}
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
	    WHERE pv.ref_id = $1 AND starts_with(p.path, $2) AND pv.from_seq <= $3 AND (pv.to_seq IS NULL OR pv.to_seq > $3))
	  OR EXISTS (SELECT 1 FROM pruned_ranges pr JOIN paths p ON p.path_id = pr.path_id
	    WHERE pr.ref_id = $1 AND starts_with(p.path, $2) AND pr.from_seq <= $3 AND pr.to_seq > $3)`, mainRefID, p, seq).Scan(&ok)
	if err != nil {
		return false, internal(err, "check path exists")
	}
	return ok, nil
}

// readAnchorPath checks a read of p like a read of a file there (D51):
// PATH_FORBIDDEN, or NOT_FOUND on a concealed level.
func (a *discAuth) readAnchorPath(p string) error {
	return a.ra.deny(p, a.ra.file(p))
}

// pinAnchor checks a request anchor and pins its moving names.
func (s *Service) pinAnchor(ctx context.Context, tx q, a *discAuth, in core.ThreadAnchor) (pinnedAnchor, error) {
	var p pinnedAnchor
	kind, ok := anchorKindOf(in.Kind)
	if !ok {
		return p, cerrf(apierr.InvalidArgument, "anchor.kind must be draft, line, version or path, not %q", in.Kind)
	}
	p.kind = kind
	switch kind {
	case anchorKindDraft:
		if in.DraftID == "" {
			return p, cerr(apierr.InvalidArgument, "anchor.draft_id is required for a draft anchor")
		}
		if in.Rev < 0 {
			return p, cerr(apierr.InvalidArgument, "anchor.rev must be at least 1")
		}
		d, err := a.draft(ctx, tx, in.DraftID)
		if err != nil {
			return p, err
		}
		if d == nil {
			return p, cerrf(apierr.NotFound, "draft %s not found", in.DraftID)
		}
		if in.Rev > d.rev {
			return p, cerrf(apierr.NotFound, "draft %s has no revision %d (current %d)", d.id, in.Rev, d.rev)
		}
		p.draftID, p.draftRev = d.id, in.Rev
		p.paths = nonNilStrings(slices.Clone(d.scope))
		for _, x := range p.paths {
			if err := a.readAnchorPath(x); err != nil {
				return p, err
			}
		}
		p.postedOn = "draft/" + d.id + "@r" + strconv.Itoa(d.rev)
		return p, nil

	case anchorKindLine:
		if in.Path == "" {
			return p, cerr(apierr.InvalidArgument, "anchor.path is required for a line anchor")
		}
		path, err := normPath(in.Path, false)
		if err != nil {
			return p, err
		}
		version := in.Version
		if version == "" {
			return p, cerr(apierr.InvalidArgument, "anchor.version is required for a line anchor (main, main@N, draft/<id> or draft/<id>@rN)")
		}
		if !lineVersionRE.MatchString(version) {
			return p, cerrf(apierr.InvalidArgument, "anchor.version %q must be main, main@N, draft/<id> or draft/<id>@rN", version)
		}
		if in.Lines.From < 1 || in.Lines.To < in.Lines.From {
			return p, cerrf(apierr.InvalidArgument, "anchor.lines %d-%d must be 1-based with from <= to", in.Lines.From, in.Lines.To)
		}
		if err := a.readAnchorPath(path); err != nil {
			return p, err
		}
		v, err := s.openView(ctx, tx, a.ra.c, version)
		if err != nil {
			return p, err
		}
		h, err := s.textBlobAt(ctx, tx, v, path)
		if err != nil {
			return p, err
		}
		n, err := s.lineCount(ctx, tx, h)
		if err != nil {
			return p, err
		}
		if in.Lines.To > n {
			return p, cerrf(apierr.InvalidArgument, "anchor.lines %d-%d lie outside %s at %s (%d lines)", in.Lines.From, in.Lines.To, path, versionName(v.rv), n)
		}
		p.path, p.blob, p.from, p.to, p.paths = path, append([]byte(nil), h[:]...), in.Lines.From, in.Lines.To, []string{path}
		if v.draft != nil {
			p.draftID, p.draftRev = v.rv.DraftID, v.rv.DraftRev
			p.postedOn = "draft/" + v.draft.id + "@r" + strconv.Itoa(v.draft.rev)
			return p, nil
		}
		p.refID, p.seq, p.hasSeq = v.rv.RefID, v.rv.Seq, true
		head, err := s.headOfMain(ctx, tx)
		if err != nil {
			return p, err
		}
		p.postedOn = "main@" + strconv.FormatInt(head, 10)
		return p, nil

	case anchorKindVersion:
		prefix := in.Prefix
		if prefix == "" {
			return p, cerr(apierr.InvalidArgument, "anchor.prefix is required for a version anchor")
		}
		prefix, err := normPathOrPrefix(prefix)
		if err != nil {
			return p, err
		}
		if !pinnedMainRE.MatchString(in.Version) {
			return p, cerrf(apierr.InvalidArgument, "anchor.version %q must be main@N (a version anchor names a fixed version of main)", in.Version)
		}
		if err := a.readAnchorPath(prefix); err != nil {
			return p, err
		}
		rv, _, err := s.resolve(ctx, tx, a.ra.c, in.Version)
		if err != nil {
			return p, err
		}
		ok, err := s.existsOnMain(ctx, tx, prefix, rv.Seq)
		if err != nil {
			return p, err
		}
		if !ok {
			// The same answer as a concealed path.
			return p, cerrf(apierr.NotFound, "%s not found", prefix)
		}
		head, err := s.headOfMain(ctx, tx)
		if err != nil {
			return p, err
		}
		p.refID, p.seq, p.hasSeq, p.path, p.paths = mainRefID, rv.Seq, true, prefix, []string{prefix}
		p.postedOn = "main@" + strconv.FormatInt(head, 10)
		return p, nil
	}

	// path
	path, err := normPathOrPrefix(in.Path)
	if err != nil {
		return p, err
	}
	if err := a.readAnchorPath(path); err != nil {
		return p, err
	}
	head, err := s.headOfMain(ctx, tx)
	if err != nil {
		return p, err
	}
	ok, err = s.existsOnMain(ctx, tx, path, head)
	if err != nil {
		return p, err
	}
	if !ok {
		return p, cerrf(apierr.NotFound, "%s not found", path)
	}
	p.path, p.paths = path, []string{path}
	p.postedOn = "main@" + strconv.FormatInt(head, 10)
	return p, nil
}

// textBlobAt is the blob of file path in v, which must exist and be text.
func (s *Service) textBlobAt(ctx context.Context, tx q, v *view, path string) (core.Hash, error) {
	ids, err := s.pathIDsOf(ctx, tx, []string{path})
	if err != nil {
		return core.Hash{}, err
	}
	id, ok := ids[path]
	if !ok {
		return core.Hash{}, cerrf(apierr.NotFound, "%s does not exist at %s", path, versionName(v.rv))
	}
	sts, err := v.states(ctx, tx, []int64{id})
	if err != nil {
		return core.Hash{}, err
	}
	st := sts[id].asOf()
	if !st.exists {
		return core.Hash{}, cerrf(apierr.NotFound, "%s does not exist at %s", path, versionName(v.rv))
	}
	metas, err := blobMetas(ctx, tx, []core.Hash{st.blob})
	if err != nil {
		return core.Hash{}, err
	}
	m, ok := metas[st.blob]
	switch {
	case !ok:
		return core.Hash{}, internal(fmt.Errorf("blob %x not registered", st.blob[:4]), "read blob")
	case m.purged:
		return core.Hash{}, s.errPurged(ctx, st.blob)
	case m.reclaimed:
		return core.Hash{}, errReclaimed(st.blob)
	case !m.isText:
		return core.Hash{}, cerrf(apierr.NotText, "%s at %s is not a text file; line anchors need text", path, versionName(v.rv))
	}
	return st.blob, nil
}

// lineCount is the number of lines of a text blob (merge.SplitLines).
func (s *Service) lineCount(ctx context.Context, tx q, h core.Hash) (int, error) {
	metas, err := blobMetas(ctx, tx, []core.Hash{h})
	if err != nil {
		return 0, err
	}
	if m, ok := metas[h]; ok && m.lineCount != nil {
		return int(*m.lineCount), nil
	}
	b, _, err := s.contentOf(ctx, tx, h)
	if err != nil {
		return 0, err
	}
	return len(splitLines(b)), nil
}

// ---------- events (call site) ----------

// discussionEvent writes thread.created, comment.added or
// thread.state_changed (D51) in the transaction of the change. The row's
// paths are the thread's paths and its draft_id the anchored draft, so
// internal/store's event filter can send it all or nothing by thread
// visibility (every path readable as a file, and the draft readable as
// GET /drafts/{id}). The payload is openapi ThreadEventData: thread_id,
// anchor, paths, plus extra (comment_id and excerpt, or from and to). The
// activity feed reads the same outbox rows.
func (s *Service) discussionEvent(ctx context.Context, tx pgx.Tx, st *txState, c core.Caller, now time.Time, typ core.EventType, t *threadRow, extra map[string]any) error {
	payload := map[string]any{"thread_id": t.id, "anchor": wAnchor(t.anchor()), "paths": nonNilStrings(t.paths)}
	for k, v := range extra {
		payload[k] = v
	}
	ev := outboxEvent{typ: typ, paths: slices.Clone(t.paths), payload: payload}
	if t.refID != nil {
		ev.refID = *t.refID
	}
	if t.draftID != nil {
		ev.draftID = *t.draftID
	}
	return s.emit(ctx, tx, st, c, now, ev)
}

// excerpt is the first core.ExcerptLength characters of a comment or note
// body (ThreadEventData.excerpt, NoteCreatedData.excerpt).
func excerpt(body string) string {
	if utf8.RuneCountInString(body) <= core.ExcerptLength {
		return body
	}
	return string([]rune(body)[:core.ExcerptLength])
}

// wAnchor is openapi ThreadAnchor for event payloads: only the fields of
// its kind, as GET /threads renders it.
func wAnchor(a core.ThreadAnchor) map[string]any {
	m := map[string]any{"kind": string(a.Kind)}
	switch a.Kind {
	case core.AnchorDraft:
		var rev *int
		if a.Rev != 0 {
			r := a.Rev
			rev = &r
		}
		m["draft_id"], m["rev"] = a.DraftID, rev
	case core.AnchorLine:
		m["path"], m["version"] = a.Path, a.Version
		m["lines"] = map[string]int{"from": a.Lines.From, "to": a.Lines.To}
		m["blob"] = wHash(a.Blob)
		if a.DraftID != "" {
			m["draft_id"] = a.DraftID
		}
	case core.AnchorVersion:
		m["version"], m["prefix"] = a.Version, a.Prefix
	case core.AnchorPath:
		m["path"] = a.Path
	}
	return m
}

// ---------- CreateThread ----------

// CreateThread implements core.Discussion.
func (s *Service) CreateThread(ctx context.Context, c core.Caller, req core.CreateThreadRequest) (core.ThreadDetail, error) {
	out, err := s.createThread(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "thread.create", "thread", req.Idem, err)
	}
	return out, err
}

func (s *Service) createThread(ctx context.Context, c core.Caller, req core.CreateThreadRequest) (core.ThreadDetail, error) {
	var out core.ThreadDetail
	if err := needRead(c); err != nil {
		return out, err
	}
	if err := checkBody("body", req.Body, core.MaxCommentBody); err != nil {
		return out, err
	}
	actor, err := discActorJSON(c)
	if err != nil {
		return out, err
	}
	now := s.now()
	// The anchor is checked and pinned, and its position computed, in the
	// transaction that inserts the thread (as createNote): what was checked
	// is what is stored.
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		a, err := s.discAuthOn(ctx, tx, c)
		if err != nil {
			return err
		}
		p, err := s.pinAnchor(ctx, tx, a, req.Anchor)
		if err != nil {
			return err
		}
		t := p.threadRow(s.ids.New("th"))
		t.state, t.principal, t.session, t.actor, t.createdAt, t.lastAt = threadStateOpen, c.Principal, nullStr(c.AgentSession), actor, now, now
		th, err := t.toThread()
		if err != nil {
			return err
		}
		if t.kind == anchorKindLine {
			if th.Position, err = s.linePositionOn(ctx, tx, c, &t, "", a); err != nil {
				return err
			}
		}
		cm := core.Comment{ID: s.ids.New("cm"), ThreadID: t.id, Author: discActorOf(c), Body: req.Body, PostedOn: p.postedOn, CreatedAt: now}
		th.CommentCount, th.FirstComment, th.LastComment = 1, &cm, &cm
		out = core.ThreadDetail{Thread: th, Comments: []core.Comment{cm}}
		if _, err := tx.Exec(ctx, `INSERT INTO threads (thread_id, anchor_kind, draft_id, draft_rev, ref_id, seq, path, blob, line_from, line_to,
		    paths, state, principal, key_id, agent_session, actor, created_at, last_activity_at)
		  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16::jsonb, $17, $17)`,
			t.id, t.kind, t.draftID, t.draftRev, t.refID, t.seq, t.path, t.blob, t.lineFrom, t.lineTo,
			t.paths, t.state, c.Principal, nullStr(c.KeyID), nullStr(c.AgentSession), string(actor), now); err != nil {
			return internal(err, "insert thread")
		}
		if err := insertComment(ctx, tx, c, cm, actor); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		au := auditFor(c, now, "thread.create", "thread/"+t.id, req.Idem)
		au.Detail = map[string]any{"anchor": string(th.Anchor.Kind), "paths": t.paths, "comment_id": cm.ID}
		if _, err := appendAudit(ctx, tx, au); err != nil {
			return err
		}
		return s.discussionEvent(ctx, tx, st, c, now, core.EventThreadCreated, &t, map[string]any{"comment_id": cm.ID, "excerpt": excerpt(cm.Body)})
	})
	if err != nil {
		return core.ThreadDetail{}, err
	}
	return out, nil
}

func insertComment(ctx context.Context, tx q, c core.Caller, cm core.Comment, actor []byte) error {
	if _, err := tx.Exec(ctx, `INSERT INTO comments (comment_id, thread_id, principal, key_id, agent_session, actor, body, posted_on, created_at)
	  VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9)`,
		cm.ID, cm.ThreadID, c.Principal, nullStr(c.KeyID), nullStr(c.AgentSession), string(actor), cm.Body, nullStr(cm.PostedOn), cm.CreatedAt); err != nil {
		return internal(err, "insert comment")
	}
	return nil
}

// ---------- ListThreads / GetThread ----------

// listScanCap bounds how many threads one GET /threads looks at before it
// returns what it found with a cursor, so a key that sees few threads among
// many does not make one request scan the table.
const listScanCap = 5000

// listScanBatch is the least number of rows one statement of a list scan
// asks for, so a key that sees few of them does not cost a round trip per
// limit+1 rows.
const listScanBatch = 200

// ListThreads implements core.Discussion.
func (s *Service) ListThreads(ctx context.Context, c core.Caller, req core.ListThreadsRequest) (core.ThreadPage, error) {
	page := core.ThreadPage{Threads: []core.Thread{}}
	if err := needRead(c); err != nil {
		return page, err
	}
	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if req.DraftID != "" {
		where = append(where, "t.draft_id = "+arg(req.DraftID))
	}
	if req.Path != "" {
		p, err := normPathOrPrefix(req.Path)
		if err != nil {
			return page, err
		}
		if strings.HasSuffix(p, "/") {
			where = append(where, "starts_with(t.path, "+arg(p)+")")
		} else {
			where = append(where, "t.path = "+arg(p))
		}
	}
	if req.Version != "" {
		m := pinnedMainRE.FindStringSubmatch(req.Version)
		if m == nil {
			return page, cerrf(apierr.InvalidArgument, "version %q must be main@N", req.Version)
		}
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return page, cerrf(apierr.InvalidArgument, "version %q must be main@N", req.Version)
		}
		where = append(where, "t.anchor_kind IN (2, 3) AND t.draft_id IS NULL AND t.seq = "+arg(n))
	}
	if len(req.Kinds) > 0 {
		var ks []int16
		for _, k := range req.Kinds {
			n, ok := anchorKindOf(k)
			if !ok {
				return page, cerrf(apierr.InvalidArgument, "kind %q must be draft, line, version or path", k)
			}
			ks = append(ks, n)
		}
		where = append(where, "t.anchor_kind = ANY("+arg(ks)+")")
	}
	switch req.State {
	case "":
	case core.ThreadOpen:
		where = append(where, "t.state = 1")
	case core.ThreadResolved:
		where = append(where, "t.state = 2")
	default:
		return page, cerrf(apierr.InvalidArgument, "state %q must be open or resolved", req.State)
	}
	if req.Author != "" {
		where = append(where, "t.principal = "+arg(req.Author))
	}
	if req.Session != "" {
		where = append(where, "t.agent_session = "+arg(req.Session))
	}
	if req.UpdatedAfter != nil {
		where = append(where, "t.last_activity_at > "+arg(req.UpdatedAfter.UTC()))
	}
	if err := checkAtSyntax(req.At); err != nil {
		return page, err
	}
	after := req.Page.Cursor
	if after != "" && checkID("th", after) != nil {
		return page, cerr(apierr.InvalidArgument, "bad cursor")
	}
	limit := clampLimit(req.Page.Limit)
	a, err := s.discAuthOn(ctx, s.pool, c)
	if err != nil {
		return page, err
	}
	var rows []threadRow
	scanned := 0
	more := false
	for len(rows) <= limit && scanned < listScanCap {
		cond := slices.Clone(where)
		cargs := slices.Clone(args)
		if after != "" {
			cargs = append(cargs, after)
			cond = append(cond, "t.thread_id < $"+strconv.Itoa(len(cargs)))
		}
		sql := `SELECT ` + threadCols + ` FROM threads t`
		if len(cond) > 0 {
			sql += ` WHERE ` + strings.Join(cond, " AND ")
		}
		batch := max(limit+1, listScanBatch)
		cargs = append(cargs, batch)
		sql += ` ORDER BY t.thread_id DESC LIMIT $` + strconv.Itoa(len(cargs))
		got, err := queryThreads(ctx, s.pool, sql, cargs...)
		if err != nil {
			return page, err
		}
		for i := range got {
			scanned++
			after = got[i].id
			ok, err := a.sees(ctx, s.pool, &got[i])
			if err != nil {
				return page, err
			}
			if ok {
				rows = append(rows, got[i])
				if len(rows) > limit {
					break
				}
			}
		}
		if len(got) < batch {
			break
		}
		if scanned >= listScanCap && len(rows) <= limit {
			more = true // stopped early: the cursor goes on from here
		}
	}
	if len(rows) > limit {
		rows = rows[:limit]
		more = true
	}
	for i := range rows {
		th, err := rows[i].toThread()
		if err != nil {
			return page, err
		}
		if rows[i].kind == anchorKindLine {
			if th.Position, err = s.linePosition(ctx, c, &rows[i], req.At, a); err != nil {
				return page, err
			}
		}
		page.Threads = append(page.Threads, th)
	}
	if err := withSummaries(ctx, s.pool, page.Threads); err != nil {
		return page, err
	}
	if more {
		if len(rows) > 0 && len(rows) == limit {
			page.NextCursor = rows[len(rows)-1].id
		} else {
			page.NextCursor = after
		}
	}
	return page, nil
}

func queryThreads(ctx context.Context, tx q, sql string, args ...any) ([]threadRow, error) {
	rs, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, internal(err, "read threads")
	}
	defer rs.Close()
	var out []threadRow
	for rs.Next() {
		t, err := scanThread(rs)
		if err != nil {
			return nil, internal(err, "scan thread")
		}
		out = append(out, t)
	}
	return out, internal(rs.Err(), "read threads")
}

// visibleThread loads a thread the key may see, else NOT_FOUND.
func (s *Service) visibleThread(ctx context.Context, tx q, a *discAuth, id string, forUpdate bool) (*threadRow, error) {
	if err := checkID("th", id); err != nil {
		return nil, err
	}
	t, err := s.loadThread(ctx, tx, id, forUpdate)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, threadNotFound(id)
	}
	ok, err := a.sees(ctx, tx, t)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, threadNotFound(id)
	}
	return t, nil
}

// GetThread implements core.Discussion.
func (s *Service) GetThread(ctx context.Context, c core.Caller, req core.GetThreadRequest) (core.ThreadDetail, error) {
	var out core.ThreadDetail
	if err := needRead(c); err != nil {
		return out, err
	}
	if err := checkAtSyntax(req.At); err != nil {
		return out, err
	}
	after := req.Page.Cursor
	if after != "" && checkID("cm", after) != nil {
		return out, cerr(apierr.InvalidArgument, "bad cursor")
	}
	a, err := s.discAuthOn(ctx, s.pool, c)
	if err != nil {
		return out, err
	}
	t, err := s.visibleThread(ctx, s.pool, a, req.ThreadID, false)
	if err != nil {
		return out, err
	}
	th, err := t.toThread()
	if err != nil {
		return out, err
	}
	if t.kind == anchorKindLine {
		if th.Position, err = s.linePosition(ctx, c, t, req.At, a); err != nil {
			return out, err
		}
	}
	ts := []core.Thread{th}
	if err := withSummaries(ctx, s.pool, ts); err != nil {
		return out, err
	}
	limit := clampLimit(req.Page.Limit)
	cs, err := queryComments(ctx, s.pool, `SELECT `+commentCols+` FROM comments c WHERE c.thread_id = $1 AND c.comment_id > $2
	  ORDER BY c.comment_id LIMIT $3`, t.id, after, limit+1)
	if err != nil {
		return out, err
	}
	out = core.ThreadDetail{Thread: ts[0], Comments: []core.Comment{}}
	if len(cs) > limit {
		cs = cs[:limit]
		out.NextCursor = cs[limit-1].ID
	}
	out.Comments = append(out.Comments, cs...)
	return out, nil
}

// ---------- AddComment ----------

// AddComment implements core.Discussion.
func (s *Service) AddComment(ctx context.Context, c core.Caller, req core.AddCommentRequest) (core.Comment, error) {
	var out core.Comment
	if err := needRead(c); err != nil {
		return out, err
	}
	if err := checkBody("body", req.Body, core.MaxCommentBody); err != nil {
		return out, err
	}
	if err := checkID("th", req.ThreadID); err != nil {
		return out, err
	}
	actor, err := discActorJSON(c)
	if err != nil {
		return out, err
	}
	now := s.now()
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		a, err := s.discAuthOn(ctx, tx, c)
		if err != nil {
			return err
		}
		t, err := s.visibleThread(ctx, tx, a, req.ThreadID, true)
		if err != nil {
			return err
		}
		postedOn, err := s.postedOn(ctx, tx, a, t)
		if err != nil {
			return err
		}
		out = core.Comment{ID: s.ids.New("cm"), ThreadID: t.id, Author: discActorOf(c), Body: req.Body, PostedOn: postedOn, CreatedAt: now}
		if err := insertComment(ctx, tx, c, out, actor); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE threads SET last_activity_at = $2 WHERE thread_id = $1`, t.id, now); err != nil {
			return internal(err, "update thread")
		}
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		au := auditFor(c, now, "comment.add", "thread/"+t.id, req.Idem)
		au.Detail = map[string]any{"comment_id": out.ID}
		if _, err := appendAudit(ctx, tx, au); err != nil {
			return err
		}
		return s.discussionEvent(ctx, tx, st, c, now, core.EventCommentAdded, t, map[string]any{"comment_id": out.ID, "excerpt": excerpt(out.Body)})
	})
	if err != nil {
		return core.Comment{}, err
	}
	return out, nil
}

// postedOn is Comment.posted_on for a comment posted now: the draft's
// revision for draft and draft-line anchors, else main@<head>.
func (s *Service) postedOn(ctx context.Context, tx q, a *discAuth, t *threadRow) (string, error) {
	if t.draftID != nil {
		d, err := a.draft(ctx, tx, *t.draftID)
		if err != nil {
			return "", err
		}
		if d != nil {
			return "draft/" + d.id + "@r" + strconv.Itoa(d.rev), nil
		}
	}
	head, err := s.headOfMain(ctx, tx)
	if err != nil {
		return "", err
	}
	return "main@" + strconv.FormatInt(head, 10), nil
}

// ---------- resolve / reopen ----------

// SetThreadState implements core.Discussion.
func (s *Service) SetThreadState(ctx context.Context, c core.Caller, req core.ThreadStateRequest) (core.Thread, error) {
	action := "thread.resolve"
	if req.State == core.ThreadOpen {
		action = "thread.reopen"
	}
	out, err := s.setThreadState(ctx, c, req, action)
	if err != nil {
		s.auditDenied(ctx, c, action, "thread/"+req.ThreadID, req.Idem, err)
	}
	return out, err
}

func (s *Service) setThreadState(ctx context.Context, c core.Caller, req core.ThreadStateRequest, action string) (core.Thread, error) {
	var out core.Thread
	if err := needRead(c); err != nil {
		return out, err
	}
	var to int16
	switch req.State {
	case core.ThreadOpen:
		to = threadStateOpen
	case core.ThreadResolved:
		to = threadStateResolved
	default:
		return out, cerrf(apierr.InvalidArgument, "state %q must be open or resolved", req.State)
	}
	if err := checkID("th", req.ThreadID); err != nil {
		return out, err
	}
	actor, err := discActorJSON(c)
	if err != nil {
		return out, err
	}
	now := s.now()
	var t *threadRow
	var a *discAuth
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		var err error
		if a, err = s.discAuthOn(ctx, tx, c); err != nil {
			return err
		}
		if t, err = s.visibleThread(ctx, tx, a, req.ThreadID, true); err != nil {
			return err
		}
		if err := s.mayResolve(ctx, tx, a, t); err != nil {
			return err
		}
		from := t.state
		au := auditFor(c, now, action, "thread/"+t.id, req.Idem)
		if from == to {
			au.Result = core.AuditUnchanged
		} else {
			t.state, t.lastAt = to, now
			if to == threadStateResolved {
				t.resolvedActor, t.resolvedAt = actor, &now
			} else {
				t.resolvedActor, t.resolvedAt = nil, nil
			}
			var ra *string
			if t.resolvedActor != nil {
				x := string(t.resolvedActor)
				ra = &x
			}
			if _, err := tx.Exec(ctx, `UPDATE threads SET state = $2, resolved_actor = $3::jsonb, resolved_at = $4, last_activity_at = $5 WHERE thread_id = $1`,
				t.id, t.state, ra, t.resolvedAt, now); err != nil {
				return internal(err, "update thread")
			}
		}
		th, err := t.toThread()
		if err != nil {
			return err
		}
		ts := []core.Thread{th}
		if err := withSummaries(ctx, tx, ts); err != nil {
			return err
		}
		out = ts[0]
		if t.kind == anchorKindLine {
			if out.Position, err = s.linePositionOn(ctx, tx, c, t, "", a); err != nil {
				return err
			}
		}
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		if _, err := appendAudit(ctx, tx, au); err != nil {
			return err
		}
		if from == to {
			return nil
		}
		return s.discussionEvent(ctx, tx, st, c, now, core.EventThreadStateChanged, t,
			map[string]any{"from": string(threadStateName(from)), "to": string(threadStateName(to))})
	})
	if err != nil {
		return core.Thread{}, err
	}
	return out, nil
}

// mayResolve: the thread's starter, the owner of an anchored draft, or a
// key with write on every entry of the thread's paths (op, key paths and
// level); else 403 OP_FORBIDDEN, need write (D51).
func (s *Service) mayResolve(ctx context.Context, tx q, a *discAuth, t *threadRow) error {
	c := a.ra.c
	if isAuthor(c, t.principal, strOr(t.session)) {
		return nil
	}
	if t.draftID != nil {
		d, err := a.draft(ctx, tx, *t.draftID)
		if err != nil {
			return err
		}
		if d != nil {
			owns, err := s.ownsDraft(ctx, tx, c, *d)
			if err != nil {
				return err
			}
			if owns {
				return nil
			}
		}
	}
	if len(t.paths) > 0 && auth.CheckPaths(scopeOf(c), auth.OpWrite, t.paths...) == nil {
		ok := true
		for _, p := range t.paths {
			if !policy.CanWrite(c, a.ra.snap, s.levels, p).OK {
				ok = false
				break
			}
		}
		if ok {
			return nil
		}
	}
	return withDetails(cerrf(apierr.OpForbidden, "key %s may not resolve or reopen thread %s: only its starter, the owner of its draft, or a key with write on all of %s",
		c.KeyID, t.id, strings.Join(t.paths, ", ")),
		&core.PathForbiddenDetails{Need: core.OpWrite, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops})
}

// ---------- edit / delete comments ----------

// commentForUpdate locks a comment and its thread, which the key must see
// (else NOT_FOUND).
func (s *Service) commentForUpdate(ctx context.Context, tx q, c core.Caller, id string) (*commentRow, *threadRow, *discAuth, error) {
	if err := checkID("cm", id); err != nil {
		return nil, nil, nil, err
	}
	a, err := s.discAuthOn(ctx, tx, c)
	if err != nil {
		return nil, nil, nil, err
	}
	var threadID string
	if err := tx.QueryRow(ctx, `SELECT thread_id FROM comments WHERE comment_id = $1`, id).Scan(&threadID); err != nil {
		if isNoRows(err) {
			return nil, nil, nil, cerrf(apierr.NotFound, "comment %s not found", id)
		}
		return nil, nil, nil, internal(err, "read comment")
	}
	t, err := s.visibleThread(ctx, tx, a, threadID, true)
	if err != nil {
		if coreCode(err) == apierr.NotFound {
			return nil, nil, nil, cerrf(apierr.NotFound, "comment %s not found", id)
		}
		return nil, nil, nil, err
	}
	r, err := scanComment(tx.QueryRow(ctx, `SELECT `+commentCols+` FROM comments c WHERE c.comment_id = $1 FOR UPDATE`, id))
	if err != nil {
		return nil, nil, nil, internal(err, "read comment")
	}
	return &r, t, a, nil
}

// EditComment implements core.Discussion.
func (s *Service) EditComment(ctx context.Context, c core.Caller, req core.EditCommentRequest) (core.Comment, error) {
	out, err := s.editComment(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "comment.edit", "comment/"+req.CommentID, req.Idem, err)
	}
	return out, err
}

func (s *Service) editComment(ctx context.Context, c core.Caller, req core.EditCommentRequest) (core.Comment, error) {
	var out core.Comment
	if err := needRead(c); err != nil {
		return out, err
	}
	if err := checkBody("body", req.Body, core.MaxCommentBody); err != nil {
		return out, err
	}
	now := s.now()
	err := s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		r, t, _, err := s.commentForUpdate(ctx, tx, c, req.CommentID)
		if err != nil {
			return err
		}
		if !isAuthor(c, r.principal, strOr(r.session)) {
			// No op grants editing someone else's comment, so no need.
			return cerrf(apierr.OpForbidden, "only the author may edit comment %s", r.id)
		}
		if r.deletedAt != nil {
			return cerrf(apierr.InvalidArgument, "comment %s was deleted; post a new one", r.id)
		}
		if _, err := tx.Exec(ctx, `UPDATE comments SET body = $2, edited_at = $3 WHERE comment_id = $1`, r.id, req.Body, now); err != nil {
			return internal(err, "edit comment")
		}
		r.body, r.editedAt = req.Body, &now
		if out, err = r.toComment(); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		au := auditFor(c, now, "comment.edit", "comment/"+r.id, req.Idem)
		au.Detail = map[string]any{"thread_id": t.id}
		_, err = appendAudit(ctx, tx, au)
		return err
	})
	if err != nil {
		return core.Comment{}, err
	}
	return out, nil
}

// DeleteComment implements core.Discussion.
func (s *Service) DeleteComment(ctx context.Context, c core.Caller, req core.DeleteCommentRequest) (core.Comment, error) {
	out, err := s.deleteComment(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "comment.delete", "comment/"+req.CommentID, req.Idem, err)
	}
	return out, err
}

func (s *Service) deleteComment(ctx context.Context, c core.Caller, req core.DeleteCommentRequest) (core.Comment, error) {
	var out core.Comment
	if err := needRead(c); err != nil {
		return out, err
	}
	now := s.now()
	err := s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		r, t, _, err := s.commentForUpdate(ctx, tx, c, req.CommentID)
		if err != nil {
			return err
		}
		if !isAuthor(c, r.principal, strOr(r.session)) && !hasOp(c, core.OpAdmin) {
			return withDetails(cerrf(apierr.OpForbidden, "only the author or a key with admin may delete comment %s", r.id),
				&core.PathForbiddenDetails{Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops})
		}
		au := auditFor(c, now, "comment.delete", "comment/"+r.id, req.Idem)
		au.Detail = map[string]any{"thread_id": t.id}
		if r.deletedAt != nil {
			au.Result = core.AuditUnchanged
		} else {
			if _, err := tx.Exec(ctx, `UPDATE comments SET body = '', deleted_at = $2, deleted_by = $3 WHERE comment_id = $1`, r.id, now, c.Principal); err != nil {
				return internal(err, "delete comment")
			}
			r.body, r.deletedAt = "", &now
		}
		if out, err = r.toComment(); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		_, err = appendAudit(ctx, tx, au)
		return err
	})
	if err != nil {
		return core.Comment{}, err
	}
	return out, nil
}
