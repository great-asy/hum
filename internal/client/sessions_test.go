package client_test

import (
	"context"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestSessionsClient(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	_, err := c.IssueKey(ctx, client.IssueKeyRequest{Kind: "session", Paths: []string{"/hum/"}, Ops: []string{"read"},
		ExpiresIn: 3600, AgentSession: "bad id"}, "")
	if e, ok := client.AsError(err); !ok || e.Code != apierr.InvalidArgument {
		t.Fatalf("bad agent_session: %v", err)
	}
	k, err := c.IssueKey(ctx, client.IssueKeyRequest{Kind: "session", Paths: []string{"/hum/"}, Ops: []string{"read"},
		ExpiresIn: 3600, AgentSession: "s_9f2c"}, "")
	if err != nil {
		t.Fatal(err)
	}

	list, err := c.ListSessions(ctx, client.SessionQuery{State: "active", Limit: 10, Cursor: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != "cursor=c&limit=10&state=active" {
		t.Fatalf("query %q", q)
	}
	if len(list.Sessions) != 1 || list.Sessions[0].SessionID != "s_9f2c" || list.Sessions[0].State != "active" ||
		list.Sessions[0].Drafts != nil || len(list.Sessions[0].Keys) != 1 || list.NextCursor != nil {
		t.Fatalf("list %s", list.Raw)
	}

	one, err := c.GetSession(ctx, "s_9f2c", "")
	if err != nil {
		t.Fatal(err)
	}
	if one.Keys[0].KeyID != k.Key.KeyID || one.Drafts == nil || one.Merges == nil || one.Counts.Denied != 0 {
		t.Fatalf("get %s", one.Raw)
	}
	if _, err := c.GetSession(ctx, "s_other", "user:x"); err == nil {
		t.Fatal("unknown session read")
	} else if e, ok := client.AsError(err); !ok || e.Code != apierr.NotFound {
		t.Fatalf("unknown: %v", err)
	}
	if q := srv.Requests()[len(srv.Requests())-1]; q.Path != "/sessions/s_other" || q.Query != "principal=user%3Ax" {
		t.Fatalf("request %+v", q)
	}

	tl, err := c.SessionTimeline(ctx, "s_9f2c", client.TimelineQuery{Action: "draft.merge", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if tl.SessionID != "s_9f2c" || tl.Entries == nil {
		t.Fatalf("timeline %s", tl.Raw)
	}
	if q := srv.Requests()[len(srv.Requests())-1]; q.Path != "/sessions/s_9f2c/timeline" || q.Query != "action=draft.merge&limit=5" {
		t.Fatalf("request %+v", q)
	}
}

func TestActivityClient(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()
	d1, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "one", Paths: []string{"/hum/"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	d2, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "two", Paths: []string{"/hum/"}}, "")
	if err != nil {
		t.Fatal(err)
	}

	page, err := c.ListActivity(ctx, client.ActivityQuery{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Type != "draft.created" || page.NextCursor == nil ||
		page.Items[0].Repo == nil || *page.Items[0].Repo != "hum" || page.Items[0].Title != nil {
		t.Fatalf("first page %s", page.Raw)
	}
	newest := page.Items[0].ID
	older, err := c.ListActivity(ctx, client.ActivityQuery{Limit: 1, Cursor: *page.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(older.Items) != 1 || older.Items[0].ID >= newest {
		t.Fatalf("older page %s", older.Raw)
	}
	refresh, err := c.ListActivity(ctx, client.ActivityQuery{After: newest})
	if err != nil || len(refresh.Items) != 0 {
		t.Fatalf("refresh %v %v", refresh, err)
	}

	_, err = c.ListActivity(ctx, client.ActivityQuery{Repo: "hum", Prefix: "/hum/", Types: []string{"draft.created", "changeset.merged"},
		Principal: "user:tester", Session: "s_1", ActorKinds: []string{"agent", "human"}, DraftID: d2.DraftID, After: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := "actor_kind=agent%2Chuman&after=1&draft_id=" + d2.DraftID + "&prefix=%2Fhum%2F&principal=user%3Atester&repo=hum" +
		"&session=s_1&types=draft.created%2Cchangeset.merged"
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != want {
		t.Fatalf("query\n %q\nwant\n %q", q, want)
	}
	byDraft, err := c.ListActivity(ctx, client.ActivityQuery{DraftID: d1.DraftID})
	if err != nil || len(byDraft.Items) != 1 {
		t.Fatalf("by draft %v %v", byDraft, err)
	}
	if _, err := c.ListActivity(ctx, client.ActivityQuery{Types: []string{"nope"}}); err == nil {
		t.Fatal("bad type accepted")
	}
}
