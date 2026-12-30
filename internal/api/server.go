// Package api is humd's HTTP layer (plan section 9, api/openapi.yaml): routing
// under /api/v1, request ids, key authentication, op checks, the 9.7 error
// object, idempotency (9.6, D1, D5, D21) and the JSON shapes of each
// endpoint. Business rules live in internal/core; this package only parses,
// checks the key's ops (x-hum-ops) and renders.
package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/oidc"
)

// Core is the part of core.Service the HTTP layer uses.
type Core interface {
	core.Reader
	core.Drafts
	core.Merger
	core.Committer
	core.Keys
	core.Repos
	core.Audit
	core.RetentionAdmin
	// Verification evidence and the green line (D44).
	core.Attestations
	core.Pointers
	// Levels is core.PolicyReader's level config (GET /levels).
	Levels() core.LevelConfig
	// ListReclassify is core.Reclassifier's job list (GET
	// /admin/reclassifications).
	ListReclassify(ctx context.Context, c core.Caller, req core.ListReclassifyRequest) (core.ReclassifyPage, error)
}

// Config wires a Server.
type Config struct {
	Core Core
	// Idem stores idempotency records. It must be shared by every humd
	// process (store.NewIdemStore on PG), because core writes final replies
	// to PG in the write's transaction: a per-process store would let a
	// retry on another instance run again. New panics when it is nil unless
	// MemoryIdem is set.
	Idem IdemStore
	// MemoryIdem allows a nil Idem and uses an in-memory store instead. It is
	// only correct for a single process (tests, local runs).
	MemoryIdem bool
	// IdemWait is how long a write whose Idempotency-Key is held by another
	// request still in progress waits for that request (polling the row)
	// before it answers 409 IDEM_IN_PROGRESS: when the other request
	// finishes, this one replays its result; when its process died and the
	// lease runs out, this one takes over and runs. A retry sent to another
	// instance right after a crash or a cancelled request then succeeds
	// without the client handling 409. 0 does not wait (tests);
	// DefaultIdemWait covers a whole lease.
	IdemWait time.Duration
	// Version is sent as Hum-Server-Version and in /healthz.
	Version string
	// Ready backs /readyz: each probe returns nil when its dependency is
	// reachable. nil probes count as ok.
	PingDB          func(ctx context.Context) error
	PingObjectStore func(ctx context.Context) error
	// MaxBodyBytes caps request bodies; larger ones get 413 TOO_LARGE.
	// 0 means DefaultMaxBodyBytes.
	MaxBodyBytes int64
	// Events, Webhooks and Jobs are optional features served outside core
	// (internal/events, internal/gitbridge). nil means the server was built
	// without them: their routes answer 503 UNAVAILABLE.
	Events   Events
	Webhooks Webhooks
	Jobs     Jobs
	// Activity serves GET /activity (D51). nil: Events when it implements
	// Activity too (store.EventsAPI does), else the route answers 503.
	Activity Activity
	// WebhookAllowHTTP lets POST /webhooks register http:// URLs (local
	// tests). By default only https:// is accepted (15.x, openapi
	// createWebhook). humd sets it from HUM_WEBHOOK_ALLOW_HTTP=true.
	WebhookAllowHTTP bool
	// RateLimit turns on per-key, per-session and per-person rate limits
	// (9.8, issue #83). nil leaves them off: no RateLimit-* headers and no
	// RATE_LIMITED from this layer. DefaultRateLimit has the initial
	// values.
	RateLimit *RateLimitConfig
	Now       func() time.Time
	Rand      io.Reader
	// Logger receives every 5xx with its request_id and internal cause, and
	// panics. Paths on concealed levels are written as hashes (logmask.go).
	// nil means slog.Default().
	Logger *slog.Logger
	// OIDC serves person login (/auth/oidc/*, 13.1, #266). nil: OIDC is
	// off (HUM_OIDC_ISSUER unset): GET /auth/oidc/config answers enabled:
	// false and the other three 404 OIDC_NOT_CONFIGURED.
	OIDC *oidc.Service
	// KeyOrigins fills Key.source, Key.oidc and Whoami.auth (v0.5) and
	// keeps POST /keys oidc; store.OIDCStore. nil leaves those fields out.
	KeyOrigins KeyOrigins
	// LogMaskKey keys the hashes of concealed paths in the log
	// (HMAC-SHA256, logmask.go MaskPath). humd should derive it from
	// HUM_MASTER_KEY. Empty: a random key per process, so tokens are
	// stable within the process only.
	LogMaskKey []byte
}

// DefaultMaxBodyBytes allows a large write of inline content (each item is
// at most core.InlineContentLimit decoded). Assumed; not fixed in 9.x.
const DefaultMaxBodyBytes = 32 << 20

// Server is the HTTP layer. Create it with New and serve Handler().
type Server struct {
	core     Core
	idem     IdemStore
	idemWait time.Duration
	// idemRenewEvery is how often a running write renews its placeholder:
	// a third of core.IdempotencyLease (tests shorten it).
	idemRenewEvery time.Duration
	version        string
	pingDB         func(ctx context.Context) error
	pingObj        func(ctx context.Context) error
	maxBody        int64
	now            func() time.Time
	rand           io.Reader
	log            *slog.Logger
	handler        http.Handler
	// lastPolicy is the last policy read for masking a log line, reused for
	// policyTTL and when the next read fails (logmask.go).
	lastPolicy    atomic.Pointer[cachedPolicy]
	policyTTL     time.Duration
	policyTimeout time.Duration
	// maskKey keys masked paths; maskKeyRandom says it was drawn by New
	// (no Config.LogMaskKey), which is warned about once.
	maskKey       []byte
	maskKeyRandom bool
	maskKeyWarn   sync.Once

	events   Events
	webhooks Webhooks
	jobs     Jobs
	activity Activity
	hookHTTP bool
	// sessions is Core's session surface (D51); nil when core has none
	// (sessionsOf).
	sessions core.Sessions
	// purger is Core's purge surface (13.9); nil when core has none
	// (purgerOf).
	purger core.Purger
	// discussion is Core's threads, comments and notes surface (D51); nil
	// when core has none (discussionOf).
	discussion core.Discussion
	// approvals is Core's review surface (D52); nil when core has none
	// (approvalsOf).
	approvals core.Approvals
	// reverter is Core's POST /revert (D54); nil when core has none
	// (reverterOf).
	reverter core.Reverter

	limits *rateLimit // nil: rate limiting off

	// oidc is person login (#266), nil when off; origins backs Key.source.
	oidc    *oidc.Service
	origins KeyOrigins

	// drain is cancelled by Drain: /readyz answers 503 from then on and
	// waiting GET /events calls return at once (rolling restarts).
	drain     context.Context
	stopDrain context.CancelFunc
}

// New builds a Server. It panics when cfg.Idem is nil and cfg.MemoryIdem is
// not set: that is a wiring mistake that would otherwise only show up as
// writes running twice across instances.
func New(cfg Config) *Server {
	if cfg.Idem == nil && !cfg.MemoryIdem {
		panic("api.New: Config.Idem is nil; pass a store shared by all instances (store.NewIdemStore), or set MemoryIdem for a single-process server")
	}
	s := &Server{
		core:     cfg.Core,
		idem:     cfg.Idem,
		idemWait: cfg.IdemWait,
		version:  cfg.Version,
		pingDB:   cfg.PingDB,
		pingObj:  cfg.PingObjectStore,
		maxBody:  cfg.MaxBodyBytes,
		now:      cfg.Now,
		rand:     cfg.Rand,
		log:      cfg.Logger,

		events:   cfg.Events,
		webhooks: cfg.Webhooks,
		jobs:     cfg.Jobs,
		activity: activityOf(cfg),
		hookHTTP: cfg.WebhookAllowHTTP,
		sessions: sessionsOf(cfg.Core),

		purger:        purgerOf(cfg.Core),
		discussion:    discussionOf(cfg.Core),
		approvals:     approvalsOf(cfg.Core),
		reverter:      reverterOf(cfg.Core),
		oidc:          cfg.OIDC,
		origins:       cfg.KeyOrigins,
		policyTTL:     policyCacheTTL,
		policyTimeout: policyLookupTimeout,
		maskKey:       slices.Clone(cfg.LogMaskKey),
	}
	if len(s.maskKey) == 0 {
		s.maskKey, s.maskKeyRandom = newLogMaskKey(), true
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.idem == nil {
		s.idem = NewMemIdemStore(s.now)
	}
	s.idemRenewEvery = core.IdempotencyLease / 3
	if s.maxBody <= 0 {
		s.maxBody = DefaultMaxBodyBytes
	}
	if s.rand == nil {
		s.rand = rand.Reader
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.version == "" {
		s.version = "dev"
	}
	s.limits = newRateLimit(cfg.RateLimit, s.now, s.log)
	s.drain, s.stopDrain = context.WithCancel(context.Background())
	s.handler = s.base(s.routes())
	return s
}

// Handler returns the root handler: /healthz, /readyz and /api/v1/*.
func (s *Server) Handler() http.Handler { return s.handler }

// Drain tells the server it is about to stop (SIGTERM during a rolling
// restart). From then on /readyz answers 503, so a load balancer that
// checks it stops sending new requests here, and GET /events?wait= calls
// that are waiting return what they have at once (an empty page whose
// next_after is the cursor they came with) instead of holding the process
// for up to MaxEventWait. Other requests are still served normally: the
// caller keeps the listener open for a while after Drain, then shuts the
// HTTP server down. Drain is idempotent.
func (s *Server) Drain() { s.stopDrain() }

// Draining reports whether Drain was called.
func (s *Server) Draining() bool { return s.drain.Err() != nil }

// route is one endpoint of api/openapi.yaml.
type route struct {
	method string
	path   string    // under /api/v1, as a ServeMux pattern
	ops    []core.Op // x-hum-ops, checked before core is called
	read   func(rc *reqCtx) (int, any, error)
	write  func(rc *reqCtx) (writeOp, error) // needs Idempotency-Key
	body   bool                              // read the request body (read-only POSTs); false leaves r.Body to the handler
	// Rate limiting (ratelimit_http.go): free routes cost nothing; cost,
	// when set, says what the request uses. Otherwise a read costs one
	// read_files and a write one write. Requests are admitted before their
	// body is read, unless costBody says cost needs rc.body.
	free     bool
	cost     func(rc *reqCtx) []cost
	costBody bool
	// public routes take no key (openapi security: []): the caller is not
	// authenticated and ops are not checked. Only the OIDC login routes.
	public bool
}

// writeOp is a parsed write: run calls core, wire maps its result to JSON.
type writeOp struct {
	status int
	// statusOf, when set, picks the success status from core's result
	// instead of status (uploads:start answers 200 or 201).
	statusOf func(result any) int
	run      func(ctx context.Context, idem *core.Idempotency) (any, error)
	wire     func(result any) (any, error)
	// secret is set on creates whose reply carries a secret shown once
	// (D40): the idempotency record keeps the reply without it.
	secret *secretReply
}

// reqCtx carries one authenticated request through a handler.
type reqCtx struct {
	s      *Server
	w      http.ResponseWriter
	r      *http.Request
	caller core.Caller
	ec     errorContext
	body   []byte
}

const apiPrefix = "/api/v1"

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	for _, rt := range s.table() {
		mux.Handle(rt.method+" "+apiPrefix+rt.path, s.endpoint(rt))
	}
	// Anything else under /api/v1 (or a method the path does not take) is
	// NOT_FOUND after authentication, so unauthenticated callers cannot probe
	// which routes exist.
	mux.Handle(apiPrefix+"/", s.endpoint(route{read: func(rc *reqCtx) (int, any, error) {
		return 0, nil, &core.Error{Code: apierr.NotFound, Message: "no such endpoint: " + rc.r.Method + " " + rc.r.URL.Path}
	}}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, &core.Error{Code: apierr.NotFound, Message: "no such endpoint: " + r.Method + " " + r.URL.Path}, errorContext{requestID: requestID(r.Context())})
	})
	return mux
}

func (s *Server) table() []route {
	R := []core.Op{core.OpRead}
	W := []core.Op{core.OpWrite}
	M := []core.Op{core.OpMerge}
	I := []core.Op{core.OpIssue}
	A := []core.Op{core.OpAdmin}
	T := []core.Op{core.OpAttest}
	V := []core.Op{core.OpReview}
	return []route{
		{method: "GET", path: "/refs", ops: R, read: (*reqCtx).listRefs},
		{method: "GET", path: "/tree", ops: R, read: (*reqCtx).listTree},
		{method: "GET", path: "/files", ops: R, read: (*reqCtx).readFile},
		{method: "POST", path: "/files:batchGet", ops: R, read: (*reqCtx).batchGetFiles, body: true, cost: costBatchGet, costBody: true},
		{method: "GET", path: "/changesets/{seq}", ops: R, read: (*reqCtx).getChangeset},
		{method: "GET", path: "/history", ops: R, read: (*reqCtx).fileHistory},
		// Line origins (v0.3, D55).
		{method: "GET", path: "/blame", ops: R, read: (*reqCtx).blameFile},
		{method: "GET", path: "/resolve", ops: R, read: (*reqCtx).resolveGitCommit},
		{method: "GET", path: "/diff", ops: R, read: (*reqCtx).diffVersions},
		{method: "GET", path: "/active-changes", ops: R, read: (*reqCtx).activeChanges},
		{method: "GET", path: "/retention", ops: R, read: (*reqCtx).getRetention},
		{method: "GET", path: "/levels", ops: R, read: (*reqCtx).listLevels},
		{method: "GET", path: "/pointers", ops: R, read: (*reqCtx).listPointers},

		{method: "POST", path: "/drafts", ops: W, write: (*reqCtx).openDraft},
		// Revert as a draft (v0.3, D54): core.Reverter (revert.go); 503 when
		// core has none.
		{method: "POST", path: "/revert", ops: W, write: (*reqCtx).revertChangeset},
		{method: "GET", path: "/drafts", ops: R, read: (*reqCtx).listDrafts},
		{method: "GET", path: "/drafts/{draft_id}", ops: R, read: (*reqCtx).getDraft},
		{method: "GET", path: "/drafts/{draft_id}/diff", ops: R, read: (*reqCtx).draftDiff},
		{method: "GET", path: "/drafts/{draft_id}/conflicts", ops: R, read: (*reqCtx).draftConflicts},
		{method: "POST", path: "/drafts/{draft_id}/uploads:check", ops: W, read: (*reqCtx).checkUploads, body: true},
		{method: "PUT", path: "/drafts/{draft_id}/uploads/{upload}", ops: W, read: (*reqCtx).uploadContent, cost: costUpload},
		// Multipart uploads (#85, D46; multipart.go). start charges the
		// declared size, sign one write so a paused session cannot keep
		// sending bytes; complete and DELETE are writes, GET a read.
		{method: "POST", path: "/drafts/{draft_id}/uploads:start", ops: W, write: (*reqCtx).startUpload, cost: costStartUpload, costBody: true},
		{method: "POST", path: "/drafts/{draft_id}/uploads/{upload}/sign", ops: W, read: (*reqCtx).signUploadParts, body: true, cost: costWrite},
		{method: "POST", path: "/drafts/{draft_id}/uploads/{upload}/complete", ops: W, write: (*reqCtx).completeUpload},
		{method: "GET", path: "/drafts/{draft_id}/uploads/{upload}", ops: W, read: (*reqCtx).getUpload},
		{method: "DELETE", path: "/drafts/{draft_id}/uploads/{upload}", ops: W, write: (*reqCtx).abortUpload},
		{method: "POST", path: "/drafts/{draft_id}/changes", ops: W, write: (*reqCtx).writeChanges},
		{method: "POST", path: "/drafts/{draft_id}/scope", ops: W, write: (*reqCtx).changeDraftScope},
		{method: "POST", path: "/drafts/{draft_id}/rebase", ops: W, write: (*reqCtx).rebaseDraft},
		{method: "POST", path: "/drafts/{draft_id}/resolve", ops: W, write: (*reqCtx).resolveConflicts},
		{method: "POST", path: "/drafts/{draft_id}/merge", ops: M, write: (*reqCtx).mergeDraft, cost: costMerge},
		{method: "POST", path: "/commit", ops: []core.Op{core.OpWrite, core.OpMerge}, write: (*reqCtx).commit, cost: costMerge},
		{method: "POST", path: "/drafts/{draft_id}/abandon", ops: W, write: (*reqCtx).abandonDraft},
		{method: "POST", path: "/drafts/{draft_id}/restore", ops: W, write: (*reqCtx).restoreDraft},

		// Verification evidence (D44).
		{method: "POST", path: "/drafts/{draft_id}/attestations", ops: T, write: (*reqCtx).attestDraft},
		{method: "GET", path: "/drafts/{draft_id}/attestations", ops: R, read: (*reqCtx).listDraftAttestations},
		{method: "POST", path: "/attestations", ops: T, write: (*reqCtx).attestVersion},
		{method: "GET", path: "/attestations", ops: R, read: (*reqCtx).listVersionAttestations},

		// Review approvals (v0.3, D52, 14.3); 503 when core has no
		// core.Approvals.
		{method: "POST", path: "/drafts/{draft_id}/approvals", ops: V, write: (*reqCtx).approveDraftFiles},
		{method: "GET", path: "/drafts/{draft_id}/approvals", ops: R, read: (*reqCtx).listDraftApprovals},
		{method: "GET", path: "/drafts/{draft_id}/review-status", ops: R, read: (*reqCtx).getReviewStatus},
		{method: "GET", path: "/review-queue", ops: V, read: (*reqCtx).listReviewQueue},

		{method: "POST", path: "/repos", ops: A, write: (*reqCtx).createRepo},
		{method: "GET", path: "/repos", ops: R, read: (*reqCtx).listRepos},

		{method: "POST", path: "/imports", ops: A, write: (*reqCtx).startImport},
		{method: "GET", path: "/imports/{job_id}", ops: A, read: (*reqCtx).getImport},
		{method: "POST", path: "/exports", ops: A, write: (*reqCtx).startExport},
		{method: "GET", path: "/exports/{job_id}", ops: A, read: (*reqCtx).getExport},

		{method: "GET", path: "/admin/retention", ops: A, read: (*reqCtx).getRetentionStatus},
		{method: "POST", path: "/admin/retention:hold", ops: A, write: (*reqCtx).holdRetention},
		{method: "POST", path: "/admin/retention:release", ops: A, write: (*reqCtx).releaseRetention},

		{method: "POST", path: "/admin/purge:preview", ops: A, read: (*reqCtx).previewPurge, body: true},
		{method: "POST", path: "/admin/purge", ops: A, write: (*reqCtx).purge},

		{method: "GET", path: "/audit", ops: A, read: (*reqCtx).listAudit},
		{method: "POST", path: "/audit:verify", ops: A, read: (*reqCtx).verifyAudit, body: true},
		{method: "GET", path: "/admin/reclassifications", ops: A, read: (*reqCtx).listReclassifications},

		{method: "GET", path: "/events", ops: R, read: (*reqCtx).listEvents},
		{method: "POST", path: "/webhooks", ops: A, write: (*reqCtx).createWebhook},
		{method: "GET", path: "/webhooks", ops: A, read: (*reqCtx).listWebhooks},
		{method: "DELETE", path: "/webhooks/{hook_id}", ops: A, write: (*reqCtx).deleteWebhook},

		// Discussion and version notes (v0.3, D51, #277): served by
		// core.Discussion (discussion.go); 503 when core has none.
		{method: "POST", path: "/threads", ops: R, write: (*reqCtx).createThread},
		{method: "GET", path: "/threads", ops: R, read: (*reqCtx).listThreads},
		{method: "GET", path: "/threads/{thread_id}", ops: R, read: (*reqCtx).getThread},
		{method: "POST", path: "/threads/{thread_id}/comments", ops: R, write: (*reqCtx).addComment},
		{method: "POST", path: "/threads/{thread_id}/resolve", ops: R, write: (*reqCtx).resolveThread},
		{method: "POST", path: "/threads/{thread_id}/reopen", ops: R, write: (*reqCtx).reopenThread},
		{method: "PATCH", path: "/comments/{comment_id}", ops: R, write: (*reqCtx).editComment},
		{method: "DELETE", path: "/comments/{comment_id}", ops: R, write: (*reqCtx).deleteComment},
		{method: "POST", path: "/notes", ops: W, write: (*reqCtx).createNote},
		{method: "GET", path: "/notes", ops: R, read: (*reqCtx).listNotes},
		{method: "DELETE", path: "/notes/{note_id}", ops: R, write: (*reqCtx).deleteNote},
		// Activity and agent sessions (v0.3, D51).
		{method: "GET", path: "/activity", ops: R, read: (*reqCtx).listActivity},
		{method: "GET", path: "/sessions", ops: R, read: (*reqCtx).listSessions},
		{method: "GET", path: "/sessions/{session_id}", ops: R, read: (*reqCtx).getSession},
		{method: "GET", path: "/sessions/{session_id}/timeline", ops: R, read: (*reqCtx).getSessionTimeline},

		{method: "GET", path: "/whoami", read: (*reqCtx).whoami, free: true},
		{method: "POST", path: "/keys", ops: I, write: (*reqCtx).issueKey},
		{method: "GET", path: "/keys", ops: I, read: (*reqCtx).listKeys},
		{method: "GET", path: "/keys/{key_id}", read: (*reqCtx).getKey},
		{method: "DELETE", path: "/keys/{key_id}", ops: I, write: (*reqCtx).revokeKey},
		// Write pause (#83 contract, D47): a placeholder that answers 503
		// until the handler lands with the access layer and pgcore.
		{method: "POST", path: "/keys/{key_id}/resume", ops: I, write: (*reqCtx).resumeKeyWritesOff},

		// Person login with OIDC (#266, oidc.go). No key, no ops; free
		// until per-address limits land.
		{method: "GET", path: "/auth/oidc/config", read: (*reqCtx).oidcConfig, public: true, free: true},
		{method: "GET", path: "/auth/oidc/start", read: (*reqCtx).oidcStart, public: true, free: true},
		{method: "GET", path: "/auth/oidc/callback", read: (*reqCtx).oidcCallback, public: true, free: true},
		{method: "POST", path: "/auth/oidc/confirm", read: (*reqCtx).oidcConfirm, body: true, public: true, free: true},
		{method: "POST", path: "/auth/oidc/exchange", write: (*reqCtx).oidcExchange, public: true, free: true},
		// Unbind (D56): admin only, with a key like every admin write.
		{method: "DELETE", path: "/auth/oidc/bindings/{principal}", ops: A, write: (*reqCtx).oidcUnbind},
	}
}

// endpoint authenticates, checks x-hum-ops, applies rate limits, reads the
// body, then serves a read or a write. Limits come before the body is read
// (up to 32 MiB), except on routes whose cost needs it (batchGet), and
// always before a write reserves its Idempotency-Key, so a limited write
// can be sent again with the same key.
func (s *Server) endpoint(rt route) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lm := s.newLogMask(r)
		rc := &reqCtx{s: s, w: w, r: r, ec: errorContext{requestID: requestID(r.Context()), draftID: r.PathValue("draft_id"), log: s.log, mask: lm}}
		if !rt.public {
			c, err := s.authenticate(r)
			if err != nil {
				writeError(w, err, rc.ec)
				return
			}
			rc.caller = c
			if err := checkOps(c, rt.ops); err != nil {
				s.auditRefused(r, c, rt, err)
				writeError(w, err, rc.ec)
				return
			}
		}
		admit := func() bool {
			if s.limits == nil {
				return true
			}
			if err := s.limits.admit(rc, rt.costs(rc)); err != nil {
				writeError(w, err, rc.ec)
				return false
			}
			return true
		}
		if !rt.costBody && !admit() {
			return
		}
		if rt.write != nil || rt.body {
			b, err := s.readBody(w, r)
			if err != nil {
				writeError(w, err, rc.ec)
				return
			}
			rc.body = b
			lm.body = b
		}
		if rt.costBody && !admit() {
			return
		}
		if rt.write != nil {
			s.serveWrite(rc, rt)
			return
		}
		status, v, err := rt.read(rc)
		if err != nil {
			writeError(w, err, rc.ec)
			return
		}
		if loc, ok := v.(redirectTo); ok {
			w.Header().Set("Location", string(loc))
			w.WriteHeader(status)
			return
		}
		if page, ok := v.(htmlPage); ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
			_, _ = w.Write(page)
			return
		}
		writeJSON(w, status, v, rc.ec)
	})
}

func (s *Server) authenticate(r *http.Request) (core.Caller, error) {
	secret, err := auth.ParseBearer(r.Header.Get("Authorization"))
	if err != nil {
		return core.Caller{}, &core.Error{Code: apierr.Unauthenticated, Message: err.Error()}
	}
	if !auth.ValidSecret(secret) {
		// Malformed keys are UNAUTHENTICATED either way (keys.go); skip the
		// lookup.
		return core.Caller{}, &core.Error{Code: apierr.Unauthenticated, Message: "access key is malformed"}
	}
	c, err := s.core.Authenticate(r.Context(), secret)
	if err != nil {
		return core.Caller{}, err
	}
	return c, nil
}

func checkOps(c core.Caller, ops []core.Op) error {
	if len(ops) == 0 {
		return nil
	}
	sc := auth.Scope{KeyID: c.KeyID, Paths: c.Paths, Ops: opsStr(c.Ops)}
	for _, op := range ops {
		if d := auth.CheckOp(sc, string(op)); d != nil {
			return deniedError(d)
		}
	}
	return nil
}

func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, &core.Error{Code: apierr.TooLarge, Message: "request body too large",
				Details: map[string]any{"limit": mbe.Limit}}
		}
		return nil, badArg("cannot read request body")
	}
	return b, nil
}

// ---------- health ----------

type wireHealth struct {
	Status      string `json:"status"`
	Version     string `json:"version,omitempty"`
	PG          string `json:"pg,omitempty"`
	ObjectStore string `json:"object_store,omitempty"`
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, wireHealth{Status: "ok", Version: s.version}, errorContext{requestID: requestID(r.Context())})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ec := errorContext{requestID: requestID(r.Context()), log: s.log, mask: s.newLogMask(r)}
	if s.Draining() {
		// Not logged as a server error: this is the expected answer while
		// the process drains.
		writeError(w, &core.Error{Code: apierr.Unavailable, Message: "not ready: shutting down"}, errorContext{requestID: ec.requestID})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	h := wireHealth{Status: "ok", Version: s.version, PG: "ok", ObjectStore: "ok"}
	var causes []error
	if s.pingDB != nil {
		if err := s.pingDB(ctx); err != nil {
			h.PG, h.Status = "down", "degraded"
			causes = append(causes, fmt.Errorf("pg: %w", err))
		}
	}
	if s.pingObj != nil {
		if err := s.pingObj(ctx); err != nil {
			h.ObjectStore, h.Status = "down", "degraded"
			causes = append(causes, fmt.Errorf("object store: %w", err))
		}
	}
	if h.Status != "ok" {
		writeError(w, &core.Error{Code: apierr.Unavailable, Message: "not ready: pg " + h.PG + ", object store " + h.ObjectStore, Cause: errors.Join(causes...)}, ec)
		return
	}
	writeJSON(w, http.StatusOK, h, ec)
}

// decodeBody decodes a required JSON body into v.
func (rc *reqCtx) decodeBody(v any) error {
	if len(rc.body) == 0 {
		return badArg("request body is required")
	}
	return unmarshal(rc.body, v)
}

// unmarshal decodes JSON and words errors without Go type names.
func unmarshal(b []byte, v any) error {
	err := json.Unmarshal(b, v)
	if err == nil {
		return nil
	}
	var ute *json.UnmarshalTypeError
	if errors.As(err, &ute) && ute.Field != "" {
		return badArg("field " + ute.Field + " has the wrong type")
	}
	return badArg("request body is not valid JSON")
}
