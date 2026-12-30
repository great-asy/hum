package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Discussion threads, comments and version notes (v0.3, D51): /threads,
// /comments and /notes.

// DiscussionActor is the author of a thread, comment or note (schema
// EventActor; ActorKind is "agent" for session keys).
type DiscussionActor struct {
	Principal string            `json:"principal"`
	OnBehalf  *string           `json:"on_behalf"`
	KeyID     *string           `json:"key_id"`
	Session   *string           `json:"session"`
	Runtime   *string           `json:"runtime"`
	Model     *string           `json:"model"`
	Ticket    *string           `json:"ticket"`
	Labels    map[string]string `json:"labels,omitempty"`
	ActorKind string            `json:"actor_kind,omitempty"`
}

// ThreadAnchor is what a thread hangs on (schema ThreadAnchor). Kind is
// draft (DraftID, Rev), line (Path, Version, Lines; Blob and DraftID in
// replies), version (Version main@N, Prefix) or path (Path).
type ThreadAnchor struct {
	Kind    string     `json:"kind"`
	DraftID string     `json:"draft_id,omitempty"`
	Rev     *int       `json:"rev,omitempty"`
	Path    string     `json:"path,omitempty"`
	Version string     `json:"version,omitempty"`
	Prefix  string     `json:"prefix,omitempty"`
	Lines   *LineRange `json:"lines,omitempty"`
	Blob    string     `json:"blob,omitempty"`
}

// LinePosition is where a line anchor's lines are at At: State current,
// moved or outdated (then Lines is nil and Reason says why).
type LinePosition struct {
	At     string     `json:"at"`
	State  string     `json:"state"`
	Lines  *LineRange `json:"lines"`
	Reason *string    `json:"reason"`
}

// Comment is one comment (schema Comment); Body is empty when Deleted.
type Comment struct {
	CommentID string          `json:"comment_id"`
	ThreadID  string          `json:"thread_id"`
	Author    DiscussionActor `json:"author"`
	Body      string          `json:"body"`
	Deleted   bool            `json:"deleted"`
	PostedOn  *string         `json:"posted_on"`
	EditedAt  *string         `json:"edited_at"`
	CreatedAt string          `json:"created_at"`

	Raw json.RawMessage `json:"-"`
}

// Thread is one thread (schema Thread).
type Thread struct {
	ThreadID       string           `json:"thread_id"`
	Anchor         ThreadAnchor     `json:"anchor"`
	Paths          []string         `json:"paths"`
	State          string           `json:"state"`
	Position       *LinePosition    `json:"position,omitempty"`
	CreatedBy      DiscussionActor  `json:"created_by"`
	ResolvedBy     *DiscussionActor `json:"resolved_by"`
	ResolvedAt     *string          `json:"resolved_at"`
	CommentCount   int              `json:"comment_count"`
	FirstComment   *Comment         `json:"first_comment,omitempty"`
	LastComment    *Comment         `json:"last_comment,omitempty"`
	CreatedAt      string           `json:"created_at"`
	LastActivityAt string           `json:"last_activity_at"`

	Raw json.RawMessage `json:"-"`
}

// ThreadDetail is a thread with a page of its comments, oldest first.
type ThreadDetail struct {
	Thread     Thread    `json:"thread"`
	Comments   []Comment `json:"comments"`
	NextCursor *string   `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// ThreadList is a page of GET /threads.
type ThreadList struct {
	Threads    []Thread `json:"threads"`
	NextCursor *string  `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// CreateThreadRequest is the body of POST /threads.
type CreateThreadRequest struct {
	Anchor ThreadAnchor `json:"anchor"`
	Body   string       `json:"body"`
}

// ListThreadsQuery filters GET /threads; zero values are left out.
type ListThreadsQuery struct {
	DraftID      string
	Path         string
	Version      string // main@N
	Kinds        []string
	State        string // open | resolved
	Author       string
	Session      string
	UpdatedAfter string // RFC 3339
	At           string
	Cursor       string
	Limit        int
}

// VersionNote is a note on main@N (schema VersionNote).
type VersionNote struct {
	NoteID    string          `json:"note_id"`
	Version   string          `json:"version"`
	Seq       int64           `json:"seq"`
	Prefix    string          `json:"prefix"`
	Body      string          `json:"body"`
	Author    DiscussionActor `json:"author"`
	CreatedAt string          `json:"created_at"`

	Raw json.RawMessage `json:"-"`
}

// VersionNoteList is a page of GET /notes.
type VersionNoteList struct {
	Notes      []VersionNote `json:"notes"`
	NextCursor *string       `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// CreateNoteRequest is the body of POST /notes. Version is main or main@N.
type CreateNoteRequest struct {
	Version string `json:"version"`
	Prefix  string `json:"prefix"`
	Body    string `json:"body"`
}

// ListNotesQuery filters GET /notes; nil seqs are unbounded.
type ListNotesQuery struct {
	Path    string
	FromSeq *int64
	ToSeq   *int64
	Author  string
	Cursor  string
	Limit   int
}

// CreateThread starts a thread with its first comment: POST /threads.
func (c *Client) CreateThread(ctx context.Context, r CreateThreadRequest, idemKey string) (*ThreadDetail, error) {
	var out ThreadDetail
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/threads", body: r, idemKey: c.idemKey(idemKey), want: http.StatusCreated}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ListThreads lists threads the key may see, newest first: GET /threads.
func (c *Client) ListThreads(ctx context.Context, r ListThreadsQuery) (*ThreadList, error) {
	q := url.Values{}
	setIf(q, "draft_id", r.DraftID)
	setIf(q, "path", r.Path)
	setIf(q, "version", r.Version)
	setIf(q, "kind", strings.Join(r.Kinds, ","))
	setIf(q, "state", r.State)
	setIf(q, "author", r.Author)
	setIf(q, "session", r.Session)
	setIf(q, "updated_after", r.UpdatedAfter)
	setIf(q, "at", r.At)
	setIf(q, "cursor", r.Cursor)
	if r.Limit > 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	var out ThreadList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/threads", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// GetThread reads one thread with a page of its comments: GET
// /threads/{thread_id}. at places line anchors ("" = default).
func (c *Client) GetThread(ctx context.Context, threadID, at, cursor string, limit int) (*ThreadDetail, error) {
	q := url.Values{}
	setIf(q, "at", at)
	setIf(q, "cursor", cursor)
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out ThreadDetail
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/threads/" + url.PathEscape(threadID), query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// AddComment replies in a thread: POST /threads/{thread_id}/comments.
func (c *Client) AddComment(ctx context.Context, threadID, body, idemKey string) (*Comment, error) {
	return c.commentCall(ctx, call{method: http.MethodPost, path: "/threads/" + url.PathEscape(threadID) + "/comments",
		body: map[string]string{"body": body}, idemKey: c.idemKey(idemKey), want: http.StatusCreated})
}

// ResolveThread marks a thread resolved: POST /threads/{thread_id}/resolve.
func (c *Client) ResolveThread(ctx context.Context, threadID, idemKey string) (*Thread, error) {
	return c.threadState(ctx, threadID, "resolve", idemKey)
}

// ReopenThread reopens a thread: POST /threads/{thread_id}/reopen.
func (c *Client) ReopenThread(ctx context.Context, threadID, idemKey string) (*Thread, error) {
	return c.threadState(ctx, threadID, "reopen", idemKey)
}

func (c *Client) threadState(ctx context.Context, threadID, verb, idemKey string) (*Thread, error) {
	var out Thread
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/threads/" + url.PathEscape(threadID) + "/" + verb,
		idemKey: c.idemKey(idemKey), want: http.StatusOK}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// EditComment replaces the body of one's own comment: PATCH
// /comments/{comment_id}.
func (c *Client) EditComment(ctx context.Context, commentID, body, idemKey string) (*Comment, error) {
	return c.commentCall(ctx, call{method: http.MethodPatch, path: "/comments/" + url.PathEscape(commentID),
		body: map[string]string{"body": body}, idemKey: c.idemKey(idemKey), want: http.StatusOK})
}

// DeleteComment turns a comment into a tombstone: DELETE
// /comments/{comment_id} (author or admin).
func (c *Client) DeleteComment(ctx context.Context, commentID, idemKey string) (*Comment, error) {
	return c.commentCall(ctx, call{method: http.MethodDelete, path: "/comments/" + url.PathEscape(commentID),
		idemKey: c.idemKey(idemKey), want: http.StatusOK})
}

func (c *Client) commentCall(ctx context.Context, cl call) (*Comment, error) {
	var out Comment
	res, err := c.do(ctx, cl, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// CreateNote leaves a note on a version of main: POST /notes (write on
// the prefix).
func (c *Client) CreateNote(ctx context.Context, r CreateNoteRequest, idemKey string) (*VersionNote, error) {
	var out VersionNote
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/notes", body: r, idemKey: c.idemKey(idemKey), want: http.StatusCreated}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ListNotes lists notes, newest version first: GET /notes.
func (c *Client) ListNotes(ctx context.Context, r ListNotesQuery) (*VersionNoteList, error) {
	q := url.Values{}
	setIf(q, "path", r.Path)
	setIf(q, "author", r.Author)
	setIf(q, "cursor", r.Cursor)
	if r.FromSeq != nil {
		q.Set("from_seq", strconv.FormatInt(*r.FromSeq, 10))
	}
	if r.ToSeq != nil {
		q.Set("to_seq", strconv.FormatInt(*r.ToSeq, 10))
	}
	if r.Limit > 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	var out VersionNoteList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/notes", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// DeleteNote removes a note: DELETE /notes/{note_id} (author or admin).
func (c *Client) DeleteNote(ctx context.Context, noteID, idemKey string) error {
	_, err := c.do(ctx, call{method: http.MethodDelete, path: "/notes/" + url.PathEscape(noteID),
		idemKey: c.idemKey(idemKey), want: http.StatusNoContent}, nil)
	return err
}
