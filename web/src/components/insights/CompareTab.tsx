import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import {
  api,
  type AccountView,
  type CompareCategory,
  type CompareItem,
  type CompareRun,
  type MountCheckResult,
  type SyncJobView,
  type TreeSnapshot,
} from "../../api";
import type { AppRoute } from "../../router";
import { useTaskQuery } from "../tasks/useTaskQuery";
import { useLiveStream } from "../../sse";
import {
  COMPARE_CATEGORIES,
  compareCategoryMeta,
  formatBytes,
  formatDateTime,
  runStatusBadge,
  triggerBlobDownload,
} from "../../utils/format";
import { IconCompare, IconDownload, IconFolder, IconPlus, IconSearch, IconStop } from "../Icons";
import { Drawer } from "../Overlay";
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
} from "../ui";

const MIN_SIZE_OPTIONS: ReadonlyArray<{ label: string; bytes: number }> = [
  { label: "全部体积", bytes: 0 },
  { label: ">= 1 MiB", bytes: 1024 * 1024 },
  { label: ">= 10 MiB", bytes: 10 * 1024 * 1024 },
  { label: ">= 100 MiB", bytes: 100 * 1024 * 1024 },
  { label: ">= 1 GiB", bytes: 1024 * 1024 * 1024 },
];

export function CompareTab({
  accounts,
  syncJobs,
  selectedAccountId,
  fileOpsEnabled,
  downloadEnabled,
  refreshSignal,
  createDrawerOpen,
  onOpenCreateDrawer,
  onCloseCreateDrawer,
  onDataChanged,
  onNavigate,
}: {
  accounts: AccountView[];
  syncJobs: SyncJobView[];
  selectedAccountId: string;
  fileOpsEnabled: boolean;
  downloadEnabled: boolean;
  refreshSignal: number;
  createDrawerOpen: boolean;
  onOpenCreateDrawer: () => void;
  onCloseCreateDrawer: () => void;
  onDataChanged: () => void;
  onNavigate: (route: AppRoute, query?: Record<string, string | undefined>) => void;
}) {
  const { pushToast } = useToast();
  const stream = useLiveStream();

  const [runs, setRuns] = useState<CompareRun[]>([]);
  const [runsLoading, setRunsLoading] = useState(true);
  const [runsError, setRunsError] = useState<string | null>(null);
  const [selectedRunId, setSelectedRunId] = useState<string>("");
  const [cancellingId, setCancellingId] = useState<string | null>(null);

  // 明细筛选与分页（页码与分类筛选绑定当前账号，切换顶部账号立即归零避免请求旧账号越界页）
  const [items, setItems] = useState<CompareItem[]>([]);
  const [itemsTotal, setItemsTotal] = useState(0);
  const [itemsPageState, setItemsPageState] = useState<{ accountId: string; page: number }>({
    accountId: selectedAccountId,
    page: 1,
  });
  const [itemsPageSize, setItemsPageSize] = useState(20);
  const [categoryState, setCategoryState] = useState<{ accountId: string; category: CompareCategory | "" }>({
    accountId: selectedAccountId,
    category: "",
  });
  const [searchInput, setSearchInput] = useState("");
  const [searchApplied, setSearchApplied] = useState("");
  const [minSizeFilter, setMinSizeFilter] = useState(0);
  const [itemsLoading, setItemsLoading] = useState(false);
  const [itemsError, setItemsError] = useState<string | null>(null);
  const [exportingFormat, setExportingFormat] = useState<"json" | "csv" | null>(null);

  const itemsPage = itemsPageState.accountId === selectedAccountId ? itemsPageState.page : 1;
  const setItemsPage = useCallback(
    (page: number) => setItemsPageState({ accountId: selectedAccountId, page }),
    [selectedAccountId]
  );
  const categoryFilter = categoryState.accountId === selectedAccountId ? categoryState.category : "";
  const setCategoryFilter = useCallback(
    (next: CompareCategory | "" | ((prev: CompareCategory | "") => CompareCategory | "")) => {
      setCategoryState((prevState) => {
        const cur = prevState.accountId === selectedAccountId ? prevState.category : "";
        const val = typeof next === "function" ? next(cur) : next;
        return { accountId: selectedAccountId, category: val };
      });
    },
    [selectedAccountId]
  );

  // 发起比对抽屉表单状态
  const [completedSnapshots, setCompletedSnapshots] = useState<TreeSnapshot[]>([]);
  const [formAccountId, setFormAccountId] = useState(selectedAccountId);
  const [formSyncJobId, setFormSyncJobId] = useState("");
  const [formLocalRoot, setFormLocalRoot] = useState("");
  const [formRemoteCid, setFormRemoteCid] = useState("0");
  const [formRemoteDisplay, setFormRemoteDisplay] = useState("/");
  const [formSnapshotId, setFormSnapshotId] = useState("");
  const [formVerifySha1, setFormVerifySha1] = useState(true);
  const [formExcludeRules, setFormExcludeRules] = useState("");
  const [mountProbe, setMountProbe] = useState<MountCheckResult | null>(null);
  const [probingMount, setProbingMount] = useState(false);
  const [mountProbeErr, setMountProbeErr] = useState<string | null>(null);
  const [formErrors, setFormErrors] = useState<Record<string, string | null>>({});
  const [formSubmitErr, setFormSubmitErr] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [dirPickerOpen, setDirPickerOpen] = useState(false);

  const drawerDefaultsRef = useRef({ selectedAccountId, accounts });
  drawerDefaultsRef.current = { selectedAccountId, accounts };
  const wasCreateDrawerOpenRef = useRef(false);
  const prevAccountRef = useRef(selectedAccountId);
  const itemsReqSeqRef = useRef(0);

  const accountSyncJobs = useMemo(
    () => syncJobs.filter((j) => !formAccountId || j.account_id === formAccountId),
    [syncJobs, formAccountId]
  );

  const visibleRuns = useMemo(
    () => (selectedAccountId ? runs.filter((r) => r.account_id === selectedAccountId) : runs),
    [runs, selectedAccountId]
  );

  const selectedRun = useMemo(
    () => visibleRuns.find((r) => r.id === selectedRunId) ?? visibleRuns[0] ?? null,
    [visibleRuns, selectedRunId]
  );

  const runAccount = selectedRun?.account_id;
  const loadPolicy = useCallback(() => api.getFileOpsPolicy(runAccount!), [runAccount]);
  const policy = useTaskQuery(fileOpsEnabled && runAccount ? loadPolicy : null, refreshSignal);
  const [selection, setSelection] = useState<{ action: "organize" | "recycle"; ids: number[] } | null>(null);
  useEffect(() => setSelection(null), [selectedRun?.id, selectedAccountId]);
  const canOrganize = policy.data?.allowed_actions.some((a) => a !== "mkdir");
  const canRecycle = policy.data?.allow_recycle;
  const disabledReason = !fileOpsEnabled ? "云端文件管理默认关闭，需配置 DECK_ENABLE_CLOUD_FILEOPS=true。"
    : selectedRun?.status !== "completed" ? "比对完成后可勾选条目。"
    : policy.loading ? "正在读取账号策略…"
    : policy.error ? "读取账号策略失败，请刷新后重试。"
    : !policy.data?.enabled ? "请先在设置中启用此账号的云端整理策略。"
    : !canOrganize && !canRecycle ? "此账号未授权移动、改名或回收。"
    : "";

  const loadRuns = useCallback(
    async (silent = false) => {
      if (!silent) setRunsLoading(true);
      setRunsError(null);
      try {
        const res = await api.listCompares({
          account_id: selectedAccountId || undefined,
          limit: 50,
          offset: 0,
        });
        const list = res.items ?? [];
        setRuns(list);
        setSelectedRunId((prev) => {
          if (prev && list.some((r) => r.id === prev)) return prev;
          return list[0]?.id ?? "";
        });
      } catch (err) {
        setRunsError(err instanceof Error ? err.message : "加载离线比对历史失败");
      } finally {
        setRunsLoading(false);
      }
    },
    [selectedAccountId]
  );

  const loadItems = useCallback(async () => {
    const seq = ++itemsReqSeqRef.current;
    if (!selectedRun) {
      setItems([]);
      setItemsTotal(0);
      setItemsLoading(false);
      return;
    }
    setItemsLoading(true);
    setItemsError(null);
    try {
      const res = await api.listCompareItems(selectedRun.id, {
        category: categoryFilter || undefined,
        search: searchApplied || undefined,
        min_size: minSizeFilter > 0 ? minSizeFilter : undefined,
        page: itemsPage,
        page_size: itemsPageSize,
      });
      if (itemsReqSeqRef.current !== seq) return;
      setItems(res.items ?? []);
      setItemsTotal(res.total ?? 0);
    } catch (err) {
      if (itemsReqSeqRef.current !== seq) return;
      setItemsError(err instanceof Error ? err.message : "加载离线比对明细失败");
    } finally {
      if (itemsReqSeqRef.current === seq) {
        setItemsLoading(false);
      }
    }
  }, [selectedRun, categoryFilter, searchApplied, minSizeFilter, itemsPage, itemsPageSize]);

  // 切换顶部账号时立即重置批次选择与旧明细缓存
  useEffect(() => {
    if (prevAccountRef.current !== selectedAccountId) {
      prevAccountRef.current = selectedAccountId;
      setItemsPageState({ accountId: selectedAccountId, page: 1 });
      setCategoryState({ accountId: selectedAccountId, category: "" });
      setSelectedRunId("");
      setItems([]);
      setItemsTotal(0);
    }
  }, [selectedAccountId]);

  useEffect(() => {
    void loadRuns(false);
  }, [loadRuns, refreshSignal]);

  useEffect(() => {
    void loadItems();
  }, [loadItems]);

  const refreshRef = useRef({ loadRuns, loadItems });
  refreshRef.current = { loadRuns, loadItems };

  useEffect(() => {
    if (stream.insightsVersion === 0) return;
    void refreshRef.current.loadRuns(true);
    void refreshRef.current.loadItems();
  }, [stream.insightsVersion]);

  // 仅在抽屉由关闭变为打开（false -> true）瞬间初始化默认值，避免后台 SSE 刷新 accounts 清空表单草稿
  useEffect(() => {
    const justOpened = createDrawerOpen && !wasCreateDrawerOpenRef.current;
    wasCreateDrawerOpenRef.current = createDrawerOpen;
    if (!justOpened) return;
    const { selectedAccountId: accId, accounts: accList } = drawerDefaultsRef.current;
    setFormAccountId(accId || accList[0]?.id || "");
    setFormSyncJobId("");
    setFormLocalRoot("");
    setFormRemoteCid("0");
    setFormRemoteDisplay("/");
    setFormSnapshotId("");
    setFormVerifySha1(true);
    setFormExcludeRules("");
    setMountProbe(null);
    setMountProbeErr(null);
    setFormErrors({});
    setFormSubmitErr(null);
  }, [createDrawerOpen]);

  useEffect(() => {
    if (!createDrawerOpen || !formAccountId) {
      setCompletedSnapshots([]);
      return;
    }
    let cancelled = false;
    void api
      .listSnapshots({ account_id: formAccountId, status: "completed", limit: 20 })
      .then((res) => {
        if (!cancelled) setCompletedSnapshots(res.items ?? []);
      })
      .catch(() => {
        if (!cancelled) setCompletedSnapshots([]);
      });
    return () => {
      cancelled = true;
    };
  }, [createDrawerOpen, formAccountId]);

  const probeLocalMount = async (targetPath: string) => {
    const trimmed = targetPath.trim();
    if (!trimmed) {
      setMountProbe(null);
      setMountProbeErr(null);
      return;
    }
    setProbingMount(true);
    setMountProbeErr(null);
    try {
      const res = await api.probeSourceMount(trimmed);
      setMountProbe(res);
    } catch (err) {
      setMountProbeErr(err instanceof Error ? err.message : "探测本地挂载状态失败");
    } finally {
      setProbingMount(false);
    }
  };

  const handleSelectSyncJob = (jobId: string) => {
    setFormSyncJobId(jobId);
    const job = syncJobs.find((j) => j.id === jobId);
    if (!job) return;
    setFormAccountId(job.account_id);
    setFormLocalRoot(job.local_root);
    setFormRemoteCid(job.remote_cid || "0");
    setFormRemoteDisplay(job.remote_path_display || "/");
    setFormExcludeRules((job.exclude_rules ?? []).join("\n"));
    setMountProbe(job.source_mount);
    setMountProbeErr(null);
    setFormErrors((prev) => ({ ...prev, localRoot: null, account: null }));
  };

  const handleStartCompare = async (e: FormEvent) => {
    e.preventDefault();
    setFormSubmitErr(null);
    const errs: Record<string, string | null> = {};

    if (!formAccountId && !formSyncJobId) {
      errs.account = "请选择目标 115 账号。";
    }
    if (!formSyncJobId && !formLocalRoot.trim()) {
      errs.localRoot = "请输入本地只读源目录路径（例如 /sources/photos），或先关联已有同步任务。";
    }

    setFormErrors(errs);
    if (errs.account) {
      focusInvalidField("cmp-account");
      return;
    }
    if (errs.localRoot) {
      focusInvalidField("cmp-local-root");
      return;
    }

    const customExcludes = formExcludeRules
      .split(/\r?\n/)
      .map((l) => l.trim())
      .filter(Boolean);

    setSubmitting(true);
    try {
      const res = await api.startCompare({
        account_id: formAccountId || undefined,
        snapshot_id: formSnapshotId || undefined,
        sync_job_id: formSyncJobId || undefined,
        local_root: formLocalRoot.trim() || undefined,
        remote_cid: formRemoteCid.trim() || "0",
        remote_path_display: formRemoteDisplay.trim() || "/",
        verify_sha1: formVerifySha1,
        ...(customExcludes.length > 0 ? { exclude_rules: customExcludes } : {}),
      });
      pushToast("已启动本地 vs 云端零流量离线比对批次。", "success");
      setSelectedRunId(res.run.id);
      setCategoryFilter("");
      setItemsPage(1);
      onCloseCreateDrawer();
      await loadRuns(true);
      onDataChanged();
    } catch (err) {
      setFormSubmitErr(err instanceof Error ? err.message : "启动离线比对失败");
      window.requestAnimationFrame(() => focusInvalidField("cmp-form-error"));
    } finally {
      setSubmitting(false);
    }
  };

  const handleCancelCompare = async (runId: string) => {
    setCancellingId(runId);
    try {
      await api.cancelCompare(runId);
      pushToast("已请求取消当前离线比对批次。", "info");
      await loadRuns(true);
      onDataChanged();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "取消比对失败", "danger");
    } finally {
      setCancellingId(null);
    }
  };

  const handleExport = async (format: "json" | "csv") => {
    if (!selectedRun) return;
    setExportingFormat(format);
    try {
      const { blob, filename } = await api.exportCompareReport(
        selectedRun.id,
        format,
        categoryFilter || undefined
      );
      triggerBlobDownload(blob, filename);
      pushToast(`脱敏比对报告已导出：${filename}（已自动剔除宿主机绝对路径）。`, "success");
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "导出脱敏比对报告失败", "danger");
    } finally {
      setExportingFormat(null);
    }
  };

  const categoryCounts = useMemo(() => {
    if (!selectedRun) {
      return {
        matched: { count: 0, bytes: 0 },
        local_only: { count: 0, bytes: 0 },
        remote_only: { count: 0, bytes: 0 },
        conflict_sha1: { count: 0, bytes: 0 },
        moved_or_renamed: { count: 0, bytes: 0 },
      };
    }
    return {
      matched: { count: selectedRun.matched_count, bytes: selectedRun.matched_bytes },
      local_only: { count: selectedRun.local_only_count, bytes: selectedRun.local_only_bytes },
      remote_only: { count: selectedRun.remote_only_count, bytes: selectedRun.remote_only_bytes },
      conflict_sha1: { count: selectedRun.conflict_sha1_count, bytes: selectedRun.conflict_sha1_bytes },
      moved_or_renamed: { count: selectedRun.moved_or_renamed_count, bytes: selectedRun.moved_or_renamed_bytes },
    };
  }, [selectedRun]);

  return (
    <section
      id="insights-panel-compare"
      role="tabpanel"
      aria-labelledby="insights-tab-compare"
      className="flex flex-col gap-4"
    >
      {runsError ? (
        <AlertBanner
          tone="danger"
          title="加载离线比对历史失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadRuns(false)}>
              重试
            </Button>
          }
        >
          {runsError}
        </AlertBanner>
      ) : null}

      {runsLoading && visibleRuns.length === 0 ? (
        <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
          <span className="deck-spinner" aria-hidden="true" />
          <span className="deck-text-muted">正在加载离线比对记录…</span>
        </div>
      ) : visibleRuns.length === 0 ? (
        <EmptyState
          icon={<IconCompare size={32} />}
          title="尚未执行本地 vs 云端离线比对"
          description="复用本地 :ro 源目录索引与云端 remote_tree_cache 快照缓存，零下载流量精准识别完全一致、本地待备份、云端独有、同名异 SHA-1 冲突及异路径改名文件。"
          action={
            <Button variant="primary" disabled={accounts.length === 0} onClick={onOpenCreateDrawer}>
              <IconPlus size={16} />
              <span>发起首次离线比对</span>
            </Button>
          }
        />
      ) : selectedRun ? (
        <>
          {/* 批次选择与当前比对摘要 */}
          <div className="deck-card flex flex-col gap-3">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="flex flex-wrap items-center gap-2 min-w-0 flex-1">
                <label htmlFor="compare-run-select" className="deck-label whitespace-nowrap">
                  比对批次
                </label>
                <select
                  id="compare-run-select"
                  className="deck-select deck-select-compact deck-select-auto min-w-[240px]"
                  value={selectedRun.id}
                  onChange={(e) => {
                    setSelectedRunId(e.target.value);
                    setCategoryFilter("");
                    setItemsPage(1);
                  }}
                >
                  {visibleRuns.map((run) => (
                    <option key={run.id} value={run.id}>
                      {formatDateTime(run.started_at)} · {run.remote_path_display || "/"}（
                      {runStatusBadge(run.status).label}）
                    </option>
                  ))}
                </select>
                <Badge tone={runStatusBadge(selectedRun.status).tone}>
                  {runStatusBadge(selectedRun.status).label}
                </Badge>
                <Badge
                  tone={
                    selectedRun.source_mount_status === "ro"
                      ? "success"
                      : selectedRun.source_writable_warning
                        ? "danger"
                        : "warning"
                  }
                >
                  {selectedRun.source_mount_status === "ro"
                    ? "源目录只读 (:ro)"
                    : selectedRun.source_writable_warning
                      ? "源目录可写告警 (:rw)"
                      : `挂载态：${selectedRun.source_mount_status || "unknown"}`}
                </Badge>
                <Badge tone="neutral">{selectedRun.verify_sha1 ? "已启用 SHA-1 精检" : "仅按体积比对"}</Badge>
              </div>

              <div className="flex flex-wrap items-center gap-2">
                {selectedRun.running || selectedRun.status === "running" || selectedRun.status === "pending" ? (
                  <Button
                    variant="danger-secondary"
                    compact
                    loading={cancellingId === selectedRun.id}
                    loadingText="取消中…"
                    onClick={() => void handleCancelCompare(selectedRun.id)}
                  >
                    <IconStop size={16} />
                    <span>取消比对</span>
                  </Button>
                ) : null}
                {downloadEnabled && selectedRun.remote_only_count > 0 ? (
                  <Button
                    variant="secondary"
                    compact
                    disabled={selectedRun.status !== "completed"}
                    onClick={() =>
                      onNavigate("tasks", {
                        tab: "download",
                        compare_run_id: selectedRun.id,
                      })
                    }
                  >
                    <IconDownload size={16} />
                    <span>补全下载云端独有项（{selectedRun.remote_only_count}）</span>
                  </Button>
                ) : null}
                <Button
                  variant="secondary"
                  compact
                  loading={exportingFormat === "json"}
                  loadingText="导出中…"
                  disabled={selectedRun.status !== "completed" || exportingFormat !== null}
                  onClick={() => void handleExport("json")}
                >
                  <IconDownload size={16} />
                  <span>导出脱敏 JSON</span>
                </Button>
                <Button
                  variant="secondary"
                  compact
                  loading={exportingFormat === "csv"}
                  loadingText="导出中…"
                  disabled={selectedRun.status !== "completed" || exportingFormat !== null}
                  onClick={() => void handleExport("csv")}
                >
                  <IconDownload size={16} />
                  <span>导出脱敏 CSV</span>
                </Button>
              </div>
            </div>

            {selectedRun.source_writable_warning ? (
              <AlertBanner tone="warning" title="本地源目录可写挂载提醒">
                该比对批次探测到本地源目录处于可写（:rw）挂载态。115Deck 全程仅执行只读扫描与流式哈希，但仍强烈建议在容器配置中添加{" "}
                <span className="font-mono-code">:ro</span> 实现内核级只读保护。
              </AlertBanner>
            ) : null}

            {selectedRun.error_message ? (
              <AlertBanner tone="danger" title="比对异常信息">
                {selectedRun.error_message}
              </AlertBanner>
            ) : null}

            <div className="deck-kv-grid deck-small-text">
              <div className="deck-kv-item">
                <span className="deck-kv-label">本地源目录（仅界面核对，导出报告自动剔除）</span>
                <span className="deck-kv-value font-mono-code">{selectedRun.local_root || "—"}</span>
              </div>
              <div className="deck-kv-item">
                <span className="deck-kv-label">云端比对范围与扫描统计</span>
                <span className="deck-kv-value font-mono-code tabular-nums">
                  {selectedRun.remote_path_display || "/"}（CID: {selectedRun.remote_cid}）· 本地{" "}
                  {selectedRun.local_files_scanned} 个文件 / 云端缓存 {selectedRun.remote_files_loaded} 个文件
                </span>
              </div>
            </div>
          </div>

          {/* 五分类汇总卡片（点击一键筛选） */}
          <section aria-label="五分类比对汇总">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-5">
              {COMPARE_CATEGORIES.map((cat) => {
                const stat = categoryCounts[cat.value];
                const isSelected = categoryFilter === cat.value;
                return (
                  <button
                    key={cat.value}
                    type="button"
                    className="deck-category-card"
                    aria-pressed={isSelected}
                    onClick={() => {
                      setCategoryFilter((prev) => (prev === cat.value ? "" : cat.value));
                      setItemsPage(1);
                    }}
                  >
                    <div className="flex items-center justify-between gap-2 w-full">
                      <span className="font-medium">{cat.shortLabel}</span>
                      <Badge tone={cat.tone}>{isSelected ? "已筛选" : "筛选"}</Badge>
                    </div>
                    <div className="text-2xl font-semibold font-mono-code tabular-nums">{stat.count}</div>
                    <div className="deck-small-text deck-text-muted font-mono-code tabular-nums">
                      {formatBytes(stat.bytes)}
                    </div>
                  </button>
                );
              })}
            </div>
          </section>

          {/* 筛选工具栏 */}
          <div className="deck-toolbar">
            <form
              className="deck-filter-group"
              onSubmit={(e) => {
                e.preventDefault();
                setSearchApplied(searchInput.trim());
                setItemsPage(1);
              }}
            >
              <select
                className="deck-select deck-select-compact deck-select-auto"
                aria-label="按五分类筛选"
                value={categoryFilter}
                onChange={(e) => {
                  setCategoryFilter(e.target.value as CompareCategory | "");
                  setItemsPage(1);
                }}
              >
                <option value="">全部分类</option>
                {COMPARE_CATEGORIES.map((cat) => (
                  <option key={cat.value} value={cat.value}>
                    {cat.label}
                  </option>
                ))}
              </select>

              <select
                className="deck-select deck-select-compact deck-select-auto"
                aria-label="按最小文件体积筛选"
                value={minSizeFilter}
                onChange={(e) => {
                  setMinSizeFilter(Number(e.target.value));
                  setItemsPage(1);
                }}
              >
                {MIN_SIZE_OPTIONS.map((opt) => (
                  <option key={opt.bytes} value={opt.bytes}>
                    {opt.label}
                  </option>
                ))}
              </select>

              <input
                type="search"
                className="deck-input deck-input-compact deck-search-input"
                placeholder="搜索相对路径或文件名关键词…"
                aria-label="搜索比对明细路径"
                value={searchInput}
                onChange={(e) => setSearchInput(e.target.value)}
              />

              <Button type="submit" variant="secondary" compact>
                <IconSearch size={16} />
                <span>查询</span>
              </Button>

              {categoryFilter || searchApplied || minSizeFilter > 0 ? (
                <Button
                  variant="ghost"
                  compact
                  onClick={() => {
                    setCategoryFilter("");
                    setSearchInput("");
                    setSearchApplied("");
                    setMinSizeFilter(0);
                    setItemsPage(1);
                  }}
                >
                  重置筛选
                </Button>
              ) : null}
            </form>
          </div>

          <div className="deck-subpanel flex flex-col gap-2 wrap-anywhere">
            <div className="flex flex-wrap items-center gap-2">
              <Button disabled={!!disabledReason || !selection?.ids.length}
                onClick={() => selection && onNavigate("tasks", {
                  tab: "fileops", account_id: selectedRun.account_id,
                  compare_run_id: selectedRun.id, item_ids: selection.ids.join(","), action: selection.action,
                })}>
                预览云端整理计划
              </Button>
              <span role="status">跨页已选 {selection?.ids.length ?? 0} 项
                {selection && (selection.action === "recycle" ? " · 移入回收站" : " · 按本地路径整理")}
              </span>
              {selection && <Button compact variant="ghost" onClick={() => setSelection(null)}>清除选择</Button>}
            </div>
            <p className="m-0 deck-text-muted">
              {disabledReason || [
                canOrganize && "匹配或移动改名项可按本地相对路径整理。",
                canRecycle && "云端独有项可单独预览回收。",
                "两类操作分批勾选，仅处理显式选择的文件。每批最多 " + policy.data?.max_batch_items + " 项。",
              ].filter(Boolean).join("")}
            </p>
          </div>
          {itemsError ? (
            <AlertBanner
              tone="danger"
              title="加载比对明细失败"
              actions={
                <Button variant="secondary" compact onClick={() => void loadItems()}>
                  重试
                </Button>
              }
            >
              {itemsError}
            </AlertBanner>
          ) : null}

          {/* 比对明细表格 */}
          {itemsLoading && items.length === 0 ? (
            <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在加载比对明细…</span>
            </div>
          ) : items.length === 0 ? (
            <EmptyState
              icon={<IconSearch size={32} />}
              title={
                categoryFilter || searchApplied || minSizeFilter > 0
                  ? "当前筛选条件下无匹配比对项"
                  : selectedRun.running
                    ? "离线比对正在扫描计算中…"
                    : "该比对批次暂无差异或文件记录"
              }
              description={
                categoryFilter || searchApplied || minSizeFilter > 0
                  ? "可尝试放宽分类、最小体积或路径关键词筛选条件。"
                  : "完成比对后可在此按五分类查看明细并导出脱敏 JSON / CSV 报告。"
              }
              action={
                categoryFilter || searchApplied || minSizeFilter > 0 ? (
                  <Button
                    variant="secondary"
                    onClick={() => {
                      setCategoryFilter("");
                      setSearchInput("");
                      setSearchApplied("");
                      setMinSizeFilter(0);
                      setItemsPage(1);
                    }}
                  >
                    清空筛选
                  </Button>
                ) : undefined
              }
            />
          ) : (
            <>
              <p className="m-0 deck-text-muted lg:hidden">可左右滑动表格查看完整对照。</p>
              <div className="deck-table-wrap">
                <table className="deck-table">
                  <caption className="deck-table-caption-sr">本地与云端离线比对五分类明细列表</caption>
                  <thead>
                    <tr>
                      <th scope="col">选择</th>
                      <th scope="col">分类</th>
                      <th scope="col">路径对照（本地 / 云端）</th>
                      <th scope="col" className="num">
                        本地体积
                      </th>
                      <th scope="col" className="num">
                        云端体积
                      </th>
                      <th scope="col">SHA-1 摘要</th>
                      <th scope="col">说明</th>
                    </tr>
                  </thead>
                  <tbody>
                    {items.map((item) => {
                      const meta = compareCategoryMeta(item.category);
                      const action = item.category === "remote_only" ? "recycle"
                        : ["matched", "moved_or_renamed"].includes(item.category) ? "organize" : null;
                      const checked = selection?.ids.includes(item.id) ?? false;
                      const allowed = action === "organize" ? canOrganize : canRecycle;
                      const primarySha1 = item.local_sha1 || item.remote_sha1 || "";
                      return (
                        <tr key={item.id} data-selected={checked}>
                          <td>
                            {action && item.remote_file_id && item.run_id === selectedRun.id ? (
                              <label className="deck-check-label min-w-11 justify-center">
                                <input className="deck-checkbox" type="checkbox" checked={checked}
                                  aria-label={`选择${item.rel_path || item.remote_path}（${action === "recycle" ? "回收" : "整理"}）`}
                                  disabled={!!disabledReason || !allowed || itemsLoading || (!!selection && !checked &&
                                    (selection.action !== action || selection.ids.length >= (policy.data?.max_batch_items ?? 0)))}
                                  onChange={() => {
                                    const ids = checked ? selection!.ids.filter((id) => id !== item.id)
                                      : [...(selection?.ids ?? []), item.id];
                                    setSelection(ids.length ? { ids, action } : null);
                                  }} />
                              </label>
                            ) : "—"}
                          </td>
                          <td>
                            <Badge tone={meta.tone}>{meta.shortLabel}</Badge>
                          </td>
                          <td>
                            <div className="deck-path-code">{item.rel_path || "—"}</div>
                            {item.remote_path && item.remote_path !== item.rel_path ? (
                              <div className="deck-small-text deck-text-muted deck-path-code mt-0.5">
                                云端位置：{item.remote_path}
                              </div>
                            ) : null}
                          </td>
                          <td className="num font-mono-code">
                            {item.category === "remote_only" ? "—" : formatBytes(item.local_size)}
                          </td>
                          <td className="num font-mono-code">
                            {item.category === "local_only" ? "—" : formatBytes(item.remote_size)}
                          </td>
                          <td>
                            {item.category === "conflict_sha1" && item.local_sha1 && item.remote_sha1 ? (
                              <div className="flex flex-col gap-1 deck-small-text font-mono-code">
                                <div className="inline-flex items-center gap-1">
                                  <span title={item.local_sha1}>本地：{item.local_sha1.slice(0, 12)}…</span>
                                  <CopyButton value={item.local_sha1} label="复制本地 SHA-1" />
                                </div>
                                <div className="inline-flex items-center gap-1">
                                  <span title={item.remote_sha1}>云端：{item.remote_sha1.slice(0, 12)}…</span>
                                  <CopyButton value={item.remote_sha1} label="复制云端 SHA-1" />
                                </div>
                              </div>
                            ) : primarySha1 ? (
                              <div className="inline-flex items-center gap-1">
                                <span className="font-mono-code deck-small-text" title={primarySha1}>
                                  {primarySha1.slice(0, 12)}…
                                </span>
                                <CopyButton value={primarySha1} label="复制 SHA-1" />
                              </div>
                            ) : (
                              <span className="deck-text-muted">—</span>
                            )}
                          </td>
                          <td className="deck-small-text deck-text-muted break-words max-w-xs">
                            {item.note || "—"}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>

              <Pagination
                page={itemsPage}
                pageSize={itemsPageSize}
                total={itemsTotal}
                loading={itemsLoading}
                onPageChange={setItemsPage}
                onPageSizeChange={(size) => {
                  setItemsPageSize(size);
                  setItemsPage(1);
                }}
              />
            </>
          )}
        </>
      ) : null}

      {/* 发起离线比对抽屉 */}
      <Drawer
        open={createDrawerOpen}
        title="发起本地 vs 云端离线比对"
        description="完全基于本地只读源目录与 SQLite remote_tree_cache 快照执行零流量离线比对，绝不下载云端文件，绝不写入本地源盘。"
        onClose={() => {
          if (!submitting) onCloseCreateDrawer();
        }}
        footer={
          <>
            <Button variant="secondary" disabled={submitting} onClick={onCloseCreateDrawer}>
              取消
            </Button>
            <Button
              type="submit"
              form="deck-compare-start-form"
              variant="primary"
              loading={submitting}
              loadingText="启动中…"
            >
              开始离线比对
            </Button>
          </>
        }
      >
        <form
          id="deck-compare-start-form"
          onSubmit={(e) => void handleStartCompare(e)}
          noValidate
          className="flex flex-col gap-4"
        >
          {formSubmitErr ? (
            <div id="cmp-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title="无法发起离线比对">
                {formSubmitErr}
              </AlertBanner>
            </div>
          ) : null}

          <Field id="cmp-account" label="目标 115 账号" required error={formErrors.account}>
            <select
              id="cmp-account"
              className="deck-select"
              value={formAccountId}
              onChange={(e) => {
                setFormAccountId(e.target.value);
                setFormSyncJobId("");
                setFormSnapshotId("");
                if (formErrors.account) setFormErrors((prev) => ({ ...prev, account: null }));
              }}
              aria-invalid={formErrors.account ? "true" : "false"}
              aria-describedby={fieldDescribedBy("cmp-account", false, Boolean(formErrors.account))}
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
            id="cmp-sync-job"
            label="快捷关联已有同步任务（可选）"
            help="关联同步任务后将自动继承源路径、云端目录、排除规则并复用本地 SHA-1 索引缓存。"
          >
            <select
              id="cmp-sync-job"
              className="deck-select"
              value={formSyncJobId}
              onChange={(e) => handleSelectSyncJob(e.target.value)}
              disabled={submitting}
            >
              <option value="">不关联，自定义本地 :ro 源目录</option>
              {accountSyncJobs.map((job) => (
                <option key={job.id} value={job.id}>
                  {job.name}（{job.local_root} → {job.remote_path_display || "/"}）
                </option>
              ))}
            </select>
          </Field>

          <Field
            id="cmp-local-root"
            label="本地只读源目录路径"
            required={!formSyncJobId}
            help="容器内已挂载的源目录（强烈建议 :ro 只读挂载），例如 /sources/photos。"
            error={formErrors.localRoot}
          >
            <div className="flex flex-wrap items-center gap-2">
              <input
                id="cmp-local-root"
                type="text"
                className="deck-input font-mono-code flex-1 min-w-0"
                placeholder="/sources/photos"
                value={formLocalRoot}
                onChange={(e) => {
                  setFormLocalRoot(e.target.value);
                  if (formErrors.localRoot) setFormErrors((prev) => ({ ...prev, localRoot: null }));
                }}
                onBlur={() => void probeLocalMount(formLocalRoot)}
                aria-invalid={formErrors.localRoot ? "true" : "false"}
                aria-describedby={fieldDescribedBy("cmp-local-root", true, Boolean(formErrors.localRoot))}
                disabled={submitting}
                required={!formSyncJobId}
              />
              <Button
                variant="secondary"
                loading={probingMount}
                loadingText="探测中…"
                disabled={submitting || !formLocalRoot.trim()}
                onClick={() => void probeLocalMount(formLocalRoot)}
              >
                检测只读态
              </Button>
            </div>
          </Field>

          {mountProbeErr ? <AlertBanner tone="danger">{mountProbeErr}</AlertBanner> : null}

          {mountProbe ? (
            <AlertBanner
              tone={
                !mountProbe.exists || !mountProbe.is_dir
                  ? "danger"
                  : mountProbe.status === "ro"
                    ? "success"
                    : mountProbe.source_writable_warning
                      ? "warning"
                      : "info"
              }
              title={
                !mountProbe.exists
                  ? "路径不存在"
                  : !mountProbe.is_dir
                    ? "目标不是目录"
                    : mountProbe.status === "ro"
                      ? "挂载检测通过：只读挂载 (:ro)"
                      : mountProbe.source_writable_warning
                        ? "安全告警：当前目录处于可写挂载 (:rw)"
                        : `挂载状态：${mountProbe.status}`
              }
            >
              {mountProbe.message ||
                (mountProbe.mount_point
                  ? `挂载点：${mountProbe.mount_point}（${mountProbe.fs_type || "未知文件系统"}）`
                  : "已通过只读 /proc/self/mountinfo 完成探测，未写入任何文件。")}
            </AlertBanner>
          ) : null}

          <Field id="cmp-remote-display" label="云端比对根目录" help="默认与所选账号全盘或指定子目录缓存比对。">
            <div className="flex flex-wrap items-center gap-2">
              <input
                id="cmp-remote-display"
                type="text"
                readOnly
                className="deck-input font-mono-code flex-1 min-w-0"
                value={`${formRemoteDisplay || "/"}（CID: ${formRemoteCid || "0"}）`}
                aria-describedby="cmp-remote-display-help"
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

          <Field
            id="cmp-snapshot-id"
            label="基准云端快照（可选）"
            help="留空时自动使用当前账号最新的本地 remote_tree_cache 元数据缓存。"
          >
            <select
              id="cmp-snapshot-id"
              className="deck-select"
              value={formSnapshotId}
              onChange={(e) => {
                const sid = e.target.value;
                setFormSnapshotId(sid);
                const snap = completedSnapshots.find((s) => s.id === sid);
                if (snap) {
                  setFormRemoteCid(snap.root_cid || "0");
                  setFormRemoteDisplay(snap.root_path_display || "/");
                }
              }}
              disabled={submitting}
            >
              <option value="">自动使用最新云端缓存</option>
              {completedSnapshots.map((snap) => (
                <option key={snap.id} value={snap.id}>
                  {formatDateTime(snap.finished_at ?? snap.started_at)} · {snap.root_path_display || "/"}（
                  {snap.files_scanned} 文件）
                </option>
              ))}
            </select>
          </Field>

          <label className="deck-check-label">
            <input
              type="checkbox"
              className="deck-checkbox"
              checked={formVerifySha1}
              onChange={(e) => setFormVerifySha1(e.target.checked)}
              disabled={submitting}
            />
            <span>启用 SHA-1 精检（优先复用本地索引缓存，按需流式哈希）</span>
          </label>

          <Field
            id="cmp-excludes"
            label="自定义排除规则（可选，每行一条）"
            help="除内置 NAS 垃圾目录外，支持按目录名或通配符排除，例如 *.tmp 或 @Recycle。"
          >
            <textarea
              id="cmp-excludes"
              className="deck-textarea font-mono-code"
              placeholder={"*.tmp\n.DS_Store"}
              value={formExcludeRules}
              onChange={(e) => setFormExcludeRules(e.target.value)}
              disabled={submitting}
            />
          </Field>
        </form>
      </Drawer>

      <RemoteDirPickerModal
        open={dirPickerOpen}
        accountId={formAccountId}
        initialCid={formRemoteCid}
        initialPathDisplay={formRemoteDisplay}
        onClose={() => setDirPickerOpen(false)}
        onSelect={(cid, display) => {
          setFormRemoteCid(cid);
          setFormRemoteDisplay(display);
        }}
      />
    </section>
  );
}
