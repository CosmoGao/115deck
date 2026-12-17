import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import {
  api,
  type AccountView,
  type ExcludeDefaults,
  type FileIndexItem,
  type IssueItem,
  type MountCheckResult,
  type SyncJobView,
  type SyncRun,
} from "../api";
import {
  IconCheckCircle,
  IconEdit,
  IconFolder,
  IconPause,
  IconPlay,
  IconPlus,
  IconRefresh,
  IconSearch,
  IconShield,
  IconStop,
  IconSync,
  IconTrash,
} from "../components/Icons";
import { ConfirmDialog, Drawer, Modal } from "../components/Overlay";
import { RemoteDirPickerModal } from "../components/RemoteDirPickerModal";
import { useToast } from "../components/Toast";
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
} from "../components/ui";
import { useLiveStream } from "../sse";
import {
  fileStateBadge,
  formatBytes,
  formatChannelName,
  formatDateTime,
  formatSpeed,
  runStatusBadge,
  triggerTypeLabel,
} from "../utils/format";

type SyncTab = "jobs" | "runs" | "files" | "issues";

function parseSyncTab(raw: string | null): SyncTab {
  if (raw === "runs" || raw === "files" || raw === "issues") return raw;
  return "jobs";
}

export function SyncPage({
  initialParams,
  onNavigateTab,
}: {
  initialParams: URLSearchParams;
  onNavigateTab: (query: Record<string, string | undefined>) => void;
}) {
  const { pushToast } = useToast();
  const stream = useLiveStream();

  const [activeTab, setActiveTab] = useState<SyncTab>(() => parseSyncTab(initialParams.get("tab")));
  const [accounts, setAccounts] = useState<AccountView[]>([]);
  const [excludeDefaults, setExcludeDefaults] = useState<ExcludeDefaults | null>(null);

  // 任务列表
  const [jobs, setJobs] = useState<SyncJobView[]>([]);
  const [jobsLoading, setJobsLoading] = useState(true);
  const [jobsError, setJobsError] = useState<string | null>(null);
  const [jobSearch, setJobSearch] = useState("");
  const [jobAccountFilter, setJobAccountFilter] = useState("");
  const [busyJobId, setBusyJobId] = useState<string | null>(null);
  const [deleteJobTarget, setDeleteJobTarget] = useState<SyncJobView | null>(null);
  const [deletingJob, setDeletingJob] = useState(false);

  // 批次历史
  const [runs, setRuns] = useState<SyncRun[]>([]);
  const [runsTotal, setRunsTotal] = useState(0);
  const [runsPage, setRunsPage] = useState(1);
  const [runsPageSize, setRunsPageSize] = useState(20);
  const [runsJobFilter, setRunsJobFilter] = useState("");
  const [runsStatusFilter, setRunsStatusFilter] = useState("");
  const [runsLoading, setRunsLoading] = useState(false);
  const [runsError, setRunsError] = useState<string | null>(null);
  const [detailRun, setDetailRun] = useState<SyncRun | null>(null);

  // 文件队列
  const [files, setFiles] = useState<FileIndexItem[]>([]);
  const [filesTotal, setFilesTotal] = useState(0);
  const [filesPage, setFilesPage] = useState(1);
  const [filesPageSize, setFilesPageSize] = useState(20);
  const [filesJobFilter, setFilesJobFilter] = useState("");
  const [filesStateFilter, setFilesStateFilter] = useState("");
  const [filesSearchInput, setFilesSearchInput] = useState("");
  const [filesSearchApplied, setFilesSearchApplied] = useState("");
  const [filesLoading, setFilesLoading] = useState(false);
  const [filesError, setFilesError] = useState<string | null>(null);

  // 冲突与命名异常面板
  const [issues, setIssues] = useState<IssueItem[]>([]);
  const [issuesTotal, setIssuesTotal] = useState(0);
  const [issuesPage, setIssuesPage] = useState(1);
  const [issuesPageSize, setIssuesPageSize] = useState(20);
  const [issuesJobFilter, setIssuesJobFilter] = useState("");
  const [issuesTypeFilter, setIssuesTypeFilter] = useState<string>(() => initialParams.get("type") ?? "all");
  const [includeAcknowledged, setIncludeAcknowledged] = useState(false);
  const [issuesLoading, setIssuesLoading] = useState(false);
  const [issuesError, setIssuesError] = useState<string | null>(null);
  const [ackingIssueId, setAckingIssueId] = useState<string | null>(null);

  // 任务新建/编辑抽屉
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [editingJob, setEditingJob] = useState<SyncJobView | null>(null);
  const [formDirty, setFormDirty] = useState(false);
  const [discardConfirmOpen, setDiscardConfirmOpen] = useState(false);
  const [dirPickerOpen, setDirPickerOpen] = useState(false);

  const [formAccountId, setFormAccountId] = useState("");
  const [formName, setFormName] = useState("");
  const [formLocalRoot, setFormLocalRoot] = useState("");
  const [formRemoteCid, setFormRemoteCid] = useState("0");
  const [formRemoteDisplay, setFormRemoteDisplay] = useState("/");
  const [formEnabled, setFormEnabled] = useState(true);
  const [formCron, setFormCron] = useState("");
  const [formConcurrency, setFormConcurrency] = useState("1");
  const [formIntervalMs, setFormIntervalMs] = useState("2000");
  const [formJitterMs, setFormJitterMs] = useState("500");
  const [formRateLimit, setFormRateLimit] = useState("0");
  const [formMinSize, setFormMinSize] = useState("0");
  const [formCustomExcludes, setFormCustomExcludes] = useState("");
  const [mountProbe, setMountProbe] = useState<MountCheckResult | null>(null);
  const [probingMount, setProbingMount] = useState(false);
  const [mountProbeErr, setMountProbeErr] = useState<string | null>(null);
  const [formErrors, setFormErrors] = useState<Record<string, string | null>>({});
  const [formSubmitErr, setFormSubmitErr] = useState<string | null>(null);
  const [savingJob, setSavingJob] = useState(false);

  // 同步外部 query 参数（如总览页快捷跳转冲突/命名异常）
  useEffect(() => {
    const t = parseSyncTab(initialParams.get("tab"));
    setActiveTab(t);
    const issueType = initialParams.get("type");
    if (issueType && ["all", "conflict", "naming_blocked"].includes(issueType)) {
      setIssuesTypeFilter(issueType);
      setIssuesPage(1);
    }
  }, [initialParams]);

  const accountNameMap = useMemo(() => {
    const map: Record<string, string> = {};
    for (const acc of accounts) {
      map[acc.id] = acc.name;
    }
    return map;
  }, [accounts]);

  const jobNameMap = useMemo(() => {
    const map: Record<string, string> = {};
    for (const job of jobs) {
      map[job.id] = job.name;
    }
    return map;
  }, [jobs]);

  const loadBase = useCallback(async (silent = false) => {
    if (!silent) setJobsLoading(true);
    setJobsError(null);
    try {
      const [jobsRes, accRes, defRes] = await Promise.all([
        api.listSyncJobs(),
        api.listAccounts(),
        api.getExcludeDefaults(),
      ]);
      setJobs(jobsRes.items ?? []);
      setAccounts(accRes.items ?? []);
      setExcludeDefaults(defRes);
    } catch (err) {
      setJobsError(err instanceof Error ? err.message : "加载同步任务失败");
    } finally {
      setJobsLoading(false);
    }
  }, []);

  const loadRuns = useCallback(async () => {
    setRunsLoading(true);
    setRunsError(null);
    try {
      const res = await api.listSyncRuns({
        job_id: runsJobFilter || undefined,
        status: runsStatusFilter || undefined,
        page: runsPage,
        page_size: runsPageSize,
      });
      setRuns(res.items ?? []);
      setRunsTotal(res.total ?? 0);
    } catch (err) {
      setRunsError(err instanceof Error ? err.message : "加载执行批次历史失败");
    } finally {
      setRunsLoading(false);
    }
  }, [runsJobFilter, runsStatusFilter, runsPage, runsPageSize]);

  const loadFiles = useCallback(async () => {
    setFilesLoading(true);
    setFilesError(null);
    try {
      const res = await api.listSyncFiles({
        job_id: filesJobFilter || undefined,
        state: filesStateFilter || undefined,
        search: filesSearchApplied || undefined,
        page: filesPage,
        page_size: filesPageSize,
      });
      setFiles(res.items ?? []);
      setFilesTotal(res.total ?? 0);
    } catch (err) {
      setFilesError(err instanceof Error ? err.message : "加载文件传输队列失败");
    } finally {
      setFilesLoading(false);
    }
  }, [filesJobFilter, filesStateFilter, filesSearchApplied, filesPage, filesPageSize]);

  const loadIssues = useCallback(async () => {
    setIssuesLoading(true);
    setIssuesError(null);
    try {
      const res = await api.listSyncIssues({
        job_id: issuesJobFilter || undefined,
        type: issuesTypeFilter || "all",
        include_acknowledged: includeAcknowledged,
        page: issuesPage,
        page_size: issuesPageSize,
      });
      setIssues(res.items ?? []);
      setIssuesTotal(res.total ?? 0);
    } catch (err) {
      setIssuesError(err instanceof Error ? err.message : "加载冲突与命名异常清单失败");
    } finally {
      setIssuesLoading(false);
    }
  }, [issuesJobFilter, issuesTypeFilter, includeAcknowledged, issuesPage, issuesPageSize]);

  useEffect(() => {
    void loadBase(false);
  }, [loadBase]);

  useEffect(() => {
    if (activeTab === "runs") void loadRuns();
  }, [activeTab, loadRuns]);

  useEffect(() => {
    if (activeTab === "files") void loadFiles();
  }, [activeTab, loadFiles]);

  useEffect(() => {
    if (activeTab === "issues") void loadIssues();
  }, [activeTab, loadIssues]);

  const syncRefreshRef = useRef({
    activeTab,
    loadBase,
    loadRuns,
    loadFiles,
    loadIssues,
  });
  syncRefreshRef.current = {
    activeTab,
    loadBase,
    loadRuns,
    loadFiles,
    loadIssues,
  };

  // 仅当 SSE syncVersion 实际递增时刷新当前视图，避免切 Tab / 筛选 / 翻页重复发请求
  useEffect(() => {
    if (stream.syncVersion === 0) return;
    const cur = syncRefreshRef.current;
    void cur.loadBase(true);
    if (cur.activeTab === "runs") void cur.loadRuns();
    if (cur.activeTab === "files") void cur.loadFiles();
    if (cur.activeTab === "issues") void cur.loadIssues();
  }, [stream.syncVersion]);

  const switchTab = (tab: SyncTab) => {
    setActiveTab(tab);
    onNavigateTab({ tab });
  };

  const probeMountPath = async (targetPath: string) => {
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
      setMountProbeErr(err instanceof Error ? err.message : "检测源目录挂载状态失败");
    } finally {
      setProbingMount(false);
    }
  };

  const openCreateDrawer = () => {
    setEditingJob(null);
    setFormAccountId(accounts[0]?.id ?? "");
    setFormName("");
    setFormLocalRoot("");
    setFormRemoteCid("0");
    setFormRemoteDisplay("/");
    setFormEnabled(true);
    setFormCron("");
    setFormConcurrency("1");
    setFormIntervalMs("2000");
    setFormJitterMs("500");
    setFormRateLimit("0");
    setFormMinSize("0");
    setFormCustomExcludes("");
    setMountProbe(null);
    setMountProbeErr(null);
    setFormErrors({});
    setFormSubmitErr(null);
    setFormDirty(false);
    setDrawerOpen(true);
  };

  const openEditDrawer = (job: SyncJobView) => {
    setEditingJob(job);
    setFormAccountId(job.account_id);
    setFormName(job.name);
    setFormLocalRoot(job.local_root);
    setFormRemoteCid(job.remote_cid || "0");
    setFormRemoteDisplay(job.remote_path_display || "/");
    setFormEnabled(job.enabled);
    setFormCron(job.schedule_cron || "");
    setFormConcurrency(String(job.concurrency));
    setFormIntervalMs(String(job.file_interval_ms));
    setFormJitterMs(String(job.jitter_ms));
    setFormRateLimit(String(job.rate_limit_kbps));
    setFormMinSize(String(job.min_file_size_bytes));
    setFormCustomExcludes((job.exclude_rules ?? []).join("\n"));
    setMountProbe(job.source_mount);
    setMountProbeErr(null);
    setFormErrors({});
    setFormSubmitErr(null);
    setFormDirty(false);
    setDrawerOpen(true);
  };

  const requestCloseDrawer = () => {
    if (savingJob) return;
    if (formDirty) {
      setDiscardConfirmOpen(true);
      return;
    }
    setDrawerOpen(false);
  };

  const handleSaveJob = async (e: FormEvent) => {
    e.preventDefault();
    setFormSubmitErr(null);
    const errs: Record<string, string | null> = {};

    const trimmedName = formName.trim();
    const trimmedRoot = formLocalRoot.trim();
    const numConcurrency = Number(formConcurrency);
    const numInterval = Number(formIntervalMs);
    const numJitter = Number(formJitterMs);
    const numRate = Number(formRateLimit);
    const numMinSize = Number(formMinSize);

    if (!editingJob && !formAccountId) {
      errs.account = "请先选择一个 115 账号（如尚未添加，请先前往「连接与凭证」创建）。";
    }
    if (!trimmedName) {
      errs.name = "请输入同步任务名称。";
    }
    if (!trimmedRoot) {
      errs.localRoot = "请输入本地源目录路径，例如 /sources/photos。";
    }
    if (!Number.isInteger(numConcurrency) || numConcurrency < 1 || numConcurrency > 16) {
      errs.concurrency = "并发数须为 1–16 的整数。";
    }
    if (!Number.isInteger(numInterval) || numInterval < 0) {
      errs.interval = "单文件间隔须为不小于 0 的整数。";
    }
    if (!Number.isInteger(numJitter) || numJitter < 0) {
      errs.jitter = "随机抖动须为不小于 0 的整数。";
    }
    if (!Number.isInteger(numRate) || numRate < 0) {
      errs.rate = "上行限速须为不小于 0 的整数（0 表示不限速）。";
    }
    if (!Number.isInteger(numMinSize) || numMinSize < 0) {
      errs.minSize = "最小文件体积门槛须为不小于 0 的字节数。";
    }

    setFormErrors(errs);
    // 按表单视觉顺序定位首个无效字段，立即聚焦并滚入抽屉可视区
    const fieldOrder: Array<[string, string]> = [
      ["name", "job-name"],
      ["account", "job-account"],
      ["localRoot", "job-local-root"],
      ["concurrency", "job-concurrency"],
      ["rate", "job-rate-limit"],
      ["interval", "job-interval"],
      ["jitter", "job-jitter"],
      ["minSize", "job-min-size"],
    ];
    for (const [key, fieldId] of fieldOrder) {
      if (errs[key]) {
        focusInvalidField(fieldId);
        return;
      }
    }

    const customExcludeList = formCustomExcludes
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter(Boolean);

    setSavingJob(true);
    try {
      if (editingJob) {
        // 严格遵守 API 契约：更新任务请求体严禁携带 account_id 或未知字段
        const res = await api.updateSyncJob(editingJob.id, {
          name: trimmedName,
          local_root: trimmedRoot,
          remote_cid: formRemoteCid.trim() || "0",
          remote_path_display: formRemoteDisplay.trim() || "/",
          enabled: formEnabled,
          schedule_cron: formCron.trim(),
          concurrency: numConcurrency,
          file_interval_ms: numInterval,
          jitter_ms: numJitter,
          rate_limit_kbps: numRate,
          min_file_size_bytes: numMinSize,
          exclude_rules: customExcludeList,
          conflict_policy: "skip_and_record",
        });
        setJobs((prev) => prev.map((j) => (j.id === res.job.id ? res.job : j)));
        pushToast(`同步任务「${res.job.name}」已更新。`, "success");
      } else {
        const res = await api.createSyncJob({
          account_id: formAccountId,
          name: trimmedName,
          local_root: trimmedRoot,
          remote_cid: formRemoteCid.trim() || "0",
          remote_path_display: formRemoteDisplay.trim() || "/",
          enabled: formEnabled,
          schedule_cron: formCron.trim(),
          concurrency: numConcurrency,
          file_interval_ms: numInterval,
          jitter_ms: numJitter,
          rate_limit_kbps: numRate,
          min_file_size_bytes: numMinSize,
          exclude_rules: customExcludeList,
          conflict_policy: "skip_and_record",
        });
        setJobs((prev) => [res.job, ...prev]);
        pushToast(`同步任务「${res.job.name}」已创建。`, "success");
      }
      setFormDirty(false);
      setDrawerOpen(false);
    } catch (err) {
      setFormSubmitErr(err instanceof Error ? err.message : "保存同步任务失败");
      window.requestAnimationFrame(() => focusInvalidField("sync-job-form-error"));
    } finally {
      setSavingJob(false);
    }
  };

  const handleJobAction = async (job: SyncJobView, action: "run" | "pause" | "cancel") => {
    setBusyJobId(job.id);
    try {
      if (action === "run") {
        await api.triggerSyncJob(job.id);
        pushToast(`已手动触发任务「${job.name}」开始同步。`, "success");
      } else if (action === "pause") {
        await api.pauseSyncJob(job.id);
        pushToast(`已发送暂停指令至「${job.name}」（已完成分片断点已保留）。`, "info");
      } else {
        await api.cancelSyncJob(job.id);
        pushToast(`已发送取消指令至「${job.name}」（已完成分片断点已保留）。`, "info");
      }
      await loadBase(true);
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "执行任务操作失败", "danger");
    } finally {
      setBusyJobId(null);
    }
  };

  const handleDeleteJob = async () => {
    if (!deleteJobTarget) return;
    setDeletingJob(true);
    try {
      await api.deleteSyncJob(deleteJobTarget.id);
      setJobs((prev) => prev.filter((j) => j.id !== deleteJobTarget.id));
      pushToast(`已删除同步任务「${deleteJobTarget.name}」。`, "success");
      setDeleteJobTarget(null);
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "删除同步任务失败", "danger");
    } finally {
      setDeletingJob(false);
    }
  };

  const handleAcknowledgeIssue = async (issue: IssueItem) => {
    setAckingIssueId(issue.id);
    try {
      await api.acknowledgeSyncIssue(issue.id);
      pushToast(`已将「${issue.rel_path}」标记为已知晓（未对云端与本地文件做任何改动）。`, "success");
      await Promise.all([loadIssues(), loadBase(true)]);
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "标记已知晓失败", "danger");
    } finally {
      setAckingIssueId(null);
    }
  };

  const filteredJobs = useMemo(() => {
    const q = jobSearch.trim().toLowerCase();
    return jobs.filter((job) => {
      if (jobAccountFilter && job.account_id !== jobAccountFilter) return false;
      if (
        q &&
        !job.name.toLowerCase().includes(q) &&
        !job.local_root.toLowerCase().includes(q) &&
        !(job.remote_path_display || "").toLowerCase().includes(q)
      ) {
        return false;
      }
      return true;
    });
  }, [jobs, jobSearch, jobAccountFilter]);

  const totalPendingIssues = useMemo(
    () => jobs.reduce((acc, j) => acc + j.conflict_count + j.naming_blocked_count, 0),
    [jobs]
  );

  const concurrencyNum = Number(formConcurrency);

  return (
    <div className="deck-main-inner">
      <div className="deck-page-header">
        <div className="deck-page-header-copy">
          <h1 className="deck-page-title">同步备份</h1>
          <p className="deck-page-desc">
            面向只读源盘（:ro）的单向低风控大文件优先秒传与分片续传调度；云端坚持只增不删、绝不覆盖。
          </p>
        </div>
        <div className="deck-page-actions">
          <Button
            variant="secondary"
            loading={jobsLoading}
            loadingText="刷新中…"
            onClick={() => {
              void loadBase(false);
              if (activeTab === "runs") void loadRuns();
              if (activeTab === "files") void loadFiles();
              if (activeTab === "issues") void loadIssues();
            }}
          >
            <IconRefresh size={16} />
            <span>刷新</span>
          </Button>
          <Button variant="primary" onClick={openCreateDrawer}>
            <IconPlus size={16} />
            <span>新建同步任务</span>
          </Button>
        </div>
      </div>

      {/* 标签栏 */}
      <div
        className="deck-tabs"
        role="tablist"
        aria-label="同步工作区视图"
        onKeyDown={(e) => {
          const order: SyncTab[] = ["jobs", "runs", "files", "issues"];
          const idx = order.indexOf(activeTab);
          if (idx === -1) return;
          let nextIdx: number | null = null;
          if (e.key === "ArrowRight") nextIdx = (idx + 1) % order.length;
          else if (e.key === "ArrowLeft") nextIdx = (idx - 1 + order.length) % order.length;
          else if (e.key === "Home") nextIdx = 0;
          else if (e.key === "End") nextIdx = order.length - 1;
          if (nextIdx !== null) {
            e.preventDefault();
            const nextTab = order[nextIdx];
            switchTab(nextTab);
            document.getElementById(`sync-tab-${nextTab}`)?.focus();
          }
        }}
      >
        <button
          type="button"
          role="tab"
          id="sync-tab-jobs"
          tabIndex={activeTab === "jobs" ? 0 : -1}
          aria-selected={activeTab === "jobs"}
          aria-controls="sync-panel-jobs"
          className="deck-tab"
          onClick={() => switchTab("jobs")}
        >
          <span>同步任务</span>
          <Badge tone="neutral">{jobs.length}</Badge>
        </button>
        <button
          type="button"
          role="tab"
          id="sync-tab-runs"
          tabIndex={activeTab === "runs" ? 0 : -1}
          aria-selected={activeTab === "runs"}
          aria-controls="sync-panel-runs"
          className="deck-tab"
          onClick={() => switchTab("runs")}
        >
          <span>执行批次历史</span>
        </button>
        <button
          type="button"
          role="tab"
          id="sync-tab-files"
          tabIndex={activeTab === "files" ? 0 : -1}
          aria-selected={activeTab === "files"}
          aria-controls="sync-panel-files"
          className="deck-tab"
          onClick={() => switchTab("files")}
        >
          <span>实时文件队列</span>
        </button>
        <button
          type="button"
          role="tab"
          id="sync-tab-issues"
          tabIndex={activeTab === "issues" ? 0 : -1}
          aria-selected={activeTab === "issues"}
          aria-controls="sync-panel-issues"
          className="deck-tab"
          onClick={() => switchTab("issues")}
        >
          <span>冲突与命名异常</span>
          {totalPendingIssues > 0 ? <Badge tone="warning">{totalPendingIssues}</Badge> : <Badge tone="neutral">0</Badge>}
        </button>
      </div>

      {/* 1. 同步任务列表 */}
      {activeTab === "jobs" ? (
        <section id="sync-panel-jobs" role="tabpanel" aria-labelledby="sync-tab-jobs" className="flex flex-col gap-4">
          {jobsError ? (
            <AlertBanner
              tone="danger"
              title="加载同步任务失败"
              actions={
                <Button variant="secondary" compact onClick={() => void loadBase(false)}>
                  重试
                </Button>
              }
            >
              {jobsError}
            </AlertBanner>
          ) : null}

          <div className="deck-toolbar">
            <div className="deck-filter-group">
              <input
                type="search"
                className="deck-input deck-input-compact deck-search-input"
                placeholder="搜索任务名称、源路径或远端目录…"
                aria-label="搜索同步任务"
                value={jobSearch}
                onChange={(e) => setJobSearch(e.target.value)}
              />
              <select
                className="deck-select deck-select-compact deck-select-auto min-w-[160px]"
                aria-label="按 115 账号筛选"
                value={jobAccountFilter}
                onChange={(e) => setJobAccountFilter(e.target.value)}
              >
                <option value="">全部 115 账号</option>
                {accounts.map((acc) => (
                  <option key={acc.id} value={acc.id}>
                    {acc.name}
                  </option>
                ))}
              </select>
              {jobSearch || jobAccountFilter ? (
                <Button
                  variant="ghost"
                  compact
                  onClick={() => {
                    setJobSearch("");
                    setJobAccountFilter("");
                  }}
                >
                  重置筛选
                </Button>
              ) : null}
            </div>
          </div>

          {jobsLoading && jobs.length === 0 ? (
            <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在加载同步任务…</span>
            </div>
          ) : jobs.length === 0 ? (
            <EmptyState
              icon={<IconSync size={32} />}
              title="尚未创建同步任务"
              description="配置首个只读源盘到 115 网盘的单向增量备份任务，支持大文件优先、流式秒传、OSS 断点续传与零覆盖冲突队列。"
              action={
                <Button variant="primary" onClick={openCreateDrawer}>
                  <IconPlus size={16} />
                  <span>新建同步任务</span>
                </Button>
              }
            />
          ) : filteredJobs.length === 0 ? (
            <EmptyState
              icon={<IconSearch size={32} />}
              title="没有匹配的同步任务"
              description="当前筛选条件下未找到任务，可清空筛选条件查看全部任务。"
              action={
                <Button
                  variant="secondary"
                  onClick={() => {
                    setJobSearch("");
                    setJobAccountFilter("");
                  }}
                >
                  清空筛选
                </Button>
              }
            />
          ) : (
            <div className="flex flex-col gap-4">
              {filteredJobs.map((job) => {
                const liveTransfer = stream.transfersByJob[job.id];
                const latestStatus = job.latest_run ? runStatusBadge(job.latest_run.status) : null;
                const mountBadge =
                  job.source_mount.status === "ro"
                    ? { label: "只读挂载 (:ro)", tone: "success" as const }
                    : job.source_writable_warning
                      ? { label: "可写挂载告警 (:rw)", tone: "danger" as const }
                      : { label: `挂载状态：${job.source_mount.status || "unknown"}`, tone: "warning" as const };

                return (
                  <article key={job.id} className="deck-card flex flex-col gap-3">
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      <div className="min-w-0 flex-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <h2 className="deck-card-title">{job.name}</h2>
                          <Badge tone={job.enabled ? "success" : "neutral"}>{job.enabled ? "已启用" : "已停用"}</Badge>
                          {job.running ? <Badge tone="info">同步运行中</Badge> : null}
                          <Badge tone={mountBadge.tone}>{mountBadge.label}</Badge>
                          {job.concurrency > 2 ? (
                            <Badge tone="warning">并发 {job.concurrency}（偏高风控）</Badge>
                          ) : null}
                        </div>
                        <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                          账号：{accountNameMap[job.account_id] ?? job.account_id} · 排程：
                          <span className="font-mono-code">{job.schedule_cron || "仅手动触发"}</span> · 并发：
                          <span className="font-mono-code tabular-nums">{job.concurrency}</span> · 限速：
                          <span className="font-mono-code tabular-nums">
                            {job.rate_limit_kbps > 0 ? `${job.rate_limit_kbps} KB/s` : "不限速"}
                          </span>
                        </p>
                      </div>

                      <div className="flex flex-wrap items-center gap-2">
                        {job.running ? (
                          <>
                            <Button
                              variant="secondary"
                              compact
                              loading={busyJobId === job.id}
                              loadingText="暂停中…"
                              onClick={() => void handleJobAction(job, "pause")}
                            >
                              <IconPause size={16} />
                              <span>暂停</span>
                            </Button>
                            <Button
                              variant="danger-secondary"
                              compact
                              loading={busyJobId === job.id}
                              loadingText="取消中…"
                              onClick={() => void handleJobAction(job, "cancel")}
                            >
                              <IconStop size={16} />
                              <span>取消</span>
                            </Button>
                          </>
                        ) : (
                          <Button
                            variant="secondary"
                            compact
                            loading={busyJobId === job.id}
                            loadingText="启动中…"
                            onClick={() => void handleJobAction(job, "run")}
                          >
                            <IconPlay size={16} />
                            <span>立即运行</span>
                          </Button>
                        )}
                        <Button
                          variant="ghost"
                          compact
                          onClick={() => {
                            setFilesJobFilter(job.id);
                            setFilesPage(1);
                            switchTab("files");
                          }}
                        >
                          查看队列
                        </Button>
                        <Button variant="ghost" compact onClick={() => openEditDrawer(job)}>
                          <IconEdit size={16} />
                          <span>编辑</span>
                        </Button>
                        <Button variant="danger-secondary" compact onClick={() => setDeleteJobTarget(job)}>
                          <IconTrash size={16} />
                          <span>删除</span>
                        </Button>
                      </div>
                    </div>

                    {job.source_writable_warning ? (
                      <AlertBanner tone="warning" title="源目录可写挂载安全告警">
                        {job.source_mount.message ||
                          "检测到该源目录当前以可写（rw）方式挂载。115Deck 绝不会主动写入源目录，但强烈建议在 Docker / Portainer 卷映射中追加 :ro 实现内核级只读保护。"}
                      </AlertBanner>
                    ) : null}

                    <div className="deck-kv-grid deck-small-text">
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">本地源路径</span>
                        <span className="deck-kv-value font-mono-code">{job.local_root}</span>
                      </div>
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">115 远端目标目录</span>
                        <span className="deck-kv-value font-mono-code">
                          {job.remote_path_display || "/"}（CID: {job.remote_cid}）
                        </span>
                      </div>
                    </div>

                    {liveTransfer ? (
                      <div className="deck-subpanel flex flex-col gap-2">
                        <div className="flex flex-wrap items-center justify-between gap-2 deck-small-text">
                          <span className="font-mono-code break-all">正在传输：{liveTransfer.rel_path}</span>
                          <span className="font-mono-code font-semibold tabular-nums">
                            {formatSpeed(liveTransfer.bytes_per_second)}
                          </span>
                        </div>
                        <ProgressBar
                          value={liveTransfer.bytes_transferred}
                          max={Math.max(1, liveTransfer.total_bytes)}
                          label={`${job.name} 实时传输进度`}
                        />
                      </div>
                    ) : null}

                    <div className="flex flex-wrap items-center justify-between gap-2 pt-2 border-t border-[var(--color-border)] deck-small-text tabular-nums">
                      <div className="flex flex-wrap items-center gap-3">
                        <span>待传：{job.pending_count}</span>
                        <span className="deck-text-success">已同步：{job.synced_count}</span>
                        <span className={job.conflict_count > 0 ? "deck-text-warning font-medium" : "deck-text-muted"}>
                          冲突：{job.conflict_count}
                        </span>
                        <span
                          className={job.naming_blocked_count > 0 ? "deck-text-warning font-medium" : "deck-text-muted"}
                        >
                          命名拦截：{job.naming_blocked_count}
                        </span>
                        <span className={job.failed_count > 0 ? "deck-text-danger font-medium" : "deck-text-muted"}>
                          失败：{job.failed_count}
                        </span>
                      </div>
                      <div className="flex flex-wrap items-center gap-2">
                        {latestStatus ? (
                          <>
                            <span className="deck-text-muted">最近批次：</span>
                            <Badge tone={latestStatus.tone}>{latestStatus.label}</Badge>
                            <span className="deck-text-muted font-mono-code">
                              {formatDateTime(job.latest_run?.started_at)}
                            </span>
                          </>
                        ) : (
                          <span className="deck-text-muted">尚未执行过批次</span>
                        )}
                      </div>
                    </div>
                  </article>
                );
              })}
            </div>
          )}
        </section>
      ) : null}

      {/* 2. 执行批次历史 */}
      {activeTab === "runs" ? (
        <section id="sync-panel-runs" role="tabpanel" aria-labelledby="sync-tab-runs" className="flex flex-col gap-4">
          <div className="deck-toolbar">
            <div className="deck-filter-group">
              <select
                className="deck-select deck-select-compact deck-select-auto min-w-[160px]"
                aria-label="按任务筛选批次"
                value={runsJobFilter}
                onChange={(e) => {
                  setRunsJobFilter(e.target.value);
                  setRunsPage(1);
                }}
              >
                <option value="">全部同步任务</option>
                {jobs.map((j) => (
                  <option key={j.id} value={j.id}>
                    {j.name}
                  </option>
                ))}
              </select>
              <select
                className="deck-select deck-select-compact deck-select-auto min-w-[140px]"
                aria-label="按状态筛选批次"
                value={runsStatusFilter}
                onChange={(e) => {
                  setRunsStatusFilter(e.target.value);
                  setRunsPage(1);
                }}
              >
                <option value="">全部状态</option>
                <option value="running">运行中</option>
                <option value="completed">已完成</option>
                <option value="paused">已暂停</option>
                <option value="paused_risk">风控暂停</option>
                <option value="failed">执行失败</option>
                <option value="cancelled">已取消</option>
                <option value="interrupted">重启中断</option>
              </select>
              {runsJobFilter || runsStatusFilter ? (
                <Button
                  variant="ghost"
                  compact
                  onClick={() => {
                    setRunsJobFilter("");
                    setRunsStatusFilter("");
                    setRunsPage(1);
                  }}
                >
                  重置筛选
                </Button>
              ) : null}
            </div>
          </div>

          {runsError ? (
            <AlertBanner
              tone="danger"
              title="加载批次历史失败"
              actions={
                <Button variant="secondary" compact onClick={() => void loadRuns()}>
                  重试
                </Button>
              }
            >
              {runsError}
            </AlertBanner>
          ) : runsLoading && runs.length === 0 ? (
            <div className="deck-card flex items-center gap-2" role="status">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在加载执行批次历史…</span>
            </div>
          ) : runs.length === 0 ? (
            <EmptyState
              icon={<IconSync size={32} />}
              title="暂无执行批次记录"
              description="手动触发或定时排程运行同步任务后，每次批次的扫描、秒传命中、OSS 上传与异常摘要都会持久化记录在此。"
            />
          ) : (
            <>
              <div className="deck-table-wrap">
                <table className="deck-table">
                  <caption className="deck-table-caption-sr">同步执行批次历史列表</caption>
                  <thead>
                    <tr>
                      <th scope="col">开始时间</th>
                      <th scope="col">任务名称</th>
                      <th scope="col">触发 / 通道</th>
                      <th scope="col">状态</th>
                      <th scope="col" className="num">
                        秒传 / OSS
                      </th>
                      <th scope="col" className="num">
                        冲突 / 拦截 / 失败
                      </th>
                      <th scope="col" className="num">
                        已传体积
                      </th>
                      <th scope="col" className="num">
                        操作
                      </th>
                    </tr>
                  </thead>
                  <tbody>
                    {runs.map((run) => {
                      const st = runStatusBadge(run.status);
                      return (
                        <tr key={run.id}>
                          <td className="font-mono-code whitespace-nowrap">{formatDateTime(run.started_at)}</td>
                          <td className="font-medium">{jobNameMap[run.job_id] ?? run.job_id}</td>
                          <td className="whitespace-nowrap">
                            {triggerTypeLabel(run.trigger_type)} · {formatChannelName(run.auth_channel_used)}
                          </td>
                          <td>
                            <Badge tone={st.tone}>{st.label}</Badge>
                          </td>
                          <td className="num font-mono-code">
                            {run.uploaded_rapid} / {run.uploaded_oss}
                          </td>
                          <td className="num font-mono-code">
                            {run.conflict_count} / {run.naming_blocked_count} / {run.failed_count}
                          </td>
                          <td className="num font-mono-code">{formatBytes(run.bytes_uploaded)}</td>
                          <td className="num">
                            <Button variant="ghost" compact onClick={() => setDetailRun(run)}>
                              详情
                            </Button>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
              <Pagination
                page={runsPage}
                pageSize={runsPageSize}
                total={runsTotal}
                loading={runsLoading}
                onPageChange={setRunsPage}
                onPageSizeChange={(size) => {
                  setRunsPageSize(size);
                  setRunsPage(1);
                }}
              />
            </>
          )}
        </section>
      ) : null}

      {/* 3. 实时文件传输队列 */}
      {activeTab === "files" ? (
        <section id="sync-panel-files" role="tabpanel" aria-labelledby="sync-tab-files" className="flex flex-col gap-4">
          {stream.activeTransfer ? (
            <div className="deck-card flex flex-col gap-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex flex-wrap items-center gap-2">
                  <Badge tone="info">实时传输中</Badge>
                  {stream.activeTransfer.channel ? (
                    <Badge tone="neutral">通道：{formatChannelName(stream.activeTransfer.channel)}</Badge>
                  ) : null}
                  {stream.activeTransfer.resumed ? <Badge tone="info">断点续传</Badge> : null}
                </div>
                <span className="font-mono-code font-semibold tabular-nums">
                  {formatSpeed(stream.activeTransfer.bytes_per_second)}
                </span>
              </div>
              <div className="font-mono-code break-all">{stream.activeTransfer.rel_path}</div>
              <ProgressBar
                value={stream.activeTransfer.bytes_transferred}
                max={Math.max(1, stream.activeTransfer.total_bytes)}
                label="当前实时文件传输进度"
              />
              <div className="flex flex-wrap justify-between gap-2 deck-small-text deck-text-muted tabular-nums">
                <span>
                  {formatBytes(stream.activeTransfer.bytes_transferred)} /{" "}
                  {formatBytes(stream.activeTransfer.total_bytes)}
                </span>
                {stream.activeTransfer.total_parts ? (
                  <span>
                    分片 {stream.activeTransfer.completed_parts ?? stream.activeTransfer.current_part ?? 0} /{" "}
                    {stream.activeTransfer.total_parts}
                  </span>
                ) : null}
              </div>
            </div>
          ) : null}

          <form
            className="deck-toolbar"
            onSubmit={(e) => {
              e.preventDefault();
              setFilesSearchApplied(filesSearchInput.trim());
              setFilesPage(1);
            }}
          >
            <div className="deck-filter-group">
              <select
                className="deck-select deck-select-compact deck-select-auto min-w-[160px]"
                aria-label="按任务筛选文件队列"
                value={filesJobFilter}
                onChange={(e) => {
                  setFilesJobFilter(e.target.value);
                  setFilesPage(1);
                }}
              >
                <option value="">全部同步任务</option>
                {jobs.map((j) => (
                  <option key={j.id} value={j.id}>
                    {j.name}
                  </option>
                ))}
              </select>
              <select
                className="deck-select deck-select-compact deck-select-auto min-w-[140px]"
                aria-label="按同步状态筛选文件"
                value={filesStateFilter}
                onChange={(e) => {
                  setFilesStateFilter(e.target.value);
                  setFilesPage(1);
                }}
              >
                <option value="">全部状态</option>
                <option value="uploading">传输中</option>
                <option value="pending">待同步（大文件优先）</option>
                <option value="synced">已同步</option>
                <option value="conflict">同名异哈希冲突</option>
                <option value="naming_blocked">命名兼容拦截</option>
                <option value="failed">失败</option>
                <option value="acknowledged">已知晓</option>
                <option value="skipped">已跳过</option>
              </select>
              <input
                type="search"
                className="deck-input deck-input-compact deck-search-input"
                placeholder="按相对路径搜索，回车查询…"
                aria-label="搜索文件路径"
                value={filesSearchInput}
                onChange={(e) => setFilesSearchInput(e.target.value)}
              />
              <Button type="submit" variant="secondary" compact loading={filesLoading} loadingText="查询中…">
                查询
              </Button>
              {filesJobFilter || filesStateFilter || filesSearchApplied ? (
                <Button
                  variant="ghost"
                  compact
                  onClick={() => {
                    setFilesJobFilter("");
                    setFilesStateFilter("");
                    setFilesSearchInput("");
                    setFilesSearchApplied("");
                    setFilesPage(1);
                  }}
                >
                  重置筛选
                </Button>
              ) : null}
            </div>
          </form>

          {filesError ? (
            <AlertBanner
              tone="danger"
              title="加载文件传输队列失败"
              actions={
                <Button variant="secondary" compact onClick={() => void loadFiles()}>
                  重试
                </Button>
              }
            >
              {filesError}
            </AlertBanner>
          ) : filesLoading && files.length === 0 ? (
            <div className="deck-card flex items-center gap-2" role="status">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在加载本地文件索引与队列…</span>
            </div>
          ) : files.length === 0 ? (
            <EmptyState
              icon={<IconFolder size={32} />}
              title="当前无匹配的文件索引记录"
              description="运行同步任务后，本地文件索引将按大文件优先顺序进入队列并实时更新传输状态。"
            />
          ) : (
            <>
              <div className="deck-table-wrap">
                <table className="deck-table">
                  <caption className="deck-table-caption-sr">本地文件索引与实时传输队列（大文件优先排序）</caption>
                  <thead>
                    <tr>
                      <th scope="col">相对路径</th>
                      <th scope="col">所属任务</th>
                      <th scope="col" className="num">
                        文件体积
                      </th>
                      <th scope="col">状态</th>
                      <th scope="col">SHA-1 / 说明</th>
                      <th scope="col">更新时间</th>
                    </tr>
                  </thead>
                  <tbody>
                    {files.map((item) => {
                      const st = fileStateBadge(item.sync_state);
                      const note = item.conflict_reason || item.naming_issue || item.last_error || "";
                      return (
                        <tr key={item.id}>
                          <td className="font-mono-code break-all max-w-md">{item.rel_path}</td>
                          <td className="whitespace-nowrap">{jobNameMap[item.job_id] ?? item.job_id}</td>
                          <td className="num font-mono-code">{formatBytes(item.size)}</td>
                          <td>
                            <Badge tone={st.tone}>{st.label}</Badge>
                          </td>
                          <td className="max-w-xs">
                            {note ? (
                              <span className="deck-text-danger break-words">{note}</span>
                            ) : item.full_sha1 ? (
                              <span className="font-mono-code deck-small-text deck-text-muted">
                                {item.full_sha1.slice(0, 12)}…
                              </span>
                            ) : (
                              <span className="deck-text-muted">—</span>
                            )}
                          </td>
                          <td className="font-mono-code deck-text-muted whitespace-nowrap">
                            {formatDateTime(item.updated_at)}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
              <Pagination
                page={filesPage}
                pageSize={filesPageSize}
                total={filesTotal}
                loading={filesLoading}
                onPageChange={setFilesPage}
                onPageSizeChange={(size) => {
                  setFilesPageSize(size);
                  setFilesPage(1);
                }}
              />
            </>
          )}
        </section>
      ) : null}

      {/* 4. 冲突与命名异常面板（绝无覆盖/删除云端文件按钮！） */}
      {activeTab === "issues" ? (
        <section id="sync-panel-issues" role="tabpanel" aria-labelledby="sync-tab-issues" className="flex flex-col gap-4">
          <AlertBanner tone="info" title="云端零覆盖安全保护承诺">
            115Deck 对 115 云端坚持「只增不删、绝不覆盖」原则：所有同名异 SHA-1 冲突与命名兼容异常文件均已自动跳过并保留在此清单中。请根据下方修复建议在本地或 115 官方客户端妥善处理后，点击非破坏性的「标记已知晓」归档。
          </AlertBanner>

          <div className="deck-toolbar">
            <div className="deck-filter-group">
              <select
                className="deck-select deck-select-compact deck-select-auto min-w-[160px]"
                aria-label="按任务筛选异常项"
                value={issuesJobFilter}
                onChange={(e) => {
                  setIssuesJobFilter(e.target.value);
                  setIssuesPage(1);
                }}
              >
                <option value="">全部同步任务</option>
                {jobs.map((j) => (
                  <option key={j.id} value={j.id}>
                    {j.name}
                  </option>
                ))}
              </select>

              <select
                className="deck-select deck-select-compact deck-select-auto min-w-[160px]"
                aria-label="按异常类型筛选"
                value={issuesTypeFilter}
                onChange={(e) => {
                  setIssuesTypeFilter(e.target.value);
                  setIssuesPage(1);
                }}
              >
                <option value="all">全部异常类型</option>
                <option value="conflict">同名异 SHA-1 冲突</option>
                <option value="naming_blocked">命名兼容拦截</option>
              </select>

              <label className="deck-check-label">
                <input
                  type="checkbox"
                  className="deck-checkbox"
                  checked={includeAcknowledged}
                  onChange={(e) => {
                    setIncludeAcknowledged(e.target.checked);
                    setIssuesPage(1);
                  }}
                />
                <span>显示已知晓项</span>
              </label>

              {issuesJobFilter || issuesTypeFilter !== "all" || includeAcknowledged ? (
                <Button
                  variant="ghost"
                  compact
                  onClick={() => {
                    setIssuesJobFilter("");
                    setIssuesTypeFilter("all");
                    setIncludeAcknowledged(false);
                    setIssuesPage(1);
                  }}
                >
                  重置筛选
                </Button>
              ) : null}
            </div>
          </div>

          {issuesError ? (
            <AlertBanner
              tone="danger"
              title="加载冲突与命名异常失败"
              actions={
                <Button variant="secondary" compact onClick={() => void loadIssues()}>
                  重试
                </Button>
              }
            >
              {issuesError}
            </AlertBanner>
          ) : issuesLoading && issues.length === 0 ? (
            <div className="deck-card flex items-center gap-2" role="status">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在加载冲突与命名异常清单…</span>
            </div>
          ) : issues.length === 0 ? (
            <EmptyState
              icon={<IconCheckCircle size={32} />}
              title="当前无待处理的冲突或命名异常"
              description="所有已扫描文件均未发现云端同名异哈希冲突或命名兼容问题。"
            />
          ) : (
            <>
              <div className="flex flex-col gap-3">
                {issues.map((item) => {
                  const isAck = item.sync_state === "acknowledged";
                  return (
                    <article key={item.id} className="deck-card flex flex-col gap-3">
                      <div className="flex flex-wrap items-start justify-between gap-3">
                        <div className="min-w-0 flex-1">
                          <div className="flex flex-wrap items-center gap-2">
                            <Badge tone={item.issue_type === "conflict" ? "warning" : "info"}>
                              {item.issue_type === "conflict" ? "同名异 SHA-1 冲突" : "命名兼容拦截"}
                            </Badge>
                            <Badge tone={isAck ? "neutral" : "warning"}>{isAck ? "已知晓" : "待处理"}</Badge>
                            <span className="deck-small-text deck-text-muted">任务：{item.job_name}</span>
                            <span className="deck-small-text deck-text-muted font-mono-code tabular-nums">
                              {formatBytes(item.size)}
                            </span>
                          </div>
                          <div className="mt-2 font-mono-code break-all font-medium">{item.rel_path}</div>
                        </div>

                        <div className="flex items-center gap-2">
                          {isAck ? (
                            <Button variant="secondary" compact disabled>
                              已标记知晓
                            </Button>
                          ) : (
                            <Button
                              variant="secondary"
                              compact
                              loading={ackingIssueId === item.id}
                              loadingText="标记中…"
                              onClick={() => void handleAcknowledgeIssue(item)}
                            >
                              <IconCheckCircle size={16} />
                              <span>标记已知晓</span>
                            </Button>
                          )}
                        </div>
                      </div>

                      <div className="deck-subpanel grid grid-cols-1 gap-3 md:grid-cols-2">
                        <div>
                          <div className="deck-small-text deck-text-muted font-medium mb-1">拦截原因</div>
                          <p className="m-0 break-words">{item.reason || "—"}</p>
                        </div>
                        <div>
                          <div className="deck-small-text deck-text-muted font-medium mb-1">修复建议</div>
                          <p className="m-0 break-words">{item.suggestion || "—"}</p>
                        </div>
                      </div>

                      <div className="flex flex-wrap items-center justify-between gap-2 deck-small-text deck-text-muted">
                        <span>
                          {item.remote_file_id ? (
                            <>
                              云端同名文件 ID：<span className="font-mono-code">{item.remote_file_id}</span>
                            </>
                          ) : (
                            "本地预检阶段拦截（未向云端发起上传）"
                          )}
                        </span>
                        <span className="font-mono-code">更新时间：{formatDateTime(item.updated_at)}</span>
                      </div>
                    </article>
                  );
                })}
              </div>
              <Pagination
                page={issuesPage}
                pageSize={issuesPageSize}
                total={issuesTotal}
                loading={issuesLoading}
                onPageChange={setIssuesPage}
                onPageSizeChange={(size) => {
                  setIssuesPageSize(size);
                  setIssuesPage(1);
                }}
              />
            </>
          )}
        </section>
      ) : null}

      {/* 新建 / 编辑同步任务抽屉 */}
      <Drawer
        open={drawerOpen}
        title={editingJob ? `编辑同步任务 · ${editingJob.name}` : "新建同步任务"}
        description="默认并发=1、单文件间隔 2000ms、冲突策略固定为只记不覆盖，保障低风控稳定备份。"
        onClose={requestCloseDrawer}
        footer={
          <>
            <Button variant="secondary" disabled={savingJob} onClick={requestCloseDrawer}>
              取消
            </Button>
            <Button
              type="submit"
              form="deck-sync-job-form"
              variant="primary"
              loading={savingJob}
              loadingText="保存中…"
            >
              {editingJob ? "保存任务修改" : "创建同步任务"}
            </Button>
          </>
        }
      >
        <form id="deck-sync-job-form" onSubmit={(e) => void handleSaveJob(e)} noValidate className="flex flex-col gap-4">
          {formSubmitErr ? (
            <div id="sync-job-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title="保存失败">
                {formSubmitErr}
              </AlertBanner>
            </div>
          ) : null}

          <Field id="job-name" label="任务名称" required error={formErrors.name}>
            <input
              id="job-name"
              type="text"
              className="deck-input"
              placeholder="例如：家庭相册单向备份"
              value={formName}
              onChange={(e) => {
                setFormName(e.target.value);
                setFormDirty(true);
              }}
              aria-invalid={formErrors.name ? "true" : "false"}
              aria-describedby={fieldDescribedBy("job-name", false, Boolean(formErrors.name))}
              disabled={savingJob}
              required
            />
          </Field>

          {editingJob ? (
            <Field id="job-account-readonly" label="目标 115 账号" help="任务创建后所属 115 账号不可变更，以保证本地文件索引一致性。">
              <input
                id="job-account-readonly"
                type="text"
                className="deck-input"
                value={accountNameMap[editingJob.account_id] ?? editingJob.account_id}
                readOnly
              />
            </Field>
          ) : (
            <Field id="job-account" label="目标 115 账号" required error={formErrors.account}>
              <select
                id="job-account"
                className="deck-select"
                value={formAccountId}
                onChange={(e) => {
                  setFormAccountId(e.target.value);
                  setFormDirty(true);
                }}
                aria-invalid={formErrors.account ? "true" : "false"}
                aria-describedby={fieldDescribedBy("job-account", false, Boolean(formErrors.account))}
                disabled={savingJob}
                required
              >
                {accounts.length === 0 ? <option value="">请先在「连接与凭证」页新增 115 账号</option> : null}
                {accounts.map((acc) => (
                  <option key={acc.id} value={acc.id}>
                    {acc.name}
                  </option>
                ))}
              </select>
            </Field>
          )}

          {/* 本地源路径 + 只读状态检测 */}
          <div className="flex flex-col gap-2">
            <Field
              id="job-local-root"
              label="本地源目录路径（容器内挂载路径）"
              required
              help="推荐挂载为只读卷（:ro），检测仅读取 /proc/self/mountinfo，绝不向源目录写入任何文件。"
              error={formErrors.localRoot}
            >
              <div className="flex flex-wrap gap-2">
                <input
                  id="job-local-root"
                  type="text"
                  className="deck-input font-mono-code flex-1 min-w-[180px]"
                  placeholder="/sources/photos"
                  value={formLocalRoot}
                  onChange={(e) => {
                    setFormLocalRoot(e.target.value);
                    setFormDirty(true);
                  }}
                  onBlur={() => void probeMountPath(formLocalRoot)}
                  aria-invalid={formErrors.localRoot ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("job-local-root", true, Boolean(formErrors.localRoot))}
                  disabled={savingJob}
                  required
                />
                <Button
                  variant="secondary"
                  loading={probingMount}
                  loadingText="检测中…"
                  onClick={() => void probeMountPath(formLocalRoot)}
                >
                  检测 :ro
                </Button>
              </div>
            </Field>

            {mountProbeErr ? <p className="m-0 deck-small-text deck-text-danger">{mountProbeErr}</p> : null}

            {mountProbe ? (
              mountProbe.source_writable_warning ? (
                <AlertBanner tone="warning" title="安全告警：检测到源目录为可写挂载 (:rw)">
                  {mountProbe.message || "强烈建议在容器卷配置中追加 :ro，避免误操作风险。"}
                  {mountProbe.mount_point ? `（挂载点：${mountProbe.mount_point}，文件系统：${mountProbe.fs_type || "未知"}）` : ""}
                </AlertBanner>
              ) : mountProbe.status === "ro" ? (
                <AlertBanner tone="success" title="只读挂载校验通过 (:ro)">
                  {mountProbe.message || "源目录处于只读挂载，满足零写入安全基线。"}
                </AlertBanner>
              ) : (
                <AlertBanner tone="info" title={`挂载状态：${mountProbe.status}`}>
                  {mountProbe.message || (mountProbe.exists ? "目录存在但无法确认挂载属性。" : "路径当前不存在或不是目录。")}
                </AlertBanner>
              )
            ) : null}
          </div>

          {/* 115 远端目录选择器 */}
          <div className="deck-field">
            <span className="deck-label">115 远端目标目录</span>
            <div className="deck-subpanel flex flex-wrap items-center justify-between gap-2">
              <div className="min-w-0">
                <div className="font-mono-code break-all">{formRemoteDisplay || "/"}</div>
                <div className="deck-small-text deck-text-muted font-mono-code">CID: {formRemoteCid || "0"}</div>
              </div>
              <Button variant="secondary" compact onClick={() => setDirPickerOpen(true)}>
                <IconFolder size={16} />
                <span>浏览选择目录</span>
              </Button>
            </div>
          </div>

          <label className="deck-check-label">
            <input
              type="checkbox"
              className="deck-checkbox"
              checked={formEnabled}
              onChange={(e) => {
                setFormEnabled(e.target.checked);
                setFormDirty(true);
              }}
              disabled={savingJob}
            />
            <span>启用该同步任务（开启 Cron 自动排程与手动触发）</span>
          </label>

          <Field
            id="job-cron"
            label="Cron 定时排程（可选，标准 5 字段）"
            help="留空表示仅手动运行；例如 0 3 * * * 表示每日凌晨 03:00 执行。"
          >
            <input
              id="job-cron"
              type="text"
              className="deck-input font-mono-code"
              placeholder="例如：0 3 * * *"
              value={formCron}
              onChange={(e) => {
                setFormCron(e.target.value);
                setFormDirty(true);
              }}
              disabled={savingJob}
            />
            <div className="flex flex-wrap gap-1.5 mt-1">
              {[
                { label: "仅手动", value: "" },
                { label: "每日 03:00", value: "0 3 * * *" },
                { label: "每 6 小时", value: "0 */6 * * *" },
                { label: "每周日 02:00", value: "0 2 * * 0" },
              ].map((preset) => (
                <Button
                  key={preset.label}
                  variant="ghost"
                  compact
                  onClick={() => {
                    setFormCron(preset.value);
                    setFormDirty(true);
                  }}
                >
                  {preset.label}
                </Button>
              ))}
            </div>
          </Field>

          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <Field
              id="job-concurrency"
              label="上传并发数"
              required
              help="默认 1，推荐 1–2；最大 16。"
              error={formErrors.concurrency}
            >
              <input
                id="job-concurrency"
                type="number"
                min="1"
                max="16"
                step="1"
                className="deck-input font-mono-code tabular-nums"
                value={formConcurrency}
                onChange={(e) => {
                  setFormConcurrency(e.target.value);
                  setFormDirty(true);
                }}
                aria-invalid={formErrors.concurrency ? "true" : "false"}
                aria-describedby={fieldDescribedBy("job-concurrency", true, Boolean(formErrors.concurrency))}
                disabled={savingJob}
                required
              />
            </Field>

            <Field
              id="job-rate-limit"
              label="上行限速（KB/s）"
              required
              help="0 表示不限速；运行中修改可即时热生效。"
              error={formErrors.rate}
            >
              <input
                id="job-rate-limit"
                type="number"
                min="0"
                step="512"
                className="deck-input font-mono-code tabular-nums"
                value={formRateLimit}
                onChange={(e) => {
                  setFormRateLimit(e.target.value);
                  setFormDirty(true);
                }}
                aria-invalid={formErrors.rate ? "true" : "false"}
                aria-describedby={fieldDescribedBy("job-rate-limit", true, Boolean(formErrors.rate))}
                disabled={savingJob}
                required
              />
            </Field>
          </div>

          {/* 并发 > 2 明确风控警示 */}
          {Number.isFinite(concurrencyNum) && concurrencyNum > 2 ? (
            <AlertBanner tone="warning" title="高并发风控警示">
              您设置的并发数（{concurrencyNum}）大于 2。过高并发会显著增加触发 115 上游 405/429 限流、验证码弹窗或账号风控熔断的风险，推荐保持 1–2。
            </AlertBanner>
          ) : null}

          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <Field id="job-interval" label="单文件间隔（ms）" required help="默认 2000 ms。" error={formErrors.interval}>
              <input
                id="job-interval"
                type="number"
                min="0"
                step="100"
                className="deck-input font-mono-code tabular-nums"
                value={formIntervalMs}
                onChange={(e) => {
                  setFormIntervalMs(e.target.value);
                  setFormDirty(true);
                }}
                aria-invalid={formErrors.interval ? "true" : "false"}
                aria-describedby={fieldDescribedBy("job-interval", true, Boolean(formErrors.interval))}
                disabled={savingJob}
                required
              />
            </Field>

            <Field id="job-jitter" label="随机抖动上限（ms）" required help="默认 500 ms。" error={formErrors.jitter}>
              <input
                id="job-jitter"
                type="number"
                min="0"
                step="50"
                className="deck-input font-mono-code tabular-nums"
                value={formJitterMs}
                onChange={(e) => {
                  setFormJitterMs(e.target.value);
                  setFormDirty(true);
                }}
                aria-invalid={formErrors.jitter ? "true" : "false"}
                aria-describedby={fieldDescribedBy("job-jitter", true, Boolean(formErrors.jitter))}
                disabled={savingJob}
                required
              />
            </Field>
          </div>

          <Field
            id="job-min-size"
            label="最小文件体积门槛（字节）"
            required
            help={`0 表示同步全部文件；当前换算：${formatBytes(Number(formMinSize) || 0)}。`}
            error={formErrors.minSize}
          >
            <input
              id="job-min-size"
              type="number"
              min="0"
              step="1024"
              className="deck-input font-mono-code tabular-nums"
              value={formMinSize}
              onChange={(e) => {
                setFormMinSize(e.target.value);
                setFormDirty(true);
              }}
              aria-invalid={formErrors.minSize ? "true" : "false"}
              aria-describedby={fieldDescribedBy("job-min-size", true, Boolean(formErrors.minSize))}
              disabled={savingJob}
              required
            />
          </Field>

          <Field id="job-conflict-policy" label="冲突保护策略" help="系统安全红线锁定：绝不覆盖或删除 115 云端已有文件。">
            <input
              id="job-conflict-policy"
              type="text"
              className="deck-input"
              value="跳过并记录至冲突队列 (skip_and_record)"
              readOnly
            />
          </Field>

          {/* 内置默认排除规则展示 */}
          {excludeDefaults ? (
            <div className="deck-subpanel flex flex-col gap-2">
              <div className="flex items-center gap-2 font-medium">
                <IconShield size={16} className="deck-text-muted" />
                <span>内置默认排除规则（自动生效，防同步 NAS 系统回收站与临时文件）</span>
              </div>
              <div className="flex flex-wrap gap-1.5">
                {excludeDefaults.directories.map((d) => (
                  <Badge key={`dir-${d}`} tone="neutral" className="font-mono-code">
                    {d}/
                  </Badge>
                ))}
                {excludeDefaults.file_patterns.map((p) => (
                  <Badge key={`pat-${p}`} tone="neutral" className="font-mono-code">
                    {p}
                  </Badge>
                ))}
              </div>
            </div>
          ) : null}

          <Field
            id="job-custom-excludes"
            label="自定义追加排除规则（每行一条，可选）"
            help="支持 glob 通配符（如 *.log、cache/**）或以 re: 开头的正则表达式（如 re:\\.bak$）。"
          >
            <textarea
              id="job-custom-excludes"
              className="deck-textarea font-mono-code"
              placeholder={"*.log\ncache/**\nre:\\.bak$"}
              value={formCustomExcludes}
              onChange={(e) => {
                setFormCustomExcludes(e.target.value);
                setFormDirty(true);
              }}
              disabled={savingJob}
            />
          </Field>
        </form>
      </Drawer>

      {/* 远端目录选择器弹窗 */}
      <RemoteDirPickerModal
        open={dirPickerOpen}
        accountId={formAccountId}
        initialCid={formRemoteCid}
        initialPathDisplay={formRemoteDisplay}
        onClose={() => setDirPickerOpen(false)}
        onSelect={(cid, display) => {
          setFormRemoteCid(cid);
          setFormRemoteDisplay(display);
          setFormDirty(true);
        }}
      />

      {/* 未保存草稿离开确认 */}
      <ConfirmDialog
        open={discardConfirmOpen}
        title="放弃未保存的任务更改？"
        description="您对当前同步任务表单的修改尚未保存，关闭抽屉将丢失这些草稿。"
        confirmLabel="放弃并关闭"
        cancelLabel="继续编辑"
        danger
        onCancel={() => setDiscardConfirmOpen(false)}
        onConfirm={() => {
          setDiscardConfirmOpen(false);
          setFormDirty(false);
          setDrawerOpen(false);
        }}
      />

      {/* 删除任务二次确认 */}
      <ConfirmDialog
        open={Boolean(deleteJobTarget)}
        title={`删除同步任务「${deleteJobTarget?.name ?? ""}」`}
        description="仅删除本地数据库中的同步任务配置、批次历史与索引记录；绝不会修改或删除您的本地源目录及 115 云端上的任何文件。若任务正在运行将先安全取消。"
        confirmLabel="删除任务"
        danger
        loading={deletingJob}
        onCancel={() => setDeleteJobTarget(null)}
        onConfirm={() => void handleDeleteJob()}
      />

      {/* 批次详情弹窗（模板 10.2 详情） */}
      <Modal
        open={Boolean(detailRun)}
        title="同步批次详情"
        description={detailRun ? `任务：${jobNameMap[detailRun.job_id] ?? detailRun.job_id}` : undefined}
        onClose={() => setDetailRun(null)}
        footer={
          <Button variant="primary" onClick={() => setDetailRun(null)}>
            关闭
          </Button>
        }
      >
        {detailRun ? (
          <div className="flex flex-col gap-4">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex items-center gap-2">
                <Badge tone={runStatusBadge(detailRun.status).tone}>{runStatusBadge(detailRun.status).label}</Badge>
                <Badge tone="neutral">{triggerTypeLabel(detailRun.trigger_type)}</Badge>
                <Badge tone="info">通道：{formatChannelName(detailRun.auth_channel_used)}</Badge>
              </div>
              <CopyButton value={detailRun.id} label="复制批次 ID" />
            </div>

            <div className="deck-kv-grid">
              <div className="deck-kv-item">
                <span className="deck-kv-label">批次编号</span>
                <span className="deck-kv-value font-mono-code">{detailRun.id}</span>
              </div>
              <div className="deck-kv-item">
                <span className="deck-kv-label">已上传体积</span>
                <span className="deck-kv-value font-mono-code tabular-nums">{formatBytes(detailRun.bytes_uploaded)}</span>
              </div>
              <div className="deck-kv-item">
                <span className="deck-kv-label">开始时间</span>
                <span className="deck-kv-value font-mono-code">{formatDateTime(detailRun.started_at)}</span>
              </div>
              <div className="deck-kv-item">
                <span className="deck-kv-label">结束时间</span>
                <span className="deck-kv-value font-mono-code">{formatDateTime(detailRun.finished_at)}</span>
              </div>
              <div className="deck-kv-item">
                <span className="deck-kv-label">扫描 / 跳过文件数</span>
                <span className="deck-kv-value font-mono-code tabular-nums">
                  {detailRun.scanned_files} / {detailRun.skipped_files}
                </span>
              </div>
              <div className="deck-kv-item">
                <span className="deck-kv-label">秒传 / OSS 上传数</span>
                <span className="deck-kv-value font-mono-code tabular-nums">
                  {detailRun.uploaded_rapid} / {detailRun.uploaded_oss}
                </span>
              </div>
              <div className="deck-kv-item">
                <span className="deck-kv-label">同名冲突 / 命名拦截</span>
                <span className="deck-kv-value font-mono-code tabular-nums">
                  {detailRun.conflict_count} / {detailRun.naming_blocked_count}
                </span>
              </div>
              <div className="deck-kv-item">
                <span className="deck-kv-label">失败文件数</span>
                <span className="deck-kv-value font-mono-code tabular-nums">{detailRun.failed_count}</span>
              </div>
            </div>

            {detailRun.error_message ? (
              <AlertBanner tone="danger" title="批次错误信息">
                {detailRun.error_message}
              </AlertBanner>
            ) : null}
          </div>
        ) : null}
      </Modal>
    </div>
  );
}
