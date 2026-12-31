package api

import (
	"context"
	"net/http"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/oidc"
)

// deniedAuditor is implemented by pgcore.Service. A write refused by the
// route's x-hum-ops check never reaches core, which is where refusals are
// audited; this hands it back so it still leaves a result=denied entry
// (13.6) and counts in SessionCounts.Denied (D51).
type deniedAuditor interface {
	AuditDenied(ctx context.Context, c core.Caller, action, target string, err error)
}

// auditRefused records err, a refusal of route rt before core ran. Reads are
// not audited, as in core.
func (s *Server) auditRefused(r *http.Request, c core.Caller, rt route, err error) {
	a, ok := s.core.(deniedAuditor)
	if !ok || rt.write == nil {
		return
	}
	action, target := deniedAction(rt, r)
	a.AuditDenied(r.Context(), c, action, target, err)
}

// deniedAction names a refused write the way core names the write in
// audit_log (action, target), using only what the caller sent.
func deniedAction(rt route, r *http.Request) (action, target string) {
	draft := "draft/" + r.PathValue("draft_id")
	switch rt.method + " " + rt.path {
	case "POST /drafts":
		return "draft.create", "draft/-"
	case "POST /drafts/{draft_id}/changes":
		return "draft.changes", draft
	case "POST /drafts/{draft_id}/scope":
		return "draft.scope", draft
	case "POST /drafts/{draft_id}/rebase":
		return "draft.rebase", draft
	case "POST /drafts/{draft_id}/resolve":
		return "draft.resolve", draft
	case "POST /drafts/{draft_id}/merge":
		return "draft.merge", draft
	case "POST /commit":
		return "commit", "draft/-"
	case "POST /revert":
		return "changeset.revert", "main@-"
	case "POST /drafts/{draft_id}/abandon":
		return "draft.abandon", draft
	case "POST /drafts/{draft_id}/restore":
		return "draft.restore", draft
	case "POST /drafts/{draft_id}/attestations":
		return "attestation.add", draft
	case "POST /attestations":
		return "attestation.add", "main@-"
	case "POST /repos":
		return "repo.create", "repo/-"
	case "POST /imports":
		return "import.start", "repo/-"
	case "POST /admin/retention:hold":
		return "retention.hold", "repo/-"
	case "POST /admin/retention:release":
		return "retention.release", "repo/-"
	case "POST /admin/purge":
		return "blob.purge", "blob/-"
	case "POST /keys":
		return "key.issue", "key/-"
	case "DELETE /keys/{key_id}":
		return "key.revoke", "key/" + r.PathValue("key_id")
	case "DELETE /auth/oidc/bindings/{principal}":
		return oidc.UnbindAction, "principal/" + r.PathValue("principal")
	}
	return rt.method + " " + rt.path, "-"
}
