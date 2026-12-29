package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Discussion threads, comments and version notes (v0.3, D51; openapi tag
// "discussion"). The HTTP layer checks x-hum-ops and the request's shape;
// anchors, visibility (a thread is seen like a file at its anchor),
// authorship and the rest are core's (core.Discussion). A core without
// Discussion answers 503 UNAVAILABLE on these routes, as before.
//
// Rate classes (D51, 9.8): every write here costs one write, as any write
// route, and is stopped while the session's writes are paused, although
// the op they need is read. GET /threads costs one read_files per line
// thread whose position it computes (D51), at least one: one is taken when
// the request is admitted, as for any read, and the rest once core has
// answered and the count is known (chargeLinePositions).

// discussionOf returns c's discussion surface, or nil.
func discussionOf(c Core) core.Discussion {
	d, _ := c.(core.Discussion)
	return d
}

func discussionOff() error { return featureOff("discussion") }

// ---------- requests ----------

type wireLinesReq struct {
	From *int `json:"from"`
	To   *int `json:"to"`
}

type anchorReq struct {
	Kind    *string       `json:"kind"`
	DraftID *string       `json:"draft_id"`
	Rev     *int          `json:"rev"`
	Path    *string       `json:"path"`
	Version *string       `json:"version"`
	Prefix  *string       `json:"prefix"`
	Lines   *wireLinesReq `json:"lines"`
}

func (a *anchorReq) anchor() (core.ThreadAnchor, error) {
	var out core.ThreadAnchor
	if a == nil {
		return out, badArg("anchor is required")
	}
	if a.Kind == nil {
		return out, badArg("anchor.kind is required (draft, line, version or path)")
	}
	out.Kind = core.AnchorKind(*a.Kind)
	switch out.Kind {
	case core.AnchorDraft:
		if a.DraftID == nil {
			return out, badArg("anchor.draft_id is required for a draft anchor")
		}
		out.DraftID = *a.DraftID
		if a.Rev != nil {
			if *a.Rev < 1 {
				return out, badArg("anchor.rev must be at least 1")
			}
			out.Rev = *a.Rev
		}
	case core.AnchorLine:
		if a.Path == nil || a.Version == nil || a.Lines == nil || a.Lines.From == nil || a.Lines.To == nil {
			return out, badArg("a line anchor needs path, version and lines {from, to}")
		}
		out.Path, out.Version = *a.Path, *a.Version
		out.Lines = core.LineRange{From: *a.Lines.From, To: *a.Lines.To}
	case core.AnchorVersion:
		if a.Version == nil || a.Prefix == nil {
			return out, badArg("a version anchor needs version (main@N) and prefix")
		}
		out.Version, out.Prefix = *a.Version, *a.Prefix
	case core.AnchorPath:
		if a.Path == nil {
			return out, badArg("a path anchor needs path")
		}
		out.Path = *a.Path
	default:
		return out, badArg("anchor.kind must be draft, line, version or path")
	}
	return out, nil
}

type createThreadReq struct {
	Anchor *anchorReq `json:"anchor"`
	Body   *string    `json:"body"`
}

type commentBodyReq struct {
	Body *string `json:"body"`
}

func (r commentBodyReq) body() (string, error) {
	if r.Body == nil || *r.Body == "" {
		return "", badArg("body is required")
	}
	return *r.Body, nil
}

type createNoteReq struct {
	Version *string `json:"version"`
	Prefix  *string `json:"prefix"`
	Body    *string `json:"body"`
}

// ---------- handlers ----------

func (rc *reqCtx) createThread() (writeOp, error) {
	d := rc.s.discussion
	if d == nil {
		return writeOp{}, discussionOff()
	}
	var req createThreadReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	a, err := req.Anchor.anchor()
	if err != nil {
		return writeOp{}, err
	}
	if req.Body == nil || *req.Body == "" {
		return writeOp{}, badArg("body is required")
	}
	in := core.CreateThreadRequest{Anchor: a, Body: *req.Body}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return d.CreateThread(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.ThreadDetail) any { return toThreadDetail(r) }),
	}, nil
}

func (rc *reqCtx) listThreads() (int, any, error) {
	d := rc.s.discussion
	if d == nil {
		return 0, nil, discussionOff()
	}
	q := rc.r.URL.Query()
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	req := core.ListThreadsRequest{DraftID: q.Get("draft_id"), Path: q.Get("path"), Version: q.Get("version"),
		State: core.ThreadState(q.Get("state")), Author: q.Get("author"), Session: q.Get("session"), At: q.Get("at"), Page: page}
	for _, v := range q["kind"] {
		for _, k := range strings.Split(v, ",") {
			if k != "" {
				req.Kinds = append(req.Kinds, core.AnchorKind(k))
			}
		}
	}
	if v := q.Get("updated_after"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return 0, nil, badArg("updated_after must be an RFC 3339 time")
		}
		req.UpdatedAfter = &t
	}
	out, err := d.ListThreads(rc.r.Context(), rc.caller, req)
	if err != nil {
		return 0, nil, err
	}
	if err := rc.chargeLinePositions(out.Threads); err != nil {
		return 0, nil, err
	}
	w := wireThreadList{Threads: make([]wireThread, 0, len(out.Threads)), NextCursor: cursor(out.NextCursor)}
	for _, t := range out.Threads {
		w.Threads = append(w.Threads, toThread(t))
	}
	return http.StatusOK, w, nil
}

// chargeLinePositions takes the read_files of a thread list beyond the one
// taken on admission: one per line thread with a computed position (D51).
// When they do not fit the request answers 429 RATE_LIMITED like any other
// that does not fit, and nothing is taken; a GET can be sent again as is.
func (rc *reqCtx) chargeLinePositions(ts []core.Thread) error {
	if rc.s.limits == nil {
		return nil
	}
	n := int64(0)
	for _, t := range ts {
		if t.Position != nil {
			n++
		}
	}
	if n <= 1 {
		return nil
	}
	return rc.s.limits.admit(rc, []cost{{ClassReadFiles, n - 1}})
}

func (rc *reqCtx) getThread() (int, any, error) {
	d := rc.s.discussion
	if d == nil {
		return 0, nil, discussionOff()
	}
	q := rc.r.URL.Query()
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	out, err := d.GetThread(rc.r.Context(), rc.caller, core.GetThreadRequest{ThreadID: rc.r.PathValue("thread_id"), At: q.Get("at"), Page: page})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toThreadDetail(out), nil
}

func (rc *reqCtx) addComment() (writeOp, error) {
	d := rc.s.discussion
	if d == nil {
		return writeOp{}, discussionOff()
	}
	var req commentBodyReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	body, err := req.body()
	if err != nil {
		return writeOp{}, err
	}
	in := core.AddCommentRequest{ThreadID: rc.r.PathValue("thread_id"), Body: body}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return d.AddComment(ctx, rc.caller, in)
		},
		wire: wireAs(func(c core.Comment) any { return toComment(c) }),
	}, nil
}

func (rc *reqCtx) setThreadState(state core.ThreadState) (writeOp, error) {
	d := rc.s.discussion
	if d == nil {
		return writeOp{}, discussionOff()
	}
	in := core.ThreadStateRequest{ThreadID: rc.r.PathValue("thread_id"), State: state}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return d.SetThreadState(ctx, rc.caller, in)
		},
		wire: wireAs(func(t core.Thread) any { return toThread(t) }),
	}, nil
}

func (rc *reqCtx) resolveThread() (writeOp, error) { return rc.setThreadState(core.ThreadResolved) }

func (rc *reqCtx) reopenThread() (writeOp, error) { return rc.setThreadState(core.ThreadOpen) }

func (rc *reqCtx) editComment() (writeOp, error) {
	d := rc.s.discussion
	if d == nil {
		return writeOp{}, discussionOff()
	}
	var req commentBodyReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	body, err := req.body()
	if err != nil {
		return writeOp{}, err
	}
	in := core.EditCommentRequest{CommentID: rc.r.PathValue("comment_id"), Body: body}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return d.EditComment(ctx, rc.caller, in)
		},
		wire: wireAs(func(c core.Comment) any { return toComment(c) }),
	}, nil
}

func (rc *reqCtx) deleteComment() (writeOp, error) {
	d := rc.s.discussion
	if d == nil {
		return writeOp{}, discussionOff()
	}
	in := core.DeleteCommentRequest{CommentID: rc.r.PathValue("comment_id")}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return d.DeleteComment(ctx, rc.caller, in)
		},
		wire: wireAs(func(c core.Comment) any { return toComment(c) }),
	}, nil
}

func (rc *reqCtx) createNote() (writeOp, error) {
	d := rc.s.discussion
	if d == nil {
		return writeOp{}, discussionOff()
	}
	var req createNoteReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Version == nil || req.Prefix == nil || req.Body == nil || *req.Body == "" {
		return writeOp{}, badArg("version, prefix and body are required")
	}
	in := core.CreateNoteRequest{Version: *req.Version, Prefix: *req.Prefix, Body: *req.Body}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return d.CreateNote(ctx, rc.caller, in)
		},
		wire: wireAs(func(n core.VersionNote) any { return toNote(n) }),
	}, nil
}

func (rc *reqCtx) listNotes() (int, any, error) {
	d := rc.s.discussion
	if d == nil {
		return 0, nil, discussionOff()
	}
	q := rc.r.URL.Query()
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	req := core.ListNotesRequest{Path: q.Get("path"), Author: q.Get("author"), Page: page}
	for name, dst := range map[string]**int64{"from_seq": &req.FromSeq, "to_seq": &req.ToSeq} {
		if v := q.Get(name); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return 0, nil, badArg("query parameter " + name + " must be an integer of at least 0")
			}
			*dst = &n
		}
	}
	out, err := d.ListNotes(rc.r.Context(), rc.caller, req)
	if err != nil {
		return 0, nil, err
	}
	w := wireNoteList{Notes: make([]wireNote, 0, len(out.Notes)), NextCursor: cursor(out.NextCursor)}
	for _, n := range out.Notes {
		w.Notes = append(w.Notes, toNote(n))
	}
	return http.StatusOK, w, nil
}

func (rc *reqCtx) deleteNote() (writeOp, error) {
	d := rc.s.discussion
	if d == nil {
		return writeOp{}, discussionOff()
	}
	in := core.DeleteNoteRequest{NoteID: rc.r.PathValue("note_id")}
	return writeOp{
		status: http.StatusNoContent,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return nil, d.DeleteNote(ctx, rc.caller, in)
		},
		wire: func(any) (any, error) { return nil, nil },
	}, nil
}

// ---------- wire shapes ----------

// wireDiscActor is openapi EventActor with actor_kind (D51).
type wireDiscActor struct {
	Principal string            `json:"principal"`
	OnBehalf  *string           `json:"on_behalf"`
	KeyID     *string           `json:"key_id"`
	Session   *string           `json:"session"`
	Runtime   *string           `json:"runtime"`
	Model     *string           `json:"model"`
	Ticket    *string           `json:"ticket"`
	Labels    map[string]string `json:"labels,omitempty"`
	ActorKind *string           `json:"actor_kind,omitempty"`
}

func toDiscActor(a core.DiscussionActor) wireDiscActor {
	return wireDiscActor{Principal: a.Principal, OnBehalf: strPtr(a.OnBehalfOf), KeyID: strPtr(a.KeyID), Session: strPtr(a.Session),
		Runtime: strPtr(a.Runtime), Model: strPtr(a.Model), Ticket: strPtr(a.Ticket), Labels: a.Labels, ActorKind: strPtr(actorKindStr(a.Kind))}
}

// toAnchor renders openapi ThreadAnchor: only the fields of its kind.
func toAnchor(a core.ThreadAnchor) map[string]any {
	m := map[string]any{"kind": string(a.Kind)}
	switch a.Kind {
	case core.AnchorDraft:
		m["draft_id"] = a.DraftID
		m["rev"] = intPtr(a.Rev)
	case core.AnchorLine:
		m["path"], m["version"] = a.Path, a.Version
		m["lines"] = wireLineRange{From: a.Lines.From, To: a.Lines.To}
		m["blob"] = hashStr(a.Blob)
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

type wirePosition struct {
	At     string         `json:"at"`
	State  string         `json:"state"`
	Lines  *wireLineRange `json:"lines"`
	Reason *string        `json:"reason"`
}

type wireComment struct {
	CommentID string        `json:"comment_id"`
	ThreadID  string        `json:"thread_id"`
	Author    wireDiscActor `json:"author"`
	Body      string        `json:"body"`
	Deleted   bool          `json:"deleted"`
	PostedOn  *string       `json:"posted_on"`
	EditedAt  *string       `json:"edited_at"`
	CreatedAt string        `json:"created_at"`
}

func toComment(c core.Comment) wireComment {
	return wireComment{CommentID: c.ID, ThreadID: c.ThreadID, Author: toDiscActor(c.Author), Body: c.Body, Deleted: c.Deleted,
		PostedOn: strPtr(c.PostedOn), EditedAt: timePtr(c.EditedAt), CreatedAt: timeStr(c.CreatedAt)}
}

type wireThread struct {
	ThreadID       string         `json:"thread_id"`
	Anchor         map[string]any `json:"anchor"`
	Paths          []string       `json:"paths"`
	State          string         `json:"state"`
	Position       *wirePosition  `json:"position,omitempty"`
	CreatedBy      wireDiscActor  `json:"created_by"`
	ResolvedBy     *wireDiscActor `json:"resolved_by"`
	ResolvedAt     *string        `json:"resolved_at"`
	CommentCount   int            `json:"comment_count"`
	FirstComment   *wireComment   `json:"first_comment,omitempty"`
	LastComment    *wireComment   `json:"last_comment,omitempty"`
	CreatedAt      string         `json:"created_at"`
	LastActivityAt string         `json:"last_activity_at"`
}

func toThread(t core.Thread) wireThread {
	w := wireThread{ThreadID: t.ID, Anchor: toAnchor(t.Anchor), Paths: nonNil(t.Paths), State: string(t.State), CreatedBy: toDiscActor(t.CreatedBy),
		ResolvedAt: timePtr(t.ResolvedAt), CommentCount: t.CommentCount, CreatedAt: timeStr(t.CreatedAt), LastActivityAt: timeStr(t.LastActivityAt)}
	if p := t.Position; p != nil {
		wp := &wirePosition{At: p.At, State: p.State, Reason: strPtr(p.Reason)}
		if p.State != core.PositionOutdated {
			wp.Lines = &wireLineRange{From: p.Lines.From, To: p.Lines.To}
		}
		w.Position = wp
	}
	if t.ResolvedBy != nil {
		a := toDiscActor(*t.ResolvedBy)
		w.ResolvedBy = &a
	}
	if t.FirstComment != nil {
		c := toComment(*t.FirstComment)
		w.FirstComment = &c
	}
	if t.LastComment != nil {
		c := toComment(*t.LastComment)
		w.LastComment = &c
	}
	return w
}

type wireThreadList struct {
	Threads    []wireThread `json:"threads"`
	NextCursor *string      `json:"next_cursor"`
}

type wireThreadDetail struct {
	Thread     wireThread    `json:"thread"`
	Comments   []wireComment `json:"comments"`
	NextCursor *string       `json:"next_cursor"`
}

func toThreadDetail(d core.ThreadDetail) wireThreadDetail {
	w := wireThreadDetail{Thread: toThread(d.Thread), Comments: make([]wireComment, 0, len(d.Comments)), NextCursor: cursor(d.NextCursor)}
	for _, c := range d.Comments {
		w.Comments = append(w.Comments, toComment(c))
	}
	return w
}

type wireNote struct {
	NoteID    string        `json:"note_id"`
	Version   string        `json:"version"`
	Seq       int64         `json:"seq"`
	Prefix    string        `json:"prefix"`
	Body      string        `json:"body"`
	Author    wireDiscActor `json:"author"`
	CreatedAt string        `json:"created_at"`
}

func toNote(n core.VersionNote) wireNote {
	return wireNote{NoteID: n.ID, Version: "main@" + strconv.FormatInt(n.Seq, 10), Seq: n.Seq, Prefix: n.Prefix, Body: n.Body,
		Author: toDiscActor(n.Author), CreatedAt: timeStr(n.CreatedAt)}
}

type wireNoteList struct {
	Notes      []wireNote `json:"notes"`
	NextCursor *string    `json:"next_cursor"`
}
