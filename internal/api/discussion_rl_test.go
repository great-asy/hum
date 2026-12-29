package api

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Rate limits and write pauses on the discussion routes (D51, 9.8).

// discRLHarness is a harness on fakeDiscussionCore with rate limiting on.
func discRLHarness(t *testing.T, cfg *RateLimitConfig) (*harness, *fakeDiscussionCore) {
	h := newHarness(t)
	dc := &fakeDiscussionCore{fakeCore: h.core}
	clock := func() time.Time { h.nowMu.Lock(); defer h.nowMu.Unlock(); return h.now }
	h.srv = New(Config{Core: dc, Idem: h.idem, Version: "0.1.0-test", Now: clock, Logger: quiet, RateLimit: cfg})
	return h, dc
}

func remaining(t *testing.T, r resp, want string) {
	t.Helper()
	if r.status != 200 || r.header.Get("RateLimit-Remaining") != want {
		t.Fatalf("status %d, RateLimit-Remaining %q, want 200 and %s: %s", r.status, r.header.Get("RateLimit-Remaining"), want, r.body)
	}
}

// TestListThreadsChargesPositions: GET /threads costs one read_files per
// line thread whose position it computed (D51), and at least one.
func TestListThreadsChargesPositions(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Session.ReadFilesPerMin = 6
	h, dc := discRLHarness(t, cfg)
	line := func(id string) core.Thread {
		return core.Thread{ID: id, Anchor: core.ThreadAnchor{Kind: core.AnchorLine, Path: "/hum/a.md", Version: "main@1"},
			Position: &core.LinePosition{State: core.PositionCurrent, At: "main@1", Lines: core.LineRange{From: 1, To: 1}}}
	}
	pathThread := core.Thread{ID: "th_9", Anchor: core.ThreadAnchor{Kind: core.AnchorPath, Path: "/hum/"}}

	// Three line threads and a path thread: three.
	dc.threads = []core.Thread{line("th_1"), line("th_2"), line("th_3"), pathThread}
	remaining(t, h.do("GET", "/api/v1/threads", secretS1, "", nil), "3")
	// No line thread: the one read_files of any read.
	dc.threads = []core.Thread{pathThread}
	remaining(t, h.do("GET", "/api/v1/threads", secretS1, "", nil), "2")
	// One line thread: one, not two.
	dc.threads = []core.Thread{line("th_1"), pathThread}
	remaining(t, h.do("GET", "/api/v1/threads", secretS1, "", nil), "1")
	// Two line threads with one token left: the one taken on admission
	// fits, the second does not; 429 like any read that does not fit.
	dc.threads = []core.Thread{line("th_1"), line("th_2")}
	checkLimited(t, h.do("GET", "/api/v1/threads", secretS1, "", nil), ClassReadFiles, SubjectSession, 6, time.Minute)
	if n := h.core.count("ListThreads"); n != 4 {
		t.Fatalf("ListThreads ran %d times", n)
	}
	// Without rate limiting nothing is charged or sent.
	h2, dc2 := discRLHarness(t, nil)
	dc2.threads = []core.Thread{line("th_1"), line("th_2")}
	if r := h2.do("GET", "/api/v1/threads", secretS1, "", nil); r.status != 200 || r.header.Get("RateLimit-Limit") != "" {
		t.Fatalf("rate limiting off: %d %v", r.status, r.header)
	}
}

// TestDiscussionWritesPaused: while a session's writes are paused (9.8)
// every discussion write answers 429 SESSION_PAUSED before core runs,
// although the op they need is read; reading threads goes on, and other
// sessions are not touched.
func TestDiscussionWritesPaused(t *testing.T) {
	pauser := NewMemPauser()
	cfg := DefaultRateLimit()
	cfg.Pauser = pauser
	h, _ := discRLHarness(t, cfg)
	s1 := callers[secretS1]
	if err := pauser.PauseWrites(context.Background(), Pause{Subject: PauseSubject(s1), KeyID: s1.KeyID, Principal: s1.Principal,
		AgentSession: s1.AgentSession, Reason: "rate_limited", Class: ClassWrite, Count: 10, PausedAt: t0}); err != nil {
		t.Fatal(err)
	}
	writes := []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/v1/threads", map[string]any{"anchor": map[string]any{"kind": "path", "path": "/hum/a.md"}, "body": "x"}},
		{"POST", "/api/v1/threads/th_1/comments", map[string]any{"body": "x"}},
		{"POST", "/api/v1/threads/th_1/resolve", nil},
		{"POST", "/api/v1/threads/th_1/reopen", nil},
		{"PATCH", "/api/v1/comments/cm_1", map[string]any{"body": "x"}},
		{"DELETE", "/api/v1/comments/cm_1", nil},
		{"POST", "/api/v1/notes", map[string]any{"version": "main", "prefix": "/hum/", "body": "x"}},
		{"DELETE", "/api/v1/notes/vn_1", nil},
	}
	for i, w := range writes {
		for _, secret := range []string{secretS1, secretS1b} { // every key of the session
			e := h.do(w.method, w.path, secret, "p-"+strconv.Itoa(i), w.body).errObj(t, 429, apierr.SessionPaused)
			d, _ := e["details"].(map[string]any)
			if d["agent_session"] != "s1" || d["reason"] != "rate_limited" || d["key_id"] != s1.KeyID {
				t.Fatalf("%s %s: details %v", w.method, w.path, e["details"])
			}
		}
	}
	for _, name := range []string{"CreateThread", "AddComment", "SetThreadState:resolved", "SetThreadState:open", "EditComment", "DeleteComment", "CreateNote", "DeleteNote"} {
		noCall(t, h, name)
	}
	if r := h.do("GET", "/api/v1/threads", secretS1, "", nil); r.status != 200 {
		t.Fatalf("read while paused: %d %s", r.status, r.body)
	}
	if r := h.do("POST", "/api/v1/threads/th_1/comments", secretS2, "other", map[string]any{"body": "x"}); r.status != 201 {
		t.Fatalf("another session: %d %s", r.status, r.body)
	}
}
