package pgcore

import (
	"context"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Reading and opening drafts on the green line (8.1, 7.2, D44 decision 2):
// "main-green/<repo>" is main@N of that repo's pointers row, and plain
// "main-green" is the green line of the repo the call's paths lie in.

// greenNotFound is the answer for a green line that has not moved yet, and
// for a repo that does not exist or that the key cannot see: the same
// answer, so it does not tell whether the repo exists (D44).
func greenNotFound(repo string) error {
	return withDetails(cerrf(apierr.NotFound, "%s%s has not moved yet (no version has passed every green check)", core.GreenVersionPrefix, repo),
		map[string]any{"kind": "pointer", "id": core.GreenVersionPrefix + repo})
}

// greenSeqOf reads repo r's main-green; NOT_FOUND before its first move.
func (s *Service) greenSeqOf(ctx context.Context, tx q, r repoRow) (int64, error) {
	var seq int64
	err := tx.QueryRow(ctx, `SELECT seq FROM pointers WHERE repo_id = $1 AND name = $2`, r.id, core.PointerMainGreen).Scan(&seq)
	if isNoRows(err) {
		return 0, greenNotFound(r.name)
	}
	if err != nil {
		return 0, internal(err, "read green line")
	}
	return seq, nil
}

// greenVersion resolves "main-green/<name>" for a reader: a repo the key
// cannot see is NOT_FOUND exactly like a missing one (as GET /pointers).
func (s *Service) greenVersion(ctx context.Context, tx q, c core.Caller, name string) (int64, error) {
	repos, err := s.loadRepos(ctx, tx)
	if err != nil {
		return 0, err
	}
	var r *repoRow
	for i := range repos {
		if repos[i].name == name {
			r = &repos[i]
		}
	}
	if r == nil {
		return 0, greenNotFound(name)
	}
	ra, err := s.readAuthOn(ctx, tx, c)
	if err != nil {
		return 0, err
	}
	if !ra.repoVisible(r.prefix) {
		return 0, greenNotFound(name)
	}
	return s.greenSeqOf(ctx, tx, *r)
}

// greenSpecFor turns a green version given with paths into
// "main-green/<repo>": plain "main-green" takes the repo every path lies
// in (INVALID_ARGUMENT when they span repos or lie in none), and
// "main-green/<repo>" must hold every path (INVALID_ARGUMENT otherwise: a
// repo's green line only vouches for that repo's paths). Other versions,
// and calls without paths, come back unchanged.
func greenSpecFor(repos []repoRow, spec, field string, paths []string) (string, error) {
	if len(paths) == 0 {
		return spec, nil
	}
	switch {
	case spec == core.PointerMainGreen:
		r := repoOf(repos, paths[0])
		for _, p := range paths {
			if x := repoOf(repos, p); x == nil || r == nil || x.id != r.id {
				return "", badField(field, "main-green is the green line of one repo; the paths do not all lie in one repo (use main-green/<repo>)")
			}
		}
		return core.GreenVersionPrefix + r.name, nil
	case strings.HasPrefix(spec, core.GreenVersionPrefix):
		// Decided on the name alone, so the answer does not tell whether
		// the repo exists.
		prefix := "/" + strings.TrimPrefix(spec, core.GreenVersionPrefix) + "/"
		for _, p := range paths {
			if !strings.HasPrefix(p, prefix) {
				return "", badField(field, spec+" only covers paths under "+prefix+"; "+p+" is outside it")
			}
		}
	}
	return spec, nil
}

func isGreenSpec(spec string) bool {
	return spec == core.PointerMainGreen || strings.HasPrefix(spec, core.GreenVersionPrefix)
}

// resolveFor is resolve for a call that carries paths (ReadFiles, ListTree,
// History, Diff with a prefix, copy sources, GET /retention): it accepts
// plain "main-green" (read.go).
func (s *Service) resolveFor(ctx context.Context, tx q, c core.Caller, spec string, paths []string) (core.ResolvedVersion, *draftRow, error) {
	if !isGreenSpec(spec) || len(paths) == 0 {
		return s.resolve(ctx, tx, c, spec)
	}
	repos, err := s.loadRepos(ctx, tx)
	if err != nil {
		return core.ResolvedVersion{Requested: spec}, nil, err
	}
	g, err := greenSpecFor(repos, spec, "version", paths)
	if err != nil {
		return core.ResolvedVersion{Requested: spec}, nil, err
	}
	rv, d, err := s.resolve(ctx, tx, c, g)
	rv.Requested = spec
	return rv, d, err
}
