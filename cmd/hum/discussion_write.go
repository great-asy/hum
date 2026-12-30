package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// The write side of discussion (v0.3, D51): hum thread new, reply, resolve
// and reopen, hum comment edit and rm, hum note add and rm. Each sends one
// write and takes --idempotency-key; commenting needs only read, a note
// needs write on its prefix (the server checks both).

const (
	maxCommentChars = 20000 // CommentBody.body maxLength
	maxNoteChars    = 4000  // CreateNoteRequest.body maxLength
)

// bodyFlags adds -m and --from for the text of a comment or note.
func bodyFlags(fs *flag.FlagSet, what string) (msg, from *string) {
	msg = fs.String("m", "", what+" text (Markdown)")
	from = fs.String("from", "", "read the "+what+" text from this file, or - for stdin")
	return msg, from
}

// readBody returns the text given with -m or --from: exactly one of them,
// not empty, valid UTF-8 and at most max characters, checked here so a bad
// body is not sent.
func (a *app) readBody(cmd, msg, from string, max int) (string, error) {
	var text string
	switch {
	case msg != "" && from != "":
		return "", usagef(cmd, "give the text with -m or --from, not both")
	case msg != "":
		text = msg
	case from == "-":
		if isTerminal(a.stdin) {
			return "", usagef(cmd, "--from - reads stdin, but stdin is a terminal; pipe the text in or use -m")
		}
		b, err := io.ReadAll(io.LimitReader(a.stdin, int64(4*max+1)))
		if err != nil {
			return "", usagef(cmd, "read stdin: %v", err)
		}
		if len(b) > 4*max {
			return "", localError(apierr.TooLarge, fmt.Sprintf("the text on stdin is over %d characters", max))
		}
		text = string(b)
	case from != "":
		b, err := os.ReadFile(from)
		if err != nil {
			return "", usagef(cmd, "read --from: %v", err)
		}
		text = string(b)
	default:
		return "", usagef(cmd, "no text: pass -m <text> or --from <file|->")
	}
	if strings.TrimSpace(text) == "" {
		return "", usagef(cmd, "the text is empty")
	}
	if !utf8.ValidString(text) {
		return "", usagef(cmd, "the text is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(text); n > max {
		return "", localError(apierr.TooLarge, fmt.Sprintf("the text is %d characters; at most %d", n, max))
	}
	return text, nil
}

// parseLineRange reads --lines: "A-B" or "A", 1-based, A <= B.
func parseLineRange(cmd, v string) (*client.LineRange, error) {
	fromS, toS, ranged := strings.Cut(v, "-")
	if !ranged {
		toS = fromS
	}
	from, err1 := strconv.Atoi(fromS)
	to, err2 := strconv.Atoi(toS)
	if err1 != nil || err2 != nil || from < 1 || to < from {
		return nil, usagef(cmd, "--lines is A-B or A, 1-based with A <= B, like 10-12")
	}
	return &client.LineRange{From: from, To: to}, nil
}

// thread new: POST /threads. The anchor comes from the flags:
//
//	--draft D [--rev N]                 the draft, or one revision
//	--path P --lines A-B [--ref V]      lines of a file at V (default main)
//	--draft D [--rev N] --path P --lines A-B   lines of a file in the draft
//	--version main@N --path P           a version of main, about P
//	--path P                            a file or directory
func (a *app) threadNew(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	msg, from := bodyFlags(fs, "first comment")
	draft := fs.String("draft", "", "anchor on this draft (with --path --lines: lines in it)")
	rev := fs.Int("rev", 0, "with --draft: one revision of the draft")
	path := fs.String("path", "", "file or directory the thread is about (the prefix, with --version)")
	lines := fs.String("lines", "", "with --path: a line range of the file, like 10-12")
	ref := fs.String("ref", "", "with --lines: version of the file, main, main@N, draft/d_... or draft/d_...@rN (default main)")
	version := fs.String("version", "", "anchor on main@N, about --path")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum thread new takes no arguments; give the text with -m or --from and the anchor with --draft, --path, --lines or --version")
	}
	if *path != "" {
		if _, err := absPath(cmd, *path); err != nil {
			return err
		}
	}
	if *rev < 0 || (*rev > 0 && *draft == "") {
		return usagef(cmd, "--rev needs --draft and is 1 or more")
	}
	if *ref != "" && *lines == "" {
		return usagef(cmd, "--ref places a line anchor; it needs --path and --lines")
	}
	var anchor client.ThreadAnchor
	switch {
	case *lines != "":
		if *path == "" || strings.HasSuffix(*path, "/") {
			return usagef(cmd, "--lines needs --path naming a file")
		}
		if *version != "" {
			return usagef(cmd, "--lines takes the version as --ref, not --version")
		}
		lr, err := parseLineRange(cmd, *lines)
		if err != nil {
			return err
		}
		v := *ref
		switch {
		case *draft != "" && v != "":
			return usagef(cmd, "give the draft with --draft or --ref draft/..., not both")
		case *draft != "":
			v = "draft/" + *draft
			if *rev > 0 {
				v += "@r" + strconv.Itoa(*rev)
			}
		case v == "":
			v = "main"
		case !lineVersionRE.MatchString(v):
			return usagef(cmd, "--ref is main, main@N, draft/d_... or draft/d_...@rN")
		}
		anchor = client.ThreadAnchor{Kind: "line", Path: *path, Version: v, Lines: lr}
	case *draft != "":
		if *path != "" || *version != "" {
			return usagef(cmd, "a draft thread takes --draft and --rev only (add --path and --lines for lines in the draft)")
		}
		anchor = client.ThreadAnchor{Kind: "draft", DraftID: *draft}
		if *rev > 0 {
			anchor.Rev = rev
		}
	case *version != "":
		if !mainVersionRE.MatchString(*version) {
			return usagef(cmd, "--version is main@N, like main@1840")
		}
		if *path == "" {
			return usagef(cmd, "--version needs --path: the part of the version the thread is about, like /hum/ or /hum/internal/core/")
		}
		anchor = client.ThreadAnchor{Kind: "version", Version: *version, Prefix: *path}
	case *path != "":
		anchor = client.ThreadAnchor{Kind: "path", Path: *path}
	default:
		return usagef(cmd, "no anchor: pass --draft D, --path P --lines A-B, --version main@N --path P, or --path P")
	}
	body, err := a.readBody(cmd, *msg, *from, maxCommentChars)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	d, err := c.CreateThread(ctx, client.CreateThreadRequest{Anchor: anchor, Body: body}, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(d.Raw)
	}
	fmt.Fprintf(a.stdout, "started %s on %s\n", d.Thread.ThreadID, anchorText(d.Thread))
	fmt.Fprintf(a.stdout, "next: hum thread show %s -H\n", d.Thread.ThreadID)
	return nil
}

// thread reply: POST /threads/{id}/comments.
func (a *app) threadReply(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	msg, from := bodyFlags(fs, "comment")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, err := idArg(cmd, pos, "th_", "thread")
	if err != nil {
		return err
	}
	body, err := a.readBody(cmd, *msg, *from, maxCommentChars)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	cm, err := c.AddComment(ctx, id, body, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(cm.Raw)
	}
	fmt.Fprintf(a.stdout, "added %s to %s\n", cm.CommentID, id)
	fmt.Fprintf(a.stdout, "next: hum thread show %s -H\n", id)
	return nil
}

// thread resolve / reopen: POST /threads/{id}/resolve or /reopen. Doing it
// twice succeeds and changes nothing (D51).
func (a *app) threadResolve(ctx context.Context, cmd string, args []string) error {
	return a.threadSetState(ctx, cmd, args, true)
}

func (a *app) threadReopen(ctx context.Context, cmd string, args []string) error {
	return a.threadSetState(ctx, cmd, args, false)
}

func (a *app) threadSetState(ctx context.Context, cmd string, args []string, resolve bool) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, err := idArg(cmd, pos, "th_", "thread")
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	var t *client.Thread
	if resolve {
		t, err = c.ResolveThread(ctx, id, g.idemKey)
	} else {
		t, err = c.ReopenThread(ctx, id, g.idemKey)
	}
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(t.Raw)
	}
	fmt.Fprintf(a.stdout, "%s is %s\n", t.ThreadID, t.State)
	if t.State == "resolved" {
		fmt.Fprintf(a.stdout, "undo: hum thread reopen %s\n", t.ThreadID)
	} else {
		fmt.Fprintf(a.stdout, "undo: hum thread resolve %s\n", t.ThreadID)
	}
	return nil
}

// comment edit: PATCH /comments/{id} (the author only).
func (a *app) commentEdit(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	msg, from := bodyFlags(fs, "new comment")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, err := idArg(cmd, pos, "cm_", "comment")
	if err != nil {
		return err
	}
	body, err := a.readBody(cmd, *msg, *from, maxCommentChars)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	cm, err := c.EditComment(ctx, id, body, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(cm.Raw)
	}
	fmt.Fprintf(a.stdout, "edited %s\n", cm.CommentID)
	fmt.Fprintf(a.stdout, "next: hum thread show %s -H\n", cm.ThreadID)
	return nil
}

// comment rm: DELETE /comments/{id} (the author or admin); the comment
// stays as a tombstone.
func (a *app) commentRm(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, err := idArg(cmd, pos, "cm_", "comment")
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	cm, err := c.DeleteComment(ctx, id, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(cm.Raw)
	}
	fmt.Fprintf(a.stdout, "deleted %s (a tombstone stays in %s)\n", cm.CommentID, cm.ThreadID)
	return nil
}

// note add: POST /notes on main (pinned to the head) or main@N.
func (a *app) noteAdd(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	msg, from := bodyFlags(fs, "note")
	version := fs.String("version", "main", "version of main the note is on: main (the head) or main@N")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum note add takes one path or prefix, like hum note add /hum/internal/core/ -m \"...\"")
	}
	prefix, err := absPath(cmd, pos[0])
	if err != nil {
		return err
	}
	if *version != "main" && !mainVersionRE.MatchString(*version) {
		return usagef(cmd, "--version is main or main@N")
	}
	body, err := a.readBody(cmd, *msg, *from, maxNoteChars)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	n, err := c.CreateNote(ctx, client.CreateNoteRequest{Version: *version, Prefix: prefix, Body: body}, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(n.Raw)
	}
	fmt.Fprintf(a.stdout, "added %s on %s %s\n", n.NoteID, n.Version, n.Prefix)
	fmt.Fprintf(a.stdout, "next: hum note list %s --to %s -H\n", n.Prefix, n.Version)
	return nil
}

// note rm: DELETE /notes/{id} (the author or admin). Notes are not edited;
// delete and add again.
func (a *app) noteRm(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, err := idArg(cmd, pos, "vn_", "note")
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if err := c.DeleteNote(ctx, id, g.idemKey); err != nil {
		return err
	}
	if g.human {
		fmt.Fprintf(a.stdout, "deleted %s\n", id)
		return nil
	}
	return a.emit([]byte(fmt.Sprintf(`{"note_id":%q,"deleted":true}`, id)))
}
