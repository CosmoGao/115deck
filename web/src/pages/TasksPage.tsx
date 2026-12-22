import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api, type AccountView, type DownloadStorageStatus } from "../api";
import { IconLink, IconPlus, IconRefresh, IconShield } from "../components/Icons";
import { useTaskQuery } from "../components/tasks/useTaskQuery";
import { DownloadTab } from "../components/tasks/DownloadTab";
import { FileOpsTab } from "../components/tasks/FileOpsTab";
import { OfflineTab } from "../components/tasks/OfflineTab";
import { AlertBanner, Badge, Button } from "../components/ui";
import type { AppRoute } from "../router";
import { useLiveStream } from "../sse";
import { accountStatusBadge, formatChannelName, formatRoutingMode } from "../utils/format";

export type TasksTabKey = "download" | "offline" | "fileops";

function resolveTasksTab(
  raw: string | null,
  downloadEnabled: boolean,
  offlineEnabled: boolean
): TasksTabKey {
  if (raw === "fileops" || (!downloadEnabled && !offlineEnabled)) return "fileops";
  if (raw === "offline" && offlineEnabled) return "offline";
  if (raw === "download" && downloadEnabled) return "download";
  return downloadEnabled ? "download" : "offline";
}

export function TasksPage({
  initialParams,
  fileOpsEnabled,
  downloadEnabled,
  offlineEnabled,
  onNavigateTab,
  onNavigate,
}: {
  initialParams: URLSearchParams;
  fileOpsEnabled: boolean;
  downloadEnabled: boolean;
  offlineEnabled: boolean;
  onNavigateTab: (query: Record<string, string | undefined>) => void;
  onNavigate: (route: AppRoute, query?: Record<string, string | undefined>) => void;
}) {
  const stream = useLiveStream();

  const [activeTab, setActiveTab] = useState<TasksTabKey>(() =>
    resolveTasksTab(initialParams.get("tab"), downloadEnabled, offlineEnabled)
  );
  const [selectedAccountId, setSelectedAccountId] = useState<string>(() => initialParams.get("account_id") ?? "");
  const [pendingCompareRunId, setPendingCompareRunId] = useState<string | undefined>(
    () => activeTab === "download" ? initialParams.get("compare_run_id") ?? undefined : undefined
  );

  const [accounts, setAccounts] = useState<AccountView[]>([]);
  const [storageStatus, setStorageStatus] = useState<DownloadStorageStatus | null>(null);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshSignal, setRefreshSignal] = useState(0);

  // 页头唯一主要操作组控制的抽屉状态
  const [downloadCreateOpen, setDownloadCreateOpen] = useState(false);
  const [offlineSubmitOpen, setOfflineSubmitOpen] = useState(false);
  const consumedCompareRef = useRef<string | null>(null);

  // 响应 URL 参数变化（含从 Insights → 离线比对跳转 ?tab=download&compare_run_id=<id>）
  useEffect(() => {
    const nextTab = resolveTasksTab(initialParams.get("tab"), downloadEnabled, offlineEnabled);
    setActiveTab(nextTab);
    const paramAcc = initialParams.get("account_id");
    if (paramAcc !== null) {
      setSelectedAccountId(paramAcc);
    }
    const cmpId = initialParams.get("compare_run_id");
    if (nextTab === "download" && cmpId && downloadEnabled && consumedCompareRef.current !== cmpId) {
      consumedCompareRef.current = cmpId;
      setPendingCompareRunId(cmpId);
      setActiveTab("download");
      setDownloadCreateOpen(true);
    }
  }, [initialParams, downloadEnabled, offlineEnabled]);

  const loadBase = useCallback(
    async (silent = false) => {
      if (silent) {
        setRefreshing(true);
      } else {
        setLoading(true);
      }
      setError(null);
      try {
        const [accRes, storageRes] = await Promise.all([
          api.listAccounts(),
          downloadEnabled ? api.getDownloadStorageStatus().catch(() => null) : Promise.resolve(null),
        ]);
        const accList = accRes.items ?? [];
        setAccounts(accList);
        setStorageStatus(storageRes);
        setSelectedAccountId((prev) => {
          if (!prev) return "";
          return accList.some((a) => a.id === prev) ? prev : "";
        });
      } catch (err) {
        setError(err instanceof Error ? err.message : "加载下载与离线基础上下文失败");
      } finally {
        setLoading(false);
        setRefreshing(false);
      }
    },
    [downloadEnabled]
  );

  const queryDownload = useCallback(() => api.getDownloadSummary(selectedAccountId || undefined), [selectedAccountId]);
  const queryOffline = useCallback(() => api.getOfflineSummary(selectedAccountId || undefined), [selectedAccountId]);
  const download = useTaskQuery(downloadEnabled ? queryDownload : null, refreshSignal, stream.tasksVersion);
  const offline = useTaskQuery(offlineEnabled ? queryOffline : null, refreshSignal, stream.tasksVersion);
  const downloadSummary = download.data;
  const offlineSummary = offline.data;
  const failedSummaries = [download.error && "下载", offline.error && "离线"].filter(Boolean);

  useEffect(() => {
    if (downloadSummary?.storage) setStorageStatus(downloadSummary.storage);
  }, [downloadSummary]);

  useEffect(() => {
    void loadBase(false);
  }, [loadBase]);

  useEffect(() => {
    if (stream.accountVersion > 0) void loadBase(true);
  }, [stream.accountVersion, loadBase]);

  const tabDefs = useMemo(() => {
    const list: Array<{ id: TasksTabKey; label: string; activeCount?: number }> = [];
    if (downloadEnabled) {
      list.push({
        id: "download",
        label: "校验补全下载",
        activeCount: downloadSummary ? downloadSummary.active_tasks + downloadSummary.pending_tasks : undefined,
      });
    }
    if (offlineEnabled) {
      list.push({
        id: "offline",
        label: "离线下载编排",
        activeCount: offlineSummary?.active_tasks,
      });
    }
    list.push({ id: "fileops", label: "云端整理" });
    return list;
  }, [downloadEnabled, offlineEnabled, downloadSummary, offlineSummary]);

  const runId = activeTab === "fileops" ? initialParams.get("compare_run_id") : null;
  const queryCompare = useCallback(() => api.getCompare(runId!), [runId]);
  const compare = useTaskQuery(runId ? queryCompare : null, refreshSignal);
  const accountId = compare.data?.run.account_id ?? selectedAccountId;
  const selectedAccount = useMemo(
    () => accounts.find((a) => a.id === accountId) ?? null,
    [accounts, accountId]
  );

  const storageReady = Boolean(
    storageStatus &&
      storageStatus.configured &&
      storageStatus.enabled &&
      storageStatus.isolated &&
      storageStatus.mount_status !== "ro"
  );

  const switchTab = (tab: TasksTabKey) => {
    if (tab === activeTab) return;
    setActiveTab(tab);
    onNavigateTab({
      tab,
      account_id: selectedAccountId || undefined,
    });
  };

  const handleGlobalRefresh = () => {
    setRefreshSignal((prev) => prev + 1);
    void loadBase(true);
  };

  const primaryAction = useMemo(() => {
    if (activeTab === "download" && downloadEnabled) {
      return {
        label: "新建补全下载",
        disabled: !storageReady || accounts.length === 0,
        title: !storageReady
          ? "需先挂载并配置独立 /downloads 读写卷（DECK_DOWNLOAD_DIR）后方可创建下载任务"
          : accounts.length === 0
            ? "请先配置至少一个 115 账号"
            : undefined,
        onClick: () => setDownloadCreateOpen(true),
      };
    }
    if (activeTab === "offline" && offlineEnabled && accounts.length > 0) {
      return {
        label: "提交离线下载",
        disabled: false,
        onClick: () => setOfflineSubmitOpen(true),
      };
    }
    return null;
  }, [activeTab, downloadEnabled, offlineEnabled, storageReady, accounts.length]);

  const clearPendingCompare = useCallback(() => {
    setPendingCompareRunId(undefined);
    if (initialParams.get("compare_run_id")) {
      onNavigateTab({
        tab: "download",
        account_id: selectedAccountId || undefined,
      });
    }
  }, [initialParams, onNavigateTab, selectedAccountId]);

  return (
    <div className={activeTab === "fileops" ? "deck-main-inner deck-fileops-page" : "deck-main-inner"}>
      {/* 统一页面头部（全局刷新 + 唯一主操作按钮） */}
      <div className="deck-page-header">
        <div className="deck-page-header-copy">
          <h1 className="deck-page-title">下载与云端任务</h1>
          <p className="deck-page-desc">
            管理校验补全下载、离线任务和授权范围内的云端整理计划。
          </p>
        </div>
        <div className="deck-page-actions">
          <Button
            variant="secondary"
            loading={loading || refreshing}
            loadingText="刷新中…"
            onClick={handleGlobalRefresh}
          >
            <IconRefresh size={16} />
            <span>刷新</span>
          </Button>
          {primaryAction ? (
            <Button
              variant="primary"
              disabled={primaryAction.disabled}
              title={primaryAction.title}
              onClick={primaryAction.onClick}
            >
              <IconPlus size={16} />
              <span>{primaryAction.label}</span>
            </Button>
          ) : null}
        </div>
      </div>

      {error ? (
        <AlertBanner
          tone="danger"
          title="读取基础上下文失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadBase(false)}>
              重试
            </Button>
          }
        >
          {error}
        </AlertBanner>
      ) : null}

      {/* 顶部全局账号筛选器与安全红线上下文条 */}
      <section className="deck-insights-bar" aria-label="任务账号筛选及安全边界">
        <div className="deck-insights-bar-main">
          <div className="deck-insights-account-picker">
            <label htmlFor="tasks-account-select" className="deck-label whitespace-nowrap">
              筛选 115 账号
            </label>
            <select
              id="tasks-account-select"
              className="deck-select deck-select-compact deck-select-auto min-w-[200px]"
              value={accountId}
              onChange={(e) => {
                setSelectedAccountId(e.target.value);
                if (activeTab === "fileops") onNavigateTab({ tab: activeTab, account_id: e.target.value });
              }}
              disabled={accounts.length === 0}
            >
              {accounts.length === 0 ? (
                <option value="">尚未配置 115 账号</option>
              ) : (
                <>
                  <option value="">全部账号（{accounts.length}）</option>
                  {accounts.map((acc) => (
                    <option key={acc.id} value={acc.id}>
                      {acc.name}
                    </option>
                  ))}
                </>
              )}
            </select>
          </div>

          {selectedAccount ? (
            <div className="flex flex-wrap items-center gap-2">
              <Badge tone={accountStatusBadge(selectedAccount.status).tone}>
                {accountStatusBadge(selectedAccount.status).label}
              </Badge>
              <Badge tone="neutral">
                通道：{formatChannelName(selectedAccount.active_channel)}（
                {formatRoutingMode(selectedAccount.routing_mode)}）
              </Badge>
            </div>
          ) : null}
        </div>

        <div className="flex flex-wrap items-center gap-2 shrink-0">
          <Badge tone="info">
            <IconShield size={16} />
            <span>{activeTab === "fileops" ? (fileOpsEnabled ? "已开启 · 确认后执行" : "当前只读") : "源盘 :ro 零写入 · 云端零删改"}</span>
          </Badge>
        </div>
      </section>

      {!loading && accounts.length === 0 && activeTab === "download" ? (
        <AlertBanner
          tone="warning"
          title="尚未配置 115 账号"
          actions={
            <Button variant="secondary" compact onClick={() => onNavigate("connections")}>
              <IconLink size={16} />
              <span>前往添加账号</span>
            </Button>
          }
        >
          补全下载与离线下载编排需先配置至少一个 115 账号并完成 OpenAPI 或独立端 Cookie 授权。
        </AlertBanner>
      ) : null}

      {/* 键盘可达双子页签 */}
      <div
        className="deck-tabs"
        role="tablist"
        aria-label="任务子视图"
        onKeyDown={(e) => {
          const idx = tabDefs.findIndex((t) => t.id === activeTab);
          if (idx === -1) return;
          let nextIdx: number | null = null;
          if (e.key === "ArrowRight") nextIdx = (idx + 1) % tabDefs.length;
          else if (e.key === "ArrowLeft") nextIdx = (idx - 1 + tabDefs.length) % tabDefs.length;
          else if (e.key === "Home") nextIdx = 0;
          else if (e.key === "End") nextIdx = tabDefs.length - 1;
          if (nextIdx !== null) {
            e.preventDefault();
            const nextId = tabDefs[nextIdx].id;
            switchTab(nextId);
            document.getElementById(`tasks-tab-${nextId}`)?.focus();
          }
        }}
      >
        {tabDefs.map((tab) => (
          <button
            key={tab.id}
            type="button"
            role="tab"
            id={`tasks-tab-${tab.id}`}
            tabIndex={activeTab === tab.id ? 0 : -1}
            aria-selected={activeTab === tab.id}
            aria-controls={`tasks-panel-${tab.id}`}
            className="deck-tab"
            onClick={() => switchTab(tab.id)}
          >
            <span>{tab.label}</span>
            {tab.activeCount && tab.activeCount > 0 ? <Badge tone="info">{tab.activeCount} 进行中</Badge> : null}
          </button>
        ))}
      </div>

      {failedSummaries.length > 0 ? (
        <AlertBanner
          tone="warning"
          title={`${failedSummaries.join("和")}任务摘要读取失败`}
          actions={
            <Button
              variant="secondary"
              compact
              onClick={() => {
                if (download.error) download.retry();
                if (offline.error) offline.retry();
              }}
            >
              重试
            </Button>
          }
        >
          相关统计暂不可用，仍可查看任务列表。
        </AlertBanner>
      ) : null}

      {/* 子视图内容 */}
      {activeTab === "download" && downloadEnabled ? (
        <DownloadTab
          accounts={accounts}
          selectedAccountId={selectedAccountId}
          summary={downloadSummary}
          storageStatus={storageStatus}
          storageLoading={loading}
          refreshSignal={refreshSignal}
          createDrawerOpen={downloadCreateOpen}
          initialCompareRunId={pendingCompareRunId}
          onClearInitialCompareRunId={clearPendingCompare}
          onOpenCreateDrawer={() => setDownloadCreateOpen(true)}
          onCloseCreateDrawer={() => setDownloadCreateOpen(false)}
          onDataChanged={download.retry}
          onNavigate={onNavigate}
        />
      ) : activeTab === "fileops" ? (
        <FileOpsTab
          key={accountId + initialParams.toString()}
          account={selectedAccount}
          accounts={accounts}
          enabled={fileOpsEnabled}
          refreshSignal={refreshSignal}
          compare={compare}
          params={initialParams}
          onSettings={() => onNavigate("settings", { tab: "fileops", account_id: accountId })}
          onClearCompare={() => {
            setSelectedAccountId(accountId);
            onNavigateTab({ tab: "fileops", account_id: accountId });
          }}
        />
      ) : offlineEnabled ? (
        <OfflineTab
          accounts={accounts}
          selectedAccountId={selectedAccountId}
          refreshSignal={refreshSignal}
          submitDrawerOpen={offlineSubmitOpen}
          onOpenSubmitDrawer={() => setOfflineSubmitOpen(true)}
          onCloseSubmitDrawer={() => setOfflineSubmitOpen(false)}
          onDataChanged={offline.retry}
          onNavigate={onNavigate}
        />
      ) : null}
    </div>
  );
}
