package core

import (
	"context"
	"time"
)

// Discussion and version notes (v0.3, DECISIONS D51, issue #197/#277;
// api/openapi.yaml tag "discussion").
//
// A thread hangs on exactly one anchor (a draft or one of its revisions, a
// line range of a file at a version or draft revision, a version of main
// with a prefix, or a path) and holds comments. A version note is a short
// broadcast on main@N about a prefix.
//
// Visibility is decided like a read of a file at the anchor, every time,
// under the current policy (13.3, D43): a key sees a thread only while it
// may read each entry of Thread.Paths itself (policy.CanRead on the entry),
// and, for draft and draft-line anchors, the draft (owner, or merge on all
// its paths, as GET /drafts/{id}). A thread or note the key may not see is
// NOT_FOUND, whatever the reason.
//
// Commenting needs read, not write; creating a note needs write on its
// prefix. The author of a thread, comment or note is the session that wrote
// it (a session key) or any key of its principal without agent_session (the
// person behind the session); another session of the same principal is not
// the author (D51).
//
// Discussion is implemented by pgcore; the HTTP layer takes it from its
// core when the core has it, and answers 503 otherwise (like Purger).
type Discussion interface {
	// CreateThread starts a thread with its first comment. The anchor is
	// checked like a read (PATH_FORBIDDEN, or NOT_FOUND on a concealed
	// level); moving names are pinned. Audit thread.create.
	CreateThread(ctx context.Context, c Caller, req CreateThreadRequest) (ThreadDetail, error)
	// ListThreads lists threads the key may see now, newest first.
	// Threads it may not see are left out; never PATH_FORBIDDEN.
	ListThreads(ctx context.Context, c Caller, req ListThreadsRequest) (ThreadPage, error)
	// GetThread returns one thread with a page of its comments, oldest
	// first. NOT_FOUND when the key may not see it.
	GetThread(ctx context.Context, c Caller, req GetThreadRequest) (ThreadDetail, error)
	// AddComment replies in a thread (also a resolved one). Audit
	// comment.add.
	AddComment(ctx context.Context, c Caller, req AddCommentRequest) (Comment, error)
	// SetThreadState resolves or reopens a thread: its starter, the owner
	// of an anchored draft, or a key with write on all of Thread.Paths
	// (else OP_FORBIDDEN, need write). Setting the state it already has
	// succeeds and changes nothing. Audit thread.resolve / thread.reopen.
	SetThreadState(ctx context.Context, c Caller, req ThreadStateRequest) (Thread, error)
	// EditComment replaces a comment's body: its author only (else
	// OP_FORBIDDEN). Audit comment.edit; no event.
	EditComment(ctx context.Context, c Caller, req EditCommentRequest) (Comment, error)
	// DeleteComment turns a comment into a tombstone: its author or an
	// admin key (else OP_FORBIDDEN, need admin). Deleting a tombstone
	// succeeds and changes nothing. Audit comment.delete; no event.
	DeleteComment(ctx context.Context, c Caller, req DeleteCommentRequest) (Comment, error)

	// CreateNote leaves a note on main@N about a prefix. Checks in this
	// order: the prefix is read like a file there (PATH_FORBIDDEN, or
	// NOT_FOUND on a concealed level); it exists at main@N (NOT_FOUND, the
	// same answer as concealed); write on it (PATH_FORBIDDEN). Audit
	// note.create.
	CreateNote(ctx context.Context, c Caller, req CreateNoteRequest) (VersionNote, error)
	// ListNotes lists notes whose prefix the key may read now, newest
	// version first.
	ListNotes(ctx context.Context, c Caller, req ListNotesRequest) (VersionNotePage, error)
	// DeleteNote removes a note: its author or an admin key (else
	// OP_FORBIDDEN, need admin); NOT_FOUND when the key may not see it.
	// Audit note.delete.
	DeleteNote(ctx context.Context, c Caller, req DeleteNoteRequest) error
}

// Limits of D51 / openapi.
const (
	MaxCommentBody = 20000 // CommentBody.body, CreateThreadRequest.body, in characters
	MaxNoteBody    = 4000  // CreateNoteRequest.body, in characters
	ExcerptLength  = 280   // comment.added / note.created excerpt, in characters
)

// AnchorKind is openapi AnchorKind.
type AnchorKind string

const (
	AnchorDraft   AnchorKind = "draft"
	AnchorLine    AnchorKind = "line"
	AnchorVersion AnchorKind = "version"
	AnchorPath    AnchorKind = "path"
)

// ThreadState is openapi ThreadState.
type ThreadState string

const (
	ThreadOpen     ThreadState = "open"
	ThreadResolved ThreadState = "resolved"
)

// ThreadAnchor is openapi ThreadAnchor; which fields are used depends on
// Kind:
//   - draft: DraftID, Rev (0 = the draft as a whole).
//   - line: Path, Version, Lines. In a request Version is main, main@N,
//     draft/d_... or draft/d_...@rN; in a response the pinned form (main@N
//     or draft/d_...@rN), with Blob and, for drafts, DraftID.
//   - version: Version (main@N), Prefix.
//   - path: Path (a file, or a directory ending in "/").
type ThreadAnchor struct {
	Kind    AnchorKind
	DraftID string
	Rev     int
	Path    string
	Version string
	Prefix  string
	Lines   LineRange // 1-based, inclusive
	Blob    Hash
}

// Line position states and outdated reasons (openapi LinePosition).
const (
	PositionCurrent  = "current"
	PositionMoved    = "moved"
	PositionOutdated = "outdated"

	OutdatedChanged = "changed"
	OutdatedDeleted = "deleted"
	OutdatedPruned  = "pruned"
	OutdatedNotText = "not_text"
)

// LinePosition is where a line anchor's lines are at At (a pinned
// version), computed on read from a line diff of the anchored blob and the
// blob at At (D51). Lines is zero when State is outdated; Reason is set
// only then.
type LinePosition struct {
	At     string
	State  string
	Lines  LineRange
	Reason string
}

// DiscussionActor is who wrote a thread, comment or note: the event actor
// of the key, plus its actor kind (EventActor.actor_kind, D51).
type DiscussionActor struct {
	EventActor
	Kind ActorKind
}

// Comment is openapi Comment. Body is empty when Deleted.
type Comment struct {
	ID        string // cm_...
	ThreadID  string
	Author    DiscussionActor
	Body      string
	Deleted   bool
	PostedOn  string // draft/d_...@rN for draft anchors, else main@<head> when posted
	EditedAt  *time.Time
	CreatedAt time.Time
}

// Thread is openapi Thread.
type Thread struct {
	ID     string // th_...
	Anchor ThreadAnchor
	// Paths are what visibility is decided on (see Discussion): the
	// anchor's path or prefix; for draft anchors the draft's declared
	// paths when the thread was created.
	Paths          []string
	State          ThreadState
	Position       *LinePosition // line anchors only
	CreatedBy      DiscussionActor
	ResolvedBy     *DiscussionActor
	ResolvedAt     *time.Time
	CommentCount   int // without deleted comments
	FirstComment   *Comment
	LastComment    *Comment
	CreatedAt      time.Time
	LastActivityAt time.Time
}

// ThreadDetail is openapi ThreadDetail: the thread and a page of its
// comments, oldest first, tombstones included.
type ThreadDetail struct {
	Thread     Thread
	Comments   []Comment
	NextCursor string
}

// ThreadPage is openapi ThreadList.
type ThreadPage struct {
	Threads    []Thread
	NextCursor string
}

type CreateThreadRequest struct {
	Anchor ThreadAnchor
	Body   string
	Idem   *Idempotency
}

// ListThreadsRequest is GET /threads. Zero values are "no filter".
type ListThreadsRequest struct {
	DraftID      string
	Path         string
	Version      string // main@N
	Kinds        []AnchorKind
	State        ThreadState
	Author       string // principal that started the thread
	Session      string // agent session that started the thread
	UpdatedAfter *time.Time
	At           string // version to place line anchors at (default per anchor)
	Page         Page
}

type GetThreadRequest struct {
	ThreadID string
	At       string
	Page     Page
}

type AddCommentRequest struct {
	ThreadID string
	Body     string
	Idem     *Idempotency
}

type ThreadStateRequest struct {
	ThreadID string
	State    ThreadState
	Idem     *Idempotency
}

type EditCommentRequest struct {
	CommentID string
	Body      string
	Idem      *Idempotency
}

type DeleteCommentRequest struct {
	CommentID string
	Idem      *Idempotency
}

// VersionNote is openapi VersionNote.
type VersionNote struct {
	ID        string // vn_...
	Seq       int64  // main@Seq
	Prefix    string
	Body      string
	Author    DiscussionActor
	CreatedAt time.Time
}

// VersionNotePage is openapi VersionNoteList.
type VersionNotePage struct {
	Notes      []VersionNote
	NextCursor string
}

type CreateNoteRequest struct {
	Version string // main or main@N
	Prefix  string
	Body    string
	Idem    *Idempotency
}

// ListNotesRequest is GET /notes. FromSeq and ToSeq are inclusive; nil is
// unbounded.
type ListNotesRequest struct {
	Path    string
	FromSeq *int64
	ToSeq   *int64
	Author  string
	Page    Page
}

type DeleteNoteRequest struct {
	NoteID string
	Idem   *Idempotency
}
