package store_test

import (
	"slices"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// Thread and note events (D51) are all or nothing by level and agent
// condition too: a thread whose paths are partly confidential is not sent,
// trimmed, to an internal key (as D38 would do for other types), and a
// thread or note on a directory needs the directory itself readable
// (CanRead), not something below it (CanReadDir). The subject is in data
// (ThreadEventData.paths, NoteCreatedData.prefix): without it nothing is
// sent, and outbox.paths must be readable too.
func TestEventsFilterDiscussionAllOrNothing(t *testing.T) {
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	th := func(typ core.EventType, paths string, outbox ...string) int64 {
		t.Helper()
		return appendEv(t, es, typ, `{"thread_id":"th_1","anchor":{"kind":"path","path":"/kb/a.md"},"paths":`+paths+
			`,"comment_id":"cm_1","excerpt":""}`, outbox...)
	}
	note := func(prefix string) int64 {
		t.Helper()
		return appendEv(t, es, core.EventNoteCreated, `{"note_id":"vn_1","version":"main@3","prefix":"`+prefix+`","excerpt":""}`, prefix)
	}
	plain := th(core.EventThreadCreated, `["/kb/a.md"]`, "/kb/a.md")
	mixed := th(core.EventCommentAdded, `["/kb/a.md","/kb/conf/c.md"]`, "/kb/a.md", "/kb/conf/c.md")
	secret := th(core.EventThreadStateChanged, `["/kb/secret/s.md"]`, "/kb/secret/s.md")
	dir := th(core.EventThreadCreated, `["/kb/"]`, "/kb/")
	agents := th(core.EventThreadCreated, `["/kb/agents/x.md"]`, "/kb/agents/x.md")
	noSubject := th(core.EventThreadCreated, `[]`, "/kb/a.md")
	hiddenRow := th(core.EventThreadCreated, `["/kb/a.md"]`, "/kb/a.md", "/kb/secret/s.md")
	noteKB := note("/kb/")
	noteConf := note("/kb/conf/")
	noteSecret := note("/kb/secret/")

	session := keyAt([]string{"/"}, lvRestricted)
	session.Kind, session.AgentSession = core.KeySession, "s_1"
	for _, tc := range []struct {
		name string
		key  core.Caller
		want []int64
	}{
		{"internal on /", keyAt([]string{"/"}, lvInternal), []int64{plain, dir, agents, noteKB}},
		{"confidential on /", keyAt([]string{"/"}, lvConfidential), []int64{plain, mixed, dir, agents, noteKB, noteConf}},
		{"restricted on /", keyAt([]string{"/"}, lvRestricted),
			[]int64{plain, mixed, secret, dir, agents, hiddenRow, noteKB, noteConf, noteSecret}},
		// An agent may not read /kb/agents/.
		{"session on /", session, []int64{plain, mixed, secret, dir, hiddenRow, noteKB, noteConf, noteSecret}},
		// Reads /kb/conf/ but not /kb/ itself: neither the thread on /kb/
		// nor the note on it, though something below is readable.
		{"restricted on /kb/conf/", keyAt([]string{"/kb/conf/"}, lvRestricted), []int64{noteConf}},
		{"restricted on one file", keyAt([]string{"/kb/a.md"}, lvRestricted), []int64{plain}},
	} {
		got := seen(t, a, tc.key)
		ids := keys(got)
		slices.Sort(ids)
		if !slices.Equal(ids, tc.want) {
			t.Errorf("%s: sees %v, want %v", tc.name, ids, tc.want)
			continue
		}
		for _, id := range ids {
			if string(got[id].Data) != storedPayload(t, es, id) {
				t.Errorf("%s: event %d trimmed to %s", tc.name, id, got[id].Data)
			}
		}
		if slices.Contains(ids, noSubject) {
			t.Errorf("%s: a thread event without data.paths is shown", tc.name)
		}
	}
}
