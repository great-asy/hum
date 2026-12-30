package store_test

import (
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// attestation.added is all or nothing (D38, D44; #278 review): a key gets
// it only when it can read every path of the event (the evidence's watch,
// and a draft's scope and changed files), each one itself. Nothing is
// trimmed out of it, so a key that cannot see the draft does not learn its
// id, and none learns a result on paths it cannot read.
func TestEventsFilterAttestationAllOrNothing(t *testing.T) {
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	// Main evidence watching a public-ish directory and a confidential file.
	mainEv := appendEv(t, es, core.EventAttestationAdded,
		`{"attestation_id":"at_1","subject":"ref_seq","repo":"kb","draft":null,"watch":["/kb/src/","/kb/conf/c.md"]}`,
		"/kb/src/", "/kb/conf/c.md")
	// Draft evidence: watch /kb/src/, the draft's scope /kb/secret/ and its
	// file /kb/secret/n.md.
	draftEv := appendEv(t, es, core.EventAttestationAdded,
		`{"attestation_id":"at_2","subject":"draft_rev","repo":"kb","draft":{"id":"d_x","rev":1},"watch":["/kb/src/"]}`,
		"/kb/src/", "/kb/secret/", "/kb/secret/n.md")
	// Watch only, all internal.
	plainEv := appendEv(t, es, core.EventAttestationAdded,
		`{"attestation_id":"at_3","subject":"ref_seq","repo":"kb","draft":null,"watch":["/kb/src/"]}`, "/kb/src/")

	for _, tc := range []struct {
		name string
		key  core.Caller
		want []int64
	}{
		{"internal on /", keyAt([]string{"/"}, lvInternal), []int64{plainEv}},
		{"confidential on /", keyAt([]string{"/"}, lvConfidential), []int64{mainEv, plainEv}},
		{"restricted on /", keyAt([]string{"/"}, lvRestricted), []int64{mainEv, draftEv, plainEv}},
		{"restricted on /kb/src/", keyAt([]string{"/kb/src/"}, lvRestricted), []int64{plainEv}},
		// Reads a file under watch, not the watched directory itself.
		{"restricted on one file", keyAt([]string{"/kb/src/x.go"}, lvRestricted), nil},
	} {
		got := seen(t, a, tc.key)
		if len(got) != len(tc.want) {
			t.Errorf("%s: sees %v, want %v", tc.name, keys(got), tc.want)
			continue
		}
		for _, id := range tc.want {
			ev, ok := got[id]
			if !ok {
				t.Errorf("%s: sees %v, want %v", tc.name, keys(got), tc.want)
				continue
			}
			if string(ev.Data) != storedPayload(t, es, id) {
				t.Errorf("%s: event %d trimmed to %s", tc.name, id, ev.Data)
			}
		}
	}
}
