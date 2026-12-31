package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// 0015 (D56) adds oidc_exchanges.awaiting_confirm and return_to with their
// CHECK, nothing else; Down is the schema before Up.
func TestMigrate0015UpDownUp(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)
	if err := store.MigrateUpTo(ctx, db.Pool, 14); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if err := store.MigrateUpTo(ctx, db.Pool, 15); err != nil {
		t.Fatalf("up to 15: %v", err)
	}
	up := schemaShape(t, db)
	for _, want := range []string{
		"column oidc_exchanges.awaiting_confirm boolean",
		"column oidc_exchanges.return_to text",
		"constraint oidc_exchanges.oidc_exchanges_confirm CHECK",
	} {
		if !hasLine(up, want) {
			t.Errorf("after up: no line starting with %q", want)
		}
	}
	onlyBefore, onlyUp := shapeDiff(before, up)
	for _, l := range onlyBefore {
		t.Errorf("0015 Up removed or changed: %s", l)
	}
	for _, l := range onlyUp {
		if !strings.Contains(l, "awaiting_confirm") && !strings.Contains(l, "return_to") && !strings.Contains(l, "oidc_exchanges_confirm") {
			t.Errorf("0015 Up added something else: %s", l)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	// Waiting rows need their return_to.
	const ins = `INSERT INTO oidc_exchanges (code_sha256, exchange_challenge, client, issuer, subject, created_at, expires_at, awaiting_confirm, return_to)
	  VALUES ($1, 'c', 'cli', 'https://idp.example', 's', now(), now(), $2, $3)`
	if _, err := db.Pool.Exec(ctx, ins, []byte{1}, true, nil); err == nil {
		t.Error("a waiting row without return_to went in")
	}
	if _, err := db.Pool.Exec(ctx, ins, []byte{2}, true, "http://127.0.0.1:5000/cb"); err != nil {
		t.Errorf("a waiting row: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `DELETE FROM oidc_exchanges`); err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateDown(ctx, db.Pool, 14); err != nil {
		t.Fatalf("down to 14: %v", err)
	}
	if a, b := shapeDiff(before, schemaShape(t, db)); len(a)+len(b) > 0 {
		t.Fatalf("down is not the schema before up:\n-%s\n+%s", strings.Join(a, "\n-"), strings.Join(b, "\n+"))
	}
	if err := store.MigrateUpTo(ctx, db.Pool, 15); err != nil {
		t.Fatalf("up again: %v", err)
	}
}
