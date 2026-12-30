package main

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"testing"
	"time"
)

// Issue #281, how the lease can outlive a stopped loop. Run is cancelled
// while its round's Acquire (an autocommit upsert) is still executing on
// the server, as happens on a loaded database. pgx returns at once and
// closes the connection, sending the server a CancelRequest on a new
// connection in the background; Run returns and release deletes the
// leases row on another connection. When the upsert finishes before the
// CancelRequest lands, it commits after the DELETE and the row is back
// with the stopped instance's holder: another instance waits out the
// whole lease TTL (core.RetentionLeaseTTL, 2 minutes) instead of taking
// over at once, which is what TestRetentionLoopTwoInstances ran into.
//
// A trigger sleeping a few milliseconds before the upsert stands in for
// the load; each attempt cancels Run at a random point of that window. The
// test asserts what Run's comment promises (nothing left with the stopped
// holder) and fails against the current loop, so it only runs with
// HUM_TEST_KNOWN_BUGS=1.
func TestRetentionLoopReleaseOvertakenByInflightAcquire(t *testing.T) {
	if os.Getenv("HUM_TEST_KNOWN_BUGS") == "" {
		t.Skip("known bug (#281): set HUM_TEST_KNOWN_BUGS=1 to run")
	}
	e := newRetEnvPG(t)
	if _, err := e.pool.Exec(e.ctx, `
		CREATE FUNCTION slow_lease() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_sleep(0.02); RETURN NEW; END $$;
		CREATE TRIGGER slow_lease BEFORE INSERT ON leases FOR EACH ROW EXECUTE FUNCTION slow_lease();`); err != nil {
		t.Fatal(err)
	}
	const attempts = 100
	left := 0
	for range attempts {
		a := e.loop()
		a.tick = time.Hour // one round: the one cancelled mid-Acquire
		stop := startLoop(a)
		time.Sleep(time.Duration(rand.IntN(25000)) * time.Microsecond)
		if err := stop(); !errors.Is(err, context.Canceled) {
			t.Fatalf("a: %v", err)
		}
		// Well past the trigger's sleep: a cancelled upsert can still be
		// committing some time after Run returned.
		time.Sleep(300 * time.Millisecond)
		if h := e.leaseHolder(); h != "" {
			if h != a.holder {
				t.Fatalf("holder %q, want %q or none", h, a.holder)
			}
			left++
			t.Logf("lease left with stopped holder %q after its release", h)
			if _, err := e.pool.Exec(e.ctx, `DELETE FROM leases`); err != nil {
				t.Fatal(err)
			}
		}
	}
	if left > 0 {
		t.Fatalf("%d of %d stopped loops left the lease behind after release", left, attempts)
	}
}
