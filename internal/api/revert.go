package api

import (
	"context"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
)

// POST /revert (v0.3, D54): a draft owned by the caller that takes back a
// version of main. The HTTP layer checks x-hum-ops (write) and the shape of
// RevertRequest; which files, permissions on them, retention and the sync
// are core's (core.Reverter).

// reverterOf returns c's revert surface, or nil when the core was built
// without it; the route then answers 503 UNAVAILABLE (featureOff).
func reverterOf(c Core) core.Reverter {
	r, _ := c.(core.Reverter)
	return r
}

type revertReq struct {
	Version *string  `json:"version"`
	Paths   []string `json:"paths"`
	Title   *string  `json:"title"`
	Ticket  string   `json:"ticket"`
}

func (rc *reqCtx) revertChangeset() (writeOp, error) {
	if rc.s.reverter == nil {
		return writeOp{}, featureOff("revert")
	}
	var req revertReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Version == nil || *req.Version == "" {
		return writeOp{}, badArg("version is required")
	}
	if req.Paths != nil && len(req.Paths) == 0 {
		return writeOp{}, badArg("paths, when given, must name at least one file")
	}
	if len(req.Paths) > core.MaxRevertPaths {
		return writeOp{}, badArg("at most " + strconv.Itoa(core.MaxRevertPaths) + " paths")
	}
	in := core.RevertRequest{Version: *req.Version, Paths: req.Paths, Ticket: req.Ticket}
	if req.Title != nil {
		if *req.Title == "" {
			return writeOp{}, badArg("title, when given, must not be empty")
		}
		if utf8.RuneCountInString(*req.Title) > MaxTitleLen {
			return writeOp{}, badArg("title is longer than 200 characters")
		}
		in.Title = *req.Title
	}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.reverter.Revert(ctx, rc.caller, in)
		},
		wire: wireAs(func(d core.Draft) any { return toDraft(d, true) }),
	}, nil
}

// mainVersionPtr is "main@N" for N > 0, nil for 0 (Draft.reverts,
// Changeset.reverts).
func mainVersionPtr(n int64) *string {
	if n <= 0 {
		return nil
	}
	s := "main@" + strconv.FormatInt(n, 10)
	return &s
}
