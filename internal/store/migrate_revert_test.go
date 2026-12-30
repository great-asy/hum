package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0013UpDownUp: 0013 (D54) only adds drafts.reverts_seq and
// changesets.reverts_seq with their CHECKs, its Down puts the schema back
// exactly as it was (at 0012, #293's approvals), and it applies again after
// that.
func TestMigrate0013UpDownUp(t *testing.T) {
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

	if err := store.MigrateUpTo(ctx, db.Pool, 12); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if err := store.MigrateUpTo(ctx, db.Pool, 13); err != nil {
		t.Fatalf("up to 13: %v", err)
	}
	up := schemaShape(t, db)
	for _, want := range []string{
		"column drafts.reverts_seq bigint",
		"column changesets.reverts_seq bigint",
		"constraint drafts.drafts_reverts_seq CHECK",
		"constraint changesets.changesets_reverts_seq CHECK",
	} {
		if !hasLine(up, want) {
			t.Errorf("after up: no line starting with %q", want)
		}
	}
	onlyBefore, onlyUp := shapeDiff(before, up)
	for _, l := range onlyBefore {
		// 0013 rewrites the comment on changesets.kind; nothing else may go.
		if !strings.HasPrefix(l, "column changesets.kind ") {
			t.Errorf("0013 Up removed or changed: %s", l)
		}
	}
	for _, l := range onlyUp {
		if !strings.Contains(l, "reverts_seq") && !strings.HasPrefix(l, "column changesets.kind ") {
			t.Errorf("0013 Up added something else: %s", l)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	// The CHECKs: a revert changeset names what it takes back, an earlier
	// version of main; only normal drafts carry reverts_seq.
	const cs = `INSERT INTO changesets (ref_id, seq, hash, parent_hash, kind, message, author, author_name, author_email, actor_kind, file_count, created_at, reverts_seq)
	  VALUES (1, $1, $2, '\x00'::bytea, $3, 'm', 'user:a', 'A', 'a@example.com', 1, 0, now(), $4)`
	mustExec(cs, 1, []byte{1}, 1, nil)
	mustExec(cs, 2, []byte{2}, 2, 1)
	if err := exec(cs, 3, []byte{3}, 2, nil); err == nil {
		t.Error("kind 2 without reverts_seq went in")
	}
	if err := exec(cs, 3, []byte{3}, 2, 3); err == nil {
		t.Error("a changeset reverting itself went in")
	}
	if err := exec(cs, 3, []byte{3}, 2, 0); err == nil {
		t.Error("reverts_seq 0 went in")
	}
	const dr = `INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, state, owner, key_id, kind, last_active_at, expires_at, created_at, updated_at, reverts_seq)
	  VALUES ($1, 1, 1, 3, 1, 'user:a', 'k_1', $2, now(), now(), now(), now(), $3)`
	mustExec(dr, "d_1", 1, 1)
	mustExec(dr, "d_2", 1, nil)
	if err := exec(dr, "d_3", 2, 1); err == nil {
		t.Error("a temporary draft with reverts_seq went in")
	}
	if err := exec(dr, "d_4", 1, 0); err == nil {
		t.Error("draft reverts_seq 0 went in")
	}
	mustExec(`DELETE FROM drafts`)
	mustExec(`DELETE FROM changesets`)

	if err := store.MigrateDown(ctx, db.Pool, 12); err != nil {
		t.Fatalf("down to 12: %v", err)
	}
	if a, b := shapeDiff(before, schemaShape(t, db)); len(a)+len(b) > 0 {
		t.Fatalf("down is not the schema before up:\n-%s\n+%s", strings.Join(a, "\n-"), strings.Join(b, "\n+"))
	}
	if err := store.MigrateUpTo(ctx, db.Pool, 13); err != nil {
		t.Fatalf("up again: %v", err)
	}
}
