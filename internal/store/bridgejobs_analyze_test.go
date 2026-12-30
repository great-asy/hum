package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// AnalyzeImport refreshes the planner's row counts of the tables an import
// fills (#283), on the schema the pool uses; every table it names exists.
func TestJobStoreAnalyzeImport(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	var s gitbridge.JobStore = store.NewJobStore(db.Pool, time.Minute)
	sa, ok := s.(gitbridge.StatsAnalyzer)
	if !ok {
		t.Fatal("store.JobStore is not a gitbridge.StatsAnalyzer")
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO paths (path, is_dir, parent_id, name, name_fold, depth)
		SELECT '/f' || i, false, (SELECT path_id FROM paths WHERE path = '/'), 'f' || i, 'f' || i, 1
		FROM generate_series(1, 500) AS i`); err != nil {
		t.Fatal(err)
	}
	reltuples := func() float64 {
		t.Helper()
		var n float64
		if err := db.Pool.QueryRow(ctx, `SELECT reltuples FROM pg_class WHERE oid = 'paths'::regclass`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := reltuples(); n >= 501 {
		t.Fatalf("paths reltuples %v before ANALYZE; the test needs stale statistics", n)
	}
	if err := sa.AnalyzeImport(ctx); err != nil {
		t.Fatal(err)
	}
	if n := reltuples(); n != 501 {
		t.Fatalf("paths reltuples %v after AnalyzeImport, want 501", n)
	}
	var analyzed int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema() AND c.relname = ANY($1) AND c.reltuples >= 0`,
		[]string{"paths", "path_versions", "dir_versions", "pruned_ranges", "changesets", "changeset_files", "blobs", "git_map", "git_commits"}).Scan(&analyzed); err != nil {
		t.Fatal(err)
	}
	if analyzed != 9 {
		t.Fatalf("%d of the 9 import tables have statistics after AnalyzeImport", analyzed)
	}
}
