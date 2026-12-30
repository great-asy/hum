package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// later is a Reaper clock past the TTL of everything made now.
func later() time.Time { return time.Now().Add(2 * time.Hour) }

func putStr(t *testing.T, st core.ObjectStore, key, body string) {
	t.Helper()
	if err := st.Put(context.Background(), key, int64(len(body)), strings.NewReader(body)); err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
}

func exists(t *testing.T, st core.ObjectStore, key string) bool {
	t.Helper()
	ok, err := st.Exists(context.Background(), key)
	if err != nil {
		t.Fatalf("exists %s: %v", key, err)
	}
	return ok
}

// The Reaper runs on the router and cleans every level, including a level
// under a key prefix in its own backend (restricted/staging/l2/...) and a
// level sharing the main backend under a prefix (pub/staging/l0/...): on
// the bare backends those keys are not staging keys and would be skipped.
// Live keys, blobs and other keys are left alone.
func TestLevelRouterReaper(t *testing.T) {
	ctx := context.Background()
	mainFS, _ := newSignedFS(t, time.Now)
	l2FS, _ := newSignedFS(t, time.Now)
	r, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{
		0: {Prefix: "pub"},
		2: {Store: l2FS, Prefix: "restricted"},
	})
	if err != nil {
		t.Fatal(err)
	}
	uploads := []string{"staging/l2/d_r/u_1", "staging/l0/d_r/u_2", "staging/l1/d_r/u_3", "staging/d_r/u_4"}
	for _, k := range uploads {
		if _, err := r.CreateMultipart(ctx, k); err != nil {
			t.Fatalf("create %s: %v", k, err)
		}
	}
	void := []string{"staging/l2/d_r/u_5", "staging/l0/d_r/u_6", "staging/l1/d_r/u_7", "staging/d_r/u_8"}
	for _, k := range void {
		putStr(t, r, k, "void")
	}
	liveKey := "staging/l2/d_r/u_9"
	putStr(t, r, liveKey, "live")
	blob := BlobKey(2, randHash(), false)
	putStr(t, r, blob, "blob")
	putStr(t, mainFS, "readyz/probe", "x")

	// Precondition: the prefixed keys are where the review said the bare
	// backend's Reaper cannot see them.
	if !exists(t, l2FS, "restricted/staging/l2/d_r/u_5") || !exists(t, mainFS, "pub/staging/l0/d_r/u_6") {
		t.Fatal("prefixed staging objects not where expected")
	}

	rp := &Reaper{Store: r, TTL: time.Hour, Now: later, Live: func(_ context.Context, k string) (bool, error) {
		if !IsStagingKey(k) {
			t.Errorf("Live asked about non-router key %q", k)
		}
		return k == liveKey, nil
	}}
	stats, err := rp.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Aborted != len(uploads) || stats.Deleted != len(void) || stats.Kept != 1 || len(stats.Errors) != 0 {
		t.Fatalf("stats %+v, want %d aborted, %d deleted, 1 kept", stats, len(uploads), len(void))
	}
	for _, st := range []MultipartStore{mainFS, l2FS} {
		if p, err := st.ListMultipartUploads(ctx, "", "", ""); err != nil || len(p.Uploads) != 0 {
			t.Fatalf("uploads left on a backend: %+v, %v", p, err)
		}
	}
	for _, k := range void {
		if exists(t, r, k) {
			t.Fatalf("void object %s left", k)
		}
	}
	if !exists(t, r, liveKey) || !exists(t, r, blob) || !exists(t, mainFS, "readyz/probe") {
		t.Fatal("reaper removed a live staging object, a blob or a non-staging key")
	}

	// A prefix naming one level reaches only that level.
	putStr(t, r, "staging/l1/d_r/u_10", "void")
	putStr(t, r, "staging/l2/d_r/u_11", "void")
	rp.Prefix = "staging/l2/"
	if stats, err := rp.Run(ctx); err != nil || stats.Deleted != 1 {
		t.Fatalf("reap staging/l2/: %+v, %v", stats, err)
	}
	if exists(t, r, "staging/l2/d_r/u_11") || !exists(t, r, "staging/l1/d_r/u_10") {
		t.Fatal("reap of staging/l2/ removed the wrong objects")
	}
}

// The same on S3: level 2 in its own bucket under a prefix, the Reaper on
// the router aborts its upload and deletes its void object there.
func TestLevelRouterReaperS3(t *testing.T) {
	ctx := context.Background()
	f, srv := newFakeS3(t)
	f.addBucket("hum-restricted")
	mainCfg := S3Config{Endpoint: srv.URL, Bucket: f.bucket, AccessKeyID: f.creds.accessKey, SecretKey: f.creds.secretKey, Now: f.now}
	r, err := OpenLevelRouter(threeLevels(map[core.Level]LevelStorage{
		2: {Bucket: "hum-restricted", Prefix: "r"},
	}), MainBackend{S3: &mainCfg})
	if err != nil {
		t.Fatal(err)
	}
	k2, kMain := "staging/l2/d_s/u_1", "staging/l1/d_s/u_2"
	for _, k := range []string{k2, kMain} {
		if _, err := r.CreateMultipart(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	putStr(t, r, "staging/l2/d_s/u_3", "void")
	putStr(t, r, "staging/l1/d_s/u_4", "void")
	stats, err := (&Reaper{Store: r, TTL: time.Hour, Now: later, Live: notLive}).Run(ctx)
	if err != nil || stats.Aborted != 2 || stats.Deleted != 2 || len(stats.Errors) != 0 {
		t.Fatalf("reap = %+v, %v", stats, err)
	}
	if p, err := r.ListMultipartUploads(ctx, "staging/", "", ""); err != nil || len(p.Uploads) != 0 {
		t.Fatalf("uploads left %+v, %v", p, err)
	}
	if p, err := r.ListObjects(ctx, "staging/", ""); err != nil || len(p.Objects) != 0 {
		t.Fatalf("objects left %+v, %v", p, err)
	}
}

// DiscardUpload runs on the router: an open upload of a prefixed level is
// aborted on its backend, a completed one's object deleted there.
func TestLevelRouterDiscardUpload(t *testing.T) {
	ctx := context.Background()
	mainFS, _ := newSignedFS(t, time.Now)
	l2FS, _ := newSignedFS(t, time.Now)
	r, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{2: {Store: l2FS, Prefix: "restricted"}})
	if err != nil {
		t.Fatal(err)
	}

	open := "staging/l2/d_d/u_1"
	id, err := r.CreateMultipart(ctx, open)
	if err != nil {
		t.Fatal(err)
	}
	plan := PartPlan{Size: 3, PartSize: 3, Count: 1, Last: 3}
	if s := putPart(t, mustSign(t, r, open, id, plan, 1, 3), strings.NewReader("abc")); s != 200 {
		t.Fatalf("part: HTTP %d", s)
	}
	if err := DiscardUpload(ctx, r, open, id); err != nil {
		t.Fatalf("discard open upload: %v", err)
	}
	if p, err := l2FS.ListMultipartUploads(ctx, "", "", ""); err != nil || len(p.Uploads) != 0 {
		t.Fatalf("upload left on level 2's backend: %+v, %v", p, err)
	}
	if _, err := r.ListParts(ctx, open, id, 0); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("parts after discard = %v, want ErrNoSuchUpload", err)
	}

	done := "staging/l2/d_d/u_2"
	id, err = r.CreateMultipart(ctx, done)
	if err != nil {
		t.Fatal(err)
	}
	if s := putPart(t, mustSign(t, r, done, id, plan, 1, 3), strings.NewReader("abc")); s != 200 {
		t.Fatalf("part: HTTP %d", s)
	}
	pp, err := r.ListParts(ctx, done, id, 0)
	if err != nil || len(pp.Parts) != 1 {
		t.Fatalf("parts %+v, %v", pp, err)
	}
	if err := r.CompleteMultipart(ctx, done, id, []CompletedPart{{Number: 1, ETag: pp.Parts[0].ETag}}); err != nil {
		t.Fatal(err)
	}
	if !exists(t, l2FS, "restricted/"+done) {
		t.Fatal("completed object not on level 2's backend")
	}
	// The upload id is gone after Complete: the abort answers
	// ErrNoSuchUpload, which DiscardUpload passes over to the delete.
	if err := DiscardUpload(ctx, r, done, id); err != nil {
		t.Fatalf("discard completed upload: %v", err)
	}
	if exists(t, l2FS, "restricted/"+done) {
		t.Fatal("completed object left on level 2's backend")
	}

	putStr(t, r, "staging/l2/d_d/u_3", "put")
	if err := DiscardUpload(ctx, r, "staging/l2/d_d/u_3", ""); err != nil || exists(t, l2FS, "restricted/staging/l2/d_d/u_3") {
		t.Fatalf("discard single-PUT object: %v", err)
	}
}

// ListObjects pages across routes: more than one page, a page boundary
// inside one route and the next page continuing into another, keys only
// once, in order, with router keys.
func TestLevelRouterListObjectsPaging(t *testing.T) {
	ctx := context.Background()
	mainFS, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l2FS, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{
		0: {Prefix: "pub"},
		2: {Store: l2FS, Prefix: "restricted"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	add := func(n int, f string) {
		for i := 0; i < n; i++ {
			k := fmt.Sprintf(f, i)
			putStr(t, r, k, "x")
			want = append(want, k)
		}
	}
	add(1100, "staging/d_a/u_%04d") // main: the first page ends inside it
	add(300, "staging/l0/d_b/u_%04d")
	add(700, "staging/l2/d_c/u_%04d")
	putStr(t, r, BlobKey(2, randHash(), false), "blob") // not under staging/
	sort.Strings(want)

	var got []string
	after, pages := "", 0
	for {
		p, err := r.ListObjects(ctx, "staging/", after)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if len(p.Objects) > routerListPage {
			t.Fatalf("page of %d", len(p.Objects))
		}
		for _, o := range p.Objects {
			got = append(got, o.Key)
		}
		if !p.Truncated {
			break
		}
		if p.Next != p.Objects[len(p.Objects)-1].Key || p.Next <= after {
			t.Fatalf("next %q after %q", p.Next, after)
		}
		after = p.Next
		if pages > 10 {
			t.Fatal("no end")
		}
	}
	if pages != 3 {
		t.Fatalf("%d pages, want 3", pages)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("listed %d keys, want %d (first difference matters)", len(got), len(want))
	}

	// One route gives exactly a page (its backend's first page of 1000)
	// and has more: the router's page must say so although it did not
	// collect more than a page.
	p, err := r.ListObjects(ctx, "staging/d_a/", "")
	if err != nil || len(p.Objects) != routerListPage || !p.Truncated || p.Next != "staging/d_a/u_0999" {
		t.Fatalf("staging/d_a/: %d objects, truncated %v, next %q, %v", len(p.Objects), p.Truncated, p.Next, err)
	}
	if p, err := r.ListObjects(ctx, "staging/d_a/", p.Next); err != nil || len(p.Objects) != 100 || p.Truncated {
		t.Fatalf("staging/d_a/ page 2: %d objects, truncated %v, %v", len(p.Objects), p.Truncated, err)
	}

	// One level by prefix; after inside it.
	p, err = r.ListObjects(ctx, "staging/l2/", "staging/l2/d_c/u_0599")
	if err != nil || len(p.Objects) != 100 || p.Truncated || p.Objects[0].Key != "staging/l2/d_c/u_0600" {
		t.Fatalf("level 2 after u_0599: %d objects, truncated %v, %v", len(p.Objects), p.Truncated, err)
	}
}

// ListMultipartUploads pages across routes the same way, and the markers
// carry a key that has several uploads over a page boundary.
func TestLevelRouterListUploadsPaging(t *testing.T) {
	ctx := context.Background()
	mainFS, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l2FS, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{2: {Store: l2FS, Prefix: "restricted"}})
	if err != nil {
		t.Fatal(err)
	}
	type up struct{ key, id string }
	var want []up
	create := func(k string) {
		id, err := r.CreateMultipart(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, up{k, id})
	}
	for i := 0; i < 1000; i++ {
		create(fmt.Sprintf("staging/d_a/u_%04d", i))
	}
	// Uploads 1000..1003 in key order share one key: the first page ends
	// on its first upload, the second starts with the other three.
	for i := 0; i < 3; i++ {
		create("staging/d_a/u_0999")
	}
	for i := 0; i < 200; i++ {
		create(fmt.Sprintf("staging/l2/d_b/u_%04d", i))
	}
	sort.Slice(want, func(i, j int) bool {
		if want[i].key != want[j].key {
			return want[i].key < want[j].key
		}
		return want[i].id < want[j].id
	})

	p1, err := r.ListMultipartUploads(ctx, "staging/", "", "")
	if err != nil || len(p1.Uploads) != routerListPage || !p1.Truncated {
		t.Fatalf("page 1: %d uploads, truncated %v, %v", len(p1.Uploads), p1.Truncated, err)
	}
	last := p1.Uploads[len(p1.Uploads)-1]
	if p1.NextKeyMarker != last.Key || p1.NextIDMarker != last.ID || last.Key != "staging/d_a/u_0999" {
		t.Fatalf("page 1 markers %q %q, last %+v", p1.NextKeyMarker, p1.NextIDMarker, last)
	}
	p2, err := r.ListMultipartUploads(ctx, "staging/", p1.NextKeyMarker, p1.NextIDMarker)
	if err != nil || p2.Truncated || len(p2.Uploads) != 203 {
		t.Fatalf("page 2: %d uploads, truncated %v, %v", len(p2.Uploads), p2.Truncated, err)
	}
	if p2.Uploads[0].Key != "staging/d_a/u_0999" || p2.Uploads[3].Key != "staging/l2/d_b/u_0000" {
		t.Fatalf("page 2 starts %q, %q", p2.Uploads[0].Key, p2.Uploads[3].Key)
	}
	got := append(p1.Uploads, p2.Uploads...)
	for i, u := range got {
		if u.Key != want[i].key || u.ID != want[i].id {
			t.Fatalf("upload %d = %s#%s, want %s#%s", i, u.Key, u.ID, want[i].key, want[i].id)
		}
	}
}

// failingLister is an FSStore whose listings fail.
type failingLister struct{ *FSStore }

var errListBroken = errors.New("list broken")

func (failingLister) ListMultipartUploads(context.Context, string, string, string) (UploadPage, error) {
	return UploadPage{}, errListBroken
}

func (failingLister) ListObjects(context.Context, string, string) (ObjectPage, error) {
	return ObjectPage{}, errListBroken
}

// One backend failing to list fails the router's whole listing (not a
// partial page that would look complete), and the Reaper stops on it.
func TestLevelRouterListBackendError(t *testing.T) {
	ctx := context.Background()
	mainFS, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l2FS, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{2: {Store: failingLister{l2FS}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateMultipart(ctx, "staging/d_e/u_1"); err != nil {
		t.Fatal(err)
	}
	putStr(t, r, "staging/d_e/u_2", "x")
	if _, err := r.ListMultipartUploads(ctx, "staging/", "", ""); !errors.Is(err, errListBroken) {
		t.Fatalf("list uploads = %v, want the backend's error", err)
	}
	if _, err := r.ListObjects(ctx, "staging/", ""); !errors.Is(err, errListBroken) {
		t.Fatalf("list objects = %v, want the backend's error", err)
	}
	// A prefix that names only the main route's keys still lists.
	if p, err := r.ListObjects(ctx, "staging/l1/", ""); err != nil || len(p.Objects) != 0 {
		t.Fatalf("list staging/l1/ = %+v, %v", p, err)
	}
	if _, err := (&Reaper{Store: r, TTL: time.Hour, Now: later, Live: notLive}).Run(ctx); !errors.Is(err, errListBroken) {
		t.Fatalf("reaper = %v, want the backend's error", err)
	}
}

// After a level's storage changes, an upload started under the old route
// fails closed through the new router: ListParts, Complete and Abort answer
// ErrNoSuchUpload, nothing is written to the new location, and the new
// router does not list it. Its parts stay in the old backend until that
// backend's own lifecycle rule (or a Reaper on the old layout) removes them.
func TestLevelRouterRouteChange(t *testing.T) {
	ctx := context.Background()
	mainFS, _ := newSignedFS(t, time.Now)
	l2FS, _ := newSignedFS(t, time.Now)
	old, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{2: {Store: l2FS, Prefix: "restricted"}})
	if err != nil {
		t.Fatal(err)
	}
	key := "staging/l2/d_c/u_1"
	id, err := old.CreateMultipart(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	plan := PartPlan{Size: 3, PartSize: 3, Count: 1, Last: 3}
	if s := putPart(t, mustSign(t, old, key, id, plan, 1, 3), strings.NewReader("abc")); s != 200 {
		t.Fatalf("part: HTTP %d", s)
	}
	pp, err := old.ListParts(ctx, key, id, 0)
	if err != nil || len(pp.Parts) != 1 {
		t.Fatalf("parts %+v, %v", pp, err)
	}
	parts := []CompletedPart{{Number: 1, ETag: pp.Parts[0].ETag}}

	for name, routes := range map[string]map[core.Level]LevelRoute{
		"moved to the main backend":    nil,
		"same backend, other prefix":   {2: {Store: l2FS, Prefix: "moved"}},
		"same backend, prefix dropped": {2: {Store: l2FS}},
	} {
		t.Run(name, func(t *testing.T) {
			nr, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, routes)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := nr.ListParts(ctx, key, id, 0); !errors.Is(err, ErrNoSuchUpload) {
				t.Fatalf("list parts = %v, want ErrNoSuchUpload", err)
			}
			if err := nr.CompleteMultipart(ctx, key, id, parts); !errors.Is(err, ErrNoSuchUpload) {
				t.Fatalf("complete = %v, want ErrNoSuchUpload", err)
			}
			if err := nr.AbortMultipart(ctx, key, id); !errors.Is(err, ErrNoSuchUpload) {
				t.Fatalf("abort = %v, want ErrNoSuchUpload", err)
			}
			if ok, err := nr.Exists(ctx, key); err != nil || ok {
				t.Fatalf("object at the new location: %v, %v", ok, err)
			}
			if p, err := nr.ListMultipartUploads(ctx, "staging/", "", ""); err != nil || len(p.Uploads) != 0 {
				t.Fatalf("new router lists %+v, %v", p, err)
			}
		})
	}
	// The old upload is untouched and still completes on the old layout.
	if err := old.CompleteMultipart(ctx, key, id, parts); err != nil {
		t.Fatalf("complete on the old router: %v", err)
	}
}

// Two levels may not use nested key prefixes in the same backend (x and
// x/staging), like checkDisjointDirs for directories; equal prefixes,
// sibling prefixes and nested prefixes in different backends are fine.
func TestLevelRouterNestedPrefixes(t *testing.T) {
	fs, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		routes map[core.Level]LevelRoute
		ok     bool
	}{
		{"nested", map[core.Level]LevelRoute{0: {Prefix: "x"}, 2: {Prefix: "x/staging"}}, false},
		{"nested, outer second", map[core.Level]LevelRoute{0: {Prefix: "x/y/z"}, 2: {Prefix: "x"}}, false},
		{"nested, explicit store", map[core.Level]LevelRoute{0: {Store: fs, Prefix: "x"}, 2: {Prefix: "x/a"}}, false},
		{"equal", map[core.Level]LevelRoute{0: {Prefix: "x"}, 2: {Prefix: "x/"}}, true},
		{"siblings", map[core.Level]LevelRoute{0: {Prefix: "x"}, 2: {Prefix: "xy"}}, true},
		{"other backend", map[core.Level]LevelRoute{0: {Prefix: "x"}, 2: {Store: other, Prefix: "x/staging"}}, true},
	} {
		_, err := newLevelRouter(core.DefaultLevelConfig(), fs, c.routes)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", c.name, err, c.ok)
		}
	}

	// S3: two stores on one bucket (different encryption) are one backend.
	f, srv := newFakeS3(t)
	mainCfg := S3Config{Endpoint: srv.URL, Bucket: f.bucket, AccessKeyID: f.creds.accessKey, SecretKey: f.creds.secretKey, Now: f.now}
	if _, err := OpenLevelRouter(threeLevels(map[core.Level]LevelStorage{
		1: {Prefix: "x"},
		2: {SSE: SSEKMS, KMSKeyID: "k", Prefix: "x/r"},
	}), MainBackend{S3: &mainCfg}); err == nil {
		t.Fatal("nested prefixes in one bucket accepted")
	}
	f.addBucket("hum-other")
	if _, err := OpenLevelRouter(threeLevels(map[core.Level]LevelStorage{
		1: {Prefix: "x"},
		2: {Bucket: "hum-other", Prefix: "x/r"},
	}), MainBackend{S3: &mainCfg}); err != nil {
		t.Fatalf("nested prefixes in different buckets: %v", err)
	}
}
