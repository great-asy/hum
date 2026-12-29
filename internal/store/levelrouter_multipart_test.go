package store

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// A multipart upload of a level 2 staging key runs on level 2's backend
// under the route's prefix, never on the main one; the router lists
// uploads across backends with router keys, completes, aborts and refuses
// keys outside staging/ like the backends do.
func TestLevelRouterMultipart(t *testing.T) {
	clock := time.Now()
	now := func() time.Time { return clock }
	mainFS, _ := newSignedFS(t, now)
	l2FS, _ := newSignedFS(t, now)
	r, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{2: {Store: l2FS, Prefix: "restricted"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	parts := []string{"abcdefg", "hij"}
	plan := PartPlan{Size: 10, PartSize: 7, Count: 2, Last: 3}

	key := "staging/l2/d_mp/u_1"
	id, err := r.CreateMultipart(ctx, key)
	if err != nil || id == "" {
		t.Fatalf("create on level 2 = %q, %v", id, err)
	}
	if p, err := l2FS.ListMultipartUploads(ctx, "restricted/staging/", "", ""); err != nil || len(p.Uploads) != 1 || p.Uploads[0].Key != "restricted/"+key {
		t.Fatalf("level 2 backend uploads %+v, %v", p, err)
	}
	if p, err := mainFS.ListMultipartUploads(ctx, "", "", ""); err != nil || len(p.Uploads) != 0 {
		t.Fatalf("main backend has %+v, %v: a level 2 upload leaked there", p, err)
	}

	keyMain := "staging/d_mp/u_2"
	idMain, err := r.CreateMultipart(ctx, keyMain)
	if err != nil {
		t.Fatal(err)
	}
	// Both, with router keys, in key order ("staging/d..." < "staging/l...").
	p, err := r.ListMultipartUploads(ctx, "staging/", "", "")
	if err != nil || len(p.Uploads) != 2 || p.Truncated || p.Uploads[0].Key != keyMain || p.Uploads[0].ID != idMain ||
		p.Uploads[1].Key != key || p.Uploads[1].ID != id {
		t.Fatalf("router list %+v, %v", p, err)
	}
	if p, err := r.ListMultipartUploads(ctx, "staging/l2/", "", ""); err != nil || len(p.Uploads) != 1 || p.Uploads[0].Key != key {
		t.Fatalf("router list of level 2 %+v, %v", p, err)
	}
	if p, err := r.ListMultipartUploads(ctx, "staging/", keyMain, idMain); err != nil || len(p.Uploads) != 1 || p.Uploads[0].Key != key {
		t.Fatalf("router list after the markers %+v, %v", p, err)
	}

	// Parts through the signed URLs, then complete: the object is on level
	// 2's backend under its prefix and reads back through the router.
	for n := 1; n <= plan.Count; n++ {
		if s := putPart(t, mustSign(t, r, key, id, plan, n, plan.PartLen(n)), strings.NewReader(parts[n-1])); s != 200 {
			t.Fatalf("part %d: HTTP %d", n, s)
		}
	}
	pp, err := r.ListParts(ctx, key, id, 0)
	if err != nil || len(pp.Parts) != 2 {
		t.Fatalf("parts %+v, %v", pp, err)
	}
	done := make([]CompletedPart, len(pp.Parts))
	for i, x := range pp.Parts {
		done[i] = CompletedPart{Number: x.Number, ETag: x.ETag}
	}
	if err := r.CompleteMultipart(ctx, key, id, done); err != nil {
		t.Fatalf("complete: %v", err)
	}
	rc, err := r.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "abcdefghij" {
		t.Fatalf("content %q", b)
	}
	if ok, err := l2FS.Exists(ctx, "restricted/"+key); err != nil || !ok {
		t.Fatalf("object on level 2's backend: %v %v", ok, err)
	}
	if ok, _ := mainFS.Exists(ctx, key); ok {
		t.Fatal("object on the main backend")
	}

	if err := r.AbortMultipart(ctx, keyMain, idMain); err != nil {
		t.Fatalf("abort: %v", err)
	}
	if p, err := r.ListMultipartUploads(ctx, "staging/", "", ""); err != nil || len(p.Uploads) != 0 {
		t.Fatalf("uploads left %+v, %v", p, err)
	}

	if _, err := r.CreateMultipart(ctx, "blobs/l2/ab"); !errors.Is(err, ErrBadKey) {
		t.Fatalf("multipart into blobs/ = %v, want ErrBadKey", err)
	}
	if _, err := r.CreateMultipart(ctx, "staging/l7/d_x/u_1"); !errors.Is(err, ErrUnknownLevel) {
		t.Fatalf("unknown level = %v, want ErrUnknownLevel", err)
	}
	// The prefixed root is accepted only for staging/: the backend still
	// refuses a prefixed key outside it.
	if _, err := l2FS.CreateMultipart(ctx, "restricted/blobs/l2/ab"); !errors.Is(err, ErrBadKey) {
		t.Fatalf("backend multipart into restricted/blobs/ = %v, want ErrBadKey", err)
	}
}

// A backend without multipart support makes the router answer UNAVAILABLE,
// as core answers for a store without the interface.
func TestLevelRouterMultipartUnsupported(t *testing.T) {
	fs, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := newLevelRouter(core.DefaultLevelConfig(), plainStore{fs}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.CreateMultipart(context.Background(), "staging/d_x/u_1")
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.Unavailable {
		t.Fatalf("create on a backend without multipart = %v, want UNAVAILABLE", err)
	}
	if p, err := r.ListMultipartUploads(context.Background(), "staging/", "", ""); err != nil || len(p.Uploads) != 0 {
		t.Fatalf("list = %+v, %v", p, err)
	}
}

// A level that shares the main backend under a key prefix: its uploads are
// listed once, with router keys, never as the main route's (review of the
// router's multipart methods).
func TestLevelRouterMultipartSharedBackend(t *testing.T) {
	fs, _ := newSignedFS(t, time.Now)
	r, err := newLevelRouter(core.DefaultLevelConfig(), fs, map[core.Level]LevelRoute{2: {Prefix: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	k2, kMain := "staging/l2/d_s/u_1", "staging/d_s/u_2"
	id2, err := r.CreateMultipart(ctx, k2)
	if err != nil {
		t.Fatal(err)
	}
	idMain, err := r.CreateMultipart(ctx, kMain)
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"", "staging/", "staging/l2", "p/"} {
		p, err := r.ListMultipartUploads(ctx, prefix, "", "")
		if err != nil {
			t.Fatalf("list %q: %v", prefix, err)
		}
		var got []string
		for _, u := range p.Uploads {
			got = append(got, u.Key+"#"+u.ID)
		}
		var want []string
		switch prefix {
		case "", "staging/":
			want = []string{kMain + "#" + idMain, k2 + "#" + id2}
		case "staging/l2":
			want = []string{k2 + "#" + id2}
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("list %q = %v, want %v", prefix, got, want)
		}
	}
}

// A level's key prefix may not start with blobs/ or staging/, and a prefix
// ending inside the level segment does not narrow the listing to one level.
func TestLevelRouterPrefixRules(t *testing.T) {
	fs, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"blobs", "blobs/l1", "staging", "staging/x"} {
		if _, err := newLevelRouter(core.DefaultLevelConfig(), fs, map[core.Level]LevelRoute{2: {Prefix: p}}); err == nil {
			t.Fatalf("prefix %q accepted", p)
		}
	}
	r, err := newLevelRouter(core.DefaultLevelConfig(), fs, map[core.Level]LevelRoute{2: {Prefix: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(r.routesFor("staging/l2/")); n != 1 {
		t.Fatalf("routes for staging/l2/ = %d, want 1", n)
	}
	if n := len(r.routesFor("staging/l2")); n < 2 {
		t.Fatalf("routes for staging/l2 = %d: it also matches staging/l20...", n)
	}
}

var testPlan = PartPlan{Size: 10, PartSize: 7, Count: 2, Last: 3}

var testParts = []string{"abcdefg", "hij"}

// Signed part URLs of FS backends go through LevelRouter.Handler to the
// FSStore of the upload's level: a level dir's URLs carry its "@l{n}"
// segment and its own secret, so a part URL of one level cannot write
// through another level's handler, and the parts land in that level's
// directory only.
func TestLevelRouterMultipartHandler(t *testing.T) {
	ctx := context.Background()
	mainDir, restricted := t.TempDir(), t.TempDir()
	r, _ := newFSRouter(t, threeLevels(map[core.Level]LevelStorage{
		0: {Prefix: "pub"},
		2: {Dir: restricted},
	}), mainDir)
	plan := testPlan
	f := func(root, k string) string { return filepath.Join(root, filepath.FromSlash(k)) }

	upload := func(key string) []SignedPart {
		t.Helper()
		id, err := r.CreateMultipart(ctx, key)
		if err != nil {
			t.Fatalf("create %s: %v", key, err)
		}
		var sps []SignedPart
		for n := 1; n <= plan.Count; n++ {
			sp := mustSign(t, r, key, id, plan, n, plan.PartLen(n))
			if s := putPart(t, sp, strings.NewReader(testParts[n-1])); s != http.StatusOK {
				t.Fatalf("%s part %d through the router's handler: HTTP %d", key, n, s)
			}
			sps = append(sps, sp)
		}
		if err := FinishMultipart(ctx, r, key, id, plan); err != nil {
			t.Fatalf("finish %s: %v", key, err)
		}
		return sps
	}

	k2 := StagingLevelKey(2, "d_h", "u_1")
	sp2 := upload(k2)
	if !strings.Contains(sp2[0].URL, "/_objects/@l2/") {
		t.Fatalf("level 2 part URL %s, want the level dir's @l2 segment", sp2[0].URL)
	}
	if got := fileBytes(t, f(restricted, k2)); string(got) != "abcdefghij" {
		t.Fatalf("level 2 object = %q", got)
	}
	noFile(t, f(mainDir, k2))

	k0 := StagingLevelKey(0, "d_h", "u_2")
	sp0 := upload(k0)
	if strings.Contains(sp0[0].URL, "/@") || !strings.Contains(sp0[0].URL, "/_objects/pub/staging/l0/") {
		t.Fatalf("level 0 part URL %s, want the main handler under the level's prefix", sp0[0].URL)
	}
	if got := fileBytes(t, f(mainDir, "pub/"+k0)); string(got) != "abcdefghij" {
		t.Fatalf("level 0 object = %q", got)
	}

	kLegacy := StagingKey("d_h", "u_3")
	upload(kLegacy)
	if got := fileBytes(t, f(mainDir, kLegacy)); string(got) != "abcdefghij" {
		t.Fatalf("pre-level staging object = %q", got)
	}

	// A level 2 part URL moved to the main handler (or to a segment no
	// level dir has) is refused: the main directory's secret does not sign
	// it, and an unknown segment has no handler.
	k2b := StagingLevelKey(2, "d_h", "u_4")
	id, err := r.CreateMultipart(ctx, k2b)
	if err != nil {
		t.Fatal(err)
	}
	sp := mustSign(t, r, k2b, id, plan, 1, plan.PartLen(1))
	moved := sp
	moved.URL = strings.Replace(sp.URL, "/_objects/@l2/", "/_objects/", 1)
	if s := putPart(t, moved, strings.NewReader(testParts[0])); s != http.StatusForbidden && s != http.StatusNotFound {
		t.Fatalf("level 2 part URL on the main handler: HTTP %d, want 403 or 404", s)
	}
	moved.URL = strings.Replace(sp.URL, "/_objects/@l2/", "/_objects/@l1/", 1)
	if s := putPart(t, moved, strings.NewReader(testParts[0])); s != http.StatusNotFound {
		t.Fatalf("part URL with a segment no level dir has: HTTP %d, want 404", s)
	}
	if pp, err := r.ListParts(ctx, k2b, id, 0); err != nil || len(pp.Parts) != 0 {
		t.Fatalf("parts after refused PUTs = %+v, %v", pp, err)
	}
	if s := putPart(t, sp, strings.NewReader(testParts[0])); s != http.StatusOK {
		t.Fatalf("level 2 part URL as signed: HTTP %d", s)
	}
	if pp, err := r.ListParts(ctx, k2b, id, 0); err != nil || len(pp.Parts) != 1 {
		t.Fatalf("parts after the signed PUT = %+v, %v", pp, err)
	}
}

// S3: CreateMultipart goes to the bucket of the upload's level with that
// level's SSE headers, so the staged object is encrypted like the level's
// blobs; single-PUT staging objects get the same encryption.
func TestLevelRouterMultipartSSE(t *testing.T) {
	ctx := context.Background()
	f, srv := newFakeS3(t)
	f.addBucket("hum-restricted")
	mainCfg := S3Config{Endpoint: srv.URL, Bucket: f.bucket, AccessKeyID: f.creds.accessKey, SecretKey: f.creds.secretKey, Now: f.now}
	r, err := OpenLevelRouter(threeLevels(map[core.Level]LevelStorage{
		0: {SSE: SSES3},
		2: {Bucket: "hum-restricted", SSE: SSEKMS, KMSKeyID: "key-1", Prefix: "r"},
	}), MainBackend{S3: &mainCfg})
	if err != nil {
		t.Fatal(err)
	}
	plan := testPlan

	type want struct {
		bucket, key, sse, kms string
	}
	k2, k0, k1, kLegacy := StagingLevelKey(2, "d_e", "u_1"), StagingLevelKey(0, "d_e", "u_2"), StagingLevelKey(1, "d_e", "u_3"), StagingKey("d_e", "u_4")
	cases := []struct {
		key string
		w   want
	}{
		{k2, want{"hum-restricted", "r/" + k2, SSEKMS, "key-1"}},
		{k0, want{f.bucket, k0, SSES3, ""}},
		{k1, want{f.bucket, k1, "", ""}},
		{kLegacy, want{f.bucket, kLegacy, "", ""}},
	}
	for _, c := range cases {
		key, w := c.key, c.w
		id, err := r.CreateMultipart(ctx, key)
		if err != nil {
			t.Fatalf("create %s: %v", key, err)
		}
		f.mu.Lock()
		u := f.uploads[id]
		if u == nil || u.bucket != w.bucket || u.key != w.key {
			f.mu.Unlock()
			t.Fatalf("%s: upload %+v, want %s/%s", key, u, w.bucket, w.key)
		}
		if got := u.create.Header.Get("X-Amz-Server-Side-Encryption"); got != w.sse {
			t.Errorf("%s: CreateMultipartUpload sse header %q, want %q", key, got, w.sse)
		}
		if got := u.create.Header.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"); got != w.kms {
			t.Errorf("%s: CreateMultipartUpload kms key header %q, want %q", key, got, w.kms)
		}
		f.mu.Unlock()
		for n := 1; n <= plan.Count; n++ {
			if s := putPart(t, mustSign(t, r, key, id, plan, n, plan.PartLen(n)), strings.NewReader(testParts[n-1])); s != http.StatusOK {
				t.Fatalf("%s part %d: HTTP %d", key, n, s)
			}
		}
		if err := FinishMultipart(ctx, r, key, id, plan); err != nil {
			t.Fatalf("finish %s: %v", key, err)
		}
		f.mu.Lock()
		got := string(f.bucketObjects(w.bucket)[w.key])
		sse, written := f.sse[w.bucket+"/"+w.key]
		_, inMain := f.objects[key]
		f.mu.Unlock()
		if got != "abcdefghij" {
			t.Errorf("%s: object in %s/%s = %q", key, w.bucket, w.key, got)
		}
		wantSSE := w.sse
		if w.kms != "" {
			wantSSE += "|" + w.kms
		}
		if !written || sse != wantSSE {
			t.Errorf("%s: completed object sse %q (recorded %v), want %q", key, sse, written, wantSSE)
		}
		if w.bucket != f.bucket && inMain {
			t.Errorf("%s: object also in the main bucket", key)
		}
		if b := mustRead(t)(r.Get(ctx, key)); string(b) != "abcdefghij" {
			t.Errorf("%s: read back %q", key, b)
		}
	}

	// The level 2 upload lists with its router key, from its own bucket.
	k := StagingLevelKey(2, "d_e", "u_5")
	id, err := r.CreateMultipart(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.ListMultipartUploads(ctx, "staging/", "", "")
	if err != nil || len(p.Uploads) != 1 || p.Uploads[0].Key != k || p.Uploads[0].ID != id {
		t.Fatalf("router list = %+v, %v", p, err)
	}
	if err := r.AbortMultipart(ctx, k, id); err != nil {
		t.Fatal(err)
	}

	// A staging object written with one PUT is encrypted the same way.
	single := StagingLevelKey(2, "d_e", "u_6")
	if err := r.Put(ctx, single, 2, strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.sse["hum-restricted/r/"+single]; got != SSEKMS+"|key-1" {
		t.Errorf("single-PUT staging object sse %q", got)
	}
}
