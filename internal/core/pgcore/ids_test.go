package pgcore

import (
	"crypto/rand"
	"strings"
	"testing"
)

// The default id generator must be monotonic: thread, comment and note
// lists order by id, and many ids are made in the same millisecond.
func TestDefaultIDsMonotonic(t *testing.T) {
	g := &ulidIDs{s: &Service{rand: rand.Reader}}
	prev := g.New("vn")
	for i := 0; i < 20000; i++ {
		id := g.New("vn")
		if !strings.HasPrefix(id, "vn_") || len(id) != len("vn_")+26 {
			t.Fatalf("bad id %q", id)
		}
		if id <= prev {
			t.Fatalf("id %d not increasing: %s after %s", i, id, prev)
		}
		prev = id
	}
}

func TestDefaultIDsRandomOverflow(t *testing.T) {
	g := &ulidIDs{s: &Service{rand: rand.Reader}}
	first := g.New("th")
	g.lastMS += 1000 // pretend the clock stepped back a second
	for i := range g.last {
		g.last[i] = 0xff
	}
	next := g.New("th")
	if next <= first {
		t.Fatalf("after overflow %s not after %s", next, first)
	}
	if g.lastMS == 0 {
		t.Fatal("lastMS not kept")
	}
}
