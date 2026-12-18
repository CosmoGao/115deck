import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import {
  api,
  ApiError,
  type AccountView,
  type OfflineQuota,
  type OfflineRemoteTaskList,
  type OfflineTask,
} from "../../api";
import type { AppRoute } from "../../router";
import { useLiveStream } from "../../sse";
import {
  formatBytes,
  formatChannelName,
  formatDateTime,
  offlineStatusBadge,
} from "../../utils/format";
import {
  IconCloudDownload,
  IconFolder,
  IconLink,
  IconPlus,
  IconRefresh,
  IconShield,
  IconTrash,
} from "../Icons";
import { ConfirmDialog, Drawer } from "../Overlay";
import { RemoteDirPickerModal } from "../RemoteDirPickerModal";
import { useToast } from "../Toast";
import {
  AlertBanner,
  Badge,
  Button,
  CopyButton,
  EmptyState,
  Field,
  fieldDescribedBy,
  focusInvalidField,
  Pagination,
  ProgressBar,
} from "../ui";

const OFFLINE_STATUS_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: "", label: "全部任务状态" },
  { value: "submitted", label: "已提交" },
  { value: "pending", label: "云端排队中" },
  { value: "downloading", label: "云端下载中" },
  { value: "completed", label: "已完成" },
  { value: "failed", label: "失败" },
  { value: "unknown", label: "待同步" },
];

const ALLOWED_SCHEMES = ["magnet:", "ed2k://", "http://", "https://", "ftp://", "thunder://"] as const;

function parseOfflineURLInput(raw: string): { urls: string[]; error: string | null } {
  const lines = raw
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
  if (lines.length === 0) {
    return { urls: [], error: "请输入至少一条离线下载链接（支持 magnet: / ed2k:// / http(s):// / ftp:// / thunder://）。" };
  }
  if (lines.length > 50) {
    return { urls: [], error: `单次最多提交 50 条链接，当前输入了 ${lines.length} 条。` };
  }
  for (let i = 0; i < lines.length; i++) {
    const lower = lines[i].toLowerCase();
    const ok = ALLOWED_SCHEMES.some((prefix) => lower.startsWith(prefix));
    if (!ok) {
      return {
        urls: [],
        error: `第 ${i + 1} 行链接协议不受支持，仅允许 magnet:、ed2k://、http://、https://、ftp:// 或 thunder://。`,
      };
    }
  }
  return { urls: lines, error: null };
}

type OfflineViewMode = "local" | "remote";

export function OfflineTab({
  accounts,
  selectedAccountId,
  refreshSignal,
  submitDrawerOpen,
  onOpenSubmitDrawer,
  onCloseSubmitDrawer,
  onDataChanged,
  onNavigate,
}: {
  accounts: AccountView[];
  selectedAccountId: string;
  refreshSignal: number;
  submitDrawerOpen: boolean;
  onOpenSubmitDrawer: () => void;
  onCloseSubmitDrawer: () => void;
  onDataChanged: () => void;
  onNavigate: (route: AppRoute, query?: Record<string, string | undefined>) => void;
}) {
  const { pushToast } = useToast();
  const stream = useLiveStream();

  const [viewMode, setViewMode] = useState<OfflineViewMode>("local");

  // 配额与云端对账目标账号（若顶部筛选为“全部账号”，则配额与远端列表默认展示首个账号）
  const effectiveAccountId = selectedAccountId || accounts[0]?.id || "";
  const effectiveAccount = useMemo(
    () => accounts.find((a) => a.id === effectiveAccountId) ?? null,
    [accounts, effectiveAccountId]
  );
  const accountHasCredential = Boolean(
    effectiveAccount &&
      effectiveAccount.status !== "unconfigured" &&
      (effectiveAccount.openapi.configured || effectiveAccount.cookie.configured)
  );
  const accountOfflineReady = Boolean(
    accountHasCredential && effectiveAccount?.capabilities?.offline_task !== false
  );

  const accountNameMap = useMemo(() => {
    const map = new Map<string, string>();
    for (const acc of accounts) {
      map.set(acc.id, acc.name);
    }
    return map;
  }, [accounts]);

  // 离线配额状态
  const [quota, setQuota] = useState<OfflineQuota | null>(null);
  const [quotaLoading, setQuotaLoading] = useState(false);
  const [quotaError, setQuotaError] = useState<string | null>(null);
  const [syncingRemote, setSyncingRemote] = useState(false);

  // 视图 1：本地编排任务列表
  const [localTasks, setLocalTasks] = useState<OfflineTask[]>([]);
  const [localTotal, setLocalTotal] = useState(0);
  const [statusFilter, setStatusFilter] = useState("");
  const [localPage, setLocalPage] = useState(1);
  const [localPageSize, setLocalPageSize] = useState(20);
  const [localLoading, setLocalLoading] = useState(true);
  const [localError, setLocalError] = useState<string | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<OfflineTask | null>(null);
  const [deletingLocal, setDeletingLocal] = useState(false);

  // 视图 2：远端实时任务列表（严格只读，零删除按钮）
  const [remoteList, setRemoteList] = useState<OfflineRemoteTaskList | null>(null);
  const [remotePage, setRemotePage] = useState(1);
  const [remoteLoading, setRemoteLoading] = useState(false);
  const [remoteError, setRemoteError] = useState<string | null>(null);

  // 提交离线下载抽屉表单状态
  const [formAccountId, setFormAccountId] = useState(effectiveAccountId);
  const [formUrlsText, setFormUrlsText] = useState("");
  const [formTargetCid, setFormTargetCid] = useState("0");
  const [formTargetDisplay, setFormTargetDisplay] = useState("/");
  const [formErrors, setFormErrors] = useState<Record<string, string | null>>({});
  const [formSubmitErr, setFormSubmitErr] = useState<string | null>(null);
  const [formValidationItems, setFormValidationItems] = useState<Array<{ index: number; message: string }>>([]);
  const [submitting, setSubmitting] = useState(false);
  const [dirPickerOpen, setDirPickerOpen] = useState(false);

  const wasDrawerOpenRef = useRef(false);
  const drawerDefaultsRef = useRef({ effectiveAccountId });
  drawerDefaultsRef.current = { effectiveAccountId };

  const loadQuota = useCallback(async () => {
    if (!effectiveAccountId || !accountOfflineReady) {
      setQuota(null);
      setQuotaError(null);
      setQuotaLoading(false);
      return;
    }
    setQuotaLoading(true);
    setQuotaError(null);
    try {
      const res = await api.getOfflineQuota(effectiveAccountId);
      setQuota(res);
    } catch (err) {
      setQuota(null);
      setQuotaError(err instanceof Error ? err.message : "读取离线下载配额失败");
    } finally {
      setQuotaLoading(false);
    }
  }, [effectiveAccountId, accountOfflineReady]);

  const loadLocalTasks = useCallback(
    async (silent = false) => {
      if (!silent) setLocalLoading(true);
      setLocalError(null);
      try {
        const res = await api.listOfflineTasks({
          account_id: selectedAccountId || undefined,
          status: statusFilter || undefined,
          page: localPage,
          page_size: localPageSize,
        });
        setLocalTasks(res.items ?? []);
        setLocalTotal(res.total ?? 0);
      } catch (err) {
        setLocalError(err instanceof Error ? err.message : "加载本地离线任务列表失败");
      } finally {
        setLocalLoading(false);
      }
    },
    [selectedAccountId, statusFilter, localPage, localPageSize]
  );

  const loadRemoteTasks = useCallback(async () => {
    if (!effectiveAccountId || !accountOfflineReady) {
      setRemoteList(null);
      setRemoteError(null);
      setRemoteLoading(false);
      return;
    }
    setRemoteLoading(true);
    setRemoteError(null);
    try {
      const res = await api.listOfflineRemoteTasks(effectiveAccountId, remotePage);
      setRemoteList(res);
    } catch (err) {
      setRemoteError(err instanceof Error ? err.message : "读取 115 云端实时离线任务失败");
    } finally {
      setRemoteLoading(false);
    }
  }, [effectiveAccountId, accountOfflineReady, remotePage]);

  useEffect(() => {
    setLocalPage(1);
    setRemotePage(1);
  }, [selectedAccountId]);

  useEffect(() => {
    void loadLocalTasks(false);
  }, [loadLocalTasks, refreshSignal]);

  useEffect(() => {
    void loadQuota();
  }, [loadQuota, refreshSignal]);

  useEffect(() => {
    if (viewMode === "remote") {
      void loadRemoteTasks();
    }
  }, [viewMode, loadRemoteTasks, refreshSignal]);

  const refreshRef = useRef({ loadLocalTasks, loadQuota, loadRemoteTasks, viewMode });
  refreshRef.current = { loadLocalTasks, loadQuota, loadRemoteTasks, viewMode };

  useEffect(() => {
    if (stream.tasksVersion === 0) return;
    void refreshRef.current.loadLocalTasks(true);
  }, [stream.tasksVersion]);

  useEffect(() => {
    const justOpened = submitDrawerOpen && !wasDrawerOpenRef.current;
    wasDrawerOpenRef.current = submitDrawerOpen;
    if (!justOpened) return;
    setFormAccountId(drawerDefaultsRef.current.effectiveAccountId);
    setFormUrlsText("");
    setFormTargetCid("0");
    setFormTargetDisplay("/");
    setFormErrors({});
    setFormSubmitErr(null);
    setFormValidationItems([]);
  }, [submitDrawerOpen]);

  const handleSyncRemote = async () => {
    if (!effectiveAccountId) return;
    setSyncingRemote(true);
    try {
      const res = await api.syncOfflineRemote(effectiveAccountId);
      pushToast(
        `远端进度同步完成：拉取 ${res.pages_fetched} 页（${res.remote_count} 条远端任务），更新 ${res.updated_count} 条本地状态。`,
        "success"
      );
      await Promise.all([
        loadLocalTasks(true),
        loadQuota(),
        viewMode === "remote" ? loadRemoteTasks() : Promise.resolve(),
      ]);
      onDataChanged();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "同步 115 云端离线进度失败", "danger");
    } finally {
      setSyncingRemote(false);
    }
  };

  const handleSubmitOffline = async (e: FormEvent) => {
    e.preventDefault();
    setFormSubmitErr(null);
    setFormValidationItems([]);

    const errs: Record<string, string | null> = {};
    if (!formAccountId) {
      errs.account = "请选择目标 115 账号。";
    }
    const parsed = parseOfflineURLInput(formUrlsText);
    if (parsed.error) {
      errs.urls = parsed.error;
    }

    setFormErrors(errs);
    if (errs.account) {
      focusInvalidField("offline-account");
      return;
    }
    if (errs.urls) {
      focusInvalidField("offline-urls");
      return;
    }

    setSubmitting(true);
    try {
      const res = await api.submitOfflineTasks({
        account_id: formAccountId,
        urls: parsed.urls,
        target_cid: formTargetCid.trim() || "0",
        target_path_display: formTargetDisplay.trim() || "/",
      });
      if (res.failed_count > 0) {
        pushToast(
          `离线提交完成：成功 ${res.submitted_count} 条，上游拒绝 ${res.failed_count} 条（可在列表中查看脱敏失败原因）。`,
          "warning"
        );
      } else {
        pushToast(`已成功提交 ${res.submitted_count} 条离线下载任务至 115 云端。`, "success");
      }
      onCloseSubmitDrawer();
      setLocalPage(1);
      await Promise.all([
        loadLocalTasks(true),
        loadQuota(),
        viewMode === "remote" ? loadRemoteTasks() : Promise.resolve(),
      ]);
      onDataChanged();
    } catch (err) {
      if (err instanceof ApiError && err.items && err.items.length > 0) {
        setFormValidationItems(err.items);
      }
      setFormSubmitErr(err instanceof Error ? err.message : "提交离线下载任务失败");
      window.requestAnimationFrame(() => focusInvalidField("offline-form-error"));
    } finally {
      setSubmitting(false);
    }
  };

  const handleConfirmDeleteLocal = async () => {
    if (!deleteTarget) return;
    setDeletingLocal(true);
    try {
      await api.deleteOfflineLocalTask(deleteTarget.id);
      pushToast("已清理该条本地离线编排记录（115 云端任务与文件不受任何影响）。", "success");
      setDeleteTarget(null);
      await loadLocalTasks(true);
      onDataChanged();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "清理本地离线记录失败", "danger");
    } finally {
      setDeletingLocal(false);
    }
  };

  const nonEmptyLineCount = useMemo(
    () =>
      formUrlsText
        .split(/\r?\n/)
        .map((l) => l.trim())
        .filter(Boolean).length,
    [formUrlsText]
  );

  if (accounts.length === 0) {
    return (
      <section
        id="tasks-panel-offline"
        role="tabpanel"
        aria-labelledby="tasks-tab-offline"
        className="flex flex-col gap-4"
      >
        <EmptyState
          icon={<IconLink size={32} />}
          title="尚未配置 115 账号"
          description="请先在「连接与凭证」页添加并授权至少一个 115 账号，随后即可提交离线下载任务并监控云端进度。"
          action={
            <Button variant="primary" onClick={() => onNavigate("connections")}>
              前往配置 115 账号
            </Button>
          }
        />
      </section>
    );
  }

  return (
    <section
      id="tasks-panel-offline"
      role="tabpanel"
      aria-labelledby="tasks-tab-offline"
      className="flex flex-col gap-4"
    >
      {/* 账号离线配额摘要与云端同步条 */}
      <div className="deck-card flex flex-wrap items-center justify-between gap-4">
        <div className="flex flex-col gap-1 min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <h2 className="deck-card-title">
              离线下载配额摘要{effectiveAccount ? ` · ${effectiveAccount.name}` : ""}
            </h2>
            <Badge tone="info">
              <IconShield size={16} />
              <span>云端零删改</span>
            </Badge>
            {quota?.channel_used ? <Badge tone="neutral">通道：{formatChannelName(quota.channel_used)}</Badge> : null}
          </div>

          {!accountHasCredential ? (
            <div className="flex flex-wrap items-center gap-2 deck-small-text deck-text-muted">
              <span>当前账号尚未完成 OpenAPI 或独立端 Cookie 授权，完成授权后即可自动查询离线配额与远端进度。</span>
              <Button variant="link" compact onClick={() => onNavigate("connections")}>
                前往配置授权
              </Button>
            </div>
          ) : !accountOfflineReady ? (
            <div className="deck-small-text deck-text-warning">
              当前账号激活通道暂不支持离线下载接口（offline_task），请在「连接与凭证」检查路由策略或凭据状态。
            </div>
          ) : quotaLoading && !quota ? (
            <div className="flex items-center gap-2 deck-small-text deck-text-muted" role="status">
              <span className="deck-spinner" aria-hidden="true" />
              <span>正在查询 115 离线下载配额…</span>
            </div>
          ) : quotaError ? (
            <div className="deck-small-text deck-text-warning">
              配额暂不可用：{quotaError}（账号凭据失效或处于风控窗口时将自动降级）
            </div>
          ) : quota?.available ? (
            <div className="flex flex-wrap items-center gap-3 deck-small-text tabular-nums">
              <span>
                剩余配额：<strong className="font-mono-code text-base">{quota.remain}</strong> /{" "}
                <span className="font-mono-code">{quota.total}</span>
              </span>
              <span className="deck-text-muted font-mono-code">已使用 {quota.used}</span>
              {!selectedAccountId && accounts.length > 1 ? (
                <span className="deck-text-muted">（顶部选定具体账号可切换对应配额与远端列表）</span>
              ) : null}
            </div>
          ) : (
            <div className="deck-small-text deck-text-muted">
              {quota?.message || "当前通道暂未返回配额数值，可直接提交离线任务或同步云端进度。"}
            </div>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-2 shrink-0">
          <Button
            variant="secondary"
            loading={syncingRemote}
            loadingText="同步中…"
            disabled={!effectiveAccountId || !accountOfflineReady}
            title={!accountOfflineReady ? "请先为该账号完成 OpenAPI 或 Cookie 授权" : undefined}
            onClick={() => void handleSyncRemote()}
          >
            <IconRefresh size={16} />
            <span>同步云端进度</span>
          </Button>
        </div>
      </div>

      {/* 双视角切换与筛选工具栏 */}
      <div className="deck-toolbar">
        <div className="flex flex-wrap items-center gap-2" role="group" aria-label="离线任务视图切换">
          <Button
            variant="secondary"
            compact
            aria-pressed={viewMode === "local"}
            onClick={() => setViewMode("local")}
          >
            <span>本地编排任务</span>
            <Badge tone="neutral">{localTotal}</Badge>
          </Button>
          <Button
            variant="secondary"
            compact
            aria-pressed={viewMode === "remote"}
            onClick={() => setViewMode("remote")}
          >
            <span>远端实时任务（只读）</span>
            {remoteList ? <Badge tone="neutral">{remoteList.total}</Badge> : null}
          </Button>
        </div>

        {viewMode === "local" ? (
          <div className="deck-filter-group justify-end">
            <select
              className="deck-select deck-select-compact deck-select-auto"
              aria-label="按离线任务状态筛选"
              value={statusFilter}
              onChange={(e) => {
                setStatusFilter(e.target.value);
                setLocalPage(1);
              }}
            >
              {OFFLINE_STATUS_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
            {statusFilter ? (
              <Button
                variant="ghost"
                compact
                onClick={() => {
                  setStatusFilter("");
                  setLocalPage(1);
                }}
              >
                重置筛选
              </Button>
            ) : null}
          </div>
        ) : (
          <div className="flex items-center gap-2">
            <Button
              variant="secondary"
              compact
              loading={remoteLoading}
              loadingText="刷新中…"
              onClick={() => void loadRemoteTasks()}
            >
              <IconRefresh size={16} />
              <span>刷新远端列表</span>
            </Button>
          </div>
        )}
      </div>

      {/* 视图 1：本地编排任务列表 */}
      {viewMode === "local" ? (
        <>
          {localError ? (
            <AlertBanner
              tone="danger"
              title="加载本地离线编排历史失败"
              actions={
                <Button variant="secondary" compact onClick={() => void loadLocalTasks(false)}>
                  重试
                </Button>
              }
            >
              {localError}
            </AlertBanner>
          ) : null}

          {localLoading && localTasks.length === 0 ? (
            <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在加载本地离线编排记录…</span>
            </div>
          ) : localTasks.length === 0 ? (
            <EmptyState
              icon={<IconCloudDownload size={32} />}
              title={statusFilter ? "当前筛选条件下无本地离线记录" : "暂无离线下载编排记录"}
              description={
                statusFilter
                  ? "可尝试放宽状态筛选条件，或切换至「远端实时任务（只读）」查看云端已有任务。"
                  : "支持批量提交 magnet / ed2k / http(s) / ftp / thunder 链接至指定 115 目录，来源链接自动脱敏并由后台低频对账同步进度。"
              }
              action={
                statusFilter ? (
                  <Button
                    variant="secondary"
                    onClick={() => {
                      setStatusFilter("");
                      setLocalPage(1);
                    }}
                  >
                    重置筛选
                  </Button>
                ) : (
                  <Button variant="secondary" onClick={onOpenSubmitDrawer}>
                    <IconPlus size={16} />
                    <span>提交离线下载</span>
                  </Button>
                )
              }
            />
          ) : (
            <>
              <div className="deck-table-wrap">
                <table className="deck-table">
                  <caption className="deck-table-caption-sr">本地离线下载编排任务历史列表</caption>
                  <thead>
                    <tr>
                      <th scope="col">任务名称与脱敏来源</th>
                      <th scope="col">状态</th>
                      <th scope="col">云端进度与体积</th>
                      <th scope="col">提交与同步时间</th>
                      <th scope="col" className="num">
                        本地操作
                      </th>
                    </tr>
                  </thead>
                  <tbody>
                    {localTasks.map((task) => {
                      const st = offlineStatusBadge(task.status);
                      const pct = Math.max(0, Math.min(100, Number(task.progress_percent || 0)));
                      return (
                        <tr key={task.id}>
                          <td>
                            <div className="flex flex-col gap-1 min-w-[220px]">
                              <div className="flex flex-wrap items-center gap-2">
                                <span className="font-medium break-words">
                                  {task.remote_name || "待远端解析任务名称"}
                                </span>
                                <Badge tone="neutral">{task.url_scheme || "link"}</Badge>
                                {task.channel_used ? (
                                  <Badge tone="info">{formatChannelName(task.channel_used)}</Badge>
                                ) : null}
                              </div>
                              <div className="deck-small-text deck-text-muted deck-path-code">
                                脱敏来源：{task.source_url_masked}
                              </div>
                              <div className="deck-small-text deck-text-muted">
                                账号：{accountNameMap.get(task.account_id) ?? task.account_id} · 目标目录：
                                <span className="font-mono-code">
                                  {task.target_path_display || "/"}（CID: {task.target_cid || "0"}）
                                </span>
                              </div>
                              {task.error_message ? (
                                <div className="deck-small-text deck-text-danger break-words">
                                  {task.error_message}
                                </div>
                              ) : null}
                            </div>
                          </td>
                          <td>
                            <Badge tone={st.tone}>{st.label}</Badge>
                          </td>
                          <td>
                            <div className="flex flex-col gap-1.5 min-w-[180px]">
                              <ProgressBar
                                value={pct}
                                max={100}
                                label={`离线任务进度 ${pct.toFixed(1)}%`}
                                tone={
                                  task.status === "completed"
                                    ? "success"
                                    : task.status === "failed"
                                      ? "danger"
                                      : "primary"
                                }
                              />
                              <div className="flex flex-wrap items-center justify-between gap-2 deck-small-text deck-text-muted font-mono-code tabular-nums">
                                <span>{pct.toFixed(1)}%</span>
                                <span>{task.size_bytes > 0 ? formatBytes(task.size_bytes) : "—"}</span>
                              </div>
                            </div>
                          </td>
                          <td className="deck-small-text deck-text-muted font-mono-code whitespace-nowrap">
                            <div>提交：{formatDateTime(task.submitted_at)}</div>
                            <div>同步：{formatDateTime(task.last_synced_at)}</div>
                          </td>
                          <td className="num">
                            <Button
                              variant="danger-secondary"
                              compact
                              onClick={() => setDeleteTarget(task)}
                            >
                              <IconTrash size={16} />
                              <span>清理本地记录</span>
                            </Button>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>

              <Pagination
                page={localPage}
                pageSize={localPageSize}
                total={localTotal}
                loading={localLoading}
                onPageChange={setLocalPage}
                onPageSizeChange={(size) => {
                  setLocalPageSize(size);
                  setLocalPage(1);
                }}
              />
            </>
          )}
        </>
      ) : (
        /* 视图 2：远端实时任务列表（严格只读，零删除按钮） */
        <div className="flex flex-col gap-4">
          <AlertBanner tone="info" title="115 远端离线任务只读视图">
            当前展示账号「{effectiveAccount?.name ?? "—"}」在 115 云端的实时离线任务列表。遵循云端零删改红线，本视图严格只读，不提供删除云端离线任务或云端文件的操作。
          </AlertBanner>

          {remoteError ? (
            <AlertBanner
              tone="danger"
              title="读取远端实时任务失败"
              actions={
                <Button variant="secondary" compact onClick={() => void loadRemoteTasks()}>
                  重试
                </Button>
              }
            >
              {remoteError}
            </AlertBanner>
          ) : null}

          {!accountOfflineReady ? (
            <EmptyState
              icon={<IconLink size={32} />}
              title="当前账号尚未授权离线通道"
              description="请先前往「连接与凭证」为该账号完成 OpenAPI 或独立端 Cookie 授权，随后即可只读查看 115 云端实时离线任务。"
              action={
                <Button variant="secondary" onClick={() => onNavigate("connections")}>
                  前往配置授权
                </Button>
              }
            />
          ) : remoteLoading && !remoteList ? (
            <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在拉取 115 云端实时离线任务…</span>
            </div>
          ) : !remoteList || (remoteList.tasks ?? []).length === 0 ? (
            <EmptyState
              icon={<IconCloudDownload size={32} />}
              title="远端暂无离线任务记录"
              description="该 115 账号云端离线列表当前为空，或请点击「提交离线下载」添加新任务。"
            />
          ) : (
            <>
              <div className="deck-table-wrap">
                <table className="deck-table">
                  <caption className="deck-table-caption-sr">115 云端远端实时离线任务只读列表</caption>
                  <thead>
                    <tr>
                      <th scope="col">远端任务名称与标识</th>
                      <th scope="col">状态</th>
                      <th scope="col">进度与体积</th>
                      <th scope="col">添加 / 更新时间</th>
                    </tr>
                  </thead>
                  <tbody>
                    {remoteList.tasks.map((rt, idx) => {
                      const st = offlineStatusBadge(rt.status);
                      const pct = Math.max(0, Math.min(100, Number(rt.percent_done || 0)));
                      return (
                        <tr key={`${rt.info_hash || "rt"}-${idx}`}>
                          <td>
                            <div className="flex flex-col gap-1 min-w-[220px]">
                              <span className="font-medium break-words">{rt.name || "未命名远端任务"}</span>
                              {rt.url_masked ? (
                                <div className="deck-small-text deck-text-muted deck-path-code">{rt.url_masked}</div>
                              ) : null}
                              {rt.info_hash ? (
                                <div className="inline-flex items-center gap-1 deck-small-text deck-text-muted font-mono-code">
                                  <span>Hash: {rt.info_hash.slice(0, 16)}…</span>
                                  <CopyButton
                                    value={rt.info_hash}
                                    label="复制"
                                    ariaLabel={`复制远端任务 ${rt.name || idx + 1} 的 InfoHash`}
                                  />
                                </div>
                              ) : null}
                            </div>
                          </td>
                          <td>
                            <Badge tone={st.tone}>{st.label}</Badge>
                          </td>
                          <td>
                            <div className="flex flex-col gap-1.5 min-w-[180px]">
                              <ProgressBar
                                value={pct}
                                max={100}
                                label={`远端任务进度 ${pct.toFixed(1)}%`}
                                tone={
                                  rt.status === "completed"
                                    ? "success"
                                    : rt.status === "failed"
                                      ? "danger"
                                      : "primary"
                                }
                              />
                              <div className="flex flex-wrap items-center justify-between gap-2 deck-small-text deck-text-muted font-mono-code tabular-nums">
                                <span>{pct.toFixed(1)}%</span>
                                <span>{rt.size > 0 ? formatBytes(rt.size) : "—"}</span>
                              </div>
                            </div>
                          </td>
                          <td className="deck-small-text deck-text-muted font-mono-code whitespace-nowrap">
                            <div>添加：{formatDateTime(rt.added_at)}</div>
                            <div>更新：{formatDateTime(rt.updated_at)}</div>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>

              <div className="deck-pagination" aria-label="远端离线任务分页">
                <div className="deck-text-muted tabular-nums">
                  共 {remoteList.total} 条远端任务 · 第 {remoteList.page} / {Math.max(1, remoteList.page_count)} 页
                </div>
                <div className="flex items-center gap-2">
                  <Button
                    variant="secondary"
                    compact
                    disabled={remoteLoading || remotePage <= 1}
                    onClick={() => setRemotePage((p) => Math.max(1, p - 1))}
                  >
                    上一页
                  </Button>
                  <Button
                    variant="secondary"
                    compact
                    disabled={remoteLoading || remotePage >= Math.max(1, remoteList.page_count)}
                    onClick={() => setRemotePage((p) => p + 1)}
                  >
                    下一页
                  </Button>
                </div>
              </div>
            </>
          )}
        </div>
      )}

      {/* 提交离线下载抽屉 */}
      <Drawer
        open={submitDrawerOpen}
        title="提交 115 离线下载任务"
        description="批量提交磁力、ed2k 或 HTTP(S) 链接至指定 115 云端目录，持久化记录将自动脱敏隐藏查询参数与私有密钥。"
        onClose={() => {
          if (!submitting) onCloseSubmitDrawer();
        }}
        footer={
          <>
            <Button variant="secondary" disabled={submitting} onClick={onCloseSubmitDrawer}>
              取消
            </Button>
            <Button
              type="submit"
              form="deck-offline-submit-form"
              variant="primary"
              loading={submitting}
              loadingText="提交中…"
            >
              提交至 115 云端
            </Button>
          </>
        }
      >
        <form
          id="deck-offline-submit-form"
          onSubmit={(e) => void handleSubmitOffline(e)}
          noValidate
          className="flex flex-col gap-4"
        >
          <AlertBanner tone="info" title="云端零删改安全说明">
            云端零删改：本模块仅提交新增离线任务与监控进度，绝不删除、覆盖或静默重命名 115 云端已有文件。
          </AlertBanner>

          {formSubmitErr ? (
            <div id="offline-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title="离线任务提交失败">
                <p className="m-0">{formSubmitErr}</p>
                {formValidationItems.length > 0 ? (
                  <ul className="mt-2 mb-0 pl-5 deck-small-text">
                    {formValidationItems.map((it) => (
                      <li key={it.index}>
                        第 {it.index + 1} 条：{it.message}
                      </li>
                    ))}
                  </ul>
                ) : null}
              </AlertBanner>
            </div>
          ) : null}

          <Field id="offline-account" label="目标 115 账号" required error={formErrors.account}>
            <select
              id="offline-account"
              className="deck-select"
              value={formAccountId}
              onChange={(e) => {
                setFormAccountId(e.target.value);
                if (formErrors.account) setFormErrors((prev) => ({ ...prev, account: null }));
              }}
              aria-invalid={formErrors.account ? "true" : "false"}
              aria-describedby={fieldDescribedBy("offline-account", false, Boolean(formErrors.account))}
              disabled={submitting}
              required
            >
              <option value="">请选择 115 账号…</option>
              {accounts.map((acc) => (
                <option key={acc.id} value={acc.id}>
                  {acc.name}
                </option>
              ))}
            </select>
          </Field>

          <Field
            id="offline-urls"
            label={`离线下载链接（每行一条，当前 ${nonEmptyLineCount} / 50 条）`}
            required
            help="支持 magnet:、ed2k://、http://、https://、ftp://、thunder://；持久化与界面展示时将自动脱敏隐藏查询参数与 passkey。"
            error={formErrors.urls}
          >
            <textarea
              id="offline-urls"
              rows={6}
              className="deck-textarea font-mono-code"
              placeholder={"magnet:?xt=urn:btih:...\nhttps://example.com/archive.iso"}
              value={formUrlsText}
              onChange={(e) => {
                setFormUrlsText(e.target.value);
                if (formErrors.urls) setFormErrors((prev) => ({ ...prev, urls: null }));
              }}
              aria-invalid={formErrors.urls ? "true" : "false"}
              aria-describedby={fieldDescribedBy("offline-urls", true, Boolean(formErrors.urls))}
              disabled={submitting}
              required
            />
          </Field>

          <Field
            id="offline-target-dir"
            label="云端目标保存目录"
            help="默认保存至所选 115 账号根目录（CID: 0），可点击「选择目录」浏览指定文件夹。"
          >
            <div className="flex flex-wrap items-center gap-2">
              <input
                id="offline-target-dir"
                type="text"
                readOnly
                className="deck-input font-mono-code flex-1 min-w-0"
                value={`${formTargetDisplay || "/"}（CID: ${formTargetCid || "0"}）`}
                aria-describedby="offline-target-dir-help"
              />
              <Button
                variant="secondary"
                disabled={submitting || !formAccountId}
                onClick={() => setDirPickerOpen(true)}
              >
                <IconFolder size={16} />
                <span>选择目录</span>
              </Button>
            </div>
          </Field>
        </form>
      </Drawer>

      {/* 仅清理本地记录确认弹窗 */}
      <ConfirmDialog
        open={Boolean(deleteTarget)}
        title="仅清理本地离线编排记录"
        description="此操作仅删除本地 SQLite 中的编排历史记录（local_only），绝不会取消、修改或删除 115 云端的离线任务及云端文件。"
        confirmLabel="清理本地记录"
        danger
        loading={deletingLocal}
        onCancel={() => setDeleteTarget(null)}
        onConfirm={() => void handleConfirmDeleteLocal()}
      >
        <p className="m-0">
          确认移除本地记录「<strong>{deleteTarget?.remote_name || deleteTarget?.source_url_masked || "—"}</strong>
          」？该操作严格仅作用于本地数据库，<strong>不影响 115 云端任务与任何云端文件</strong>。
        </p>
      </ConfirmDialog>

      <RemoteDirPickerModal
        open={dirPickerOpen}
        accountId={formAccountId}
        initialCid={formTargetCid}
        initialPathDisplay={formTargetDisplay}
        onClose={() => setDirPickerOpen(false)}
        onSelect={(cid, display) => {
          setFormTargetCid(cid);
          setFormTargetDisplay(display);
        }}
      />
    </section>
  );
}
