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
}

export interface AccountCapabilitySummary {
  account_id: string;
  name: string;
  status: AccountStatus;
  routing_mode: RoutingMode;
  active_channel?: ChannelType;
  capabilities: ProviderCapabilities;
}

export interface CapabilitiesResponse {
  version: string;
  modules: ModuleMeta[];
  capabilities: string[];
  accounts?: AccountCapabilitySummary[];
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

export class ApiError extends Error {
  status: number;
  code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
  }
}

interface ApiErrorPayload {
  error?: {
    code?: string;
    message?: string;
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
    throw new ApiError(res.status, code, msg);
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

export const api = {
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
  exportDiagnostics: async (): Promise<{ blob: Blob; filename: string }> => {
    const res = await fetch("/api/v1/diagnostics/export", {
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
    const match = /filename="([^"]+)"/.exec(disposition);
    const filename = match?.[1] ?? "115deck-diagnostics.json";
    const blob = await res.blob();
    return { blob, filename };
  },
};
