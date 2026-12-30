// Wire types for the parts of api/openapi.yaml the UI reads. Field names
// match the spec exactly. Enums are open (clients must accept unknown
// values), so they are typed as known literals | string.

export type Sha256 = string;
export type Principal = string;
export type Op = 'read' | 'write' | 'merge' | 'admin' | 'issue' | 'review' | 'attest' | 'act_for' | (string & {});
export type DraftState =
  | 'open'
  | 'in_review'
  | 'mergeable'
  | 'conflicted'
  | 'merged'
  | 'abandoned'
  | 'expired'
  | 'folded'
  | (string & {});
export type FileOp = 'add' | 'modify' | 'delete' | 'chmod' | (string & {});
export type Take = 'draft' | 'target' | 'content' | (string & {});

export interface ApiErrorBody {
  code: string;
  message: string;
  next: string[];
  details: Record<string, unknown>;
  request_id?: string;
  retryable?: boolean;
}

export interface Key {
  key_id: string;
  name?: string | null;
  kind: string;
  principal: Principal;
  author_name?: string;
  author_email?: string;
  paths: string[];
  ops: Op[];
  can_merge?: boolean;
  issued_by?: Principal;
  parent_key_id?: string | null;
  revoked_reason?: string | null;
  agent_session?: string | null;
  agent_runtime?: string | null;
  agent_model?: string | null;
  ticket?: string | null;
  max_level?: number;
  expires_at?: string | null;
  revoked_at?: string | null;
  last_used_at?: string | null;
  created_at: string;
}

export interface Repo {
  name: string;
  prefix: string;
  mode: string;
  remote_url?: string | null;
  export_remote?: string | null;
  legacy_ref?: string | null;
  cutover_seq?: number | null;
  last_exported_seq?: number | null;
  created_at: string;
}

export interface RepoList {
  repos: Repo[];
}

export interface Ref {
  name: string;
  kind: string;
  head_seq: number;
  head_hash: Sha256;
  frozen: boolean;
  frozen_reason?: string | null;
  created_at?: string;
}

export interface RefList {
  refs: Ref[];
}

export interface Provenance {
  author: Principal;
  author_name?: string;
  author_email?: string;
  on_behalf_of?: string | null;
  actor_kind?: string;
  key_id?: string | null;
  agent_session?: string | null;
  agent_runtime?: string | null;
  agent_model?: string | null;
  ticket?: string | null;
  labels?: Record<string, string>;
}

export interface TreeEntry {
  name: string;
  type: 'file' | 'dir' | 'symlink' | 'gitlink' | (string & {});
  mode?: string;
  blob?: Sha256;
  size?: number;
  children?: TreeEntry[];
  pruned?: boolean;
  level?: number;
  /** With `last_change=true`, files only. */
  last_change?: LastChange;
  git_sha1?: string;
}

export interface TreeResponse {
  ref: string;
  seq: number;
  draft_rev?: number | null;
  path: string;
  entries: TreeEntry[];
  next_cursor: string | null;
  /** With `last_change=true` only, newest first. */
  changes?: TreeChange[];
}

export interface PrunedRange {
  from: string;
  to: string;
  changes: number;
  first_at?: string;
  last_at?: string;
}

export interface VersionPrunedDetails {
  path: string;
  version: string;
  pruned?: PrunedRange;
  oldest_kept?: string;
  rule?: { repo: string; pattern: string; keep_versions?: number | null; keep_days?: number | null };
}

export interface ActiveChange {
  path: string;
  draft_id: string;
  title?: string | null;
  owner: Principal;
  agent_session?: string | null;
  ticket?: string | null;
  rev?: number;
  state?: DraftState;
  how: 'modified' | 'declared' | (string & {});
  scope?: string | null;
  last_active_at: string;
  expires_at: string;
}

export interface ActiveChangesResponse {
  items: ActiveChange[];
}

export interface FileResponse {
  path: string;
  exists: boolean;
  blob?: Sha256;
  mode?: string;
  size?: number;
  is_text?: boolean;
  total_lines?: number | null;
  content?: string;
  content_b64?: string;
  download_url?: string;
  truncated?: boolean;
  pruned?: VersionPrunedDetails;
  level?: number;
  ref: string;
  seq: number;
  draft_rev?: number | null;
  active_changes?: ActiveChange[];
}

export interface DiffEntry {
  path: string;
  op: FileOp;
  old_blob?: Sha256 | null;
  new_blob?: Sha256 | null;
  old_mode?: string | null;
  new_mode?: string | null;
  unified?: string;
  pruned?: boolean;
}

export interface DiffResponse {
  from: string;
  to: string;
  entries: DiffEntry[];
}

export interface ChangesetFile {
  path: string;
  op: FileOp;
  old_blob?: Sha256 | null;
  new_blob?: Sha256 | null;
  old_mode?: string | null;
  new_mode?: string | null;
  merge_kind?: string;
}

export interface Changeset {
  ref: string;
  seq: number;
  hash: Sha256;
  parent_hash: Sha256;
  kind: string;
  message: string;
  by: Provenance;
  draft_id?: string | null;
  draft_rev?: number | null;
  auto_merged_files?: number;
  file_count: number;
  files: ChangesetFile[];
  git_commits?: string[];
  /** v0.3 (D54): for kind revert, the version it takes back. */
  reverts?: string | null;
  created_at: string;
}

export interface HiddenChangeset {
  hidden: true;
  ref: string;
  seq: number;
  created_at: string;
}

export interface HistoryEntry {
  kind: 'change' | 'pruned' | (string & {});
  pruned?: PrunedRange;
  ref: string;
  seq?: number;
  op?: FileOp;
  old_blob?: Sha256 | null;
  new_blob?: Sha256 | null;
  message?: string;
  draft_id?: string | null;
  draft_rev?: number | null;
  by?: Provenance;
  created_at?: string;
  /** Directory history only. */
  file_count?: number;
  files?: ChangesetFile[];
  files_truncated?: boolean;
}

export interface HistoryResponse {
  path: string;
  entries: HistoryEntry[];
  next_cursor: string | null;
}

export interface DraftBase {
  ref: string;
  seq: number;
  requested: string;
  stacked_on?: string | null;
  stacked_on_rev?: number | null;
}

export interface DraftFile {
  path: string;
  op: FileOp;
  base_blob?: Sha256 | null;
  new_blob?: Sha256 | null;
  mode?: string;
  rev: number;
}

export interface Draft {
  draft_id: string;
  ref: string;
  state: DraftState;
  rev: number;
  base: DraftBase;
  title: string | null;
  ticket?: string | null;
  owner: Principal;
  by?: Provenance;
  paths: string[];
  files?: DraftFile[];
  conflicts: number;
  merged_seq?: number | null;
  /** v0.3 (D54): the version this draft takes back. */
  reverts?: string | null;
  merged_unchanged?: boolean;
  last_active_at?: string;
  expires_at: string;
  closed_at?: string | null;
  restore_until?: string | null;
  created_at: string;
  updated_at: string;
}

export interface DraftList {
  drafts: Draft[];
  next_cursor: string | null;
}

export interface LineRange {
  from: number;
  to: number;
}

export interface Hunk {
  base_lines: LineRange;
  target_lines: LineRange;
  draft_lines: LineRange;
  base?: string;
  target?: string;
  draft?: string;
  truncated?: boolean;
}

export interface TargetChange {
  seq: number;
  author: Principal;
  agent_session?: string | null;
  draft_id?: string | null;
  ticket?: string | null;
}

export interface Conflict {
  path: string;
  kind: string;
  strategy?: string;
  base?: Sha256 | null;
  target?: Sha256 | null;
  draft?: Sha256 | null;
  target_changes?: TargetChange[];
  hunks?: Hunk[];
  other_path?: string;
  resolve: Take[];
}

export interface ConflictDetails {
  draft_id: string;
  rev: number;
  base_seq?: number;
  against: string;
  conflicts: Conflict[];
}

export interface UploadProbe {
  path: string;
  sha256: Sha256;
  size: number;
}

export interface UploadCheckResponse {
  items: { path: string; sha256: Sha256; need: boolean }[];
}

export interface Resolution {
  path: string;
  take: Take;
  content_b64?: string;
  new_blob?: Sha256;
}

export interface RevisionResult {
  draft_id: string;
  rev: number;
  state: DraftState;
  base_seq?: number;
}

export interface MergeResponse {
  merged: true;
  unchanged: boolean;
  ref: string;
  seq: number;
  changeset_hash: Sha256 | null;
  dropped?: string[];
  attempts: number;
}

export interface LastChange {
  seq: number;
  created_at: string;
}

export interface TreeChange {
  seq: number;
  message: string;
  draft_id?: string | null;
  draft_rev?: number | null;
  by: Provenance;
  created_at: string;
}

export interface GitResolution {
  repo: string;
  git: string;
  ref: string;
  seq: number;
  relation: 'one_to_one' | 'side_merge' | 'exported' | (string & {});
}

export type AttestStatus = 'pass' | 'fail' | 'error' | 'skipped' | (string & {});

export interface Attestation {
  attestation_id: string;
  subject: 'draft_rev' | 'ref_seq' | 'merge_view' | (string & {});
  repo: string;
  draft_id?: string | null;
  rev?: number | null;
  ref: string;
  base_seq: number;
  check: string;
  status: AttestStatus;
  watch: string[];
  view_hash?: string | null;
  reporter: Principal;
  key_id: string;
  self_reported: boolean;
  url?: string | null;
  summary?: string | null;
  current: boolean;
  created_at: string;
}

export interface AttestationList {
  attestations: Attestation[];
}

export interface Pointer {
  repo: string;
  name: string;
  kind: 'green' | 'tag' | (string & {});
  ref: string;
  seq: number;
  moved_by: Principal;
  attestations: string[];
  moved_at: string;
}

export interface PointerList {
  pointers: Pointer[];
}

export interface KeyList {
  keys: Key[];
  next_cursor: string | null;
}

export interface KeyIssued {
  key: Key;
  secret: string;
}

export type JobState = 'queued' | 'running' | 'succeeded' | 'failed' | (string & {});

export interface Job {
  job_id: string;
  kind: 'import' | 'export' | (string & {});
  repo: string;
  state: JobState;
  progress?: { done?: number; total?: number | null; last_git_sha?: string | null };
  result?: Record<string, unknown> | null;
  error?: ApiErrorBody | null;
  created_by?: Principal;
  created_at: string;
  started_at?: string | null;
  finished_at?: string | null;
}

export interface AuditEntry {
  id: number;
  at: string;
  principal: Principal;
  key_id?: string | null;
  on_behalf_of?: string | null;
  agent_session?: string | null;
  action: string;
  target: string;
  result: 'ok' | 'denied' | 'unchanged' | (string & {});
  error_code?: string | null;
  detail?: Record<string, unknown> | null;
  prev_hash: Sha256;
  hash: Sha256;
}

export interface AuditList {
  entries: AuditEntry[];
  next_after: number | null;
}

export interface VerifyReport {
  ok: boolean;
  audit_checked: number;
  lines?: { ref: string; checked: number; ok: boolean }[];
  first_failure?: { chain: string; id: number; at?: string; action?: string; problem: string } | null;
}

export interface Webhook {
  hook_id: string;
  url: string;
  types: string[];
  prefixes: string[];
  key_id?: string;
  owner?: Principal;
  state: 'active' | 'retrying' | 'paused' | (string & {});
  cursor: number;
  attempts?: number;
  next_attempt_at?: string | null;
  last_status?: number | null;
  last_error?: string | null;
  created_at: string;
}

export interface WebhookList {
  webhooks: Webhook[];
}

export interface WebhookCreated {
  webhook: Webhook;
  /** Signing secret for Hum-Signature, only in this reply. */
  secret: string;
}

export type SessionState = 'active' | 'ended' | (string & {});

export interface SessionCounts {
  drafts: number;
  revisions: number;
  merges: number;
  conflicts: number;
  comments: number;
  denied: number;
}

export interface AgentSession {
  session_id: string;
  principal: Principal;
  on_behalf_of?: string | null;
  runtime?: string | null;
  model?: string | null;
  ticket?: string | null;
  state: SessionState;
  keys: Key[];
  counts: SessionCounts;
  drafts?: string[];
  merges?: string[];
  first_seen_at: string;
  last_used_at?: string | null;
  expires_at?: string | null;
}

export interface AgentSessionList {
  sessions: AgentSession[];
  next_cursor: string | null;
}

export interface SessionTimelineEntry {
  audit_id: number;
  at: string;
  key_id?: string | null;
  action: string;
  target: string;
  result: 'ok' | 'denied' | 'unchanged' | (string & {});
  error_code?: string | null;
  idem_key?: string | null;
  detail?: Record<string, unknown> | null;
}

export interface SessionTimeline {
  session_id: string;
  entries: SessionTimelineEntry[];
  next_cursor: string | null;
}

export interface EventActor {
  principal: Principal;
  on_behalf?: string | null;
  key_id?: string | null;
  session?: string | null;
  runtime?: string | null;
  model?: string | null;
  ticket?: string | null;
  actor_kind?: string;
}

export type ThreadAnchor =
  | { kind: 'draft'; draft_id: string; rev?: number | null }
  | { kind: 'line'; path: string; version: string; lines: LineRange; blob?: Sha256; draft_id?: string }
  | { kind: 'version'; version: string; prefix: string }
  | { kind: 'path'; path: string };

export interface LinePosition {
  at: string;
  state: 'current' | 'moved' | 'outdated' | (string & {});
  lines: LineRange | null;
  reason?: string | null;
}

export interface Comment {
  comment_id: string;
  thread_id: string;
  author: EventActor;
  body: string;
  deleted: boolean;
  posted_on?: string | null;
  edited_at?: string | null;
  created_at: string;
}

export interface Thread {
  thread_id: string;
  anchor: ThreadAnchor;
  paths: string[];
  state: 'open' | 'resolved' | (string & {});
  position?: LinePosition;
  created_by: EventActor;
  resolved_by?: EventActor | null;
  resolved_at?: string | null;
  comment_count: number;
  first_comment?: Comment;
  last_comment?: Comment;
  created_at: string;
  last_activity_at: string;
}

export interface ThreadDetail {
  thread: Thread;
  comments: Comment[];
  next_cursor: string | null;
}

export interface ThreadList {
  threads: Thread[];
  next_cursor: string | null;
}

export interface VersionNote {
  note_id: string;
  version: string;
  seq: number;
  prefix: string;
  body: string;
  author: EventActor;
  created_at: string;
}

export interface VersionNoteList {
  notes: VersionNote[];
  next_cursor: string | null;
}
