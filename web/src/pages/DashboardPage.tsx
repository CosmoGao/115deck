import { useCallback, useEffect, useState } from "react";
import {
  api,
  type AccountView,
  type HealthResponse,
  type InsightsSummary,
  type SyncSummary,
} from "../api";
import { IconCloudDownload, IconInsights, IconLink, IconRefresh, IconShield, IconSync } from "../components/Icons";
import { useTaskQuery } from "../components/tasks/useTaskQuery";
import { useToast } from "../components/Toast";
import { AlertBanner, Badge, Button, EmptyState, ProgressBar } from "../components/ui";
import type { AppRoute } from "../router";
import { useLiveStream } from "../sse";
import {
  accountStatusBadge,
  downloadPhaseLabel,
  formatBytes,
  formatChannelName,
  formatCookieClientChannel,
  formatCountdownTo,
  formatDateTime,
  formatPercent,
  formatRoutingMode,
  formatSpeed,
  runStatusBadge,
  snapshotStrategyLabel,
} from "../utils/format";

export function DashboardPage({
  health,
  syncEnabled,
  insightsEnabled,
  downloadEnabled,
  offlineEnabled,
  onNavigate,
}: {
  health: HealthResponse | null;
  syncEnabled: boolean;
  insightsEnabled: boolean;
  downloadEnabled: boolean;
  offlineEnabled: boolean;
  onNavigate: (route: AppRoute, query?: Record<string, string | undefined>) => void;
}) {
  const { pushToast } = useToast();
  const stream = useLiveStream();

  const [accounts, setAccounts] = useState<AccountView[]>([]);
  const [summary, setSummary] = useState<SyncSummary | null>(null);
  const [insightsSummary, setInsightsSummary] = useState<InsightsSummary | null>(null);
  const [refreshSignal, setRefreshSignal] = useState(0);
  const download = useTaskQuery(downloadEnabled ? api.getDownloadSummary : null, refreshSignal, stream.tasksVersion);
  const offline = useTaskQuery(offlineEnabled ? api.getOfflineSummary : null, refreshSignal, stream.tasksVersion);
  const downloadSummary = download.data;
  const offlineSummary = offline.data;
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [resumingId, setResumingId] = useState<string | null>(null);
  const [probingId, setProbingId] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState(() => Date.now());

  const loadData = useCallback(
    async (silent = false) => {
      if (silent) {
        setRefreshing(true);
      } else {
        setLoading(true);
      }
      setError(null);
      try {
        const [accRes, sumRes, insRes] = await Promise.all([
          api.listAccounts(),
          syncEnabled ? api.getSyncSummary() : Promise.resolve(null),
          insightsEnabled ? api.getInsightsSummary().catch(() => null) : Promise.resolve(null),
        ]);
        setAccounts(accRes.items ?? []);
        setSummary(sumRes);
        setInsightsSummary(insRes);
      } catch (err) {
        setError(err instanceof Error ? err.message : "读取总览数据失败");
      } finally {
        setLoading(false);
        setRefreshing(false);
      }
    },
    [syncEnabled, insightsEnabled]
  );

  useEffect(() => {
    void loadData(false);
  }, [loadData]);

  useEffect(() => {
    if (
      stream.syncVersion > 0 ||
      stream.accountVersion > 0 ||
      stream.insightsVersion > 0
    ) {
      void loadData(true);
    }
  }, [stream.syncVersion, stream.accountVersion, stream.insightsVersion, loadData]);

  useEffect(() => {
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  const handleResumeRisk = async (acc: AccountView) => {
    setResumingId(acc.id);
    try {
      const res = await api.resumeAccountRisk(acc.id);
      setAccounts((prev) => prev.map((item) => (item.id === acc.id ? res.account : item)));
      pushToast(`已人工解除账号「${acc.name}」的风控熔断窗口。`, "success");
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "解除风控熔断失败", "danger");
    } finally {
      setResumingId(null);
    }
  };

  const handleProbe = async (acc: AccountView) => {
    setProbingId(acc.id);
    try {
      const res = await api.probeAccount(acc.id);
      setAccounts((prev) => prev.map((item) => (item.id === acc.id ? res.account : item)));
      pushToast(`账号「${acc.name}」探活完成，当前状态：${accountStatusBadge(res.account.status).label}。`, "success");
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "账号探活失败", "danger");
    } finally {
      setProbingId(null);
    }
  };

  const riskPausedAccounts = accounts.filter((a) => a.risk.paused || a.status === "risk_paused");
  const expiredAccounts = accounts.filter((a) => a.status === "auth_expired");
  const totalUploads = (summary?.total_uploaded_rapid ?? 0) + (summary?.total_uploaded_oss ?? 0);

  const phaseLabel: Record<string, string> = {
    hashing: "计算本地 SHA-1",
    init: "秒传初始化",
    uploading: "OSS 分片上传",
    rapid_hit: "秒传命中",
    completed: "上传完成",
  };

  const sseBadgeTone =
    stream.status === "connected" ? "success" : stream.status === "reconnecting" ? "warning" : "neutral";
  const sseBadgeText =
    stream.status === "connected"
      ? "SSE 实时连接正常"
      : stream.status === "reconnecting"
        ? "SSE 断线重连中…"
        : "SSE 连接中…";

  return (
    <div className="deck-main-inner">
      <div className="deck-page-header">
        <div className="deck-page-header-copy">
          <h1 className="deck-page-title">总览</h1>
          <p className="deck-page-desc">
            监控 115 双模连接状态、风控退避窗口、实时传输进度与待处理冲突/命名拦截项。
          </p>
        </div>
        <div className="deck-page-actions">
          <Badge tone={sseBadgeTone}>{sseBadgeText}</Badge>
          <Button
            variant="secondary"
            loading={loading || refreshing || download.loading || offline.loading}
            loadingText="刷新中…"
            onClick={() => {
              setRefreshSignal((prev) => prev + 1);
              void loadData(true);
            }}
          >
            <IconRefresh size={16} />
            <span>刷新数据</span>
          </Button>
          {syncEnabled ? (
            <Button variant="primary" onClick={() => onNavigate("sync")}>
              <IconSync size={16} />
              <span>管理同步任务</span>
            </Button>
          ) : null}
        </div>
      </div>

      {error ? (
        <AlertBanner
          tone="danger"
          title="总览数据读取失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadData(false)}>
              重试
            </Button>
          }
        >
          {error}
        </AlertBanner>
      ) : null}

      {/* 风控熔断全局提示条 */}
      {riskPausedAccounts.map((acc) => {
        const until = acc.risk.paused_until ?? acc.risk_paused_until;
        const countdown = formatCountdownTo(until, nowMs);
        return (
          <AlertBanner
            key={acc.id}
            tone="danger"
            title={`风控熔断生效 · ${acc.name}`}
            actions={
              <Button
                variant="danger"
                loading={resumingId === acc.id}
                loadingText="解除中…"
                onClick={() => void handleResumeRisk(acc)}
              >
                人工解除恢复
              </Button>
            }
          >
            <div className="flex flex-col gap-1">
              <span>
                触发原因：{acc.risk.reason || acc.risk_reason || "触发 115 上游 405/429 限流或验证码风控"}（累计熔断{" "}
                <span className="font-mono-code tabular-nums">{acc.risk.trip_count}</span> 次）。
              </span>
              <span className="font-mono-code tabular-nums">
                退避倒计时：{countdown} · 预计自动恢复时间：{formatDateTime(until)}
              </span>
            </div>
          </AlertBanner>
        );
      })}

      {/* 凭据失效提醒条 */}
      {expiredAccounts.length > 0 ? (
        <AlertBanner
          tone="warning"
          title={`有 ${expiredAccounts.length} 个 115 账号凭据已过期`}
          actions={
            <Button variant="secondary" compact onClick={() => onNavigate("connections")}>
              前往重新授权
            </Button>
          }
        >
          受影响账号：{expiredAccounts.map((a) => a.name).join("、")}。同步调度已自动暂停该账号请求，请重新扫码授权。
        </AlertBanner>
      ) : null}

      {/* 4 个中性核心指标块（规范 10.4：带统计口径、不铺满彩虹 KPI 卡） */}
      {syncEnabled ? (
        <section aria-label="同步核心指标" className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
          <div className="deck-card flex flex-col gap-2">
            <span className="deck-text-muted font-medium">累计秒传命中率</span>
            <div className="text-2xl font-semibold tabular-nums font-mono-code">
              {loading && !summary ? "—" : totalUploads === 0 ? "—" : formatPercent(summary?.rapid_hit_rate)}
            </div>
            <p className="m-0 deck-small-text deck-text-muted tabular-nums">
              秒传 {summary?.total_uploaded_rapid ?? 0} / OSS 上传 {summary?.total_uploaded_oss ?? 0}（全部历史累计）
            </p>
          </div>

          <div className="deck-card flex flex-col gap-2">
            <span className="deck-text-muted font-medium">同步任务与待传队列</span>
            <div className="text-2xl font-semibold tabular-nums font-mono-code">
              {loading && !summary ? "—" : `${summary?.active_runs ?? 0} / ${summary?.total_jobs ?? 0}`}
            </div>
            <p className="m-0 deck-small-text deck-text-muted tabular-nums">
              待传 {summary?.pending_files ?? 0} 个文件 · 累计已传 {formatBytes(summary?.total_bytes_uploaded)}
            </p>
          </div>

          <button
            type="button"
            className="deck-card deck-card-interactive flex flex-col gap-2"
            onClick={() => onNavigate("sync", { tab: "issues", type: "conflict" })}
          >
            <div className="flex items-center justify-between gap-2 w-full">
              <span className="deck-text-muted font-medium">待处理冲突数</span>
              {(summary?.conflict_count ?? 0) > 0 ? (
                <Badge tone="warning">需人工确认</Badge>
              ) : (
                <Badge tone="neutral">无冲突</Badge>
              )}
            </div>
            <div
              className={`text-2xl font-semibold tabular-nums font-mono-code ${
                (summary?.conflict_count ?? 0) > 0 ? "deck-text-warning" : ""
              }`}
            >
              {loading && !summary ? "—" : (summary?.conflict_count ?? 0)}
            </div>
            <p className="m-0 deck-small-text deck-text-muted">同名异 SHA-1 已安全跳过 · 点击前往冲突队列</p>
          </button>

          <button
            type="button"
            className="deck-card deck-card-interactive flex flex-col gap-2"
            onClick={() => onNavigate("sync", { tab: "issues", type: "naming_blocked" })}
          >
            <div className="flex items-center justify-between gap-2 w-full">
              <span className="deck-text-muted font-medium">命名异常拦截数</span>
              {(summary?.naming_blocked_count ?? 0) > 0 ? (
                <Badge tone="warning">待处理</Badge>
              ) : (
                <Badge tone="neutral">正常</Badge>
              )}
            </div>
            <div
              className={`text-2xl font-semibold tabular-nums font-mono-code ${
                (summary?.naming_blocked_count ?? 0) > 0 ? "deck-text-warning" : ""
              }`}
            >
              {loading && !summary ? "—" : (summary?.naming_blocked_count ?? 0)}
            </div>
            <p className="m-0 deck-small-text deck-text-muted">非法字符或超长路径已拦截 · 点击查看修复建议</p>
          </button>
        </section>
      ) : null}

      {/* 盘库与空间洞察快捷摘要卡（仅当 capabilities 启用 insights 模块时渲染） */}
      {insightsEnabled ? (
        <section className="deck-card flex flex-col gap-4" aria-labelledby="dashboard-insights-heading">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <div className="flex flex-wrap items-center gap-2">
                <h2 id="dashboard-insights-heading" className="deck-section-title">
                  盘库与空间洞察
                </h2>
                <Badge tone="info">云端只读审计</Badge>
                {(insightsSummary?.active_snapshots ?? 0) > 0 ? (
                  <Badge tone="info">快照采集中</Badge>
                ) : null}
              </div>
              <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                基于本地云端目录树元数据缓存的零流量空间冗余与盘库治理摘要。
              </p>
            </div>
            <Button variant="secondary" compact onClick={() => onNavigate("insights")}>
              <IconInsights size={16} />
              <span>进入盘库与治理</span>
            </Button>
          </div>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
            <button
              type="button"
              className="deck-subpanel deck-card-interactive flex flex-col gap-1"
              onClick={() => onNavigate("insights", { tab: "snapshots" })}
            >
              <div className="flex items-center justify-between gap-2 w-full">
                <span className="deck-small-text deck-text-muted font-medium">最近云端快照</span>
                {insightsSummary?.latest_snapshot_status ? (
                  <Badge tone={runStatusBadge(insightsSummary.latest_snapshot_status).tone}>
                    {runStatusBadge(insightsSummary.latest_snapshot_status).label}
                  </Badge>
                ) : (
                  <Badge tone="neutral">未采集</Badge>
                )}
              </div>
              <div className="font-mono-code font-semibold tabular-nums">
                {insightsSummary?.latest_snapshot_at ? formatDateTime(insightsSummary.latest_snapshot_at) : "—"}
              </div>
              <span className="deck-small-text deck-text-muted tabular-nums">
                缓存 {insightsSummary?.cached_files ?? 0} 文件 · {formatBytes(insightsSummary?.cached_bytes ?? 0)}
              </span>
            </button>

            <button
              type="button"
              className="deck-subpanel deck-card-interactive flex flex-col gap-1"
              onClick={() => onNavigate("insights", { tab: "storage" })}
            >
              <div className="flex items-center justify-between gap-2 w-full">
                <span className="deck-small-text deck-text-muted font-medium">可回收冗余空间</span>
                {(insightsSummary?.duplicate_groups ?? 0) > 0 ? (
                  <Badge tone="warning">{insightsSummary?.duplicate_groups} 组重复</Badge>
                ) : (
                  <Badge tone="neutral">0 组</Badge>
                )}
              </div>
              <div
                className={`text-xl font-semibold font-mono-code tabular-nums ${
                  (insightsSummary?.reclaimable_bytes ?? 0) > 0 ? "deck-text-warning" : ""
                }`}
              >
                {loading && !insightsSummary ? "—" : formatBytes(insightsSummary?.reclaimable_bytes ?? 0)}
              </div>
              <span className="deck-small-text deck-text-muted">按 SHA-1 查重统计 · 点击查看查重与空间</span>
            </button>

            <button
              type="button"
              className="deck-subpanel deck-card-interactive flex flex-col gap-1"
              onClick={() => onNavigate("insights", { tab: "compare" })}
            >
              <div className="flex items-center justify-between gap-2 w-full">
                <span className="deck-small-text deck-text-muted font-medium">最近比对同名冲突</span>
                {(insightsSummary?.latest_conflict_count ?? 0) > 0 ? (
                  <Badge tone="danger">需核对</Badge>
                ) : (
                  <Badge tone="neutral">正常</Badge>
                )}
              </div>
              <div
                className={`text-xl font-semibold font-mono-code tabular-nums ${
                  (insightsSummary?.latest_conflict_count ?? 0) > 0 ? "deck-text-danger" : ""
                }`}
              >
                {loading && !insightsSummary ? "—" : (insightsSummary?.latest_conflict_count ?? 0)}
              </div>
              <span className="deck-small-text deck-text-muted tabular-nums">
                本地独有 {insightsSummary?.latest_local_only_count ?? 0} ·{" "}
                {insightsSummary?.latest_compare_at ? formatDateTime(insightsSummary.latest_compare_at) : "尚未比对"}
              </span>
            </button>

            <button
              type="button"
              className="deck-subpanel deck-card-interactive flex flex-col gap-1"
              onClick={() => onNavigate("insights", { tab: "naming" })}
            >
              <div className="flex items-center justify-between gap-2 w-full">
                <span className="deck-small-text deck-text-muted font-medium">最近命名深度体检异常</span>
                {(insightsSummary?.latest_naming_issue_count ?? 0) > 0 ? (
                  <Badge tone="warning">待核对</Badge>
                ) : (
                  <Badge tone="neutral">正常</Badge>
                )}
              </div>
              <div
                className={`text-xl font-semibold font-mono-code tabular-nums ${
                  (insightsSummary?.latest_naming_issue_count ?? 0) > 0 ? "deck-text-warning" : ""
                }`}
              >
                {loading && !insightsSummary ? "—" : (insightsSummary?.latest_naming_issue_count ?? 0)}
              </div>
              <span className="deck-small-text deck-text-muted">
                {insightsSummary?.latest_naming_at ? formatDateTime(insightsSummary.latest_naming_at) : "尚未体检"} ·
                巡检计划 {insightsSummary?.patrol_schedules_enabled ?? 0}/{insightsSummary?.patrol_schedules_total ?? 0}
              </span>
            </button>
          </div>
        </section>
      ) : null}

      {/* 下载与离线（Tasks）紧凑摘要卡（仅当 capabilities 启用 download 或 offline 时渲染） */}
      {downloadEnabled || offlineEnabled ? (
        <section
          className="deck-card flex flex-col gap-4"
          aria-labelledby="dashboard-tasks-heading"
          aria-busy={download.loading || offline.loading}
        >
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <div className="flex flex-wrap items-center gap-2">
                <h2 id="dashboard-tasks-heading" className="deck-section-title">
                  下载与离线（Tasks）
                </h2>
                {downloadEnabled && downloadSummary?.storage ? (
                  downloadSummary.storage.configured &&
                  downloadSummary.storage.enabled &&
                  downloadSummary.storage.isolated &&
                  downloadSummary.storage.mount_status !== "ro" ? (
                    <Badge tone="success">/downloads 卷隔离就绪</Badge>
                  ) : !downloadSummary.storage.configured ? (
                    <Badge tone="warning">/downloads 未配置（安全禁用）</Badge>
                  ) : (
                    <Badge tone="danger">/downloads 隔离或只读异常</Badge>
                  )
                ) : null}
                <Badge tone="info">云端零删改</Badge>
              </div>
              <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                独立卷 SHA-1 校验断点补全下载队列与 115 云端离线任务编排状态摘要。
              </p>
            </div>
            <Button variant="secondary" compact onClick={() => onNavigate("tasks")}>
              <IconCloudDownload size={16} />
              <span>前往下载与离线</span>
            </Button>
          </div>

          {(download.loading && !downloadSummary) || (offline.loading && !offlineSummary) ? (
            <span className="deck-text-muted" role="status">正在读取任务摘要…</span>
          ) : null}
          {download.error ? (
            <AlertBanner
              tone="warning"
              title="下载摘要读取失败"
              actions={<Button variant="secondary" compact onClick={download.retry}>重试下载摘要</Button>}
            >
              下载队列、卷隔离状态与文件冲突数量暂时未知。
            </AlertBanner>
          ) : null}
          {offline.error ? (
            <AlertBanner
              tone="warning"
              title="离线摘要读取失败"
              actions={<Button variant="secondary" compact onClick={offline.retry}>重试离线摘要</Button>}
            >
              离线任务的数量与进度暂时未知。
            </AlertBanner>
          ) : null}

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3">
            {downloadEnabled && downloadSummary ? (
              <button
                type="button"
                className="deck-subpanel deck-card-interactive flex flex-col gap-1"
                onClick={() => onNavigate("tasks", { tab: "download" })}
              >
                <div className="flex items-center justify-between gap-2 w-full">
                  <span className="deck-small-text deck-text-muted font-medium">活跃 / 待处理下载</span>
                  {downloadSummary.active_tasks > 0 ? (
                    <Badge tone="info">运行中</Badge>
                  ) : (
                    <Badge tone="neutral">空闲</Badge>
                  )}
                </div>
                <div className="text-xl font-semibold font-mono-code tabular-nums">
                  {downloadSummary.active_tasks} / {downloadSummary.pending_tasks}
                </div>
                <span className="deck-small-text deck-text-muted tabular-nums">
                  暂停/中断 {downloadSummary.paused_tasks} · 共 {downloadSummary.total_tasks} 个下载任务
                </span>
              </button>
            ) : null}

            {downloadEnabled && downloadSummary ? (
              <button
                type="button"
                className="deck-subpanel deck-card-interactive flex flex-col gap-1"
                onClick={() => onNavigate("tasks", { tab: "download" })}
              >
                <div className="flex items-center justify-between gap-2 w-full">
                  <span className="deck-small-text deck-text-muted font-medium">校验落盘与冲突</span>
                  {downloadSummary.failed_files > 0 ? (
                    <Badge tone="danger">{downloadSummary.failed_files} 失败</Badge>
                  ) : downloadSummary.conflict_files > 0 ? (
                    <Badge tone="warning">{downloadSummary.conflict_files} 冲突</Badge>
                  ) : (
                    <Badge tone="neutral">正常</Badge>
                  )}
                </div>
                <div className="text-xl font-semibold font-mono-code tabular-nums">
                  {downloadSummary.completed_files} 文件
                </div>
                <span className="deck-small-text deck-text-muted tabular-nums">
                  已下载 {formatBytes(downloadSummary.downloaded_bytes)} · 跳过{" "}
                  {downloadSummary.skipped_files}
                </span>
              </button>
            ) : null}

            {offlineEnabled && offlineSummary ? (
              <button
                type="button"
                className="deck-subpanel deck-card-interactive flex flex-col gap-1"
                onClick={() => onNavigate("tasks", { tab: "offline" })}
              >
                <div className="flex items-center justify-between gap-2 w-full">
                  <span className="deck-small-text deck-text-muted font-medium">进行中离线任务</span>
                  {offlineSummary.active_tasks > 0 ? (
                    <Badge tone="info">同步监控中</Badge>
                  ) : (
                    <Badge tone="neutral">空闲</Badge>
                  )}
                </div>
                <div className="text-xl font-semibold font-mono-code tabular-nums">
                  {offlineSummary.active_tasks}
                </div>
                <span className="deck-small-text deck-text-muted tabular-nums">
                  已完成 {offlineSummary.completed_tasks} · 失败 {offlineSummary.failed_tasks} · 共{" "}
                  {offlineSummary.total_tasks} 条记录
                </span>
              </button>
            ) : null}
          </div>
        </section>
      ) : null}

      {/* 实时传输速率与 SSE 事件监控 */}
      <section className="deck-card flex flex-col gap-4" aria-labelledby="live-transfer-heading">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 id="live-transfer-heading" className="deck-section-title">
              实时传输与事件流
            </h2>
            <p className="mt-1 mb-0 deck-small-text deck-text-muted">
              通过服务端 SSE（<span className="font-mono-code">/api/v1/events</span>）实时推送速率、当前文件与通道切换。
              {stream.lastHeartbeatAt ? ` 最近心跳：${formatDateTime(stream.lastHeartbeatAt)}` : ""}
            </p>
          </div>
          {syncEnabled ? (
            <Button variant="secondary" compact onClick={() => onNavigate("sync", { tab: "files" })}>
              查看文件队列
            </Button>
          ) : null}
        </div>

        {stream.activeTransfer ? (
          <div className="deck-subpanel flex flex-col gap-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2 min-w-0">
                <Badge tone={stream.activeTransfer.phase === "rapid_hit" ? "success" : "info"}>
                  {phaseLabel[stream.activeTransfer.phase] ?? stream.activeTransfer.phase}
                </Badge>
                {stream.activeTransfer.channel ? (
                  <Badge tone="neutral">通道：{formatChannelName(stream.activeTransfer.channel)}</Badge>
                ) : null}
                {stream.activeTransfer.resumed ? <Badge tone="info">断点续传</Badge> : null}
              </div>
              <div className="font-mono-code font-semibold tabular-nums">
                {formatSpeed(stream.activeTransfer.bytes_per_second)}
              </div>
            </div>

            <div className="font-mono-code break-all">{stream.activeTransfer.rel_path}</div>

            <ProgressBar
              value={stream.activeTransfer.bytes_transferred}
              max={Math.max(1, stream.activeTransfer.total_bytes)}
              label={`当前传输进度：${stream.activeTransfer.rel_path}`}
              tone={stream.activeTransfer.phase === "rapid_hit" || stream.activeTransfer.phase === "completed" ? "success" : "primary"}
            />

            <div className="flex flex-wrap items-center justify-between gap-2 deck-small-text deck-text-muted tabular-nums">
              <span>
                已传输 {formatBytes(stream.activeTransfer.bytes_transferred)} /{" "}
                {formatBytes(stream.activeTransfer.total_bytes)}
              </span>
              {stream.activeTransfer.total_parts ? (
                <span>
                  分片进度：{stream.activeTransfer.completed_parts ?? stream.activeTransfer.current_part ?? 0} /{" "}
                  {stream.activeTransfer.total_parts}
                </span>
              ) : null}
            </div>
          </div>
        ) : (
          <div className="deck-subpanel flex flex-wrap items-center justify-between gap-3">
            <div className="deck-text-muted">当前无正在上传的文件；触发同步任务后，此处将实时展示速率、分片进度与活跃通道。</div>
            <span className="font-mono-code tabular-nums deck-text-muted">0 B/s</span>
          </div>
        )}

        {Object.values(stream.downloadProgressByTask).length > 0 ? (
          <div className="flex flex-col gap-2">
            {Object.values(stream.downloadProgressByTask).map((dp) => (
              <div key={dp.task_id} className="deck-subpanel flex flex-col gap-2">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-2 min-w-0">
                    <Badge tone="info">校验补全下载 · {downloadPhaseLabel(dp.phase)}</Badge>
                    {dp.channel ? <Badge tone="neutral">通道：{formatChannelName(dp.channel)}</Badge> : null}
                    <span className="font-mono-code deck-small-text break-all">{dp.rel_path}</span>
                  </div>
                  <div className="flex items-center gap-2">
                    <span className="font-mono-code font-semibold tabular-nums">
                      {formatSpeed(dp.bytes_per_second)}
                    </span>
                    <Button variant="secondary" compact onClick={() => onNavigate("tasks", { tab: "download" })}>
                      查看下载队列
                    </Button>
                  </div>
                </div>
                <ProgressBar
                  value={dp.downloaded_bytes}
                  max={Math.max(1, dp.expected_size)}
                  label={`下载进度：${dp.rel_path}`}
                  tone={dp.phase === "completed" ? "success" : "primary"}
                />
              </div>
            ))}
          </div>
        ) : null}

        {Object.values(stream.activeSnapshotByAccount).length > 0 ? (
          <div className="flex flex-col gap-2">
            {Object.values(stream.activeSnapshotByAccount).map((snap) => (
              <div key={snap.snapshot_id} className="deck-subpanel flex flex-wrap items-center justify-between gap-2">
                <div className="flex flex-wrap items-center gap-2 min-w-0">
                  <Badge tone="info">云端快照扫描中</Badge>
                  <Badge tone="neutral">{snapshotStrategyLabel(snap.strategy_used)}</Badge>
                  <span className="font-mono-code deck-small-text break-all">
                    {snap.root_path_display || "/"}（已扫 {snap.dirs_scanned} 目录 / {snap.files_scanned} 文件，待扫{" "}
                    {snap.pending_dirs}）
                  </span>
                </div>
                <Button variant="secondary" compact onClick={() => onNavigate("insights", { tab: "snapshots" })}>
                  查看快照进度
                </Button>
              </div>
            ))}
          </div>
        ) : null}

        {stream.recentEvents.length > 0 ? (
          <div>
            <h3 className="deck-card-title mb-2">最近实时事件</h3>
            <ul className="m-0 p-0 list-none flex flex-col gap-2">
              {stream.recentEvents.slice(0, 6).map((ev) => (
                <li
                  key={ev.id}
                  className="flex flex-wrap items-baseline justify-between gap-2 rounded-lg border border-[var(--color-border)] px-3 py-2"
                >
                  <span className="break-words">{ev.summary}</span>
                  <span className="deck-small-text deck-text-muted font-mono-code tabular-nums whitespace-nowrap">
                    {formatDateTime(ev.timestamp)}
                  </span>
                </li>
              ))}
            </ul>
          </div>
        ) : null}
      </section>

      {/* 双模连接状态卡 */}
      <section className="flex flex-col gap-3" aria-labelledby="dual-mode-heading">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 id="dual-mode-heading" className="deck-section-title">
            双模连接状态
          </h2>
          <Button variant="secondary" compact onClick={() => onNavigate("connections")}>
            <IconLink size={16} />
            <span>管理连接与凭证</span>
          </Button>
        </div>

        {loading && accounts.length === 0 ? (
          <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
            <span className="deck-spinner" aria-hidden="true" />
            <span className="deck-text-muted">正在加载 115 账号连接状态…</span>
          </div>
        ) : accounts.length === 0 ? (
          <EmptyState
            icon={<IconLink size={32} />}
            title="尚未配置 115 账号"
            description="请先在「连接与凭证」页新增 115 账号，并完成 OpenAPI（自配 AppID + PKCE 扫码）或独立端 Cookie 扫码授权。"
            action={
              <Button variant="primary" onClick={() => onNavigate("connections")}>
                前往配置 115 账号
              </Button>
            }
          />
        ) : (
          <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
            {accounts.map((acc) => {
              const st = accountStatusBadge(acc.status);
              const spaceRatio = acc.space_total > 0 ? Math.min(100, Math.round((acc.space_used / acc.space_total) * 100)) : 0;
              return (
                <article key={acc.id} className="deck-card flex flex-col gap-4">
                  <div className="flex flex-wrap items-start justify-between gap-2">
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-2">
                        <h3 className="deck-card-title">{acc.name}</h3>
                        <Badge tone={st.tone}>{st.label}</Badge>
                        {acc.degraded ? <Badge tone="warning">自动降级中</Badge> : null}
                      </div>
                      <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                        路由策略：{formatRoutingMode(acc.routing_mode)} · 活跃通道：
                        <strong>{formatChannelName(acc.active_channel)}</strong>
                        {acc.user_id_115 ? ` · 115 UID：${acc.user_id_115}` : ""}
                      </p>
                    </div>
                    <Button
                      variant="secondary"
                      compact
                      loading={probingId === acc.id}
                      loadingText="探活中…"
                      onClick={() => void handleProbe(acc)}
                    >
                      立即探活
                    </Button>
                  </div>

                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                    <div className="deck-subpanel flex flex-col gap-1">
                      <div className="flex items-center justify-between gap-2">
                        <span className="font-medium">OpenAPI 通道</span>
                        <Badge tone={acc.openapi.configured ? "success" : "neutral"}>
                          {acc.openapi.configured ? `已配置 · v${acc.openapi.token_version ?? 1}` : "未授权"}
                        </Badge>
                      </div>
                      <div className="deck-small-text deck-text-muted tabular-nums">
                        令牌倒计时：{acc.openapi.configured ? formatCountdownTo(acc.openapi.access_expires_at, nowMs) : "—"}
                      </div>
                      <div className="deck-small-text deck-text-muted">
                        刷新状态：{acc.openapi.refresh_status || "—"}
                      </div>
                    </div>

                    <div className="deck-subpanel flex flex-col gap-1">
                      <div className="flex items-center justify-between gap-2">
                        <span className="font-medium">独立端 Cookie</span>
                        <Badge tone={acc.cookie.configured ? "success" : "neutral"}>
                          {acc.cookie.configured ? "在线已保存" : "未配置"}
                        </Badge>
                      </div>
                      <div className="deck-small-text deck-text-muted">
                        端标识：{acc.cookie.configured ? formatCookieClientChannel(acc.cookie.client_channel) : "—"}
                      </div>
                      <div className="deck-small-text deck-text-muted">
                        最近更新：{formatDateTime(acc.cookie.updated_at)}
                      </div>
                    </div>
                  </div>

                  <div className="flex flex-col gap-1">
                    <div className="flex items-center justify-between gap-2 deck-small-text">
                      <span className="deck-text-muted">云端空间配额</span>
                      <span className="font-mono-code tabular-nums">
                        {acc.space_total > 0
                          ? `${formatBytes(acc.space_used)} / ${formatBytes(acc.space_total)} (${spaceRatio}%)`
                          : "—（探活后刷新）"}
                      </span>
                    </div>
                    <ProgressBar
                      value={acc.space_used}
                      max={Math.max(1, acc.space_total)}
                      label={`${acc.name} 空间配额使用率`}
                      tone={spaceRatio >= 90 ? "warning" : "primary"}
                    />
                  </div>
                </article>
              );
            })}
          </div>
        )}
      </section>

      {/* 系统运行底座状态摘要 */}
      {health ? (
        <section className="deck-card" aria-labelledby="system-baseline-heading">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex items-center gap-2">
              <IconShield size={20} className="deck-text-muted" />
              <h2 id="system-baseline-heading" className="deck-card-title">
                系统安全与运行底座
              </h2>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Badge tone={health.status === "ok" ? "success" : "danger"}>
                服务：{health.status === "ok" ? "正常" : health.status}
              </Badge>
              <Badge tone="info">SQLite：{health.db.journal_mode?.toUpperCase() ?? "—"} (v{health.db.schema_version ?? 0})</Badge>
              <Badge tone={health.lock.held ? "success" : "danger"}>
                {health.lock.held ? "单实例 flock 有效" : "锁异常"}
              </Badge>
              <span className="deck-small-text deck-text-muted font-mono-code">
                v{health.version} · {health.go_version}
              </span>
            </div>
          </div>
        </section>
      ) : null}
    </div>
  );
}
