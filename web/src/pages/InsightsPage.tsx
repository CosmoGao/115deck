import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api, type AccountView, type InsightsSummary, type SyncJobView } from "../api";
import { IconLink, IconPlus, IconRefresh, IconShield } from "../components/Icons";
import { CompareTab } from "../components/insights/CompareTab";
import { NamingTab } from "../components/insights/NamingTab";
import { PatrolsTab } from "../components/insights/PatrolsTab";
import { SnapshotsTab } from "../components/insights/SnapshotsTab";
import { StorageTab } from "../components/insights/StorageTab";
import { AlertBanner, Badge, Button, EmptyState } from "../components/ui";
import type { AppRoute } from "../router";
import { useLiveStream } from "../sse";
import { accountStatusBadge, formatChannelName, formatRoutingMode } from "../utils/format";

export type InsightsTabKey = "snapshots" | "compare" | "naming" | "storage" | "patrols";

const TAB_DEFS: ReadonlyArray<{ id: InsightsTabKey; label: string }> = [
  { id: "snapshots", label: "云端快照" },
  { id: "compare", label: "离线比对" },
  { id: "naming", label: "命名体检" },
  { id: "storage", label: "查重与空间" },
  { id: "patrols", label: "定时巡检" },
];

function parseInsightsTab(raw: string | null): InsightsTabKey {
  if (raw === "compare" || raw === "naming" || raw === "storage" || raw === "patrols") {
    return raw;
  }
  return "snapshots";
}

export function InsightsPage({
  initialParams,
  syncEnabled,
  fileOpsEnabled,
  downloadEnabled,
  onNavigateTab,
  onNavigate,
}: {
  initialParams: URLSearchParams;
  syncEnabled: boolean;
  fileOpsEnabled: boolean;
  downloadEnabled: boolean;
  onNavigateTab: (query: Record<string, string | undefined>) => void;
  onNavigate: (route: AppRoute, query?: Record<string, string | undefined>) => void;
}) {
  const stream = useLiveStream();

  const [activeTab, setActiveTab] = useState<InsightsTabKey>(() => parseInsightsTab(initialParams.get("tab")));
  const [storageInitialRootCid, setStorageInitialRootCid] = useState<string | undefined>(
    () => initialParams.get("root_cid") ?? undefined
  );

  const [accounts, setAccounts] = useState<AccountView[]>([]);
  const [syncJobs, setSyncJobs] = useState<SyncJobView[]>([]);
  const [selectedAccountId, setSelectedAccountId] = useState<string>(() => initialParams.get("account_id") ?? "");
  const [summary, setSummary] = useState<InsightsSummary | null>(null);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshSignal, setRefreshSignal] = useState(0);

  // 各子视图新建抽屉状态（由页头唯一主要操作组触发）
  const [snapshotCreateOpen, setSnapshotCreateOpen] = useState(false);
  const [compareCreateOpen, setCompareCreateOpen] = useState(false);
  const [namingCreateOpen, setNamingCreateOpen] = useState(false);
  const [patrolCreateOpen, setPatrolCreateOpen] = useState(false);

  // 同步外部 URL query 变化
  useEffect(() => {
    const nextTab = parseInsightsTab(initialParams.get("tab"));
    setActiveTab(nextTab);
    const paramAcc = initialParams.get("account_id");
    if (paramAcc) {
      setSelectedAccountId(paramAcc);
    }
    const paramRoot = initialParams.get("root_cid");
    if (paramRoot) {
      setStorageInitialRootCid(paramRoot);
    }
  }, [initialParams]);

  const loadBase = useCallback(
    async (silent = false) => {
      if (silent) {
        setRefreshing(true);
      } else {
        setLoading(true);
      }
      setError(null);
      try {
        const [accRes, jobsRes] = await Promise.all([
          api.listAccounts(),
          syncEnabled ? api.listSyncJobs().catch(() => ({ items: [] as SyncJobView[] })) : Promise.resolve({ items: [] as SyncJobView[] }),
        ]);
        const accList = accRes.items ?? [];
        setAccounts(accList);
        setSyncJobs(jobsRes.items ?? []);
        setSelectedAccountId((prev) => {
          if (prev && accList.some((a) => a.id === prev)) return prev;
          return accList[0]?.id ?? "";
        });
      } catch (err) {
        setError(err instanceof Error ? err.message : "加载账号与盘库基础信息失败");
      } finally {
        setLoading(false);
        setRefreshing(false);
      }
    },
    [syncEnabled]
  );

  const loadSummary = useCallback(async () => {
    try {
      const res = await api.getInsightsSummary(selectedAccountId || undefined);
      setSummary(res);
    } catch {
      // 忽略轻量摘要刷新错误
    }
  }, [selectedAccountId]);

  useEffect(() => {
    void loadBase(false);
  }, [loadBase]);

  useEffect(() => {
    void loadSummary();
  }, [loadSummary, refreshSignal]);

  const baseRefreshRef = useRef({ loadBase, loadSummary });
  baseRefreshRef.current = { loadBase, loadSummary };

  useEffect(() => {
    if (stream.accountVersion > 0) {
      void baseRefreshRef.current.loadBase(true);
    }
  }, [stream.accountVersion]);

  useEffect(() => {
    if (stream.insightsVersion > 0) {
      void baseRefreshRef.current.loadSummary();
    }
  }, [stream.insightsVersion]);

  const selectedAccount = useMemo(
    () => accounts.find((a) => a.id === selectedAccountId) ?? null,
    [accounts, selectedAccountId]
  );

  const switchTab = (tab: InsightsTabKey, extra?: Record<string, string | undefined>) => {
    setActiveTab(tab);
    onNavigateTab({ tab, ...extra });
  };

  const handleGlobalRefresh = () => {
    setRefreshSignal((prev) => prev + 1);
    void loadBase(true);
  };

  const primaryActionMeta: { label: string; onClick: () => void; disabled: boolean } | null = useMemo(() => {
    switch (activeTab) {
      case "snapshots":
        return {
          label: "发起云端快照",
          onClick: () => setSnapshotCreateOpen(true),
          disabled: accounts.length === 0,
        };
      case "compare":
        return {
          label: "发起离线比对",
          onClick: () => setCompareCreateOpen(true),
          disabled: accounts.length === 0,
        };
      case "naming":
        return {
          label: "发起命名体检",
          onClick: () => setNamingCreateOpen(true),
          disabled: false,
        };
      case "patrols":
        return {
          label: "新建巡检计划",
          onClick: () => setPatrolCreateOpen(true),
          disabled: accounts.length === 0,
        };
      case "storage":
      default:
        return null;
    }
  }, [activeTab, accounts.length]);

  const activeAccountSnap = selectedAccountId ? stream.activeSnapshotByAccount[selectedAccountId] : undefined;
  const activeSnapshotCount = Math.max(
    summary?.active_snapshots ?? 0,
    activeAccountSnap ? 1 : 0
  );

  return (
    <div className="deck-main-inner">
      {/* 页头与唯一主要操作组 */}
      <div className="deck-page-header">
        <div className="deck-page-header-copy">
          <h1 className="deck-page-title">盘库与治理</h1>
          <p className="deck-page-desc">
            零下载流量采集云端目录树元数据快照，离线执行本地-云端五分类比对、115 命名兼容性深度体检、SHA-1 查重空间洞察与 Cron 定时巡检。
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
          {primaryActionMeta ? (
            <Button
              variant="primary"
              disabled={primaryActionMeta.disabled}
              onClick={primaryActionMeta.onClick}
            >
              <IconPlus size={16} />
              <span>{primaryActionMeta.label}</span>
            </Button>
          ) : null}
        </div>
      </div>

      {error ? (
        <AlertBanner
          tone="danger"
          title="读取盘库基础信息失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadBase(false)}>
              重试
            </Button>
          }
        >
          {error}
        </AlertBanner>
      ) : null}

      {/* 顶部账号上下文条（账号选择器 + 当前通道/export_dir 能力徽标 + 只读安全标识） */}
      <section className="deck-insights-bar" aria-label="盘库账号与安全边界上下文">
        <div className="deck-insights-bar-main">
          <div className="deck-insights-account-picker">
            <label htmlFor="insights-account-select" className="deck-label whitespace-nowrap">
              当前 115 账号
            </label>
            <select
              id="insights-account-select"
              className="deck-select deck-select-compact deck-select-auto min-w-[200px]"
              value={selectedAccountId}
              onChange={(e) => setSelectedAccountId(e.target.value)}
              disabled={accounts.length === 0}
            >
              {accounts.length === 0 ? (
                <option value="">尚未配置 115 账号</option>
              ) : (
                accounts.map((acc) => (
                  <option key={acc.id} value={acc.id}>
                    {acc.name}
                  </option>
                ))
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
              <Badge tone={selectedAccount.capabilities?.export_dir ? "success" : "neutral"}>
                {selectedAccount.capabilities?.export_dir
                  ? "export_dir：支持"
                  : "export_dir：不支持（分页递归）"}
              </Badge>
            </div>
          ) : null}
        </div>

        <div className="flex flex-wrap items-center gap-2 shrink-0">
          <Badge tone="info">
            <IconShield size={16} />
            <span>云端只读审计 · 源盘 :ro 零写入</span>
          </Badge>
        </div>
      </section>

      {!loading && accounts.length === 0 ? (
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
          云端快照、离线比对、查重空间与定时巡检均需先配置至少一个 115 账号；您仍可在「命名体检」中独立对本地 :ro 源目录执行深度体检。
        </AlertBanner>
      ) : null}

      {/* 五大子视图标签栏（支持键盘 ArrowLeft/ArrowRight/Home/End 切换，同步 URL ?tab=） */}
      <div
        className="deck-tabs"
        role="tablist"
        aria-label="盘库与治理子视图"
        onKeyDown={(e) => {
          const idx = TAB_DEFS.findIndex((t) => t.id === activeTab);
          if (idx === -1) return;
          let nextIdx: number | null = null;
          if (e.key === "ArrowRight") nextIdx = (idx + 1) % TAB_DEFS.length;
          else if (e.key === "ArrowLeft") nextIdx = (idx - 1 + TAB_DEFS.length) % TAB_DEFS.length;
          else if (e.key === "Home") nextIdx = 0;
          else if (e.key === "End") nextIdx = TAB_DEFS.length - 1;
          if (nextIdx !== null) {
            e.preventDefault();
            const nextId = TAB_DEFS[nextIdx].id;
            switchTab(nextId);
            document.getElementById(`insights-tab-${nextId}`)?.focus();
          }
        }}
      >
        {TAB_DEFS.map((tab) => {
          let badgeNode = null;
          if (tab.id === "snapshots" && activeSnapshotCount > 0) {
            badgeNode = <Badge tone="info">扫描中</Badge>;
          } else if (tab.id === "patrols" && summary) {
            badgeNode = <Badge tone="neutral">{summary.patrol_schedules_total}</Badge>;
          }
          return (
            <button
              key={tab.id}
              type="button"
              role="tab"
              id={`insights-tab-${tab.id}`}
              tabIndex={activeTab === tab.id ? 0 : -1}
              aria-selected={activeTab === tab.id}
              aria-controls={`insights-panel-${tab.id}`}
              className="deck-tab"
              onClick={() => switchTab(tab.id)}
            >
              <span>{tab.label}</span>
              {badgeNode}
            </button>
          );
        })}
      </div>

      {/* 子视图内容 */}
      {loading && accounts.length === 0 ? (
        <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
          <span className="deck-spinner" aria-hidden="true" />
          <span className="deck-text-muted">正在加载盘库与治理工作台…</span>
        </div>
      ) : activeTab === "snapshots" ? (
        <SnapshotsTab
          accounts={accounts}
          selectedAccountId={selectedAccountId}
          refreshSignal={refreshSignal}
          createDrawerOpen={snapshotCreateOpen}
          onOpenCreateDrawer={() => setSnapshotCreateOpen(true)}
          onCloseCreateDrawer={() => setSnapshotCreateOpen(false)}
          onJumpToStorage={(cid) => {
            setStorageInitialRootCid(cid || "0");
            switchTab("storage", cid && cid !== "0" ? { root_cid: cid } : undefined);
          }}
          onDataChanged={() => void loadSummary()}
        />
      ) : activeTab === "compare" ? (
        <CompareTab
          accounts={accounts}
          syncJobs={syncJobs}
          selectedAccountId={selectedAccountId}
          fileOpsEnabled={fileOpsEnabled}
          downloadEnabled={downloadEnabled}
          refreshSignal={refreshSignal}
          createDrawerOpen={compareCreateOpen}
          onOpenCreateDrawer={() => setCompareCreateOpen(true)}
          onCloseCreateDrawer={() => setCompareCreateOpen(false)}
          onDataChanged={() => void loadSummary()}
          onNavigate={onNavigate}
        />
      ) : activeTab === "naming" ? (
        <NamingTab
          accounts={accounts}
          syncJobs={syncJobs}
          selectedAccountId={selectedAccountId}
          refreshSignal={refreshSignal}
          createDrawerOpen={namingCreateOpen}
          onOpenCreateDrawer={() => setNamingCreateOpen(true)}
          onCloseCreateDrawer={() => setNamingCreateOpen(false)}
          onDataChanged={() => void loadSummary()}
        />
      ) : activeTab === "storage" ? (
        accounts.length === 0 ? (
          <section
            id="insights-panel-storage"
            role="tabpanel"
            aria-labelledby="insights-tab-storage"
            className="flex flex-col gap-4"
          >
            <EmptyState
              icon={<IconLink size={32} />}
              title="尚未配置 115 账号"
              description="请先前往「连接与凭证」添加 115 账号并采集云端元数据快照，随后即可零流量离线分析 SHA-1 重复文件与空间分布。"
              action={
                <Button variant="primary" onClick={() => onNavigate("connections")}>
                  前往配置 115 账号
                </Button>
              }
            />
          </section>
        ) : (
          <StorageTab
            selectedAccountId={selectedAccountId}
            initialRootCid={storageInitialRootCid}
            refreshSignal={refreshSignal}
            onJumpToSnapshots={() => switchTab("snapshots")}
          />
        )
      ) : (
        <PatrolsTab
          accounts={accounts}
          syncJobs={syncJobs}
          selectedAccountId={selectedAccountId}
          refreshSignal={refreshSignal}
          createDrawerOpen={patrolCreateOpen}
          onOpenCreateDrawer={() => setPatrolCreateOpen(true)}
          onCloseCreateDrawer={() => setPatrolCreateOpen(false)}
          onDataChanged={() => void loadSummary()}
        />
      )}
    </div>
  );
}
