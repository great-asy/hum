package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0010UpDownUp: 0010 applies on the schema of every migration
// before it (up to 9), only adds its three indexes, its Down puts the
// schema back exactly as it was, and it applies again after that.
func TestMigrate0010UpDownUp(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)
	if err := store.MigrateUpTo(ctx, db.Pool, 9); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email, kind, paths, ops, issued_by, agent_session, created_at)
	          VALUES ('k_1', '\x01'::bytea, 'user:a', 'A', 'a@example.com', 3, '{/}', '{read,write}', 'user:a', 's_1', now())`); err != nil {
		t.Fatal(err)
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 10); err != nil {
		t.Fatalf("up to 10: %v", err)
	}
	up := schemaShape(t, db)
	for name, def := range map[string]string{
		"audit_session":     "audit_log USING btree (agent_session, principal, id) WHERE (agent_session IS NOT NULL)",
		"revisions_session": "draft_revisions USING btree (agent_session, author) WHERE (agent_session IS NOT NULL)",
		"outbox_draft":      "outbox USING btree (draft_id, event_id) WHERE (draft_id IS NOT NULL)",
	} {
		found := false
		for _, l := range up {
			if strings.HasPrefix(l, "index "+name+" ") && strings.HasSuffix(l, def) {
				found = true
			}
		}
		if !found {
			t.Errorf("after up: no index %s on %s", name, def)
		}
	}
	onlyBefore, onlyUp := shapeDiff(before, up)
	if len(onlyBefore) > 0 {
		t.Errorf("0010 Up removed or changed:\n  %s", strings.Join(onlyBefore, "\n  "))
	}
	if len(onlyUp) != 3 {
		t.Errorf("0010 Up added %d lines, want the 3 indexes:\n  %s", len(onlyUp), strings.Join(onlyUp, "\n  "))
	}
	if t.Failed() {
		t.FailNow()
	}

	if err := store.MigrateDown(ctx, db.Pool, 9); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after down", before, schemaShape(t, db))
	var keys int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM access_keys`).Scan(&keys); err != nil || keys != 1 {
		t.Fatalf("access_keys after down = %d, %v", keys, err)
	}
	if err := store.MigrateUpTo(ctx, db.Pool, 10); err != nil {
		t.Fatalf("up again: %v", err)
	}
	sameShape(t, "after up again", up, schemaShape(t, db))
}
