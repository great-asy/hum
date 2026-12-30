package store_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// approval.added (D52) goes through the generic path filter: pgcore writes
// the decided files as outbox.paths and data.paths, so a key sees the
// decision only when it can read one of them, and data.paths is cut to
// those it can read.
func TestEventsFilterApprovalAdded(t *testing.T) {
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	const mixed = `{"approval_id":"ap_01JFR50000000000000000000A","draft_id":"d_01JFR50000000000000000000A","rev":2,` +
		`"decision":"approve","reviewer_kind":"agent","paths":["/kb/a.md","/kb/secret/s.md"]}`
	both := appendRaw(t, es, core.EventApprovalAdded, mixed, []string{"/kb/a.md", "/kb/secret/s.md"}, []string{"/kb/"})
	secret := appendRaw(t, es, core.EventApprovalAdded,
		`{"approval_id":"ap_01JFR50000000000000000000B","draft_id":"d_01JFR50000000000000000000A","rev":2,`+
			`"decision":"request_changes","reviewer_kind":"person","paths":["/kb/secret/s.md"]}`,
		[]string{"/kb/secret/s.md"}, []string{"/kb/"})

	l1 := seen(t, a, keyAt([]string{"/"}, lvInternal))
	if want := []int64{both}; !slices.Equal(keys(l1), want) {
		t.Fatalf("internal key sees %v, want %v", keys(l1), want)
	}
	if p := dataField(t, l1[both], "paths"); !sameStrings(p, "/kb/a.md") {
		t.Errorf("internal approval.added paths %v", p)
	}
	var data map[string]any
	if err := json.Unmarshal(l1[both].Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["decision"] != "approve" || data["reviewer_kind"] != "agent" || data["rev"] != float64(2) {
		t.Errorf("internal approval.added data %s", l1[both].Data)
	}

	// A key whose paths cover none of the decided files hears nothing.
	other := seen(t, a, keyAt([]string{"/kb/b/"}, lvRestricted))
	if len(other) != 0 {
		t.Fatalf("key on /kb/b/ sees %v", keys(other))
	}

	l3 := seen(t, a, keyAt([]string{"/"}, lvRestricted))
	if l3[both].ID == 0 || l3[secret].ID == 0 {
		t.Fatalf("restricted key sees %v", keys(l3))
	}
	if !jsonEqual(t, l3[both].Data, mixed) {
		t.Errorf("restricted key got %s, want it unchanged", l3[both].Data)
	}
}
