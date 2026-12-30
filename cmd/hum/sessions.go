package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/airingursb/hum/internal/client"
)

// Agent sessions and the activity feed (v0.3, D51): hum session list, show
// and timeline (GET /sessions, /sessions/{id}, /sessions/{id}/timeline) and
// hum activity (GET /activity). All read only.

// eventTypesHelp lists the EventType enum of api/openapi.yaml for --types
// (TestEventTypesHelpMatchesOpenAPI keeps it complete).
const eventTypesHelp = "changeset.merged, draft.conflict, draft.created, draft.revised, draft.state_changed, " +
	"policy.changed, reclassify.done, retention.pruned, attestation.added, ref.green_advanced, blob.purged, " +
	"session.paused, session.resumed, thread.created, comment.added, thread.state_changed, note.created, " +
	"import.completed, export.completed, approval.added"

// actorKinds is the ActorKind enum of api/openapi.yaml.
var actorKinds = map[string]bool{"human": true, "agent": true, "service": true, "import": true}

// session list: GET /sessions.
func (a *app) sessionList(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	principal := fs.String("principal", "", "only sessions of this principal, like user:alice")
	runtime := fs.String("runtime", "", "only sessions of this agent runtime, like claude-code")
	model := fs.String("model", "", "only sessions of this model")
	state := fs.String("state", "", "active or ended; default both")
	limit := fs.Int("limit", 0, "sessions per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor")
	jsonl := fs.Bool("jsonl", false, "one session per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum session list takes no arguments; filter with --principal, --runtime, --model or --state")
	}
	if *state != "" && *state != "active" && *state != "ended" {
		return usagef(cmd, "--state is active or ended")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	q := client.SessionQuery{Principal: *principal, Runtime: *runtime, Model: *model, State: *state, Limit: *limit, Cursor: *cursor}
	if *jsonl {
		for {
			page, err := c.ListSessions(ctx, q)
			if err != nil {
				return err
			}
			if err := a.printItems(page.Raw, "sessions"); err != nil {
				return err
			}
			if page.NextCursor == nil || *page.NextCursor == "" || *page.NextCursor == q.Cursor {
				return nil
			}
			q.Cursor = *page.NextCursor
		}
	}
	page, err := c.ListSessions(ctx, q)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(page.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tPRINCIPAL\tSTATE\tRUNTIME\tMODEL\tDRAFTS\tMERGES\tDENIED\tLAST_USED")
	for _, s := range page.Sessions {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\n", s.SessionID, s.Principal, s.State, deref(s.Runtime),
			deref(s.Model), s.Counts.Drafts, s.Counts.Merges, s.Counts.Denied, deref(s.LastUsedAt))
	}
	_ = tw.Flush()
	if page.NextCursor != nil && *page.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum session list --cursor %s\n", *page.NextCursor)
	}
	return nil
}

// sessionArg returns the session named on the command line or, without
// one, the calling key's own agent_session (GET /whoami), so an agent can
// run hum session show with its session key and nothing else.
func (a *app) sessionArg(ctx context.Context, c *client.Client, cmd string, pos []string) (string, error) {
	switch len(pos) {
	case 1:
		if pos[0] == "" {
			return "", usagef(cmd, "the session id is empty")
		}
		return pos[0], nil
	case 0:
		k, err := c.Whoami(ctx)
		if err != nil {
			return "", err
		}
		if k.AgentSession == nil || *k.AgentSession == "" {
			return "", usagef(cmd, "this key has no agent session; name one, like hum %s <session> (hum session list shows them)", cmd)
		}
		return *k.AgentSession, nil
	}
	return "", usagef(cmd, "hum %s takes at most one session id", cmd)
}

// session show: GET /sessions/{id}; without an id, the calling key's
// session.
func (a *app) sessionShow(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	principal := fs.String("principal", "", "whose session, for an id that keys of several principals shared before v0.3")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef(cmd, "hum session show takes at most one session id")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	id, err := a.sessionArg(ctx, c, cmd, pos)
	if err != nil {
		return err
	}
	s, err := c.GetSession(ctx, id, *principal)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(s.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "session:\t%s\n", s.SessionID)
	fmt.Fprintf(tw, "principal:\t%s\n", s.Principal)
	if s.OnBehalfOf != nil {
		fmt.Fprintf(tw, "on behalf of:\t%s\n", *s.OnBehalfOf)
	}
	fmt.Fprintf(tw, "state:\t%s\n", s.State)
	fmt.Fprintf(tw, "runtime:\t%s\n", deref(s.Runtime))
	fmt.Fprintf(tw, "model:\t%s\n", deref(s.Model))
	fmt.Fprintf(tw, "ticket:\t%s\n", deref(s.Ticket))
	fmt.Fprintf(tw, "first seen:\t%s\n", s.FirstSeenAt)
	fmt.Fprintf(tw, "last used:\t%s\n", deref(s.LastUsedAt))
	fmt.Fprintf(tw, "expires:\t%s\n", deref(s.ExpiresAt))
	n := s.Counts
	fmt.Fprintf(tw, "counts:\t%d drafts, %d revisions, %d merges, %d conflicts, %d comments, %d denied\n",
		n.Drafts, n.Revisions, n.Merges, n.Conflicts, n.Comments, n.Denied)
	fmt.Fprintf(tw, "drafts:\t%s\n", listOrDash(s.Drafts))
	fmt.Fprintf(tw, "merges:\t%s\n", listOrDash(s.Merges))
	_ = tw.Flush()
	if len(s.Keys) > 0 {
		fmt.Fprintln(a.stdout, "keys:")
		kw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
		for _, k := range s.Keys {
			fmt.Fprintf(kw, "  %s\t%s\t%s\texpires %s\trevoked %s\n", k.KeyID, strings.Join(k.Ops, ","),
				strings.Join(k.Paths, " "), deref(k.ExpiresAt), deref(k.RevokedAt))
		}
		_ = kw.Flush()
	}
	fmt.Fprintf(a.stdout, "next: hum session timeline %s -H\n", s.SessionID)
	return nil
}

func listOrDash(l []string) string {
	if len(l) == 0 {
		return "-"
	}
	return strings.Join(l, " ")
}

// session timeline: GET /sessions/{id}/timeline; without an id, the calling
// key's session.
func (a *app) sessionTimeline(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	action := fs.String("action", "", "only this action, e.g. draft.merge")
	limit := fs.Int("limit", 0, "entries per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor")
	jsonl := fs.Bool("jsonl", false, "one entry per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef(cmd, "hum session timeline takes at most one session id")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	id, err := a.sessionArg(ctx, c, cmd, pos)
	if err != nil {
		return err
	}
	q := client.TimelineQuery{Action: *action, Limit: *limit, Cursor: *cursor}
	if *jsonl {
		for {
			page, err := c.SessionTimeline(ctx, id, q)
			if err != nil {
				return err
			}
			if err := a.printEntries(page.Raw); err != nil {
				return err
			}
			if page.NextCursor == nil || *page.NextCursor == "" || *page.NextCursor == q.Cursor {
				return nil
			}
			q.Cursor = *page.NextCursor
		}
	}
	page, err := c.SessionTimeline(ctx, id, q)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(page.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAT\tKEY\tACTION\tTARGET\tRESULT")
	for _, e := range page.Entries {
		res := e.Result
		if e.ErrorCode != nil {
			res += " " + *e.ErrorCode
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", e.AuditID, e.At, deref(e.KeyID), e.Action, e.Target, res)
	}
	_ = tw.Flush()
	if page.NextCursor != nil && *page.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum session timeline %s --cursor %s\n", id, *page.NextCursor)
	}
	return nil
}

// activity: GET /activity, newest first. --after refreshes (only newer
// items); --cursor and --jsonl go to older ones.
func (a *app) activity(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	repo := fs.String("repo", "", "only this repo, like hum")
	prefix := fs.String("prefix", "", "only items about this path or prefix")
	var types, kinds stringList
	fs.Var(&types, "types", "event types, comma separated ("+eventTypesHelp+")")
	principal := fs.String("principal", "", "only items by or on behalf of this principal, like user:alice")
	session := fs.String("session", "", "only items written by this agent session")
	fs.Var(&kinds, "actor-kind", "human, agent, service or import, comma separated (agent: written with a session key)")
	draft := fs.String("draft", "", "only items about this draft")
	after := fs.Int64("after", 0, "only items with a greater id (refresh); still newest first")
	limit := fs.Int("limit", 0, "items per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor (older items)")
	jsonl := fs.Bool("jsonl", false, "one item per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum activity takes no arguments; filter with --repo, --prefix, --types, --principal, --session, --actor-kind or --draft")
	}
	if *prefix != "" {
		if _, err := absPath(cmd, *prefix); err != nil {
			return err
		}
	}
	if *repo != "" && strings.Contains(*repo, "/") {
		return usagef(cmd, "--repo is a repo name like hum, not a path (use --prefix /hum/dir/ for a path)")
	}
	for _, k := range kinds {
		if !actorKinds[k] {
			return usagef(cmd, "--actor-kind %q is not one of human, agent, service, import", k)
		}
	}
	if *after < 0 {
		return usagef(cmd, "--after must be 0 or more")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	q := client.ActivityQuery{Repo: *repo, Prefix: *prefix, Types: types, Principal: *principal, Session: *session,
		ActorKinds: kinds, DraftID: *draft, After: *after, Cursor: *cursor, Limit: *limit}
	if *jsonl {
		for {
			page, err := c.ListActivity(ctx, q)
			if err != nil {
				return err
			}
			if err := a.printItems(page.Raw, "items"); err != nil {
				return err
			}
			if page.NextCursor == nil || *page.NextCursor == "" || *page.NextCursor == q.Cursor {
				return nil
			}
			q.Cursor = *page.NextCursor
		}
	}
	page, err := c.ListActivity(ctx, q)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(page.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAT\tTYPE\tACTOR\tREPO\tTITLE")
	for _, it := range page.Items {
		title := "-"
		if it.Title != nil {
			title = firstLine(*it.Title)
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", it.ID, it.At, it.Type, actorText(it.Actor), deref(it.Repo), title)
	}
	_ = tw.Flush()
	if page.NextCursor != nil && *page.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum activity --cursor %s\n", *page.NextCursor)
	}
	if len(page.Items) > 0 && q.Cursor == "" {
		fmt.Fprintf(a.stdout, "newer: hum activity --after %d\n", page.Items[0].ID)
	}
	return nil
}

// actorText is an event actor for -H: the principal, and the session when a
// session key wrote it.
func actorText(raw json.RawMessage) string {
	var actor struct {
		Principal string  `json:"principal"`
		Session   *string `json:"session"`
	}
	if err := json.Unmarshal(raw, &actor); err != nil || actor.Principal == "" {
		return "-"
	}
	if actor.Session != nil && *actor.Session != "" {
		return actor.Principal + " (" + *actor.Session + ")"
	}
	return actor.Principal
}
