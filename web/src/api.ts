export interface HealthResponse {
  status: string;
  version: string;
  commit: string;
  build_date: string;
  go_version: string;
  db: {
    status: string;
    journal_mode?: string;
    foreign_keys?: boolean;
    synchronous?: number;
    schema_version?: number;
  };
  lock: {
    held: boolean;
    status: string;
  };
}

export interface AuthUser {
  id: string;
  username: string;
}

export interface AuthStatusResponse {
  initialized: boolean;
  authenticated: boolean;
  user: AuthUser | null;
  allow_insecure_http: boolean;
}

export interface ModuleMeta {
  id: string;
  name: string;
  version: string;
  enabled: boolean;
  description: string;
  required_capabilities: string[];
  provided_capabilities: string[];
}

export type RoutingMode = "openapi_only" | "cookie_only" | "openapi_preferred";
export type ChannelType = "openapi" | "cookie" | "";
export type AccountStatus =
  | "unconfigured"
  | "active_openapi"
  | "active_cookie"
  | "degraded_cookie"
  | "auth_expired"
  | "risk_paused";
export type CookieClientChannel = "alipaymini" | "wechatmini" | "tv" | "qandroid";

export interface ProviderCapabilities {
  channel: ChannelType;
  user_info: boolean;
  list_dir: boolean;
  mkdir: boolean;
  upload_init: boolean;
  upload_sign_check: boolean;
  upload_oss: boolean;
  upload_resume: boolean;
  export_dir: boolean;
  download_url?: boolean;
  offline_task?: boolean;
  file_info: boolean;
  rename: boolean;
  move: boolean;
  recycle: boolean;
  recycle_list: boolean;
  recycle_revert: boolean;
}

export interface AccountCapabilitySummary {
  account_id: string;
  name: string;
  status: AccountStatus;
  routing_mode: RoutingMode;
  active_channel?: ChannelType;
  capabilities: ProviderCapabilities;
}

export interface CapabilitiesAuthSummary {
  kind: string;
  scopes: string[];
  is_admin: boolean;
}

export interface DownloadStorageStatus {
  configured: boolean;
  enabled: boolean;
  isolated: boolean;
  mount_status: "rw" | "ro" | "unknown" | "" | string;
  reason?: string;
}

export interface CapabilitiesResponse {
  version: string;
  modules: ModuleMeta[];
  capabilities: string[];
  accounts?: AccountCapabilitySummary[];
  auth?: CapabilitiesAuthSummary;
  download_storage?: DownloadStorageStatus;
  fileops_enabled: boolean;
}

export interface OpenAPICredentialView {
  configured: boolean;
  app_id?: string;
  token_version?: number;
  access_expires_at?: string | null;
  refresh_status?: string;
  last_refreshed_at?: string | null;
  last_error?: string;
}

export interface CookieCredentialView {
  configured: boolean;
  client_channel?: string;
  refresh_status?: string;
  updated_at?: string | null;
  last_error?: string;
}

export interface RiskAccountState {
  account_id: string;
  paused: boolean;
  paused_until?: string | null;
  remaining: number; // nanoseconds from Go time.Duration
  trip_count: number;
  trigger?: string;
  reason?: string;
  requests_per_second: number;
  burst: number;
}

export interface AccountView {
  id: string;
  name: string;
  user_id_115?: string;
  app_id?: string;
  routing_mode: RoutingMode;
  allow_cookie_fallback: boolean;
  status: AccountStatus;
  active_channel?: ChannelType;
  last_channel?: ChannelType;
  degraded: boolean;
  space_total: number;
  space_used: number;
  last_probed_at?: string | null;
  risk_paused_until?: string | null;
  risk_reason?: string;
  openapi: OpenAPICredentialView;
  cookie: CookieCredentialView;
  risk: RiskAccountState;
  capabilities: ProviderCapabilities;
  created_at: string;
  updated_at: string;
}

export interface CreateAccountInput {
  name: string;
  app_id?: string;
  routing_mode?: RoutingMode;
  allow_cookie_fallback?: boolean;
}

export interface UpdateAccountInput {
  name?: string;
  app_id?: string;
  routing_mode?: RoutingMode;
  allow_cookie_fallback?: boolean;
}

export interface UserInfo {
  user_id: string;
  user_name: string;
  space_total: number;
  space_used: number;
  channel_used?: ChannelType;
}

export type QRStatus = "waiting" | "scanned" | "authorized" | "expired" | "cancelled";

export interface PKCEStartSession {
  session_id: string;
  account_id: string;
  uid: string;
  qrcode: string;
  expires_at: string;
}

export interface PKCEPollResult {
  session_id: string;
  status: QRStatus;
  message?: string;
  token_version?: number;
  expires_at?: string;
}

export interface CookieQRStartSession {
  session_id: string;
  account_id: string;
  client_channel: CookieClientChannel;
  uid: string;
  qrcode: string;
  expires_at: string;
}

export interface CookieQRPollResult {
  session_id: string;
  client_channel: string;
  status: QRStatus;
  message?: string;
  user_id?: string;
}

export interface DirEntry {
  file_id: string;
  parent_cid: string;
  name: string;
  is_dir: boolean;
  size: number;
  sha1: string;
  pick_code: string;
  updated_at: string;
}

export interface DirListing {
  cid: string;
  entries: DirEntry[];
  total: number;
  offset: number;
  limit: number;
  has_more: boolean;
  channel_used?: ChannelType;
}

export interface MountCheckResult {
  path: string;
  resolved_path?: string;
  exists: boolean;
  is_dir: boolean;
  mount_point?: string;
  fs_type?: string;
  status: "ro" | "rw" | "unknown";
  read_only: boolean;
  source_writable_warning: boolean;
  message?: string;
}

export interface SyncRun {
  id: string;
  job_id: string;
  trigger_type: string;
  auth_channel_used: string;
  status: string;
  scanned_files: number;
  skipped_files: number;
  uploaded_rapid: number;
  uploaded_oss: number;
  conflict_count: number;
  naming_blocked_count: number;
  failed_count: number;
  bytes_uploaded: number;
  error_message?: string;
  started_at: string;
  finished_at?: string | null;
}

export interface SyncJobView {
  id: string;
  account_id: string;
  name: string;
  local_root: string;
  remote_cid: string;
  remote_path_display: string;
  enabled: boolean;
  schedule_cron: string;
  concurrency: number;
  file_interval_ms: number;
  jitter_ms: number;
  rate_limit_kbps: number;
  min_file_size_bytes: number;
  exclude_rules: string[];
  conflict_policy: string;
  created_at: string;
  updated_at: string;
  running: boolean;
  active_run_id?: string;
  source_mount: MountCheckResult;
  source_writable_warning: boolean;
  latest_run?: SyncRun | null;
  pending_count: number;
  synced_count: number;
  conflict_count: number;
  naming_blocked_count: number;
  failed_count: number;
}

export interface CreateSyncJobInput {
  account_id: string;
  name: string;
  local_root: string;
  remote_cid?: string;
  remote_path_display?: string;
  enabled?: boolean;
  schedule_cron?: string;
  concurrency?: number;
  file_interval_ms?: number;
  jitter_ms?: number;
  rate_limit_kbps?: number;
  min_file_size_bytes?: number;
  exclude_rules?: string[];
  conflict_policy?: "skip_and_record";
}

export interface UpdateSyncJobInput {
  name?: string;
  local_root?: string;
  remote_cid?: string;
  remote_path_display?: string;
  enabled?: boolean;
  schedule_cron?: string;
  concurrency?: number;
  file_interval_ms?: number;
  jitter_ms?: number;
  rate_limit_kbps?: number;
  min_file_size_bytes?: number;
  exclude_rules?: string[];
  conflict_policy?: "skip_and_record";
}

export interface SyncSummary {
  total_jobs: number;
  active_runs: number;
  total_uploaded_rapid: number;
  total_uploaded_oss: number;
  rapid_hit_rate: number;
  total_bytes_uploaded: number;
  pending_files: number;
  conflict_count: number;
  naming_blocked_count: number;
  failed_count: number;
}

export interface ExcludeDefaults {
  directories: string[];
  file_patterns: string[];
}

export interface FileIndexItem {
  id: string;
  job_id: string;
  rel_path: string;
  size: number;
  mtime_ns: number;
  pre_sha1?: string;
  full_sha1?: string;
  sync_state: string;
  remote_file_id?: string;
  remote_pick_code?: string;
  conflict_reason?: string;
  naming_issue?: string;
  last_error?: string;
  last_synced_at?: string | null;
  updated_at: string;
}

export interface IssueItem {
  id: string;
  job_id: string;
  job_name: string;
  rel_path: string;
  size: number;
  issue_type: "conflict" | "naming_blocked";
  sync_state: string;
  reason: string;
  suggestion: string;
  remote_file_id?: string;
  remote_pick_code?: string;
  updated_at: string;
}

export interface PaginatedResponse<T> {
  items: T[];
  total: number;
  page: number;
  page_size: number;
}

export type NotifyChannelType = "feishu" | "webhook";

export interface NotifyChannelView {
  id: string;
  name: string;
  channel_type: NotifyChannelType;
  enabled: boolean;
  events: string[];
  webhook_url_masked: string;
  has_secret: boolean;
  custom_header_keys: string[];
  created_at: string;
  updated_at: string;
}

export interface CreateNotifyChannelInput {
  name: string;
  channel_type: NotifyChannelType;
  enabled?: boolean;
  webhook_url: string;
  secret?: string;
  custom_headers?: Record<string, string>;
  events?: string[];
}

export interface UpdateNotifyChannelInput {
  name?: string;
  channel_type?: NotifyChannelType;
  enabled?: boolean;
  webhook_url?: string;
  secret?: string;
  clear_secret?: boolean;
  custom_headers?: Record<string, string>;
  events?: string[];
}

export interface NotifyDeliveryResult {
  channel_id: string;
  channel_name: string;
  channel_type: NotifyChannelType;
  ok: boolean;
  status_code?: number;
  error?: string;
  sent_at: string;
}

export type ThemePreference = "light" | "dark" | "system";

export interface GlobalSettings {
  risk_requests_per_second: number;
  risk_burst: number;
  default_file_interval_ms: number;
  default_jitter_ms: number;
  small_file_density_threshold: number;
  theme: ThemePreference;
}

export interface SettingsResponse {
  settings: GlobalSettings;
  system: {
    allow_insecure_http: boolean;
  };
}

// --- 盘库与治理模块（v0.2 Insights）契约类型 ---

export type SnapshotMode = "auto" | "export_dir" | "paged_bfs";
export type SnapshotStrategy = "export_dir" | "paged_bfs" | "export_dir_fallback_bfs" | string;

export interface InsightsSummary {
  account_id?: string;
  active_snapshots: number;
  active_compares: number;
  active_naming_audits: number;
  active_patrol_runs: number;
  patrol_schedules_total: number;
  patrol_schedules_enabled: number;
  latest_snapshot_id?: string;
  latest_snapshot_at?: string | null;
  latest_snapshot_status?: string;
  cached_files: number;
  cached_dirs: number;
  cached_bytes: number;
  duplicate_groups: number;
  duplicate_files: number;
  reclaimable_bytes: number;
  latest_compare_run_id?: string;
  latest_compare_at?: string | null;
  latest_conflict_count: number;
  latest_local_only_count: number;
  latest_naming_run_id?: string;
  latest_naming_at?: string | null;
  latest_naming_issue_count: number;
  latest_patrol_run_id?: string;
  latest_patrol_at?: string | null;
  latest_patrol_status?: string;
}

export interface TreeSnapshot {
  id: string;
  account_id: string;
  root_cid: string;
  root_path_display: string;
  mode_requested: SnapshotMode | string;
  strategy_used: SnapshotStrategy;
  channel_used?: string;
  status: string;
  page_size: number;
  dirs_scanned: number;
  files_scanned: number;
  total_bytes: number;
  pending_dirs: number;
  requests_made: number;
  export_id?: string;
  cursor_json?: string;
  error_message?: string;
  started_at: string;
  finished_at?: string | null;
  updated_at: string;
  running: boolean;
  resumable: boolean;
}

export interface StartSnapshotInput {
  account_id: string;
  root_cid?: string;
  root_path_display?: string;
  mode?: SnapshotMode;
  page_size?: number;
}

export type CompareCategory =
  | "matched"
  | "local_only"
  | "remote_only"
  | "conflict_sha1"
  | "moved_or_renamed";

export interface CompareRun {
  id: string;
  account_id: string;
  snapshot_id?: string;
  sync_job_id?: string;
  local_root: string;
  source_mount_status: "ro" | "rw" | "unknown" | string;
  source_writable_warning: boolean;
  remote_cid: string;
  remote_path_display: string;
  verify_sha1: boolean;
  exclude_rules: string[];
  status: string;
  local_files_scanned: number;
  remote_files_loaded: number;
  matched_count: number;
  matched_bytes: number;
  local_only_count: number;
  local_only_bytes: number;
  remote_only_count: number;
  remote_only_bytes: number;
  conflict_sha1_count: number;
  conflict_sha1_bytes: number;
  moved_or_renamed_count: number;
  moved_or_renamed_bytes: number;
  error_message?: string;
  started_at: string;
  finished_at?: string | null;
  updated_at: string;
  running: boolean;
}

export interface CompareItem {
  id: number;
  run_id: string;
  category: CompareCategory | string;
  rel_path: string;
  remote_path?: string;
  local_size: number;
  remote_size: number;
  local_sha1?: string;
  remote_sha1?: string;
  remote_file_id?: string;
  remote_pick_code?: string;
  note?: string;
}

export interface StartCompareInput {
  account_id?: string;
  snapshot_id?: string;
  sync_job_id?: string;
  local_root?: string;
  remote_cid?: string;
  remote_path_display?: string;
  verify_sha1?: boolean;
  exclude_rules?: string[];
}

export type NamingSourceType = "local" | "remote_snapshot";
export type NamingSeverity = "error" | "warning";

export interface NamingAuditRun {
  id: string;
  source_type: NamingSourceType | string;
  account_id?: string;
  snapshot_id?: string;
  sync_job_id?: string;
  local_root?: string;
  source_mount_status: "ro" | "rw" | "unknown" | string;
  source_writable_warning: boolean;
  remote_cid: string;
  remote_path_display: string;
  exclude_rules: string[];
  status: string;
  scanned_entries: number;
  issue_count: number;
  error_count: number;
  warning_count: number;
  fixable_count: number;
  error_message?: string;
  started_at: string;
  finished_at?: string | null;
  updated_at: string;
}

export interface NamingAuditItem {
  id: number;
  run_id: string;
  rel_path: string;
  parent_rel_path: string;
  name: string;
  is_dir: boolean;
  severity: NamingSeverity | string;
  rule_codes: string[];
  reasons: string[];
  suggestion: string;
  proposed_name?: string;
  proposed_rel_path?: string;
  fixable: boolean;
  remote_file_id?: string;
}

export interface StartNamingAuditInput {
  source_type: NamingSourceType;
  account_id?: string;
  snapshot_id?: string;
  sync_job_id?: string;
  local_root?: string;
  remote_cid?: string;
  remote_path_display?: string;
  exclude_rules?: string[];
}

export interface NamingFixOperation {
  rel_path: string;
  proposed_rel_path: string;
  is_dir: boolean;
  depth: number;
  rule_codes: string[];
}

export interface NamingFixScript {
  run_id: string;
  filename: string;
  content_type: string;
  operations_count: number;
  operations: NamingFixOperation[];
  script: string;
  warning: string;
}

export interface StorageOverview {
  account_id: string;
  root_cid: string;
  snapshot_id?: string;
  snapshot_finished_at?: string | null;
  strategy_used?: string;
  channel_used?: string;
  total_files: number;
  total_dirs: number;
  total_bytes: number;
  duplicate_groups: number;
  duplicate_files: number;
  reclaimable_bytes: number;
}

export interface StorageDuplicateCopy {
  file_id: string;
  name: string;
  rel_path: string;
  parent_cid: string;
  pick_code?: string;
  remote_updated_at?: string | null;
}

export interface StorageDuplicateGroup {
  sha1: string;
  file_size: number;
  copy_count: number;
  reclaimable_bytes: number;
  copies: StorageDuplicateCopy[];
}

export interface StorageDuplicatesPage {
  groups: StorageDuplicateGroup[];
  total_groups: number;
  total_reclaimable_bytes: number;
  page: number;
  page_size: number;
}

export interface StorageDirUsage {
  file_id: string;
  parent_cid: string;
  name: string;
  rel_path: string;
  depth: number;
  total_bytes: number;
  direct_bytes: number;
  file_count: number;
  dir_count: number;
  share_ratio: number;
}

export interface StorageTopDirsResult {
  account_id: string;
  root_cid: string;
  parent_cid: string;
  parent_rel_path: string;
  parent_total_bytes: number;
  scope_total_bytes: number;
  max_depth: number;
  limit: number;
  dirs: StorageDirUsage[];
}

export interface StorageCategoryUsage {
  category: string;
  file_count: number;
  total_bytes: number;
  share_ratio: number;
}

export interface StorageExtensionUsage {
  ext: string;
  category: string;
  file_count: number;
  total_bytes: number;
  share_ratio: number;
}

export interface StorageTypeBreakdownResult {
  account_id: string;
  root_cid: string;
  total_files: number;
  total_bytes: number;
  categories: StorageCategoryUsage[];
  extensions: StorageExtensionUsage[];
}

export interface StorageTemperatureBucket {
  bucket: string;
  label: string;
  file_count: number;
  total_bytes: number;
  share_ratio: number;
}

export interface StorageTemperatureResult {
  account_id: string;
  root_cid: string;
  reference_at: string;
  total_files: number;
  total_bytes: number;
  buckets: StorageTemperatureBucket[];
}

export interface PatrolSummary {
  snapshot_status?: string;
  snapshot_strategy?: string;
  snapshot_channel?: string;
  compare_executed: boolean;
  naming_executed: boolean;
  naming_source_type?: string;
  storage_executed: boolean;
  total_files: number;
  total_bytes: number;
  duplicate_groups: number;
  reclaimable_bytes: number;
  local_only_count: number;
  conflict_count: number;
  naming_issue_count: number;
  has_issues: boolean;
}

export interface PatrolRun {
  id: string;
  schedule_id: string;
  schedule_name?: string;
  account_id: string;
  trigger_type: string;
  status: string;
  snapshot_id?: string;
  compare_run_id?: string;
  naming_run_id?: string;
  total_files: number;
  total_bytes: number;
  reclaimable_bytes: number;
  duplicate_groups: number;
  local_only_count: number;
  conflict_count: number;
  naming_issue_count: number;
  summary?: PatrolSummary | null;
  error_message?: string;
  started_at: string;
  finished_at?: string | null;
  updated_at: string;
  running: boolean;
}

export interface PatrolScheduleView {
  id: string;
  account_id: string;
  name: string;
  enabled: boolean;
  schedule_cron: string;
  root_cid: string;
  root_path_display: string;
  snapshot_mode: SnapshotMode | string;
  sync_job_id?: string;
  local_root?: string;
  exclude_rules: string[];
  run_compare: boolean;
  run_naming_audit: boolean;
  run_storage_insights: boolean;
  notify_on_complete: boolean;
  notify_only_on_issues: boolean;
  last_run_at?: string | null;
  created_at: string;
  updated_at: string;
  source_mount?: MountCheckResult | null;
  source_writable_warning: boolean;
  running: boolean;
  last_run?: PatrolRun | null;
}

export interface CreatePatrolInput {
  account_id: string;
  name: string;
  enabled?: boolean;
  schedule_cron: string;
  root_cid?: string;
  root_path_display?: string;
  snapshot_mode?: SnapshotMode;
  sync_job_id?: string;
  local_root?: string;
  exclude_rules?: string[];
  run_compare?: boolean;
  run_naming_audit?: boolean;
  run_storage_insights?: boolean;
  notify_on_complete?: boolean;
  notify_only_on_issues?: boolean;
}

export interface UpdatePatrolInput {
  name?: string;
  enabled?: boolean;
  schedule_cron?: string;
  root_cid?: string;
  root_path_display?: string;
  snapshot_mode?: SnapshotMode;
  sync_job_id?: string;
  local_root?: string;
  exclude_rules?: string[];
  run_compare?: boolean;
  run_naming_audit?: boolean;
  run_storage_insights?: boolean;
  notify_on_complete?: boolean;
  notify_only_on_issues?: boolean;
}

// --- 校验补全下载模块（v0.3 Download）契约类型 ---

export type DownloadSourceType = "file" | "dir" | "compare_remote_only";
export type DownloadConflictPolicy = "skip_and_record" | "rename_with_suffix";

export interface DownloadTask {
  id: string;
  account_id: string;
  name: string;
  source_type: DownloadSourceType | string;
  remote_cid: string;
  remote_path_display: string;
  compare_run_id?: string;
  dest_subdir: string;
  conflict_policy: DownloadConflictPolicy | string;
  concurrency: number;
  file_interval_ms: number;
  jitter_ms: number;
  rate_limit_kbps: number;
  status: string;
  total_files: number;
  completed_files: number;
  skipped_files: number;
  conflict_files: number;
  failed_files: number;
  total_bytes: number;
  downloaded_bytes: number;
  channel_used?: string;
  error_message?: string;
  created_at: string;
  started_at?: string | null;
  finished_at?: string | null;
  updated_at: string;
  running: boolean;
  resumable: boolean;
}

export interface DownloadItem {
  id: string;
  task_id: string;
  account_id: string;
  remote_file_id?: string;
  remote_pick_code: string;
  remote_path?: string;
  file_name: string;
  rel_path: string;
  expected_size: number;
  expected_sha1?: string;
  downloaded_bytes: number;
  verified_sha1?: string;
  part_rel_path?: string;
  final_rel_path?: string;
  etag?: string;
  status: string;
  attempts: number;
  conflict_reason?: string;
  last_error?: string;
  created_at: string;
  updated_at: string;
  completed_at?: string | null;
}

export interface DownloadSummary {
  total_tasks: number;
  active_tasks: number;
  pending_tasks: number;
  paused_tasks: number;
  completed_tasks: number;
  failed_tasks: number;
  total_files: number;
  completed_files: number;
  skipped_files: number;
  conflict_files: number;
  failed_files: number;
  total_bytes: number;
  downloaded_bytes: number;
  storage: DownloadStorageStatus;
}

export interface CreateDownloadTaskInput {
  account_id?: string;
  name?: string;
  source_type: DownloadSourceType;
  pick_code?: string;
  file_id?: string;
  file_name?: string;
  remote_path?: string;
  expected_size?: number;
  expected_sha1?: string;
  remote_cid?: string;
  remote_path_display?: string;
  use_cache?: boolean;
  compare_run_id?: string;
  item_ids?: number[];
  dest_subdir?: string;
  conflict_policy?: DownloadConflictPolicy;
  concurrency?: number;
  file_interval_ms?: number;
  jitter_ms?: number;
  rate_limit_kbps?: number;
}

export interface DeleteDownloadTaskResult {
  ok: boolean;
  local_only: boolean;
  cleaned_part_files: number;
}

// --- 离线下载编排模块（v0.3 Offline，严格云端零删改）契约类型 ---

export type OfflineTaskStatus = "submitted" | "pending" | "downloading" | "completed" | "failed" | "unknown";

export interface OfflineTask {
  id: string;
  account_id: string;
  source_url_masked: string;
  source_url_hash: string;
  url_scheme: string;
  target_cid: string;
  target_path_display: string;
  remote_info_hash?: string;
  remote_file_id?: string;
  remote_name?: string;
  size_bytes: number;
  status: OfflineTaskStatus | string;
  remote_status_code: number;
  progress_percent: number;
  channel_used?: string;
  notify_sent: boolean;
  error_message?: string;
  submitted_at: string;
  last_synced_at?: string | null;
  completed_at?: string | null;
  updated_at: string;
}

export interface OfflineSummary {
  account_id?: string;
  total_tasks: number;
  active_tasks: number;
  submitted_tasks: number;
  pending_tasks: number;
  downloading_tasks: number;
  completed_tasks: number;
  failed_tasks: number;
  unknown_tasks: number;
  last_synced_at?: string | null;
}

export interface OfflineQuota {
  account_id: string;
  available: boolean;
  total: number;
  used: number;
  remain: number;
  channel_used?: ChannelType | string;
  message?: string;
}

export interface OfflineRemoteTask {
  info_hash: string;
  name: string;
  size: number;
  url_masked?: string;
  target_cid?: string;
  file_id?: string;
  status_code: number;
  status: OfflineTaskStatus | string;
  percent_done: number;
  added_at?: string | null;
  updated_at?: string | null;
}

export interface OfflineRemoteTaskList {
  account_id: string;
  page: number;
  page_count: number;
  page_size: number;
  total: number;
  quota_total?: number;
  quota_remain?: number;
  tasks: OfflineRemoteTask[];
  channel_used?: ChannelType | string;
}

export interface OfflineSubmitInput {
  account_id: string;
  url?: string;
  urls?: string[];
  target_cid?: string;
  target_path_display?: string;
}

export interface OfflineSubmitResult {
  account_id: string;
  target_cid: string;
  channel_used?: ChannelType | string;
  submitted_count: number;
  failed_count: number;
  tasks: OfflineTask[];
}

export interface OfflineSyncResult {
  account_id: string;
  channel_used?: ChannelType | string;
  pages_fetched: number;
  remote_count: number;
  checked_local: number;
  updated_count: number;
  completed_count: number;
  failed_count: number;
  notified_count: number;
  synced_at: string;
}

// --- 分级 API Key（v0.3，Admin Session 独占管理）契约类型 ---

export type OrganizeAction = "mkdir" | "rename" | "move" | "move_and_rename";
export type FileOpsAction = OrganizeAction | "recycle";

export interface FileOpsGrant {
  account_id: string;
  allowed_root_cids: string[];
}

export interface FileOpsPolicy extends FileOpsGrant {
  enabled: boolean;
  allowed_actions: OrganizeAction[];
  allow_recycle: boolean;
  max_batch_items: number;
  updated_at?: string;
}

export interface RemoteFileInspection {
  file_id: string;
  parent_cid: string;
  ancestors: { cid: string; name: string }[] | null;
  name: string;
  is_dir: boolean;
  size: number;
  sha1: string;
  checksum_available: boolean;
  channel_used: ChannelType;
  allowed_operations: FileOpsAction[];
  unavailable_reasons: Partial<Record<FileOpsAction, string>>;
}

export interface FileOpsItemInput {
  action: FileOpsAction;
  file_id?: string;
  target_root_cid?: string;
  target_rel_path?: string;
  target_parent_cid?: string;
  target_name?: string;
}

export type CreateFileOpsPlanInput = { account_id: string; preview_idempotency_key?: string } & (
  | { items: FileOpsItemInput[] }
  | { compare_run_id: string; compare_item_ids: number[]; action: "organize" | "recycle"; target_root_cid?: string }
);

export interface FileOpsPlanItem extends FileOpsItemInput {
  item_id: string;
  seq: number;
  compare_item_id?: number;
  before_parent_cid: string;
  before_name: string;
  before_path_display: string;
  before_sha1: string;
  before_size: number;
  checksum_available: boolean;
  actual_parent_cid: string;
  actual_name: string;
  status: string;
  reason_code: string;
  step_state: string;
  error_message: string;
  attempts: number;
  channel_used: ChannelType;
  executed_at?: string;
  recycle_item_id?: string;
  recovery_hint?: { parent_cid: string; deleted_at: string; instructions: string; revert_endpoint?: string };
  reverted_at?: string;
}

export interface FileOpsPlan {
  plan_id: string;
  account_id: string;
  compare_run_id?: string;
  plan_digest: string;
  channel_planned: ChannelType;
  channel_used: ChannelType;
  channel_capabilities: ProviderCapabilities;
  has_recycle: boolean;
  recycle_count: number;
  status: string;
  total_items: number;
  planned_mkdir_count: number;
  succeeded_count: number;
  skipped_count: number;
  failed_count: number;
  needs_manual_count: number;
  reverted_count: number;
  preserved_siblings: { parent_cid: string; count: number; names: string[] }[];
  planned_mkdirs: {
    id: string; root_cid: string; rel_dir: string; status: string; created_cid: string; reason_code: string;
  }[] | null;
  items?: FileOpsPlanItem[];
  error_message: string;
  expires_at: string;
  confirmed_at?: string;
  created_at: string;
  updated_at: string;
}

type FileOpsPage = { status?: string; page?: number; page_size?: number };

export type ApiKeyScope = "read" | "operate" | "cloud_organize" | "cloud_recycle";

export interface ApiKeyView {
  id: string;
  name: string;
  key_prefix: string;
  scopes: ApiKeyScope[];
  fileops_grant?: FileOpsGrant;
  expires_at?: string | null;
  revoked_at?: string | null;
  last_used_at?: string | null;
  created_at: string;
  active: boolean;
}

export interface CreateApiKeyInput {
  name: string;
  scopes?: ApiKeyScope[];
  fileops_grant?: FileOpsGrant;
  expires_in_days?: number;
  expires_at?: string;
}

export interface CreateApiKeyResponse {
  api_key: ApiKeyView;
  secret_key: string;
}

export interface ApiErrorItem {
  index: number;
  message: string;
}

export class ApiError extends Error {
  status: number;
  code: string;
  items?: ApiErrorItem[];

  constructor(status: number, code: string, message: string, items?: ApiErrorItem[]) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.items = items;
  }
}

interface ApiErrorPayload {
  error?: {
    code?: string;
    message?: string;
    items?: ApiErrorItem[];
  };
}

type UnauthorizedListener = () => void;
const unauthorizedListeners = new Set<UnauthorizedListener>();

export function onSessionUnauthorized(listener: UnauthorizedListener): () => void {
  unauthorizedListeners.add(listener);
  return () => {
    unauthorizedListeners.delete(listener);
  };
}

async function requestJSON<T>(url: string, init?: RequestInit & { skipAuthRedirect?: boolean }): Promise<T> {
  const { skipAuthRedirect, ...fetchInit } = init ?? {};
  const headers: Record<string, string> = {};
  if (fetchInit.body !== undefined) {
    headers["Content-Type"] = "application/json";
  }

  const res = await fetch(url, {
    credentials: "same-origin",
    ...fetchInit,
    headers: {
      ...headers,
      ...(fetchInit.headers as Record<string, string> | undefined),
    },
  });

  const text = await res.text();
  let parsed: unknown = null;
  if (text) {
    try {
      parsed = JSON.parse(text);
    } catch {
      parsed = null;
    }
  }

  if (!res.ok) {
    const errBody = parsed as ApiErrorPayload | null;
    const code = errBody?.error?.code ?? `http_${res.status}`;
    const msg = errBody?.error?.message ?? `请求失败（HTTP ${res.status}）`;
    // 严格遵守契约：仅管理员会话失效返回 401 时触发登出态回退；115 上游凭据失效为 409，绝不登出管理员。
    if (res.status === 401 && !skipAuthRedirect) {
      for (const listener of unauthorizedListeners) {
        listener();
      }
    }
    throw new ApiError(res.status, code, msg, errBody?.error?.items);
  }

  return parsed as T;
}

function withQuery(path: string, params: Record<string, string | number | boolean | undefined>): string {
  const qs = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== "") {
      qs.set(k, String(v));
    }
  }
  const str = qs.toString();
  return str ? `${path}?${str}` : path;
}

async function requestAttachment(url: string, fallbackFilename: string): Promise<{ blob: Blob; filename: string }> {
  const res = await fetch(url, {
    credentials: "same-origin",
  });
  if (!res.ok) {
    let msg = `导出失败（HTTP ${res.status}）`;
    let code = `http_${res.status}`;
    try {
      const err = (await res.json()) as ApiErrorPayload;
      if (err?.error?.message) msg = err.error.message;
      if (err?.error?.code) code = err.error.code;
    } catch {
      // 忽略非 JSON 响应体
    }
    if (res.status === 401) {
      for (const listener of unauthorizedListeners) {
        listener();
      }
    }
    throw new ApiError(res.status, code, msg);
  }
  const disposition = res.headers.get("Content-Disposition") ?? "";
  const quotedMatch = /filename="([^"]+)"/.exec(disposition);
  const plainMatch = /filename=([^;\s]+)/.exec(disposition);
  const filename = quotedMatch?.[1] ?? plainMatch?.[1] ?? fallbackFilename;
  const blob = await res.blob();
  return { blob, filename };
}

const fileOpsPath = "/api/v1/modules/fileops";
const planPath = (id: string) => `${fileOpsPath}/plans/${encodeURIComponent(id)}`;

export const api = {
  inspectRemoteFile: (accountId: string, fileId: string) =>
    requestJSON<RemoteFileInspection>(`/api/v1/accounts/${encodeURIComponent(accountId)}/files/${encodeURIComponent(fileId)}`),
  getFileOpsPolicy: (accountId: string) =>
    requestJSON<FileOpsPolicy>(`${fileOpsPath}/policies/${encodeURIComponent(accountId)}`),
  updateFileOpsPolicy: (accountId: string, input: FileOpsPolicy & { confirm_root_cid_zero?: boolean }) =>
    requestJSON<FileOpsPolicy>(`${fileOpsPath}/policies/${encodeURIComponent(accountId)}`, {
      method: "PUT", body: JSON.stringify(input),
    }),
  createFileOpsPlan: (input: CreateFileOpsPlanInput) =>
    requestJSON<FileOpsPlan>(`${fileOpsPath}/plans`, { method: "POST", body: JSON.stringify(input) }),
  listFileOpsPlans: (params: FileOpsPage & { account_id?: string } = {}) =>
    requestJSON<PaginatedResponse<FileOpsPlan>>(withQuery(`${fileOpsPath}/plans`, params)),
  getFileOpsPlan: (id: string) => requestJSON<FileOpsPlan>(planPath(id)),
  listFileOpsPlanItems: (id: string, params: FileOpsPage = {}) =>
    requestJSON<PaginatedResponse<FileOpsPlanItem>>(withQuery(`${planPath(id)}/items`, params)),
  executeFileOpsPlan: (id: string, input: {
    plan_digest: string; idempotency_key: string; confirm_recycle?: boolean; expected_recycle_count?: number;
  }) => requestJSON<FileOpsPlan>(`${planPath(id)}/execute`, { method: "POST", body: JSON.stringify(input) }),
  cancelFileOpsPlan: (id: string) => requestJSON<FileOpsPlan>(`${planPath(id)}/cancel`, { method: "POST" }),
  retryFileOpsPlanFailed: (id: string, key: string) =>
    requestJSON<FileOpsPlan>(`${planPath(id)}/retry-failed`, {
      method: "POST", body: JSON.stringify({ idempotency_key: key }),
    }),
  revertFileOpsRecycledItem: (id: string, itemId: string) =>
    requestJSON<FileOpsPlanItem>(`${planPath(id)}/items/${encodeURIComponent(itemId)}/revert`, { method: "POST" }),

  // 健康检查与认证
  getHealth: () => requestJSON<HealthResponse>("/api/v1/health", { skipAuthRedirect: true }),
  getAuthStatus: () => requestJSON<AuthStatusResponse>("/api/v1/auth/status", { skipAuthRedirect: true }),
  setupAdmin: (username: string, password: string) =>
    requestJSON<{ user: AuthUser }>("/api/v1/auth/setup", {
      method: "POST",
      body: JSON.stringify({ username, password }),
      skipAuthRedirect: true,
    }),
  login: (username: string, password: string) =>
    requestJSON<{ user: AuthUser }>("/api/v1/auth/login", {
      method: "POST",
      body: JSON.stringify({ username, password }),
      skipAuthRedirect: true,
    }),
  logout: () =>
    requestJSON<{ ok: boolean }>("/api/v1/auth/logout", {
      method: "POST",
      skipAuthRedirect: true,
    }),
  getCapabilities: () => requestJSON<CapabilitiesResponse>("/api/v1/capabilities"),

  // 115 账号与双模连接
  listAccounts: () => requestJSON<{ items: AccountView[] }>("/api/v1/accounts"),
  createAccount: (input: CreateAccountInput) =>
    requestJSON<{ account: AccountView }>("/api/v1/accounts", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  updateAccount: (id: string, input: UpdateAccountInput) =>
    requestJSON<{ account: AccountView }>(`/api/v1/accounts/${encodeURIComponent(id)}`, {
      method: "PUT",
      body: JSON.stringify(input),
    }),
  updateAccountRouting: (id: string, routing_mode: RoutingMode, allow_cookie_fallback: boolean) =>
    requestJSON<{ account: AccountView }>(`/api/v1/accounts/${encodeURIComponent(id)}/routing`, {
      method: "PUT",
      body: JSON.stringify({ routing_mode, allow_cookie_fallback }),
    }),
  deleteAccount: (id: string) =>
    requestJSON<{ ok: boolean }>(`/api/v1/accounts/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  startOpenAPIQR: (id: string, app_id?: string) =>
    requestJSON<{ session: PKCEStartSession }>(`/api/v1/accounts/${encodeURIComponent(id)}/openapi/qr/start`, {
      method: "POST",
      body: JSON.stringify(app_id !== undefined ? { app_id } : {}),
    }),
  pollOpenAPIQR: (id: string, sessionId: string) =>
    requestJSON<{ result: PKCEPollResult }>(
      withQuery(`/api/v1/accounts/${encodeURIComponent(id)}/openapi/qr/status`, { session_id: sessionId })
    ),
  cancelOpenAPIQR: (id: string, sessionId: string) =>
    requestJSON<{ ok: boolean }>(
      withQuery(`/api/v1/accounts/${encodeURIComponent(id)}/openapi/qr`, { session_id: sessionId }),
      { method: "DELETE" }
    ),
  startCookieQR: (id: string, client_channel: CookieClientChannel) =>
    requestJSON<{ session: CookieQRStartSession }>(`/api/v1/accounts/${encodeURIComponent(id)}/cookie/qr/start`, {
      method: "POST",
      body: JSON.stringify({ client_channel }),
    }),
  pollCookieQR: (id: string, sessionId: string) =>
    requestJSON<{ result: CookieQRPollResult }>(
      withQuery(`/api/v1/accounts/${encodeURIComponent(id)}/cookie/qr/status`, { session_id: sessionId })
    ),
  importCookie: (id: string, cookie: string, client_channel: CookieClientChannel) =>
    requestJSON<{ account: AccountView; user_info: UserInfo | null }>(
      `/api/v1/accounts/${encodeURIComponent(id)}/cookie/import`,
      {
        method: "POST",
        body: JSON.stringify({ cookie, client_channel }),
      }
    ),
  probeAccount: (id: string) =>
    requestJSON<{ account: AccountView; user_info: UserInfo }>(
      `/api/v1/accounts/${encodeURIComponent(id)}/probe`,
      { method: "POST" }
    ),
  resumeAccountRisk: (id: string) =>
    requestJSON<{ account: AccountView }>(`/api/v1/accounts/${encodeURIComponent(id)}/resume-risk`, {
      method: "POST",
    }),
  listAccountDirs: (id: string, cid = "0", offset = 0, limit = 200, onlyDirs = true) =>
    requestJSON<DirListing>(
      withQuery(`/api/v1/accounts/${encodeURIComponent(id)}/dirs`, {
        cid,
        offset,
        limit,
        only_dirs: onlyDirs,
      })
    ),

  // 同步备份模块
  getSyncSummary: () => requestJSON<SyncSummary>("/api/v1/modules/sync/summary"),
  getExcludeDefaults: () => requestJSON<ExcludeDefaults>("/api/v1/modules/sync/exclude-defaults"),
  probeSourceMount: (path: string) =>
    requestJSON<MountCheckResult>("/api/v1/modules/sync/probe-source", {
      method: "POST",
      body: JSON.stringify({ path }),
    }),
  listSyncJobs: () => requestJSON<{ items: SyncJobView[] }>("/api/v1/modules/sync/jobs"),
  createSyncJob: (input: CreateSyncJobInput) =>
    requestJSON<{ job: SyncJobView }>("/api/v1/modules/sync/jobs", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  updateSyncJob: (id: string, input: UpdateSyncJobInput) =>
    requestJSON<{ job: SyncJobView }>(`/api/v1/modules/sync/jobs/${encodeURIComponent(id)}`, {
      method: "PUT",
      body: JSON.stringify(input),
    }),
  deleteSyncJob: (id: string) =>
    requestJSON<{ ok: boolean }>(`/api/v1/modules/sync/jobs/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  triggerSyncJob: (id: string) =>
    requestJSON<{ run: SyncRun }>(`/api/v1/modules/sync/jobs/${encodeURIComponent(id)}/run`, {
      method: "POST",
    }),
  pauseSyncJob: (id: string) =>
    requestJSON<{ ok: boolean; status: string }>(`/api/v1/modules/sync/jobs/${encodeURIComponent(id)}/pause`, {
      method: "POST",
    }),
  cancelSyncJob: (id: string) =>
    requestJSON<{ ok: boolean; status: string }>(`/api/v1/modules/sync/jobs/${encodeURIComponent(id)}/cancel`, {
      method: "POST",
    }),
  listSyncRuns: (params: { job_id?: string; status?: string; page?: number; page_size?: number }) =>
    requestJSON<PaginatedResponse<SyncRun>>(withQuery("/api/v1/modules/sync/runs", params)),
  listSyncFiles: (params: { job_id?: string; state?: string; search?: string; page?: number; page_size?: number }) =>
    requestJSON<PaginatedResponse<FileIndexItem>>(withQuery("/api/v1/modules/sync/files", params)),
  listSyncIssues: (params: {
    job_id?: string;
    type?: string;
    include_acknowledged?: boolean;
    page?: number;
    page_size?: number;
  }) => requestJSON<PaginatedResponse<IssueItem>>(withQuery("/api/v1/modules/sync/issues", params)),
  acknowledgeSyncIssue: (id: string) =>
    requestJSON<{ issue: IssueItem }>(`/api/v1/modules/sync/issues/${encodeURIComponent(id)}/acknowledge`, {
      method: "POST",
    }),

  // 通知告警模块
  listNotifyChannels: () => requestJSON<{ items: NotifyChannelView[] }>("/api/v1/modules/notify/channels"),
  createNotifyChannel: (input: CreateNotifyChannelInput) =>
    requestJSON<{ channel: NotifyChannelView }>("/api/v1/modules/notify/channels", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  updateNotifyChannel: (id: string, input: UpdateNotifyChannelInput) =>
    requestJSON<{ channel: NotifyChannelView }>(`/api/v1/modules/notify/channels/${encodeURIComponent(id)}`, {
      method: "PUT",
      body: JSON.stringify(input),
    }),
  deleteNotifyChannel: (id: string) =>
    requestJSON<{ ok: boolean }>(`/api/v1/modules/notify/channels/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  testNotifyChannel: (id: string) =>
    requestJSON<{ result: NotifyDeliveryResult }>(`/api/v1/modules/notify/channels/${encodeURIComponent(id)}/test`, {
      method: "POST",
    }),

  // 全局设置、密码与诊断导出
  getSettings: () => requestJSON<SettingsResponse>("/api/v1/settings"),
  updateSettings: (input: Partial<GlobalSettings>) =>
    requestJSON<SettingsResponse>("/api/v1/settings", {
      method: "PUT",
      body: JSON.stringify(input),
    }),
  changePassword: (current_password: string, new_password: string) =>
    requestJSON<{ ok: boolean }>("/api/v1/settings/password", {
      method: "POST",
      body: JSON.stringify({ current_password, new_password }),
    }),
  exportDiagnostics: () => requestAttachment("/api/v1/diagnostics/export", "115deck-diagnostics.json"),

  // 盘库与治理模块（v0.2 Insights，全程云端只读审计 & 源盘 :ro 零写入）
  getInsightsSummary: (accountId?: string) =>
    requestJSON<InsightsSummary>(withQuery("/api/v1/modules/insights/summary", { account_id: accountId })),

  // 云端元数据快照
  listSnapshots: (params: {
    account_id?: string;
    root_cid?: string;
    status?: string;
    limit?: number;
    offset?: number;
  } = {}) => requestJSON<{ items: TreeSnapshot[] }>(withQuery("/api/v1/modules/insights/snapshots", params)),
  startSnapshot: (input: StartSnapshotInput) =>
    requestJSON<{ snapshot: TreeSnapshot }>("/api/v1/modules/insights/snapshots", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  getSnapshot: (id: string) =>
    requestJSON<{ snapshot: TreeSnapshot }>(`/api/v1/modules/insights/snapshots/${encodeURIComponent(id)}`),
  resumeSnapshot: (id: string) =>
    requestJSON<{ snapshot: TreeSnapshot }>(`/api/v1/modules/insights/snapshots/${encodeURIComponent(id)}/resume`, {
      method: "POST",
    }),
  cancelSnapshot: (id: string) =>
    requestJSON<{ snapshot: TreeSnapshot }>(`/api/v1/modules/insights/snapshots/${encodeURIComponent(id)}/cancel`, {
      method: "POST",
    }),

  // 本地 vs 云端零流量离线比对
  listCompares: (params: { account_id?: string; status?: string; limit?: number; offset?: number } = {}) =>
    requestJSON<{ items: CompareRun[] }>(withQuery("/api/v1/modules/insights/compares", params)),
  startCompare: (input: StartCompareInput) =>
    requestJSON<{ run: CompareRun }>("/api/v1/modules/insights/compares", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  getCompare: (id: string) =>
    requestJSON<{ run: CompareRun }>(`/api/v1/modules/insights/compares/${encodeURIComponent(id)}`),
  listCompareItems: (
    id: string,
    params: { category?: string; search?: string; min_size?: number; page?: number; page_size?: number }
  ) =>
    requestJSON<PaginatedResponse<CompareItem>>(
      withQuery(`/api/v1/modules/insights/compares/${encodeURIComponent(id)}/items`, params)
    ),
  exportCompareReport: (id: string, format: "json" | "csv", category?: string) =>
    requestAttachment(
      withQuery(`/api/v1/modules/insights/compares/${encodeURIComponent(id)}/export`, {
        format,
        category: category || undefined,
      }),
      `115deck-compare-${id}.${format}`
    ),
  cancelCompare: (id: string) =>
    requestJSON<{ run: CompareRun }>(`/api/v1/modules/insights/compares/${encodeURIComponent(id)}/cancel`, {
      method: "POST",
    }),

  // 115 命名兼容性深度体检与安全 POSIX 修复脚本（仅本地体检支持脚本预览/下载）
  listNamingAudits: (params: {
    account_id?: string;
    source_type?: string;
    status?: string;
    limit?: number;
    offset?: number;
  } = {}) => requestJSON<{ items: NamingAuditRun[] }>(withQuery("/api/v1/modules/insights/naming/audits", params)),
  startNamingAudit: (input: StartNamingAuditInput) =>
    requestJSON<{ run: NamingAuditRun }>("/api/v1/modules/insights/naming/audits", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  getNamingAudit: (id: string) =>
    requestJSON<{ run: NamingAuditRun }>(`/api/v1/modules/insights/naming/audits/${encodeURIComponent(id)}`),
  listNamingAuditItems: (
    id: string,
    params: {
      severity?: string;
      rule_code?: string;
      fixable?: boolean;
      search?: string;
      page?: number;
      page_size?: number;
    }
  ) =>
    requestJSON<PaginatedResponse<NamingAuditItem>>(
      withQuery(`/api/v1/modules/insights/naming/audits/${encodeURIComponent(id)}/items`, params)
    ),
  previewNamingFixScript: (id: string) =>
    requestJSON<NamingFixScript>(
      withQuery(`/api/v1/modules/insights/naming/audits/${encodeURIComponent(id)}/fix-script`, { preview: 1 })
    ),
  downloadNamingFixScript: (id: string) =>
    requestAttachment(
      `/api/v1/modules/insights/naming/audits/${encodeURIComponent(id)}/fix-script`,
      `115deck-naming-fix-${id}.sh`
    ),

  // 云端 SHA-1 查重与目录容量/类别/冷热洞察（纯离线只读）
  getStorageOverview: (params: { account_id: string; root_cid?: string; min_duplicate_size?: number }) =>
    requestJSON<StorageOverview>(withQuery("/api/v1/modules/insights/storage/overview", params)),
  listStorageDuplicates: (params: {
    account_id: string;
    root_cid?: string;
    search?: string;
    min_size?: number;
    page?: number;
    page_size?: number;
  }) => requestJSON<StorageDuplicatesPage>(withQuery("/api/v1/modules/insights/storage/duplicates", params)),
  getStorageTopDirs: (params: {
    account_id: string;
    root_cid?: string;
    parent_cid?: string;
    max_depth?: number;
    limit?: number;
  }) => requestJSON<StorageTopDirsResult>(withQuery("/api/v1/modules/insights/storage/top-dirs", params)),
  getStorageTypes: (params: { account_id: string; root_cid?: string; ext_limit?: number }) =>
    requestJSON<StorageTypeBreakdownResult>(withQuery("/api/v1/modules/insights/storage/types", params)),
  getStorageTemperature: (params: { account_id: string; root_cid?: string }) =>
    requestJSON<StorageTemperatureResult>(withQuery("/api/v1/modules/insights/storage/temperature", params)),

  // 定时盘库巡检计划与执行历史
  listPatrols: (accountId?: string) =>
    requestJSON<{ items: PatrolScheduleView[] }>(
      withQuery("/api/v1/modules/insights/patrols", { account_id: accountId })
    ),
  createPatrol: (input: CreatePatrolInput) =>
    requestJSON<{ patrol: PatrolScheduleView }>("/api/v1/modules/insights/patrols", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  getPatrol: (id: string) =>
    requestJSON<{ patrol: PatrolScheduleView }>(`/api/v1/modules/insights/patrols/${encodeURIComponent(id)}`),
  updatePatrol: (id: string, input: UpdatePatrolInput) =>
    requestJSON<{ patrol: PatrolScheduleView }>(`/api/v1/modules/insights/patrols/${encodeURIComponent(id)}`, {
      method: "PUT",
      body: JSON.stringify(input),
    }),
  deletePatrol: (id: string) =>
    requestJSON<{ ok: boolean }>(`/api/v1/modules/insights/patrols/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  triggerPatrol: (id: string) =>
    requestJSON<{ run: PatrolRun }>(`/api/v1/modules/insights/patrols/${encodeURIComponent(id)}/run`, {
      method: "POST",
    }),
  listPatrolRuns: (params: {
    schedule_id?: string;
    account_id?: string;
    status?: string;
    page?: number;
    page_size?: number;
  }) => requestJSON<PaginatedResponse<PatrolRun>>(withQuery("/api/v1/modules/insights/patrols/runs", params)),

  // 校验补全下载模块（v0.3 Download，独立 /downloads 卷物理隔离 & SHA-1 原子落盘）
  getDownloadSummary: (accountId?: string) =>
    requestJSON<DownloadSummary>(withQuery("/api/v1/modules/download/summary", { account_id: accountId })),
  getDownloadStorageStatus: () => requestJSON<DownloadStorageStatus>("/api/v1/modules/download/storage-status"),
  listDownloadTasks: (params: {
    account_id?: string;
    status?: string;
    limit?: number;
    offset?: number;
    page?: number;
    page_size?: number;
  } = {}) => requestJSON<{ items: DownloadTask[]; total: number }>(withQuery("/api/v1/modules/download/tasks", params)),
  createDownloadTask: (input: CreateDownloadTaskInput) =>
    requestJSON<{ task: DownloadTask }>("/api/v1/modules/download/tasks", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  getDownloadTask: (id: string) =>
    requestJSON<{ task: DownloadTask }>(`/api/v1/modules/download/tasks/${encodeURIComponent(id)}`),
  listDownloadTaskItems: (
    id: string,
    params: { status?: string; search?: string; page?: number; page_size?: number } = {}
  ) =>
    requestJSON<PaginatedResponse<DownloadItem>>(
      withQuery(`/api/v1/modules/download/tasks/${encodeURIComponent(id)}/items`, params)
    ),
  pauseDownloadTask: (id: string) =>
    requestJSON<{ task: DownloadTask }>(`/api/v1/modules/download/tasks/${encodeURIComponent(id)}/pause`, {
      method: "POST",
    }),
  resumeDownloadTask: (id: string) =>
    requestJSON<{ task: DownloadTask }>(`/api/v1/modules/download/tasks/${encodeURIComponent(id)}/resume`, {
      method: "POST",
    }),
  cancelDownloadTask: (id: string) =>
    requestJSON<{ task: DownloadTask }>(`/api/v1/modules/download/tasks/${encodeURIComponent(id)}/cancel`, {
      method: "POST",
    }),
  deleteDownloadTask: (id: string, cleanupPart = false) =>
    requestJSON<DeleteDownloadTaskResult>(
      withQuery(`/api/v1/modules/download/tasks/${encodeURIComponent(id)}`, { cleanup_part: cleanupPart }),
      { method: "DELETE" }
    ),

  // 离线下载编排模块（v0.3 Offline，严格云端零删改）
  getOfflineSummary: (accountId?: string) =>
    requestJSON<OfflineSummary>(withQuery("/api/v1/modules/offline/summary", { account_id: accountId })),
  getOfflineQuota: (accountId: string) =>
    requestJSON<OfflineQuota>(withQuery("/api/v1/modules/offline/quota", { account_id: accountId })),
  listOfflineTasks: (params: {
    account_id?: string;
    status?: string;
    page?: number;
    page_size?: number;
  } = {}) => requestJSON<PaginatedResponse<OfflineTask>>(withQuery("/api/v1/modules/offline/tasks", params)),
  submitOfflineTasks: (input: OfflineSubmitInput) =>
    requestJSON<OfflineSubmitResult>("/api/v1/modules/offline/tasks", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  getOfflineTask: (id: string) =>
    requestJSON<{ task: OfflineTask }>(`/api/v1/modules/offline/tasks/${encodeURIComponent(id)}`),
  deleteOfflineLocalTask: (id: string) =>
    requestJSON<{ ok: boolean; local_only: boolean }>(`/api/v1/modules/offline/tasks/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  listOfflineRemoteTasks: (accountId: string, page = 1) =>
    requestJSON<OfflineRemoteTaskList>(
      withQuery("/api/v1/modules/offline/remote-tasks", { account_id: accountId, page })
    ),
  syncOfflineRemote: (accountId: string) =>
    requestJSON<OfflineSyncResult>("/api/v1/modules/offline/sync-remote", {
      method: "POST",
      body: JSON.stringify({ account_id: accountId }),
    }),

  // 分级 API Key 生命周期管理（仅管理员 Session 允许访问）
  listApiKeys: () => requestJSON<{ items: ApiKeyView[] }>("/api/v1/api-keys"),
  createApiKey: (input: CreateApiKeyInput) =>
    requestJSON<CreateApiKeyResponse>("/api/v1/api-keys", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  updateApiKeyPermissions: (id: string, input: Pick<ApiKeyView, "scopes" | "fileops_grant">) =>
    requestJSON<{ api_key: ApiKeyView }>(`/api/v1/api-keys/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(input),
    }),
  revokeApiKey: (id: string) =>
    requestJSON<{ api_key: ApiKeyView }>(`/api/v1/api-keys/${encodeURIComponent(id)}/revoke`, {
      method: "POST",
    }),
  deleteApiKey: (id: string) =>
    requestJSON<{ ok: boolean }>(`/api/v1/api-keys/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
};
