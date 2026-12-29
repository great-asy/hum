package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/store"
)

// The green-advance loop (7.10, 14.7, DECISIONS D44), started unless
// HUM_GREEN=off. A round:
//
//  1. take or renew lease green-advance (store.Leases); not ours: wait for
//     the next wake-up
//  2. AdvanceGreen, which renews the lease in its own transaction and moves
//     each repo's main-green as far as its green checks allow
//
// A round runs at start, every HUM_GREEN_INTERVAL, and soon after any
// event of any type is committed on any instance (Notify, fed by the
// hum_events LISTEN loop, which carries only the event id): of those, a
// merge (changeset.merged) and new evidence (attestation.added) are what
// can move a green line; a round woken by another event finds nothing to
// move and takes no row lock (AdvanceGreen). Wake-ups are coalesced and at
// least greenMinGap apart, so a burst of events costs one round. Only the
// lease holder does any work, so one instance moves the pointers at a
// time. Errors are logged and end the round, never humd; on
// exit the lease is released, as the retention loop does.
//
// D44 decision 7 (the retention job keeps every repo's green version) is
// in pgcore's PruneBatch, so the loop is on by default.

const (
	greenInterval = time.Minute     // HUM_GREEN_INTERVAL default
	greenMinGap   = 2 * time.Second // shortest time between two rounds woken by events
)

// greenLoop runs core.GreenJobs for one humd instance.
type greenLoop struct {
	jobs   core.GreenJobs
	leases retentionLeases
	holder string
	log    *slog.Logger
	mask   errText

	now    func() time.Time
	tick   time.Duration
	ttl    time.Duration
	minGap time.Duration

	wake chan struct{}

	// badConfig is the review.yaml each repo was last warned about (one
	// goroutine runs rounds): a broken file is logged once, again only
	// when it changes or its error does, and forgotten once it parses or
	// is gone.
	badConfig map[string]badConfig
}

type badConfig struct {
	blob core.Hash
	err  string
}

func newGreenLoop(jobs core.GreenJobs, leases retentionLeases, every time.Duration, log *slog.Logger) *greenLoop {
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	if every <= 0 {
		every = greenInterval
	}
	return &greenLoop{
		jobs: jobs, leases: leases, holder: "humd:" + hex.EncodeToString(rb[:]), log: log,
		now: time.Now, tick: every, ttl: core.RetentionLeaseTTL, minGap: greenMinGap,
		wake: make(chan struct{}, 1), badConfig: map[string]badConfig{},
	}
}

// Notify implements core.Notifier: an event was committed, so a merge or
// new evidence may let a green line move. Never blocks.
func (l *greenLoop) Notify(int64) {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Run does a round now, then one per tick or wake-up until ctx ends, then
// releases the lease. It returns ctx.Err().
func (l *greenLoop) Run(ctx context.Context) error {
	defer l.release(ctx)
	t := time.NewTicker(l.tick)
	defer t.Stop()
	last := time.Time{}
	for {
		if wait := l.minGap - l.now().Sub(last); !last.IsZero() && wait > 0 {
			if !sleep(ctx, wait) {
				return ctx.Err()
			}
		}
		last = l.now()
		l.round(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		case <-l.wake:
		}
	}
}

func (l *greenLoop) release(ctx context.Context) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := l.leases.Release(rctx, pgcore.GreenLeaseName, l.holder); err != nil {
		l.log.Warn("green: release lease failed", "holder", l.holder, "err", l.mask.of(err))
	}
}

// round is steps 1 and 2.
func (l *greenLoop) round(ctx context.Context) {
	ok, err := l.leases.Acquire(ctx, pgcore.GreenLeaseName, l.holder, l.ttl)
	if err != nil {
		if ctx.Err() == nil {
			l.log.Warn("green: acquire lease failed", "err", l.mask.of(err))
		}
		return
	}
	if !ok {
		l.log.Debug("green: lease held by another instance")
		return
	}
	rep, err := l.jobs.AdvanceGreen(ctx, core.GreenRun{Holder: l.holder, Now: l.now(), LeaseTTL: l.ttl})
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return
	case errors.Is(err, core.ErrGreenLeaseLost):
		l.log.Info("green: lease lost, round stopped", "holder", l.holder)
		return
	default:
		l.log.Warn("green: advance failed", "err", l.mask.of(err))
		return
	}
	reported := make(map[string]bool, len(rep.Repos))
	for _, r := range rep.Repos {
		reported[r.Repo] = true
		if !r.ConfigInvalid {
			delete(l.badConfig, r.Repo)
		}
		switch {
		case r.ConfigInvalid:
			// A merge let a broken file in (it is not refused yet): the
			// repo's green line holds still until it is fixed. Every
			// round reports it; the log has it once per file and error.
			bc := badConfig{blob: r.ConfigBlob, err: r.ConfigError}
			if prev, ok := l.badConfig[r.Repo]; ok && prev == bc {
				continue
			}
			l.badConfig[r.Repo] = bc
			l.log.Warn("green: .hum/review.yaml at the main head does not parse; the repo's green line holds still",
				"repo", r.Repo, "err", r.ConfigError)
		case r.Moved:
			l.log.Info("green: main-green moved", "repo", r.Repo, "from", r.From, "to", r.To)
		case len(r.Blocking) > 0:
			l.log.Debug("green: waiting for checks", "repo", r.Repo, "at", r.From, "blocking", r.Blocking)
		}
	}
	for repo := range l.badConfig {
		if !reported[repo] {
			delete(l.badConfig, repo)
		}
	}
}

// addGreen builds the green-advance loop unless HUM_GREEN=off, and has the
// event listener wake it.
func (f *features) addGreen(cfg Config, pool *pgxpool.Pool, jobs core.GreenJobs, log *slog.Logger) {
	if !cfg.Green {
		log.Info("green-advance job off on this instance (HUM_GREEN=off)")
		return
	}
	f.green = newGreenLoop(jobs, store.NewLeases(pool), cfg.GreenEvery, log)
	f.notify = append(f.notify, f.green)
}
