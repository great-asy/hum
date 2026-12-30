package main

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/airingursb/hum/internal/client"
)

// Discussion threads, comments and version notes (v0.3, D51): hum thread
// list and show (GET /threads, /threads/{id}) and hum note list (GET
// /notes). The writes are in discussion_write.go.

var (
	mainVersionRE = regexp.MustCompile(`^main@[0-9]+$`)
	// lineVersionRE is where a line anchor can be placed (?at=): main,
	// main@N, draft/d_... or draft/d_...@rN.
	lineVersionRE = regexp.MustCompile(`^(main(@[0-9]+)?|draft/d_[0-9A-Za-z]+(@r[0-9]+)?)$`)
	anchorKinds   = map[string]bool{"draft": true, "line": true, "version": true, "path": true}
)

// idArg checks that pos is one id with the given prefix (th_, cm_, vn_),
// so a comment id passed as a thread fails here, not as a 404.
func idArg(cmd string, pos []string, prefix, what string) (string, error) {
	if len(pos) != 1 {
		return "", usagef(cmd, "hum %s takes one %s id (%s...)", cmd, what, prefix)
	}
	if !strings.HasPrefix(pos[0], prefix) {
		return "", usagef(cmd, "%q is not a %s id; %s ids start with %s", pos[0], what, what, prefix)
	}
	return pos[0], nil
}

// thread list: GET /threads, newest thread first.
func (a *app) threadList(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draft := fs.String("draft", "", "only threads on this draft, its revisions or lines in them")
	path := fs.String("path", "", "only threads whose anchor path or prefix is this or under it")
	version := fs.String("version", "", "only threads on main@N: version anchors on N and line anchors pinned at N")
	var kinds stringList
	fs.Var(&kinds, "kind", "anchor kinds, comma separated: draft, line, version, path")
	state := fs.String("state", "", "open or resolved; default both")
	author := fs.String("author", "", "only threads started by this principal, like user:alice")
	session := fs.String("session", "", "only threads started by this agent session")
	updatedAfter := fs.String("updated-after", "", "only threads with a comment or state change after this RFC 3339 time")
	at := fs.String("at", "", "version to place line anchors at (main, main@N, draft/d_...[@rN])")
	limit := fs.Int("limit", 0, "threads per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor")
	jsonl := fs.Bool("jsonl", false, "one thread per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum thread list takes no arguments; filter with --draft, --path, --version, --kind, --state, --author or --session")
	}
	if *path != "" {
		if _, err := absPath(cmd, *path); err != nil {
			return err
		}
	}
	if *version != "" && !mainVersionRE.MatchString(*version) {
		return usagef(cmd, "--version is main@N, like main@1840")
	}
	for _, k := range kinds {
		if !anchorKinds[k] {
			return usagef(cmd, "--kind %q is not one of draft, line, version, path", k)
		}
	}
	if *state != "" && *state != "open" && *state != "resolved" {
		return usagef(cmd, "--state is open or resolved")
	}
	if *updatedAfter != "" {
		if _, err := time.Parse(time.RFC3339, *updatedAfter); err != nil {
			return usagef(cmd, "--updated-after is an RFC 3339 time, like 2026-12-30T08:00:00Z")
		}
	}
	if *at != "" && !lineVersionRE.MatchString(*at) {
		return usagef(cmd, "--at is main, main@N, draft/d_... or draft/d_...@rN")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	q := client.ListThreadsQuery{DraftID: *draft, Path: *path, Version: *version, Kinds: kinds, State: *state,
		Author: *author, Session: *session, UpdatedAfter: *updatedAfter, At: *at, Cursor: *cursor, Limit: *limit}
	if *jsonl {
		for {
			page, err := c.ListThreads(ctx, q)
			if err != nil {
				return err
			}
			if err := a.printItems(page.Raw, "threads"); err != nil {
				return err
			}
			if page.NextCursor == nil || *page.NextCursor == "" || *page.NextCursor == q.Cursor {
				return nil
			}
			q.Cursor = *page.NextCursor
		}
	}
	page, err := c.ListThreads(ctx, q)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(page.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "THREAD\tSTATE\tANCHOR\tCOMMENTS\tLAST_ACTIVITY\tFIRST_COMMENT")
	for _, t := range page.Threads {
		first := "-"
		if t.FirstComment != nil {
			first = commentText(*t.FirstComment, 60)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", t.ThreadID, t.State, anchorText(t), t.CommentCount, t.LastActivityAt, first)
	}
	_ = tw.Flush()
	if page.NextCursor != nil && *page.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum thread list --cursor %s\n", *page.NextCursor)
	}
	if len(page.Threads) > 0 {
		fmt.Fprintf(a.stdout, "next: hum thread show %s -H\n", page.Threads[0].ThreadID)
	}
	return nil
}

// thread show: GET /threads/{id}, with its comments oldest first.
func (a *app) threadShow(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	at := fs.String("at", "", "version to place a line anchor at (main, main@N, draft/d_...[@rN])")
	limit := fs.Int("limit", 0, "comments per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor (later comments)")
	jsonl := fs.Bool("jsonl", false, "one comment per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, err := idArg(cmd, pos, "th_", "thread")
	if err != nil {
		return err
	}
	if *at != "" && !lineVersionRE.MatchString(*at) {
		return usagef(cmd, "--at is main, main@N, draft/d_... or draft/d_...@rN")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if *jsonl {
		cur := *cursor
		for {
			page, err := c.GetThread(ctx, id, *at, cur, *limit)
			if err != nil {
				return err
			}
			if err := a.printItems(page.Raw, "comments"); err != nil {
				return err
			}
			if page.NextCursor == nil || *page.NextCursor == "" || *page.NextCursor == cur {
				return nil
			}
			cur = *page.NextCursor
		}
	}
	d, err := c.GetThread(ctx, id, *at, *cursor, *limit)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(d.Raw)
	}
	t := d.Thread
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "thread:\t%s\n", t.ThreadID)
	fmt.Fprintf(tw, "state:\t%s\n", t.State)
	fmt.Fprintf(tw, "anchor:\t%s\n", anchorText(t))
	if p := t.Position; p != nil {
		where := p.State
		if p.Lines != nil {
			where += fmt.Sprintf(", lines %d-%d", p.Lines.From, p.Lines.To)
		}
		if p.Reason != nil {
			where += " (" + *p.Reason + ")"
		}
		fmt.Fprintf(tw, "position:\t%s at %s\n", where, p.At)
	}
	fmt.Fprintf(tw, "paths:\t%s\n", listOrNone(t.Paths))
	fmt.Fprintf(tw, "started:\t%s by %s\n", t.CreatedAt, discActor(t.CreatedBy))
	if t.ResolvedAt != nil {
		by := "-"
		if t.ResolvedBy != nil {
			by = discActor(*t.ResolvedBy)
		}
		fmt.Fprintf(tw, "resolved:\t%s by %s\n", *t.ResolvedAt, by)
	}
	fmt.Fprintf(tw, "comments:\t%d\n", t.CommentCount)
	_ = tw.Flush()
	for _, cm := range d.Comments {
		head := fmt.Sprintf("\n%s  %s  %s", cm.CommentID, discActor(cm.Author), cm.CreatedAt)
		if cm.PostedOn != nil {
			head += "  on " + *cm.PostedOn
		}
		if cm.EditedAt != nil {
			head += "  (edited " + *cm.EditedAt + ")"
		}
		fmt.Fprintln(a.stdout, head)
		if cm.Deleted {
			fmt.Fprintln(a.stdout, "  (deleted)")
			continue
		}
		for _, l := range strings.Split(strings.TrimRight(cm.Body, "\n"), "\n") {
			fmt.Fprintln(a.stdout, "  "+l)
		}
	}
	if d.NextCursor != nil && *d.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum thread show %s --cursor %s -H\n", t.ThreadID, *d.NextCursor)
	}
	fmt.Fprintf(a.stdout, "reply: hum thread reply %s -m \"...\"\n", t.ThreadID)
	if t.State == "open" {
		fmt.Fprintf(a.stdout, "resolve: hum thread resolve %s\n", t.ThreadID)
	} else {
		fmt.Fprintf(a.stdout, "reopen: hum thread reopen %s\n", t.ThreadID)
	}
	return nil
}

// note list: GET /notes, newest version first.
func (a *app) noteList(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	path := fs.String("path", "", "only notes whose prefix contains this path or lies under it")
	from := fs.String("from", "", "only notes on main@N or later (N or main@N)")
	to := fs.String("to", "", "only notes on main@N or earlier (N or main@N); before branching from main@N, pass it here")
	author := fs.String("author", "", "only notes by this principal, like user:alice")
	limit := fs.Int("limit", 0, "notes per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor")
	jsonl := fs.Bool("jsonl", false, "one note per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) == 1 && *path == "" {
		*path = pos[0] // hum note list /hum/internal/core/
	} else if len(pos) != 0 {
		return usagef(cmd, "hum note list takes at most one path (or --path)")
	}
	if *path != "" {
		if _, err := absPath(cmd, *path); err != nil {
			return err
		}
	}
	fromSeq, err := seqFlag(cmd, "--from", *from)
	if err != nil {
		return err
	}
	toSeq, err := seqFlag(cmd, "--to", *to)
	if err != nil {
		return err
	}
	if fromSeq != nil && toSeq != nil && *fromSeq > *toSeq {
		return usagef(cmd, "--from main@%d is after --to main@%d", *fromSeq, *toSeq)
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	q := client.ListNotesQuery{Path: *path, FromSeq: fromSeq, ToSeq: toSeq, Author: *author, Cursor: *cursor, Limit: *limit}
	if *jsonl {
		for {
			page, err := c.ListNotes(ctx, q)
			if err != nil {
				return err
			}
			if err := a.printItems(page.Raw, "notes"); err != nil {
				return err
			}
			if page.NextCursor == nil || *page.NextCursor == "" || *page.NextCursor == q.Cursor {
				return nil
			}
			q.Cursor = *page.NextCursor
		}
	}
	page, err := c.ListNotes(ctx, q)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(page.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NOTE\tVERSION\tPREFIX\tAUTHOR\tCREATED\tNOTE_TEXT")
	for _, n := range page.Notes {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", n.NoteID, n.Version, n.Prefix, discActor(n.Author), n.CreatedAt, clip(n.Body, 60))
	}
	_ = tw.Flush()
	if page.NextCursor != nil && *page.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum note list --cursor %s\n", *page.NextCursor)
	}
	return nil
}

// seqFlag reads a version flag given as N or main@N; "" is unbounded.
func seqFlag(cmd, name, v string) (*int64, error) {
	if v == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(v, "main@"), 10, 64)
	if err != nil || n < 0 {
		return nil, usagef(cmd, "%s is a version of main, like main@1840 or 1840", name)
	}
	return &n, nil
}

// anchorText is a thread's anchor for -H.
func anchorText(t client.Thread) string {
	a := t.Anchor
	switch a.Kind {
	case "draft":
		if a.Rev != nil {
			return fmt.Sprintf("draft %s@r%d", a.DraftID, *a.Rev)
		}
		return "draft " + a.DraftID
	case "line":
		if a.Lines != nil {
			return fmt.Sprintf("%s:%d-%d @%s", a.Path, a.Lines.From, a.Lines.To, a.Version)
		}
		return a.Path + " @" + a.Version
	case "version":
		return a.Version + " " + a.Prefix
	case "path":
		return a.Path
	}
	return a.Kind
}

// discActor is a thread, comment or note author for -H: the principal, and
// the session when a session key wrote it.
func discActor(x client.DiscussionActor) string {
	if x.Principal == "" {
		return "-"
	}
	if x.Session != nil && *x.Session != "" {
		return x.Principal + " (" + *x.Session + ")"
	}
	return x.Principal
}

// commentText is a comment's first line for a table, cut to n characters.
func commentText(c client.Comment, n int) string {
	if c.Deleted {
		return "(deleted)"
	}
	return clip(c.Body, n)
}

// clip is the first line of s, at most n characters, "…" when cut.
func clip(s string, n int) string {
	s = strings.TrimSpace(firstLine(s))
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	if s == "" {
		return "-"
	}
	return s
}

func listOrNone(l []string) string {
	if len(l) == 0 {
		return "-"
	}
	return strings.Join(l, " ")
}
