package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0011UpDownUp: 0011 applies on the schema of every migration
// before it (up to 10), only adds threads, comments and version_notes, its
// CHECKs hold, its Down puts the schema back exactly as it was, and it
// applies again after that.
func TestMigrate0011UpDownUp(t *testing.T) {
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
	isNew := func(l string) bool {
		for _, tbl := range []string{"threads", "comments", "version_notes"} {
			if strings.Contains(l, tbl) {
				return true
			}
		}
		return false
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 10); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	for _, tbl := range []string{"threads", "comments", "version_notes"} {
		if hasLine(before, "table "+tbl+" ") {
			t.Fatalf("%s exists before 0011", tbl)
		}
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 11); err != nil {
		t.Fatalf("up to 11: %v", err)
	}
	up := schemaShape(t, db)
	for _, want := range []string{
		"table threads -- Discussion threads (D51)",
		"table comments -- Comments of a thread (D51)",
		"table version_notes -- Notes on main@seq about prefix (D51)",
		"column threads.anchor_kind smallint NOT NULL -- 1 draft",
		"column threads.paths text[] NOT NULL -- What visibility is decided on",
		"column threads.state smallint NOT NULL DEFAULT 1 -- 1 open, 2 resolved.",
		"column comments.posted_on text -- ",
		"column version_notes.prefix text NOT NULL -- ",
		"constraint threads.threads_pkey PRIMARY KEY (thread_id)",
		"constraint threads.threads_draft_id_fkey FOREIGN KEY (draft_id) REFERENCES drafts(draft_id)",
		"constraint threads.threads_ref_id_fkey FOREIGN KEY (ref_id) REFERENCES refs(ref_id)",
		"constraint comments.comments_thread_id_fkey FOREIGN KEY (thread_id) REFERENCES threads(thread_id)",
		"index threads_draft ",
		"index threads_path ",
		"index threads_activity ",
		"index comments_thread ",
		"index version_notes_seq ",
		"index version_notes_prefix ",
	} {
		if !hasLine(up, want) {
			t.Errorf("after up: no line starting with %q", want)
		}
	}
	// Up only adds, and only to its three tables.
	onlyBefore, onlyUp := shapeDiff(before, up)
	if len(onlyBefore) > 0 {
		t.Errorf("0011 Up removed or changed:\n  %s", strings.Join(onlyBefore, "\n  "))
	}
	for _, l := range onlyUp {
		if !isNew(l) {
			t.Errorf("0011 Up added outside threads, comments, version_notes: %s", l)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	// Rows of each anchor kind, a comment and a note go in.
	const actor = `{"principal": "user:a"}`
	mustExec(`INSERT INTO threads (thread_id, anchor_kind, ref_id, seq, path, blob, line_from, line_to, paths, principal, actor, created_at, last_activity_at)
	          VALUES ('th_1', 2, 1, 0, '/a.md', '\x01'::bytea, 1, 2, '{/a.md}', 'user:a', $1::jsonb, now(), now())`, actor)
	mustExec(`INSERT INTO threads (thread_id, anchor_kind, ref_id, seq, path, paths, principal, actor, created_at, last_activity_at)
	          VALUES ('th_2', 3, 1, 0, '/kb/', '{/kb/}', 'user:a', $1::jsonb, now(), now())`, actor)
	mustExec(`INSERT INTO threads (thread_id, anchor_kind, path, paths, state, principal, actor, resolved_actor, resolved_at, created_at, last_activity_at)
	          VALUES ('th_3', 4, '/kb/', '{/kb/}', 2, 'user:a', $1::jsonb, $1::jsonb, now(), now(), now())`, actor)
	mustExec(`INSERT INTO comments (comment_id, thread_id, principal, actor, body, posted_on, created_at)
	          VALUES ('cm_1', 'th_1', 'user:a', $1::jsonb, 'hello', 'main@0', now())`, actor)
	mustExec(`UPDATE comments SET body = '', deleted_at = now(), deleted_by = 'user:a' WHERE comment_id = 'cm_1'`)
	mustExec(`INSERT INTO version_notes (note_id, seq, prefix, body, principal, actor, created_at)
	          VALUES ('vn_1', 0, '/kb/', 'note', 'user:a', $1::jsonb, now())`, actor)

	for _, bad := range []struct{ what, sql, want string }{
		{"a thread id without th_", `INSERT INTO threads (thread_id, anchor_kind, path, paths, principal, actor, created_at, last_activity_at)
		    VALUES ('x_1', 4, '/kb/', '{/kb/}', 'user:a', '{}'::jsonb, now(), now())`, "violates check constraint"},
		{"an unknown anchor kind", `INSERT INTO threads (thread_id, anchor_kind, path, paths, principal, actor, created_at, last_activity_at)
		    VALUES ('th_9', 5, '/kb/', '{/kb/}', 'user:a', '{}'::jsonb, now(), now())`, "violates check constraint"},
		{"a draft anchor without draft_id", `INSERT INTO threads (thread_id, anchor_kind, paths, principal, actor, created_at, last_activity_at)
		    VALUES ('th_9', 1, '{/kb/}', 'user:a', '{}'::jsonb, now(), now())`, "violates check constraint"},
		{"a line anchor without blob", `INSERT INTO threads (thread_id, anchor_kind, ref_id, seq, path, line_from, line_to, paths, principal, actor, created_at, last_activity_at)
		    VALUES ('th_9', 2, 1, 0, '/a.md', 1, 2, '{/a.md}', 'user:a', '{}'::jsonb, now(), now())`, "violates check constraint"},
		{"a line anchor with lines reversed", `INSERT INTO threads (thread_id, anchor_kind, ref_id, seq, path, blob, line_from, line_to, paths, principal, actor, created_at, last_activity_at)
		    VALUES ('th_9', 2, 1, 0, '/a.md', '\x01'::bytea, 3, 2, '{/a.md}', 'user:a', '{}'::jsonb, now(), now())`, "violates check constraint"},
		{"a version anchor without seq", `INSERT INTO threads (thread_id, anchor_kind, path, paths, principal, actor, created_at, last_activity_at)
		    VALUES ('th_9', 3, '/kb/', '{/kb/}', 'user:a', '{}'::jsonb, now(), now())`, "violates check constraint"},
		{"resolved without resolved_at", `UPDATE threads SET state = 2 WHERE thread_id = 'th_2'`, "violates check constraint"},
		{"resolved_at on an open thread", `UPDATE threads SET resolved_at = now() WHERE thread_id = 'th_2'`, "violates check constraint"},
		{"a deleted comment with a body", `UPDATE comments SET body = 'back' WHERE comment_id = 'cm_1'`, "violates check constraint"},
		{"deleted_at without deleted_by", `INSERT INTO comments (comment_id, thread_id, principal, actor, body, deleted_at, created_at)
		    VALUES ('cm_2', 'th_1', 'user:a', '{}'::jsonb, '', now(), now())`, "violates check constraint"},
		{"a comment on no thread", `INSERT INTO comments (comment_id, thread_id, principal, actor, body, created_at)
		    VALUES ('cm_3', 'th_404', 'user:a', '{}'::jsonb, 'x', now())`, "violates foreign key constraint"},
		{"a thread on no draft", `INSERT INTO threads (thread_id, anchor_kind, draft_id, paths, principal, actor, created_at, last_activity_at)
		    VALUES ('th_9', 1, 'd_404', '{/kb/}', 'user:a', '{}'::jsonb, now(), now())`, "violates foreign key constraint"},
		{"an empty note", `INSERT INTO version_notes (note_id, seq, prefix, body, principal, actor, created_at)
		    VALUES ('vn_2', 0, '/kb/', '', 'user:a', '{}'::jsonb, now())`, "violates check constraint"},
	} {
		if err := exec(bad.sql); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s: %v; want %q", bad.what, err, bad.want)
		}
	}

	// Down drops the three tables with their rows and leaves the schema as
	// before.
	if err := store.MigrateDown(ctx, db.Pool, 10); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after down", before, schemaShape(t, db))

	if err := store.MigrateUpTo(ctx, db.Pool, 11); err != nil {
		t.Fatalf("up again: %v", err)
	}
	sameShape(t, "after up again", up, schemaShape(t, db))
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM threads) + (SELECT count(*) FROM comments) + (SELECT count(*) FROM version_notes)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows after up again = %d, %v", n, err)
	}
}
