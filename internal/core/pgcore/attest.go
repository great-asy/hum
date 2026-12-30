package pgcore

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// Verification evidence and the green line (6.3, 6.6, 7.10, 14.6, 14.7,
// DECISIONS D44): core.Attestations, core.Pointers and core.GreenJobs on
// migration 0005's attestations and pointers tables.

var (
	_ core.Attestations = (*Service)(nil)
	_ core.Pointers     = (*Service)(nil)
	_ core.GreenJobs    = (*Service)(nil)
)

// GreenLeaseName is the leases row the green-advance job holds (7.10).
const GreenLeaseName = "green-advance"

// mainSeqRE is the only version POST/GET /attestations take: main@N.
var mainSeqRE = regexp.MustCompile(`^main@([0-9]+)$`)

func badField(field, msg string) error {
	return withDetails(cerr(apierr.InvalidArgument, msg), map[string]any{"field": field})
}

// selfReported is the D44 rule: person and session keys report checks they
// ran themselves; service and build keys are CI.
func selfReported(c core.Caller) bool {
	return c.Kind == core.KeyPerson || c.Kind == core.KeySession
}

// attestInput is the part of both write requests checked the same way.
type attestInput struct {
	check    string
	status   core.AttestStatus
	watch    []string
	viewHash *core.Hash
	url      string
	summary  string
	// draftPaths is the draft's scope and changed files (draft evidence
	// only): the event carries them so only keys that may see the draft
	// hear of it (attesterSeesDraft).
	draftPaths []string
}

// attesterSeesDraft is who may attest a draft: a key whose paths cover,
// and whose level and agent condition admit, the draft's whole scope and
// every file it changed (canSeeDraftPaths without the owner and merge
// rules: CI service keys are neither). Anyone else gets NOT_FOUND, as for
// GET /drafts/{id}/attestations, so a draft id outside the key's reach
// does not answer differently from one that does not exist.
func (s *Service) attesterSeesDraft(ctx context.Context, tx q, c core.Caller, d draftRow, files []string) (bool, error) {
	all := append(slices.Clone(d.scope), files...)
	for _, p := range all {
		if !auth.Covers(c.Paths, p) {
			return false, nil
		}
	}
	ra, err := s.readAuthOn(ctx, tx, c)
	if err != nil {
		return false, err
	}
	for _, p := range all {
		if !ra.levelOnly(p) {
			return false, nil
		}
	}
	return true, nil
}

// checkAttestFields validates what does not need the database.
func checkAttestFields(in attestInput) error {
	if in.check == "" || len(in.check) > core.AttestCheckNameMax || !utf8.ValidString(in.check) {
		return badField("check", "check must be 1 to 100 bytes of UTF-8")
	}
	if in.status < core.AttestPass || in.status > core.AttestSkipped {
		return badField("status", "status must be pass, fail, error or skipped")
	}
	if len(in.watch) == 0 || len(in.watch) > core.AttestWatchMax {
		return badField("watch", "watch must have 1 to 100 entries")
	}
	if utf8.RuneCountInString(in.summary) > core.AttestSummaryMax || !utf8.ValidString(in.summary) {
		return badField("summary", "summary is longer than 200 characters")
	}
	if in.url != "" {
		u, err := url.Parse(in.url)
		if len(in.url) > core.AttestURLMax || err != nil || u.Scheme == "" {
			return badField("url", "url must be an absolute URI of at most 2048 bytes")
		}
	}
	return nil
}

// normWatch normalises the watch entries (a trailing "/" is a directory
// prefix), drops duplicates and keeps the order given.
func normWatch(watch []string) ([]string, error) {
	out := make([]string, 0, len(watch))
	seen := map[string]bool{}
	for _, w := range watch {
		n, err := normPath(w, strings.HasSuffix(w, "/"))
		if err != nil {
			return nil, err
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, nil
}

// attestScope checks the caller may report on watch: op attest and key
// paths covering every entry (PATH_FORBIDDEN), every entry inside one repo
// (INVALID_ARGUMENT {field: watch}), and readable by level and agent
// condition (D43: a concealed path is NOT_FOUND). It returns that repo.
func (s *Service) attestScope(ctx context.Context, tx q, c core.Caller, watch []string) (repoRow, error) {
	if d := auth.CheckPaths(scopeOf(c), string(core.OpAttest), watch...); d != nil {
		return repoRow{}, denied(d)
	}
	repos, err := s.loadRepos(ctx, tx)
	if err != nil {
		return repoRow{}, err
	}
	if err := requireRepos(repos, watch); err != nil {
		return repoRow{}, err
	}
	r := repoOf(repos, watch[0])
	for _, w := range watch[1:] {
		if repoOf(repos, w).id != r.id {
			return repoRow{}, badField("watch", "watch entries must all lie in one repo")
		}
	}
	ra, err := s.readAuthOn(ctx, tx, c)
	if err != nil {
		return repoRow{}, err
	}
	for _, w := range watch {
		if err := s.attestDeny(c, w, ra.path(w)); err != nil {
			return repoRow{}, err
		}
	}
	return *r, nil
}

// attestDeny is writeDeny for the attest writes: "Writes are never
// concealed" (openapi, D43 Q6), so a watch entry the key may not read is
// 403 PATH_FORBIDDEN (need attest) on every level, never NOT_FOUND;
// need_level, path_level and the agent reason only off concealed levels.
func (s *Service) attestDeny(c core.Caller, p string, d core.Decision) error {
	err := s.writeDeny(c, p, d)
	var ce *core.Error
	if errors.As(err, &ce) {
		if det, ok := ce.Details.(*core.PathForbiddenDetails); ok {
			det.Need = core.OpAttest
			ce.Message = strings.Replace(ce.Message, " cannot write ", " cannot attest ", 1)
		}
	}
	return err
}

// watchMatch splits watch entries into exact file paths and LIKE patterns
// for directory prefixes.
func watchMatch(watch []string) (files, likes []string) {
	files, likes = []string{}, []string{}
	for _, w := range watch {
		if strings.HasSuffix(w, "/") {
			likes = append(likes, likePrefix(w))
		} else {
			files = append(files, w)
		}
	}
	return files, likes
}

func underWatch(watch []string, p string) bool {
	for _, w := range watch {
		if w == p || (strings.HasSuffix(w, "/") && strings.HasPrefix(p, w)) {
			return true
		}
	}
	return false
}

// viewFiles lists the files of a view under watch with their content
// hashes (14.6): the line's files at the view's version, a file pruned by
// retention with the hash it had then, and for a draft view its overlay
// (deletes drop the file).
func (s *Service) viewFiles(ctx context.Context, tx q, v *view, watch []string) ([]core.ViewFile, error) {
	files, likes := watchMatch(watch)
	got := map[string]core.Hash{}
	rows, err := tx.Query(ctx, `SELECT p.path, pv.blob FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
	 WHERE pv.ref_id = $1 AND pv.from_seq <= $2 AND (pv.to_seq IS NULL OR pv.to_seq > $2) AND NOT p.is_dir
	   AND (p.path = ANY($3) OR p.path LIKE ANY($4))`, v.rv.RefID, v.rv.Seq, files, likes)
	if err != nil {
		return nil, internal(err, "read checked files")
	}
	for rows.Next() {
		var p string
		var b []byte
		if err := rows.Scan(&p, &b); err != nil {
			rows.Close()
			return nil, internal(err, "scan checked file")
		}
		got[p] = mustHash(b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read checked files")
	}
	rows, err = tx.Query(ctx, `SELECT p.path, cf.new_blob FROM pruned_ranges pr JOIN paths p ON p.path_id = pr.path_id
	  LEFT JOIN LATERAL (SELECT f.new_blob FROM changeset_files f
	     WHERE f.path_id = pr.path_id AND f.ref_id = pr.ref_id AND f.seq <= $2 ORDER BY f.seq DESC LIMIT 1) cf ON true
	 WHERE pr.ref_id = $1 AND pr.from_seq <= $2 AND pr.to_seq > $2 AND NOT p.is_dir
	   AND (p.path = ANY($3) OR p.path LIKE ANY($4))`, v.rv.RefID, v.rv.Seq, files, likes)
	if err != nil {
		return nil, internal(err, "read pruned checked files")
	}
	for rows.Next() {
		var p string
		var b []byte
		if err := rows.Scan(&p, &b); err != nil {
			rows.Close()
			return nil, internal(err, "scan pruned checked file")
		}
		if _, ok := got[p]; !ok && b != nil {
			got[p] = mustHash(b)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read pruned checked files")
	}
	for p, o := range v.byPath {
		if !underWatch(watch, p) {
			continue
		}
		if o.newBlob == nil {
			delete(got, p)
		} else {
			got[p] = *o.newBlob
		}
	}
	out := make([]core.ViewFile, 0, len(got))
	for p, b := range got {
		out = append(out, core.ViewFile{Path: p, Blob: b})
	}
	return out, nil
}

func (s *Service) checkViewHash(ctx context.Context, tx q, v *view, watch []string, want *core.Hash) error {
	if want == nil {
		return nil
	}
	files, err := s.viewFiles(ctx, tx, v, watch)
	if err != nil {
		return err
	}
	if core.ViewHashOf(files) != *want {
		return badField("view_hash", "view_hash is not the hash of the checked content under watch")
	}
	return nil
}

// AttestDraft implements core.Attestations.
func (s *Service) AttestDraft(ctx context.Context, c core.Caller, req core.AttestDraftRequest) (core.Attestation, error) {
	out, err := s.attestDraft(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "attestation.add", "draft/"+req.DraftID+"@r"+strconv.Itoa(req.Rev), req.Idem, err)
	}
	return out, err
}

func (s *Service) attestDraft(ctx context.Context, c core.Caller, req core.AttestDraftRequest) (core.Attestation, error) {
	in := attestInput{check: req.Check, status: req.Status, watch: req.Watch, viewHash: req.ViewHash, url: req.URL, summary: req.Summary}
	var out core.Attestation
	if d := auth.CheckOp(scopeOf(c), string(core.OpAttest)); d != nil {
		return out, denied(d)
	}
	if req.Rev < 1 {
		return out, badField("rev", "rev must be 1 or more")
	}
	if err := checkAttestFields(in); err != nil {
		return out, err
	}
	watch, err := normWatch(req.Watch)
	if err != nil {
		return out, err
	}
	in.watch = watch
	now := s.now()
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		r, err := s.attestScope(ctx, tx, c, watch)
		if err != nil {
			return err
		}
		d, err := s.loadDraft(ctx, tx, req.DraftID, false)
		if err != nil {
			return err
		}
		files, err := s.draftPaths(ctx, tx, d.id)
		if err != nil {
			return err
		}
		if ok, err := s.attesterSeesDraft(ctx, tx, c, d, files); err != nil {
			return err
		} else if !ok {
			return cerrf(apierr.NotFound, "draft %s not found", req.DraftID)
		}
		in.draftPaths = append(slices.Clone(d.scope), files...)
		if d.state >= core.DraftMerged {
			return closedErr(d)
		}
		if req.Rev > d.rev {
			return cerrf(apierr.NotFound, "draft %s has no revision %d (current %d)", d.id, req.Rev, d.rev)
		}
		baseSeq, err := s.baseSeqAtRev(ctx, tx, d, req.Rev)
		if err != nil {
			return err
		}
		if req.ViewHash != nil {
			rv := core.ResolvedVersion{Requested: "draft/" + d.id, Kind: core.VersionDraftRev, Ref: "main", RefID: d.refID, Seq: baseSeq, DraftID: d.id, DraftRev: req.Rev}
			v, err := s.draftView(ctx, tx, rv, d, req.Rev)
			if err != nil {
				return err
			}
			if err := s.checkViewHash(ctx, tx, v, watch, req.ViewHash); err != nil {
				return err
			}
		}
		out, err = s.insertAttestation(ctx, tx, st, c, now, r, &d, req.Rev, baseSeq, in, req.Idem)
		return err
	})
	if err != nil {
		return core.Attestation{}, err
	}
	return out, nil
}

// AttestVersion implements core.Attestations.
func (s *Service) AttestVersion(ctx context.Context, c core.Caller, req core.AttestVersionRequest) (core.Attestation, error) {
	out, err := s.attestVersion(ctx, c, req)
	if err != nil {
		target := "main@-"
		if n, perr := parseMainSeq(req.Version); perr == nil {
			target = "main@" + strconv.FormatInt(n, 10)
		}
		s.auditDenied(ctx, c, "attestation.add", target, req.Idem, err)
	}
	return out, err
}

func (s *Service) attestVersion(ctx context.Context, c core.Caller, req core.AttestVersionRequest) (core.Attestation, error) {
	in := attestInput{check: req.Check, status: req.Status, watch: req.Watch, viewHash: req.ViewHash, url: req.URL, summary: req.Summary}
	var out core.Attestation
	if d := auth.CheckOp(scopeOf(c), string(core.OpAttest)); d != nil {
		return out, denied(d)
	}
	n, err := parseMainSeq(req.Version)
	if err != nil {
		return out, err
	}
	if err := checkAttestFields(in); err != nil {
		return out, err
	}
	watch, err := normWatch(req.Watch)
	if err != nil {
		return out, err
	}
	in.watch = watch
	now := s.now()
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		r, err := s.attestScope(ctx, tx, c, watch)
		if err != nil {
			return err
		}
		if err := s.mainSeqExists(ctx, tx, req.Version, n); err != nil {
			return err
		}
		if req.ViewHash != nil {
			v := &view{rv: core.ResolvedVersion{Kind: core.VersionRefSeq, Ref: "main", RefID: mainRefID, Seq: n}}
			if err := s.checkViewHash(ctx, tx, v, watch, req.ViewHash); err != nil {
				return err
			}
		}
		out, err = s.insertAttestation(ctx, tx, st, c, now, r, nil, 0, n, in, req.Idem)
		return err
	})
	if err != nil {
		return core.Attestation{}, err
	}
	return out, nil
}

func parseMainSeq(version string) (int64, error) {
	m := mainSeqRE.FindStringSubmatch(version)
	if m == nil {
		return 0, badField("version", "version must be main@N")
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, badField("version", "version must be main@N")
	}
	// main@0 is the empty line before the first changeset: there is
	// nothing to check there, and no green line can point at it.
	if n < 1 {
		return 0, badField("version", "version must be main@N with N >= 1 (main@0 is the empty line)")
	}
	return n, nil
}

func (s *Service) mainSeqExists(ctx context.Context, tx q, version string, n int64) error {
	var headSeq int64
	if err := tx.QueryRow(ctx, `SELECT head_seq FROM refs WHERE ref_id = $1`, mainRefID).Scan(&headSeq); err != nil {
		return internal(err, "read main head")
	}
	if n > headSeq {
		return cerrf(apierr.NotFound, "version %s does not exist (head is main@%d)", version, headSeq)
	}
	return nil
}

func attestSubjectStr(k core.AttestSubject) string {
	switch k {
	case core.AttestDraftRev:
		return "draft_rev"
	case core.AttestRefSeq:
		return "ref_seq"
	case core.AttestMergeView:
		return "merge_view"
	}
	return ""
}

func attestStatusStr(st core.AttestStatus) string {
	switch st {
	case core.AttestPass:
		return "pass"
	case core.AttestFail:
		return "fail"
	case core.AttestError:
		return "error"
	case core.AttestSkipped:
		return "skipped"
	}
	return ""
}

// insertAttestation writes the row, the attestation.added event, the
// attestation.add audit entry and the idempotency record (7.10 "写入事务").
// d is nil for a main version.
func (s *Service) insertAttestation(ctx context.Context, tx pgx.Tx, st *txState, c core.Caller, now time.Time, r repoRow,
	d *draftRow, rev int, baseSeq int64, in attestInput, idem *core.Idempotency) (core.Attestation, error) {
	a := core.Attestation{
		ID: s.ids.New("at"), Subject: core.AttestRefSeq, Repo: r.name, Ref: "main", BaseSeq: baseSeq,
		Check: in.check, Watch: in.watch, Status: in.status, ViewHash: in.viewHash, Reporter: c.Principal, KeyID: c.KeyID,
		SelfReported: selfReported(c), URL: in.url, Summary: in.summary, CreatedAt: now, Current: true,
	}
	refID := mainRefID
	var draftID *string
	var draftRev *int
	target := "main@" + strconv.FormatInt(baseSeq, 10)
	if d != nil {
		a.Subject, a.DraftID, a.DraftRev, a.Current = core.AttestDraftRev, d.id, rev, rev == d.rev
		refID, draftID, draftRev = d.refID, &d.id, &rev
		target = "draft/" + d.id + "@r" + strconv.Itoa(rev)
		name, err := s.refName(ctx, tx, refID)
		if err != nil {
			return a, err
		}
		a.Ref = name
	}
	if _, err := tx.Exec(ctx, `INSERT INTO attestations (attestation_id, subject_kind, repo_id, draft_id, draft_rev, ref_id, base_seq,
	    check_name, watch_prefixes, status, view_hash, reporter, key_id, self_reported, url, summary, created_at)
	  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
		a.ID, int16(a.Subject), r.id, draftID, draftRev, refID, baseSeq, a.Check, a.Watch, int16(a.Status), hashBytes(a.ViewHash),
		a.Reporter, a.KeyID, a.SelfReported, nullStr(a.URL), nullStr(a.Summary), now); err != nil {
		return a, internal(err, "insert attestation")
	}
	var draft any
	// The event's paths are watch and, for a draft, its scope and changed
	// files: the event filter delivers attestation.added only to keys that
	// may read every one of them (store.visibleTo), so a key that could
	// not see the draft (GET /drafts/{id}/attestations) does not learn its
	// id from the event either.
	evPaths := slices.Clone(a.Watch)
	for _, p := range in.draftPaths {
		if !slices.Contains(evPaths, p) {
			evPaths = append(evPaths, p)
		}
	}
	ev := outboxEvent{typ: core.EventAttestationAdded, refID: refID, paths: evPaths}
	if d != nil {
		draft = map[string]any{"id": d.id, "rev": rev}
		ev.draftID = d.id
	}
	ev.payload = map[string]any{"attestation_id": a.ID, "subject": attestSubjectStr(a.Subject), "repo": a.Repo, "draft": draft,
		"ref": a.Ref, "base_seq": a.BaseSeq, "check": a.Check, "status": attestStatusStr(a.Status), "self_reported": a.SelfReported,
		"url": wStr(a.URL), "watch": a.Watch}
	if err := s.emit(ctx, tx, st, c, now, ev); err != nil {
		return a, err
	}
	if err := saveIdem(ctx, tx, idem, a, nil); err != nil {
		return a, err
	}
	ar := auditFor(c, now, "attestation.add", target, idem)
	ar.Detail = map[string]any{"attestation_id": a.ID, "repo": a.Repo, "check": a.Check, "status": attestStatusStr(a.Status),
		"self_reported": a.SelfReported}
	if _, err := appendAudit(ctx, tx, ar); err != nil {
		return a, err
	}
	return a, nil
}

const attestationColumns = `a.attestation_id, a.subject_kind, r.name, a.draft_id, a.draft_rev, a.ref_id, a.base_seq, a.check_name,
	a.watch_prefixes, a.status, a.view_hash, a.reporter, a.key_id, a.self_reported, a.url, a.summary, a.created_at`

func scanAttestation(row scanner) (core.Attestation, int16, error) {
	var a core.Attestation
	var subject, status, refID int16
	var draftID, url, summary *string
	var draftRev *int32
	var vh []byte
	err := row.Scan(&a.ID, &subject, &a.Repo, &draftID, &draftRev, &refID, &a.BaseSeq, &a.Check, &a.Watch, &status, &vh,
		&a.Reporter, &a.KeyID, &a.SelfReported, &url, &summary, &a.CreatedAt)
	if err != nil {
		return a, 0, err
	}
	a.Subject, a.Status, a.DraftID, a.URL, a.Summary = core.AttestSubject(subject), core.AttestStatus(status), strOr(draftID), strOr(url), strOr(summary)
	if draftRev != nil {
		a.DraftRev = int(*draftRev)
	}
	a.ViewHash = toHash(vh)
	a.CreatedAt = a.CreatedAt.UTC()
	return a, refID, nil
}

func (s *Service) queryAttestations(ctx context.Context, tx q, where string, args ...any) ([]core.Attestation, error) {
	rows, err := tx.Query(ctx, `SELECT `+attestationColumns+` FROM attestations a JOIN repos r ON r.repo_id = a.repo_id WHERE `+where+
		` ORDER BY a.created_at DESC, a.attestation_id DESC`, args...)
	if err != nil {
		return nil, internal(err, "list attestations")
	}
	var out []core.Attestation
	var refIDs []int16
	for rows.Next() {
		a, refID, err := scanAttestation(rows)
		if err != nil {
			rows.Close()
			return nil, internal(err, "scan attestation")
		}
		out = append(out, a)
		refIDs = append(refIDs, refID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, internal(err, "list attestations")
	}
	names := map[int16]string{}
	for i := range out {
		name, ok := names[refIDs[i]]
		if !ok {
			if name, err = s.refName(ctx, tx, refIDs[i]); err != nil {
				return nil, err
			}
			names[refIDs[i]] = name
		}
		out[i].Ref = name
	}
	return out, nil
}

// DraftAttestations implements core.Attestations.
func (s *Service) DraftAttestations(ctx context.Context, c core.Caller, req core.DraftAttestationsRequest) ([]core.Attestation, error) {
	if err := needRead(c); err != nil {
		return nil, err
	}
	if req.Rev < 0 {
		return nil, badField("rev", "rev must be 1 or more")
	}
	d, err := s.visibleDraft(ctx, s.pool, c, req.DraftID)
	if err != nil {
		return nil, err
	}
	var out []core.Attestation
	if req.All {
		out, err = s.queryAttestations(ctx, s.pool, `a.draft_id = $1`, d.id)
	} else {
		rev := req.Rev
		if rev == 0 {
			rev = d.rev
		}
		if rev > d.rev {
			return nil, cerrf(apierr.NotFound, "draft %s has no revision %d (current %d)", d.id, rev, d.rev)
		}
		out, err = s.queryAttestations(ctx, s.pool, `a.draft_id = $1 AND a.draft_rev = $2`, d.id, rev)
	}
	if err != nil {
		return nil, err
	}
	open := d.state < core.DraftMerged
	for i := range out {
		out[i].Current = open && out[i].DraftRev == d.rev
	}
	if out == nil {
		out = []core.Attestation{}
	}
	return out, nil
}

// VersionAttestations implements core.Attestations.
func (s *Service) VersionAttestations(ctx context.Context, c core.Caller, req core.VersionAttestationsRequest) ([]core.Attestation, error) {
	if err := needRead(c); err != nil {
		return nil, err
	}
	n, err := parseMainSeq(req.Version)
	if err != nil {
		return nil, err
	}
	if len(req.Check) > core.AttestCheckNameMax {
		return nil, badField("check", "check must be 1 to 100 bytes")
	}
	if err := s.mainSeqExists(ctx, s.pool, req.Version, n); err != nil {
		return nil, err
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return nil, err
	}
	where, args := `a.subject_kind = 2 AND a.ref_id = $1 AND a.base_seq = $2`, []any{mainRefID, n}
	if req.Check != "" {
		where += ` AND a.check_name = $3`
		args = append(args, req.Check)
	}
	all, err := s.queryAttestations(ctx, s.pool, where, args...)
	if err != nil {
		return nil, err
	}
	out := []core.Attestation{}
	for _, a := range all {
		ok := true
		for _, w := range a.Watch {
			if !ra.path(w).OK {
				ok = false
				break
			}
		}
		if ok {
			a.Current = true
			out = append(out, a)
		}
	}
	return out, nil
}

// ---------- pointers ----------

type pointerReason struct {
	Attestations []string `json:"attestations"`
}

// ListPointers implements core.Pointers.
func (s *Service) ListPointers(ctx context.Context, c core.Caller, repo string) ([]core.Pointer, error) {
	if err := needRead(c); err != nil {
		return nil, err
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return nil, err
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	visible := map[int16]bool{}
	found := false
	for _, r := range repos {
		if repo != "" && r.name != repo {
			continue
		}
		if ra.repoVisible(r.prefix) {
			visible[r.id] = true
			found = true
		}
	}
	if repo != "" && !found {
		// Missing and unreadable repos get the same answer (D44 decision 2).
		return nil, cerrf(apierr.NotFound, "repo %s not found", repo)
	}
	rows, err := s.pool.Query(ctx, `SELECT p.repo_id, r.name, p.name, p.kind, p.ref_id, p.seq, p.moved_by, p.reason, p.moved_at
	  FROM pointers p JOIN repos r ON r.repo_id = p.repo_id ORDER BY r.name, p.name`)
	if err != nil {
		return nil, internal(err, "list pointers")
	}
	defer rows.Close()
	out := []core.Pointer{}
	var refIDs []int16
	for rows.Next() {
		var p core.Pointer
		var repoID, kind, refID int16
		var reason []byte
		if err := rows.Scan(&repoID, &p.Repo, &p.Name, &kind, &refID, &p.Seq, &p.MovedBy, &reason, &p.MovedAt); err != nil {
			return nil, internal(err, "scan pointer")
		}
		if !visible[repoID] {
			continue
		}
		p.Kind, p.MovedAt = core.PointerKind(kind), p.MovedAt.UTC()
		var pr pointerReason
		if len(reason) > 0 {
			if err := json.Unmarshal(reason, &pr); err != nil {
				return nil, internal(err, "decode pointer reason")
			}
		}
		p.Attestations = nonNilStrings(pr.Attestations)
		out = append(out, p)
		refIDs = append(refIDs, refID)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err, "list pointers")
	}
	rows.Close()
	for i := range out {
		if out[i].Ref, err = s.refName(ctx, s.pool, refIDs[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---------- green-advance job ----------

// interval is a closed range of main versions.
type interval struct{ from, to int64 }

// passRange is one CI pass and the versions it is valid on.
type passRange struct {
	interval
	id string
}

// AdvanceGreen implements core.GreenJobs (7.10, 14.7, D44).
func (s *Service) AdvanceGreen(ctx context.Context, run core.GreenRun) (core.GreenReport, error) {
	run.Now = run.Now.UTC().Truncate(time.Microsecond)
	if run.Now.IsZero() {
		run.Now = s.now()
	}
	if run.LeaseTTL <= 0 {
		run.LeaseTTL = core.RetentionLeaseTTL
	}
	var rep core.GreenReport
	err := s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		rep = core.GreenReport{}
		tag, err := tx.Exec(ctx, `UPDATE leases SET until = $3, version = version + 1 WHERE name = $1 AND holder = $2`,
			GreenLeaseName, run.Holder, run.Now.Add(run.LeaseTTL))
		if err != nil {
			return internal(err, "renew green-advance lease")
		}
		if tag.RowsAffected() != 1 {
			return core.ErrGreenLeaseLost
		}
		var headSeq int64
		if err := tx.QueryRow(ctx, `SELECT head_seq FROM refs WHERE ref_id = $1`, mainRefID).Scan(&headSeq); err != nil {
			return internal(err, "read main head")
		}
		repos, err := s.loadRepos(ctx, tx)
		if err != nil {
			return err
		}
		sort.Slice(repos, func(i, j int) bool { return repos[i].id < repos[j].id })
		var green []repoRow
		var cfgs []core.ReviewConfig
		for _, r := range repos {
			cfg, ok, bad, blob, err := s.reviewConfigAt(ctx, tx, r, headSeq)
			if err != nil {
				return err
			}
			if bad != nil {
				rep.Repos = append(rep.Repos, core.GreenRepoReport{Repo: r.name, ConfigInvalid: true, ConfigError: bad.Error(), ConfigBlob: blob})
				continue
			}
			if !ok || len(cfg.GreenChecks) == 0 {
				continue
			}
			green, cfgs = append(green, r), append(cfgs, cfg)
		}
		// First every repo is planned without a lock: any committed event
		// wakes the job, most rounds move nothing, and those take no row
		// lock. Then the repos rows of the repos whose plan moves, FOR NO
		// KEY UPDATE, in repo_id order and before any write: a prune batch
		// holds its repo's row FOR SHARE and reads the pointer as a
		// protected version, so a move waits for the batch, and a batch
		// that starts later waits for the move and then keeps the new
		// green version (D44 decision 7). One statement before the audit
		// and outbox writes, in the order ReclaimBlobs takes them, so no
		// batch can wait on this transaction while holding a row it needs.
		// FOR NO KEY UPDATE does not block inserts that reference the repo.
		// Each of those repos is planned again under the lock (a batch
		// that committed meanwhile may have pruned the planned version, a
		// fail may have come in) and moves only if that plan still moves.
		plans := make([]greenPlan, len(green))
		var movers []int16
		for i, r := range green {
			if plans[i], err = s.planGreen(ctx, tx, r, cfgs[i], headSeq, false); err != nil {
				return err
			}
			if plans[i].moves() {
				movers = append(movers, r.id)
			}
		}
		if len(movers) > 0 {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM repos WHERE repo_id = ANY($1) ORDER BY repo_id FOR NO KEY UPDATE`, movers); err != nil {
				return internal(err, "lock repos")
			}
			if s.greenHook != nil {
				s.greenHook("green:locked")
			}
		}
		for i, r := range green {
			if plans[i].moves() {
				if plans[i], err = s.planGreen(ctx, tx, r, cfgs[i], headSeq, true); err != nil {
					return err
				}
				if plans[i].moves() {
					if err := s.moveGreen(ctx, tx, st, r, &plans[i], run.Now); err != nil {
						return err
					}
				}
			}
			rep.Repos = append(rep.Repos, plans[i].rr)
		}
		sort.Slice(rep.Repos, func(i, j int) bool { return rep.Repos[i].Repo < rep.Repos[j].Repo })
		return nil
	})
	if err != nil {
		return core.GreenReport{}, err
	}
	return rep, nil
}

// reviewConfigAt reads /<repo>/.hum/review.yaml at main@seq. A missing
// file is ok = false. A file that does not parse comes back as bad (the
// parser's error) with ok = false: the repo has no green checks until a
// merge fixes it, since a merge that brings a broken file in is not
// refused yet, and the caller reports it (GreenRepoReport.ConfigInvalid,
// with blob, the file's content hash).
func (s *Service) reviewConfigAt(ctx context.Context, tx q, r repoRow, seq int64) (cfg core.ReviewConfig, ok bool, bad error, blob core.Hash, err error) {
	file := r.prefix + core.HumReviewFile
	ids, err := s.pathIDsOf(ctx, tx, []string{file})
	if err != nil {
		return cfg, false, nil, blob, err
	}
	id, found := ids[file]
	if !found {
		return cfg, false, nil, blob, nil
	}
	sts, err := lineStates(ctx, tx, mainRefID, seq, []int64{id})
	if err != nil {
		return cfg, false, nil, blob, err
	}
	f, found := sts[id]
	if !found || !f.exists {
		return cfg, false, nil, blob, nil
	}
	b, _, err := s.contentOf(ctx, tx, f.blob)
	if err != nil {
		return cfg, false, nil, blob, err
	}
	cfg, perr := ReviewParser{}.Parse(r.prefix, b)
	if perr != nil {
		return core.ReviewConfig{}, false, perr, f.blob, nil
	}
	return cfg, true, nil, f.blob, nil
}

// greenPlan is where one repo's main-green would move: rr is its report
// (rr.To > rr.From when it moves), version and exists describe the
// pointers row as read, ids are the passes the new version rests on.
type greenPlan struct {
	rr      core.GreenRepoReport
	version int64
	exists  bool
	ids     []string
}

func (p greenPlan) moves() bool { return p.rr.To > p.rr.From }

// planGreen works out how far one repo's main-green can move: to the
// newest version above it on which every green check has a valid CI pass.
// It writes nothing. locked reads the pointers row FOR UPDATE, for the
// plan made under the repos row lock that moveGreen then carries out.
func (s *Service) planGreen(ctx context.Context, tx q, r repoRow, cfg core.ReviewConfig, headSeq int64, locked bool) (greenPlan, error) {
	p := greenPlan{rr: core.GreenRepoReport{Repo: r.name, Checks: len(cfg.GreenChecks)}, exists: true}
	rr := &p.rr
	sql := `SELECT seq, version FROM pointers WHERE repo_id = $1 AND name = $2`
	if locked {
		sql += ` FOR UPDATE`
	}
	var from int64
	err := tx.QueryRow(ctx, sql, r.id, core.PointerMainGreen).Scan(&from, &p.version)
	if isNoRows(err) {
		p.exists = false
	} else if err != nil {
		return p, internal(err, "read green pointer")
	}
	rr.From, rr.To = from, from
	var sets [][]interval
	var passes [][]passRange
	for _, gc := range cfg.GreenChecks {
		pr, err := s.checkRanges(ctx, tx, r, gc, from, headSeq)
		if err != nil {
			return p, err
		}
		if len(pr) == 0 {
			rr.Blocking = append(rr.Blocking, gc.Name)
		}
		passes = append(passes, pr)
		ivs := make([]interval, len(pr))
		for i, x := range pr {
			ivs[i] = x.interval
		}
		sets = append(sets, mergeIntervals(ivs))
	}
	if len(rr.Blocking) > 0 {
		return p, nil
	}
	common := sets[0]
	for _, set := range sets[1:] {
		common = intersectIntervals(common, set)
	}
	if len(common) == 0 {
		return p, nil
	}
	to, err := s.greenTarget(ctx, tx, r, common, from)
	if err != nil {
		return p, err
	}
	if to <= from {
		return p, nil
	}
	p.ids = make([]string, 0, len(passes))
	for _, pr := range passes {
		// The newest pass whose range holds the new green version.
		best := ""
		bestFrom := int64(-1)
		for _, x := range pr {
			if x.from <= to && to <= x.to && x.from > bestFrom {
				best, bestFrom = x.id, x.from
			}
		}
		p.ids = append(p.ids, best)
	}
	rr.To = to
	return p, nil
}

// moveGreen carries out a plan made under the repos row lock: the
// pointers row, a ref.green_advanced event and a pointer.move audit entry.
func (s *Service) moveGreen(ctx context.Context, tx pgx.Tx, st *txState, r repoRow, p *greenPlan, now time.Time) error {
	from, to, ids := p.rr.From, p.rr.To, p.ids
	reason, err := json.Marshal(pointerReason{Attestations: ids})
	if err != nil {
		return internal(err, "encode pointer reason")
	}
	if !p.exists {
		if _, err := tx.Exec(ctx, `INSERT INTO pointers (repo_id, name, kind, ref_id, seq, version, moved_by, reason, moved_at)
		  VALUES ($1, $2, $3, $4, $5, 0, $6, $7, $8)`, r.id, core.PointerMainGreen, int16(core.PointerGreen), mainRefID, to,
			systemCaller.Principal, reason, now); err != nil {
			return internal(err, "insert green pointer")
		}
	} else {
		tag, err := tx.Exec(ctx, `UPDATE pointers SET seq = $3, version = version + 1, moved_by = $4, reason = $5, moved_at = $6
		  WHERE repo_id = $1 AND name = $2 AND version = $7 AND seq < $3`, r.id, core.PointerMainGreen, to, systemCaller.Principal, reason, now, p.version)
		if err != nil {
			return internal(err, "move green pointer")
		}
		if tag.RowsAffected() != 1 {
			return internal(errors.New("main-green changed under the green-advance lease"), "move green pointer")
		}
	}
	p.rr.Moved = true
	if err := s.emit(ctx, tx, st, systemCaller, now, outboxEvent{typ: core.EventRefGreenAdvanced, refID: mainRefID, seq: to,
		paths: []string{r.prefix}, payload: map[string]any{"repo": r.name, "pointer": core.PointerMainGreen, "ref": "main",
			"from_seq": from, "to_seq": to, "attestations": ids}}); err != nil {
		return err
	}
	a := auditFor(systemCaller, now, "pointer.move", core.GreenVersionPrefix+r.name, nil)
	a.Detail = map[string]any{"repo": r.name, "pointer": core.PointerMainGreen, "from_seq": from, "to_seq": to, "attestations": ids}
	_, err = appendAudit(ctx, tx, a)
	return err
}

// greenTarget is the newest version in common (sorted, disjoint) above
// from that no pruned range of the repo's paths covers, or from when there
// is none. A version some prune batch already took a file of cannot be
// the green line: reads and drafts there would miss content. Prune
// batches that commit after this transaction locked the repos row see the
// new pointer and keep its version (pruneBatch).
func (s *Service) greenTarget(ctx context.Context, tx q, r repoRow, common []interval, from int64) (int64, error) {
	like := likePrefix(r.prefix)
	for i := len(common) - 1; i >= 0; i-- {
		v := common[i].to
		for v >= common[i].from && v > from {
			var lo *int64
			if err := tx.QueryRow(ctx, `SELECT min(pr.from_seq) FROM pruned_ranges pr JOIN paths p ON p.path_id = pr.path_id
			 WHERE pr.ref_id = $1 AND pr.from_seq <= $2 AND pr.to_seq > $2 AND p.path LIKE $3`, mainRefID, v, like).Scan(&lo); err != nil {
				return 0, internal(err, "read pruned ranges at green target")
			}
			if lo == nil {
				return v, nil
			}
			v = *lo - 1
		}
	}
	return from, nil
}

// checkRanges returns the CI passes of one green check and the versions in
// (from, head] each is valid on (7.10): a pass on main@p is valid from p up
// to the version before the next changeset touching the check's watch, and
// before the next version whose decisive result is fail. Per version the
// newest pass or fail decides; error and skipped are ignored.
//
// Only evidence whose watch covers every configured watch entry counts
// (greenEvidenceSQL): a pass is valid until a change under the configured
// watch, so it must have checked all of it. A key narrower than the check
// can only report on part of it (its watch must lie within the key's
// paths), and that report neither passes nor fails the check.
//
// Results older than the newest decisive one at or before from are not
// read: a pass there is valid no further than that one's (the next fail
// and the next touching changeset can only come sooner), and a fail there
// ends nothing beyond from.
func (s *Service) checkRanges(ctx context.Context, tx q, r repoRow, gc core.GreenCheck, from, headSeq int64) ([]passRange, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (a.base_seq) a.base_seq, a.status, a.attestation_id FROM attestations a
	 WHERE `+greenEvidenceSQL("a")+` AND a.base_seq <= $4
	   AND a.base_seq >= coalesce((SELECT max(b.base_seq) FROM attestations b WHERE `+greenEvidenceSQL("b")+` AND b.base_seq <= $6), 0)
	 ORDER BY a.base_seq DESC, a.created_at DESC, a.attestation_id DESC`, r.id, gc.Name, mainRefID, headSeq, gc.Watch, from)
	if err != nil {
		return nil, internal(err, "read green check results")
	}
	type result struct {
		seq  int64
		pass bool
		id   string
	}
	var res []result // newest version first
	for rows.Next() {
		var x result
		var status int16
		if err := rows.Scan(&x.seq, &status, &x.id); err != nil {
			rows.Close()
			return nil, internal(err, "scan green check result")
		}
		x.pass = core.AttestStatus(status) == core.AttestPass
		res = append(res, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read green check results")
	}
	files, likes := watchMatch(gc.Watch)
	nextFail := headSeq + 1
	var out []passRange
	for _, x := range res {
		if !x.pass {
			nextFail = x.seq
			continue
		}
		end := nextFail - 1
		var touch *int64
		if err := tx.QueryRow(ctx, `SELECT min(cf.seq) FROM changeset_files cf JOIN paths p ON p.path_id = cf.path_id
		 WHERE cf.ref_id = $1 AND cf.seq > $2 AND cf.seq <= $3 AND (p.path = ANY($4) OR p.path LIKE ANY($5))`,
			mainRefID, x.seq, end, files, likes).Scan(&touch); err != nil {
			return nil, internal(err, "read changesets under green check")
		}
		if touch != nil {
			end = *touch - 1
		}
		// Ranges only grow with the version passed on: once one ends at or
		// before the current green line, every older one does too.
		if end <= from {
			break
		}
		start := max(x.seq, from+1)
		out = append(out, passRange{interval: interval{start, end}, id: x.id})
	}
	return out, nil
}

// greenEvidenceSQL is the condition on attestations row x for a result
// that can decide green check $2 of repo $1 on line $3: on a main version,
// CI (not self-reported), pass or fail, and watch covering every entry of
// the check's configured watch $5 (an entry is covered by itself or by a
// directory prefix above it).
func greenEvidenceSQL(x string) string {
	return x + `.subject_kind = 2 AND ` + x + `.repo_id = $1 AND ` + x + `.check_name = $2 AND ` + x + `.ref_id = $3
	   AND NOT ` + x + `.self_reported AND ` + x + `.status IN (1, 2)
	   AND NOT EXISTS (SELECT 1 FROM unnest($5::text[]) w(p) WHERE NOT EXISTS (SELECT 1 FROM unnest(` + x + `.watch_prefixes) e(p)
	     WHERE e.p = w.p OR (right(e.p, 1) = '/' AND left(w.p, length(e.p)) = e.p)))`
}

// mergeIntervals sorts and joins overlapping or adjacent ranges.
func mergeIntervals(in []interval) []interval {
	in = slices.Clone(in)
	sort.Slice(in, func(i, j int) bool { return in[i].from < in[j].from })
	var out []interval
	for _, iv := range in {
		if n := len(out); n > 0 && iv.from <= out[n-1].to+1 {
			out[n-1].to = max(out[n-1].to, iv.to)
			continue
		}
		out = append(out, iv)
	}
	return out
}

// intersectIntervals intersects two sorted, disjoint range lists.
func intersectIntervals(a, b []interval) []interval {
	var out []interval
	for i, j := 0, 0; i < len(a) && j < len(b); {
		lo, hi := max(a[i].from, b[j].from), min(a[i].to, b[j].to)
		if lo <= hi {
			out = append(out, interval{lo, hi})
		}
		if a[i].to < b[j].to {
			i++
		} else {
			j++
		}
	}
	return out
}
