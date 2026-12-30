package api

import (
	"net/http"

	"github.com/airingursb/hum/internal/core"
)

// GET /blame (v0.3, D55): which version last changed each line of a file.

type wireBlameRange struct {
	Start int    `json:"start"`
	Count int    `json:"count"`
	Seq   *int64 `json:"seq"`
}

type wireBlameChangeset struct {
	Seq       int64          `json:"seq"`
	Kind      string         `json:"kind"`
	Message   string         `json:"message"`
	CreatedAt string         `json:"created_at"`
	By        wireProvenance `json:"by"`
	DraftID   *string        `json:"draft_id"`
}

type wireBlame struct {
	Path           string               `json:"path"`
	Ref            string               `json:"ref"`
	Seq            int64                `json:"seq"`
	Blob           string               `json:"blob"`
	LineCount      int                  `json:"line_count"`
	Ranges         []wireBlameRange     `json:"ranges"`
	Changesets     []wireBlameChangeset `json:"changesets"`
	StoppedAt      *int64               `json:"stopped_at"`
	StoppedBecause *string              `json:"stopped_because"`
}

func (rc *reqCtx) blameFile() (int, any, error) {
	q := rc.r.URL.Query()
	path, err := required(q, "path")
	if err != nil {
		return 0, nil, err
	}
	depth, err := intParam(q, "depth", core.DefaultBlameDepth, 1, core.MaxBlameDepth)
	if err != nil {
		return 0, nil, err
	}
	res, err := rc.s.core.Blame(rc.r.Context(), rc.caller, core.BlameRequest{Version: refParam(q, "ref"), Path: path, Depth: depth})
	if err != nil {
		return 0, nil, err
	}
	setVersionHeaders(rc.w, res.Version)
	return http.StatusOK, toBlame(res), nil
}

func toBlame(r core.BlameResult) wireBlame {
	out := wireBlame{
		Path:       r.Path,
		Ref:        versionRef(r.Version),
		Seq:        r.Version.Seq,
		Blob:       hashStr(r.Blob),
		LineCount:  r.LineCount,
		Ranges:     make([]wireBlameRange, 0, len(r.Ranges)),
		Changesets: make([]wireBlameChangeset, 0, len(r.Changesets)),
	}
	for _, g := range r.Ranges {
		w := wireBlameRange{Start: g.Start, Count: g.Count}
		if g.Seq != 0 {
			seq := g.Seq
			w.Seq = &seq
		}
		out.Ranges = append(out.Ranges, w)
	}
	for _, cs := range r.Changesets {
		out.Changesets = append(out.Changesets, wireBlameChangeset{Seq: cs.Seq, Kind: changesetKindStr(cs.Kind), Message: cs.Message,
			CreatedAt: timeStr(cs.CreatedAt), By: toProvenance(cs.By), DraftID: strPtr(cs.DraftID)})
	}
	if r.StoppedBecause != "" {
		at, why := r.StoppedAt, string(r.StoppedBecause)
		out.StoppedAt, out.StoppedBecause = &at, &why
	}
	return out
}
