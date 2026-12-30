package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/store"
)

// The green-advance loop (D44, #278 review blocker 1).

// ---------- configuration ----------

func TestLoadConfigGreen(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o"}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Green || c.GreenEvery != time.Minute {
		t.Fatalf("defaults: green %t every %v", c.Green, c.GreenEvery)
	}
	c, err = LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o", "HUM_GREEN": "off", "HUM_GREEN_INTERVAL": "15s"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Green || c.GreenEvery != 15*time.Second {
		t.Fatalf("off: green %t every %v", c.Green, c.GreenEvery)
	}
	for _, tc := range []struct{ name, value string }{
		{"HUM_GREEN", "yes"}, {"HUM_GREEN", "ON"}, {"HUM_GREEN", "true"},
		{"HUM_GREEN_INTERVAL", "soon"}, {"HUM_GREEN_INTERVAL", "0"}, {"HUM_GREEN_INTERVAL", "-1m"}, {"HUM_GREEN_INTERVAL", "1d"},
	} {
		_, err := LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o", tc.name: tc.value}))
		if err == nil || !strings.Contains(err.Error(), tc.name) {
			t.Errorf("%s=%q: want an error naming it, got %v", tc.name, tc.value, err)
		}
	}
}

func TestAddGreen(t *testing.T) {
	f := &features{}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	f.addGreen(Config{Green: false}, nil, &fakeGreen{}, log)
	if f.green != nil || len(f.notify) != 0 || !strings.Contains(f.String(), "green=false") {
		t.Fatalf("off built a loop: %s", f.String())
	}
	if !strings.Contains(logs.String(), "HUM_GREEN=off") {
		t.Fatalf("off not logged: %s", logs.String())
	}
	f.addGreen(Config{Green: true, GreenEvery: 7 * time.Second}, nil, &fakeGreen{}, log)
	if f.green == nil || !strings.Contains(f.String(), "green=true") {
		t.Fatalf("on built no loop: %s", f.String())
	}
	// The event listener wakes it.
	if len(f.notify) != 1 || f.notify[0] != core.Notifier(f.green) {
		t.Fatalf("notify %v", f.notify)
	}
	l := f.green
	if !strings.HasPrefix(l.holder, "humd:") || l.tick != 7*time.Second || l.ttl != core.RetentionLeaseTTL || l.minGap != greenMinGap {
		t.Fatalf("loop defaults: %+v", l)
	}
}

// ---------- loop control flow, with fakes ----------

// greenLeases is the green-advance leases row shared by fake instances.
type greenLeases struct {
	mu       sync.Mutex
	holder   string
	releases []string
	fail     error
}

func (f *greenLeases) Acquire(_ context.Context, name, holder string, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name != pgcore.GreenLeaseName {
		return false, fmt.Errorf("lease %q", name)
	}
	if f.fail != nil {
		return false, f.fail
	}
	if f.holder == "" || f.holder == holder {
		f.holder = holder
		return true, nil
	}
	return false, nil
}

func (f *greenLeases) Release(_ context.Context, name, holder string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, name+":"+holder)
	if f.holder == holder {
		f.holder = ""
	}
	return nil
}

// fakeGreen scripts AdvanceGreen and counts the calls.
type fakeGreen struct {
	mu      sync.Mutex
	runs    []core.GreenRun
	reports []core.GreenReport
	err     error
	called  chan struct{}
}

func (f *fakeGreen) AdvanceGreen(_ context.Context, run core.GreenRun) (core.GreenReport, error) {
	f.mu.Lock()
	f.runs = append(f.runs, run)
	var r core.GreenReport
	if len(f.reports) > 0 {
		r, f.reports = f.reports[0], f.reports[1:]
	}
	err, ch := f.err, f.called
	f.mu.Unlock()
	if ch != nil {
		ch <- struct{}{}
	}
	return r, err
}

func (f *fakeGreen) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runs)
}

func testGreenLoop(jobs core.GreenJobs, leases retentionLeases, log *slog.Logger) *greenLoop {
	l := newGreenLoop(jobs, leases, time.Hour, log)
	l.holder = "humd:a"
	l.minGap = 0
	return l
}

func TestGreenRound(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	jobs := &fakeGreen{reports: []core.GreenReport{{Repos: []core.GreenRepoReport{
		{Repo: "bad", ConfigInvalid: true, ConfigError: "INVALID_ARGUMENT: /bad/.hum/review.yaml line 1: bad_yaml"},
		{Repo: "kb", From: 3, To: 7, Moved: true, Checks: 1},
		{Repo: "wait", From: 2, To: 2, Checks: 2, Blocking: []string{"ci:unit"}},
	}}}}
	leases := &greenLeases{}
	l := testGreenLoop(jobs, leases, log)
	l.round(context.Background())
	if jobs.calls() != 1 || jobs.runs[0].Holder != "humd:a" || jobs.runs[0].LeaseTTL != core.RetentionLeaseTTL || jobs.runs[0].Now.IsZero() {
		t.Fatalf("runs %+v", jobs.runs)
	}
	s := logs.String()
	for _, want := range []string{
		`level=WARN msg="green: .hum/review.yaml at the main head does not parse; the repo's green line holds still" repo=bad`,
		`level=INFO msg="green: main-green moved" repo=kb from=3 to=7`,
		`level=DEBUG msg="green: waiting for checks" repo=wait`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("log lacks %q:\n%s", want, s)
		}
	}
	// Another instance holds the lease: no call.
	other := testGreenLoop(jobs, leases, quietLog())
	other.holder = "humd:b"
	other.round(context.Background())
	if jobs.calls() != 1 {
		t.Fatalf("instance without the lease ran AdvanceGreen")
	}
}

func TestGreenRoundErrors(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	jobs := &fakeGreen{err: core.ErrGreenLeaseLost}
	l := testGreenLoop(jobs, &greenLeases{}, log)
	l.round(context.Background())
	if !strings.Contains(logs.String(), "green: lease lost") {
		t.Fatalf("lease lost not logged: %s", logs.String())
	}
	logs.Reset()
	jobs.err = errors.New("boom")
	l.mask = func(err error) string { return "masked:" + err.Error() }
	l.round(context.Background())
	if s := logs.String(); !strings.Contains(s, "level=WARN") || !strings.Contains(s, "masked:boom") {
		t.Fatalf("error not logged through the mask: %s", s)
	}
	logs.Reset()
	// Acquire failing: logged, no call.
	n := jobs.calls()
	l = testGreenLoop(jobs, &greenLeases{fail: errors.New("db down")}, log)
	l.round(context.Background())
	if jobs.calls() != n || !strings.Contains(logs.String(), "green: acquire lease failed") {
		t.Fatalf("calls %d -> %d, log %s", n, jobs.calls(), logs.String())
	}
}

// A round at start, then one per Notify (an event was committed) long
// before the tick; wake-ups that arrive during a round are coalesced.
// The lease is released on exit.
func TestGreenRunWakesOnNotify(t *testing.T) {
	jobs := &fakeGreen{called: make(chan struct{}, 16)}
	leases := &greenLeases{}
	l := testGreenLoop(jobs, leases, quietLog())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	wait := func(what string) {
		t.Helper()
		select {
		case <-jobs.called:
		case <-time.After(10 * time.Second):
			t.Fatalf("no round %s", what)
		}
	}
	wait("at start")
	l.Notify(1)
	wait("after Notify")
	// Three events at once: at most one more round each time the channel
	// is drained, never one per event.
	l.Notify(2)
	l.Notify(3)
	l.Notify(4)
	wait("after a burst")
	time.Sleep(100 * time.Millisecond)
	if n := jobs.calls(); n > 4 {
		t.Fatalf("%d rounds for a burst of 3 events", n)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
	if len(leases.releases) != 1 || leases.releases[0] != pgcore.GreenLeaseName+":humd:a" || leases.holder != "" {
		t.Fatalf("releases %v holder %q", leases.releases, leases.holder)
	}
}

// Wake-ups are at least minGap apart.
func TestGreenRunMinGap(t *testing.T) {
	jobs := &fakeGreen{called: make(chan struct{}, 16)}
	l := testGreenLoop(jobs, &greenLeases{}, quietLog())
	l.minGap = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = l.Run(ctx) }()
	<-jobs.called
	start := time.Now()
	l.Notify(1)
	select {
	case <-jobs.called:
	case <-time.After(10 * time.Second):
		t.Fatal("no second round")
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("second round after %v, want >= minGap", d)
	}
}

// ---------- on PostgreSQL ----------

// humd's loop on a real service: a merge and CI evidence move main-green,
// woken by Notify; the loop holds green-advance while running and releases
// it on exit; a second instance does nothing while the first holds it.
func TestGreenLoopEndToEnd(t *testing.T) {
	e := newRetEnvPG(t)
	e.upsert("/kb/.hum/review.yaml", "green_checks: [ci:unit]\n")
	e.upsert("/kb/a.md", "a1\n")
	head := e.count(`SELECT head_seq FROM refs WHERE name = 'main'`)
	ci := e.ciKey()

	l := newGreenLoop(e.svc, store.NewLeases(e.pool), time.Hour, quietLog())
	l.minGap = 0
	other := newGreenLoop(e.svc, store.NewLeases(e.pool), 20*time.Millisecond, quietLog())
	stop := startGreen(l)
	waitFor(t, "lease taken", func() bool { return e.greenHolder() == l.holder })
	stopOther := startGreen(other)

	if _, err := e.svc.AttestVersion(e.ctx, ci, core.AttestVersionRequest{Version: fmt.Sprintf("main@%d", head), Check: "ci:unit",
		Status: core.AttestPass, Watch: []string{"/kb/"}}); err != nil {
		t.Fatal(err)
	}
	l.Notify(1) // what the hum_events listener does for attestation.added
	waitFor(t, "main-green moved", func() bool { return e.greenSeq() == head })
	var movedBy string
	if err := e.pool.QueryRow(e.ctx, `SELECT moved_by FROM pointers WHERE name = 'main-green'`).Scan(&movedBy); err != nil || movedBy != "app:humd" {
		t.Fatalf("moved_by %q %v", movedBy, err)
	}
	if h := e.greenHolder(); h != l.holder {
		t.Fatalf("lease holder %q, want %q", h, l.holder)
	}
	if err := stopOther(); !errors.Is(err, context.Canceled) {
		t.Fatalf("other Run returned %v", err)
	}
	if h := e.greenHolder(); h != l.holder {
		t.Fatalf("the other instance's exit released %q's lease: %q", l.holder, h)
	}
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
	if h := e.greenHolder(); h != "" {
		t.Fatalf("lease still held by %q after exit", h)
	}
}

func startGreen(l *greenLoop) (stop func() error) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(20 * time.Second):
			return errors.New("Run did not stop")
		}
	}
}

// ciKey is a service key on /kb/ with attest. The bootstrap key holds no
// attest and cannot issue it, so the op is added in the table.
func (e *retEnv) ciKey() core.Caller {
	e.t.Helper()
	k, err := e.svc.IssueKey(e.ctx, e.admin, core.IssueKeyRequest{Kind: core.KeyService, Principal: "app:ci", Paths: []string{"/kb/"},
		Ops: []core.Op{core.OpRead}})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE access_keys SET ops = array_append(ops, 'attest') WHERE key_id = $1`, k.Info.KeyID); err != nil {
		e.t.Fatal(err)
	}
	c, err := e.svc.Authenticate(e.ctx, k.Secret)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *retEnv) greenHolder() string {
	e.t.Helper()
	var h string
	err := e.pool.QueryRow(e.ctx, `SELECT holder FROM leases WHERE name = $1`, pgcore.GreenLeaseName).Scan(&h)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

func (e *retEnv) greenSeq() int64 {
	e.t.Helper()
	var s int64
	err := e.pool.QueryRow(e.ctx, `SELECT seq FROM pointers WHERE name = 'main-green'`).Scan(&s)
	if errors.Is(err, pgx.ErrNoRows) {
		return -1
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}
