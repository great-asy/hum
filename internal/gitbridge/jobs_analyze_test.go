package gitbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
)

func TestAnalyzeAfter(t *testing.T) {
	var got []int
	for n := 0; n <= 5000; n++ {
		if analyzeAfter(n) {
			got = append(got, n)
		}
	}
	if want := []int{16, 64, 256, 1024, 4096}; !slices.Equal(got, want) {
		t.Fatalf("analyzeAfter fires at %v, want %v", got, want)
	}
}

// analyzeStore records when the Runner asks for fresh statistics, and how
// many commits the job had recorded by then.
type analyzeStore struct {
	*MemJobStore
	id   string
	at   []int
	fail bool
}

func (s *analyzeStore) AnalyzeImport(ctx context.Context) error {
	j, err := s.MemJobStore.GetJob(ctx, s.id)
	if err != nil {
		return err
	}
	var p ImportProgress
	if err := json.Unmarshal(j.Progress, &p); err != nil {
		return err
	}
	s.at = append(s.at, p.Done)
	if s.fail {
		return errors.New("analyze refused")
	}
	return nil
}

// An import job refreshes statistics after the 16th and 64th commit it
// appends (#283), and an AnalyzeImport error does not fail the job.
func TestRunnerImportAnalyzesAsItGrows(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", fail), func(t *testing.T) {
			src := newTestRepo(t)
			for i := 0; i < 70; i++ {
				src.write(fmt.Sprintf("d%d/f.txt", i%7), fmt.Sprintf("v%d\n", i))
				src.commit(fmt.Sprintf("c%d", i))
			}
			fc := newFakeCore()
			fc.addRepo("hum")
			store := &analyzeStore{MemJobStore: NewMemJobStore(), fail: fail}
			r := newRunner(t, fc, store)
			j, err := r.StartImport(context.Background(), admin, "hum", ImportParams{RemoteURL: src.dir})
			if err != nil {
				t.Fatal(err)
			}
			store.id = j.ID
			if ran, err := r.RunOnce(context.Background()); !ran || err != nil {
				t.Fatalf("RunOnce %v %v", ran, err)
			}
			got, _ := store.GetJob(context.Background(), j.ID)
			var res ImportResult
			if err := json.Unmarshal(got.Result, &res); err != nil || got.State != JobSucceeded || res.CommitsImported != 70 {
				t.Fatalf("job %+v result %s", got, got.Result)
			}
			if !slices.Equal(store.at, []int{16, 64}) {
				t.Fatalf("AnalyzeImport after commits %v, want [16 64]", store.at)
			}
		})
	}
}
