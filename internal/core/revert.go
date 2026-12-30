package core

import "context"

// Reverter opens a draft that takes back a version of main (POST /revert,
// v0.3, DECISIONS D54). It is optional: internal/api answers 503
// UNAVAILABLE when the core it is given does not implement it.
type Reverter interface {
	// Revert opens a draft owned by the caller that undoes main@N on top of
	// the head of main. The result is the same as opening a draft at
	// main@N, writing each selected file of N back to its state at
	// main@N-1 (a file N added is deleted, one it deleted comes back) and
	// syncing the draft to the head; all of it happens in one transaction.
	// Later changes to the same lines leave the draft conflicted (no error;
	// Draft.State says so). The draft records Reverts = N; merging it writes
	// a changeset of kind ChangesetRevert with Reverts = N.
	//
	// Checks, in order: the key holds write (OP_FORBIDDEN); Version is
	// main@N with N >= 1 (INVALID_ARGUMENT); N is on main and the key can
	// read at least one of its files (NOT_FOUND otherwise, like a missing
	// version; files on a level concealed from the key are treated as files
	// N did not change); the key may read every selected file, all of N's
	// when Paths is empty (PATH_FORBIDDEN, whose message and details name no
	// path); every path in Paths is one of N's files (INVALID_ARGUMENT); the key may write every selected path
	// (PATH_FORBIDDEN); the content at main@N-1 is still there (410
	// VERSION_PRUNED when retention reclaimed it, 410 PURGED when it was
	// purged). Events: draft.created, and draft.conflict when the sync
	// conflicts. Audit action: changeset.revert.
	Revert(ctx context.Context, c Caller, req RevertRequest) (Draft, error)
}

// RevertRequest is openapi RevertRequest.
type RevertRequest struct {
	Version string   // "main@N", N >= 1
	Paths   []string // some of N's files; empty = all of them (at most MaxRevertPaths)
	Title   string   // "" = Revert "<first line of N's message>" (cut to 200 characters)
	Ticket  string   // used only if the key carries no ticket
	Idem    *Idempotency
}

// MaxRevertPaths is the most paths a RevertRequest may name (openapi
// RevertRequest.paths maxItems).
const MaxRevertPaths = 1000
