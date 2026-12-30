package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0012UpDownUp: 0012 applies on the schema of every migration
// before it, only adds approvals, rejects rows the checks forbid, its Down
// puts the schema back exactly as it was, and it applies again after that.
func TestMigrate0012UpDownUp(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)
	exec := func(sql string, args ...any) error {
		t.Helper()
		_, err := db.Pool.Exec(ctx, sql, args...)
		return err
	}
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if err := exec(sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 11); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if hasLine(before, "table approvals ") {
		t.Fatal("approvals exists before 0012")
	}
	mustExec(`INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, rev, state, owner, key_id, last_active_at, expires_at, created_at, updated_at)
	          VALUES ('d_1', 1, 0, 1, 1, 1, 'user:a', 'k_1', now(), now() + interval '14 days', now(), now())`)

	if err := store.MigrateUpTo(ctx, db.Pool, 12); err != nil {
		t.Fatalf("up to 12: %v", err)
	}
	up := schemaShape(t, db)
	for _, want := range []string{
		"table approvals -- Review decisions on files of a draft revision",
		"column approvals.approval_id text NOT NULL -- 'ap_' + ULID.",
		"column approvals.files jsonb NOT NULL -- JSON object {path: ",
		"column approvals.decision smallint NOT NULL -- 1 approve, 2 request changes.",
		"constraint approvals.approvals_pkey PRIMARY KEY (approval_id)",
	} {
		if !hasLine(up, want) {
			t.Errorf("after up: no line starting with %q", want)
		}
	}
	onlyBefore, onlyUp := shapeDiff(before, up)
	if len(onlyBefore) > 0 {
		t.Errorf("0012 Up removed or changed:\n  %s", strings.Join(onlyBefore, "\n  "))
	}
	for _, l := range onlyUp {
		if !strings.Contains(l, "approvals") {
			t.Errorf("0012 Up added outside approvals: %s", l)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	const cols = `approval_id, draft_id, rev, reviewer, key_id, reviewer_kind, decision, files, created_at`
	mustExec(`INSERT INTO approvals (` + cols + `) VALUES ('ap_1', 'd_1', 1, 'user:b', 'k_2', 1, 1, '{"/hum/a.go": "sha256:00", "/hum/b.go": null}', now())`)
	for _, bad := range []struct{ what, sql, want string }{
		{"rev 0", `INSERT INTO approvals (` + cols + `) VALUES ('ap_2', 'd_1', 0, 'user:b', 'k_2', 1, 1, '{"/a": null}', now())`, "check constraint"},
		{"an unknown reviewer kind", `INSERT INTO approvals (` + cols + `) VALUES ('ap_2', 'd_1', 1, 'user:b', 'k_2', 3, 1, '{"/a": null}', now())`, "check constraint"},
		{"an unknown decision", `INSERT INTO approvals (` + cols + `) VALUES ('ap_2', 'd_1', 1, 'user:b', 'k_2', 1, 0, '{"/a": null}', now())`, "check constraint"},
		{"no files", `INSERT INTO approvals (` + cols + `) VALUES ('ap_2', 'd_1', 1, 'user:b', 'k_2', 1, 1, '{}', now())`, "check constraint"},
		{"files as an array", `INSERT INTO approvals (` + cols + `) VALUES ('ap_2', 'd_1', 1, 'user:b', 'k_2', 1, 1, '["/a"]', now())`, "check constraint"},
		{"a draft that does not exist", `INSERT INTO approvals (` + cols + `) VALUES ('ap_2', 'd_2', 1, 'user:b', 'k_2', 1, 1, '{"/a": null}', now())`, "foreign key"},
	} {
		if err := exec(bad.sql); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s: %v; want a %s violation", bad.what, err, bad.want)
		}
	}

	if err := store.MigrateDown(ctx, db.Pool, 11); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after down", before, schemaShape(t, db))
	if err := store.MigrateUpTo(ctx, db.Pool, 12); err != nil {
		t.Fatalf("up again: %v", err)
	}
	sameShape(t, "after up again", up, schemaShape(t, db))
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM approvals`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("approvals after up again = %d, %v", n, err)
	}
}
