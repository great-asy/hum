package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
)

// Review fixes for #278 (L82r3): the review.yaml warning is logged once
// per file and error, and a committed event reaches the loop through the
// hum_events LISTEN.

// The same broken file is reported by every round and logged once; a
// changed file, a changed error, or the same file again after it parsed
// or was gone, is logged again.
func TestGreenConfigWarnOnce(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	bad := func(blob byte, msg string) core.GreenRepoReport {
		return core.GreenRepoReport{Repo: "kb", ConfigInvalid: true, ConfigError: msg, ConfigBlob: core.Hash{blob}}
	}
	ok := core.GreenRepoReport{Repo: "kb", Checks: 1, Blocking: []string{"ci:unit"}}
	steps := []struct {
		name  string
		repos []core.GreenRepoReport
		warn  bool
	}{
		{"first time", []core.GreenRepoReport{bad(1, "line 1: bad_yaml")}, true},
		{"same file", []core.GreenRepoReport{bad(1, "line 1: bad_yaml")}, false},
		{"same file again", []core.GreenRepoReport{bad(1, "line 1: bad_yaml")}, false},
		{"another broken file, same error", []core.GreenRepoReport{bad(2, "line 1: bad_yaml")}, true},
		{"same file, another error", []core.GreenRepoReport{bad(2, "line 2: bad_yaml")}, true},
		{"fixed", []core.GreenRepoReport{ok}, false},
		{"broken again after the fix", []core.GreenRepoReport{bad(2, "line 2: bad_yaml")}, true},
		{"file removed", nil, false},
		{"broken again after the removal", []core.GreenRepoReport{bad(2, "line 2: bad_yaml")}, true},
	}
	var reports []core.GreenReport
	for _, s := range steps {
		reports = append(reports, core.GreenReport{Repos: s.repos})
	}
	l := testGreenLoop(&fakeGreen{reports: reports}, &greenLeases{}, log)
	for _, s := range steps {
		logs.Reset()
		l.round(context.Background())
		got := strings.Contains(logs.String(), "does not parse")
		if got != s.warn {
			t.Fatalf("%s: warned %t, want %t:\n%s", s.name, got, s.warn, logs.String())
		}
	}
	// Two repos are tracked apart.
	logs.Reset()
	other := core.GreenRepoReport{Repo: "wiki", ConfigInvalid: true, ConfigError: "line 1: bad_yaml", ConfigBlob: core.Hash{9}}
	l.jobs = &fakeGreen{reports: []core.GreenReport{
		{Repos: []core.GreenRepoReport{bad(2, "line 2: bad_yaml"), other}},
		{Repos: []core.GreenRepoReport{bad(2, "line 2: bad_yaml"), other}},
	}}
	l.round(context.Background())
	if n := strings.Count(logs.String(), "does not parse"); n != 1 || !strings.Contains(logs.String(), "repo=wiki") {
		t.Fatalf("two repos, first round: %d warnings:\n%s", n, logs.String())
	}
	logs.Reset()
	l.round(context.Background())
	if strings.Contains(logs.String(), "does not parse") {
		t.Fatalf("two repos, second round warned:\n%s", logs.String())
	}
}

// countingGreen counts started and finished AdvanceGreen calls. A round
// commits its move inside AdvanceGreen, so main-green can be seen to move
// before n counts that round.
type countingGreen struct {
	core.GreenJobs
	started, n atomic.Int32
}

func (c *countingGreen) AdvanceGreen(ctx context.Context, run core.GreenRun) (core.GreenReport, error) {
	c.started.Add(1)
	r, err := c.GreenJobs.AdvanceGreen(ctx, run)
	c.n.Add(1)
	return r, err
}

// The chain humd builds (features.addGreen, then the hum_events listener
// fed with f.notify): CI evidence is committed, its pg_notify reaches the
// listener, the listener calls Notify on the loop, and a round moves
// main-green. The loop ticks once an hour, so only the notification can
// wake that round.
func TestGreenWokenByListen(t *testing.T) {
	e := newRetEnvPG(t)
	e.upsert("/kb/.hum/review.yaml", "green_checks: [ci:unit]\n")
	e.upsert("/kb/a.md", "a1\n")
	head := e.count(`SELECT head_seq FROM refs WHERE name = 'main'`)
	ci := e.ciKey()

	f := &features{}
	jobs := &countingGreen{GreenJobs: e.svc}
	f.addGreen(Config{Green: true, GreenEvery: time.Hour}, e.pool, jobs, quietLog())
	f.green.minGap = 0
	var mu sync.Mutex
	var ids []int64
	notify := append(store.Notifiers{store.NotifierFunc(func(id int64) {
		mu.Lock()
		ids = append(ids, id)
		mu.Unlock()
	})}, f.notify...)
	seen := func(want func(int64) bool) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, id := range ids {
			if want(id) {
				return true
			}
		}
		return false
	}

	stopRun := startGreen(f.green)
	var once sync.Once
	var stopErr error
	stop := func() error {
		once.Do(func() { stopErr = stopRun() })
		return stopErr
	}
	defer func() { _ = stop() }()
	ctx, cancel := context.WithCancel(context.Background())
	lnDone := make(chan error, 1)
	go func() {
		lnDone <- store.NewListener(e.pool, notify, store.WithApplicationName("green-r3-test")).Run(ctx)
	}()
	defer func() {
		cancel()
		<-lnDone
	}()
	// The listener is in place (it calls Notify(0) once LISTEN is), and
	// the loop has done its round at start and the one Notify(0) woke,
	// and no round is in flight.
	waitFor(t, "listener connected", func() bool { return seen(func(id int64) bool { return id == 0 }) })
	waitFor(t, "two rounds", func() bool { n := jobs.n.Load(); return n >= 2 && jobs.started.Load() == n })
	if s := e.greenSeq(); s != -1 {
		t.Fatalf("main-green at %d before any evidence", s)
	}
	rounds := jobs.n.Load()

	if _, err := e.svc.AttestVersion(e.ctx, ci, core.AttestVersionRequest{Version: fmt.Sprintf("main@%d", head), Check: "ci:unit",
		Status: core.AttestPass, Watch: []string{"/kb/"}}); err != nil {
		t.Fatal(err)
	}
	var evID int64
	if err := e.pool.QueryRow(e.ctx, `SELECT max(event_id) FROM outbox WHERE type = 'attestation.added'`).Scan(&evID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attestation.added notified", func() bool { return seen(func(id int64) bool { return id == evID }) })
	waitFor(t, "main-green moved", func() bool { return e.greenSeq() == head })
	// The round that moved it may still be returning from AdvanceGreen.
	waitFor(t, "a round after the evidence", func() bool { return jobs.n.Load() > rounds })
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
}
