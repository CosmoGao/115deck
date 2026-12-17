import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import {
  api,
  ApiError,
  type AccountView,
  type MountCheckResult,
  type PatrolRun,
  type PatrolScheduleView,
  type SnapshotMode,
  type SyncJobView,
} from "../../api";
import { useLiveStream } from "../../sse";
import {
  formatBytes,
  formatDateTime,
  runStatusBadge,
  snapshotModeLabel,
  triggerTypeLabel,
} from "../../utils/format";
import { IconClock, IconEdit, IconFolder, IconPlay, IconPlus, IconTrash } from "../Icons";
import { ConfirmDialog, Drawer } from "../Overlay";
import { RemoteDirPickerModal } from "../RemoteDirPickerModal";
import { useToast } from "../Toast";
import {
  AlertBanner,
  Badge,
  Button,
  EmptyState,
  Field,
  fieldDescribedBy,
  focusInvalidField,
  Pagination,
} from "../ui";

const CRON_PRESETS: ReadonlyArray<{ label: string; expr: string }> = [
  { label: "每日 03:00", expr: "0 3 * * *" },
  { label: "每周日 02:00", expr: "0 2 * * 0" },
  { label: "每月 1 日 02:00", expr: "0 2 1 * *" },
  { label: "每天 (@daily)", expr: "@daily" },
  { label: "每周 (@weekly)", expr: "@weekly" },
];

export function PatrolsTab({
  accounts,
  syncJobs,
  selectedAccountId,
  refreshSignal,
  createDrawerOpen,
  onOpenCreateDrawer,
  onCloseCreateDrawer,
  onDataChanged,
}: {
  accounts: AccountView[];
  syncJobs: SyncJobView[];
  selectedAccountId: string;
  refreshSignal: number;
  createDrawerOpen: boolean;
  onOpenCreateDrawer: () => void;
  onCloseCreateDrawer: () => void;
  onDataChanged: () => void;
}) {
  const { pushToast } = useToast();
  const stream = useLiveStream();

  // 巡检计划列表
  const [patrols, setPatrols] = useState<PatrolScheduleView[]>([]);
  const [patrolsLoading, setPatrolsLoading] = useState(true);
  const [patrolsError, setPatrolsError] = useState<string | null>(null);
  const [busyPatrolId, setBusyPatrolId] = useState<string | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<PatrolScheduleView | null>(null);
  const [deleting, setDeleting] = useState(false);

  // 巡检历史记录（将 schedule_id 筛选与页码同步绑定所属账号，切换顶部账号时立即重置避免跨账号误筛空或请求越界页）
  const [runs, setRuns] = useState<PatrolRun[]>([]);
  const [runsTotal, setRunsTotal] = useState(0);
  const [runsPageState, setRunsPageState] = useState<{ accountId: string; page: number }>({
    accountId: selectedAccountId,
    page: 1,
  });
  const [runsPageSize, setRunsPageSize] = useState(20);
  const [runsScheduleSelection, setRunsScheduleSelection] = useState<{ accountId: string; scheduleId: string }>({
    accountId: selectedAccountId,
    scheduleId: "",
  });
  const [runsStatusFilter, setRunsStatusFilter] = useState("");
  const [runsLoading, setRunsLoading] = useState(false);
  const [runsError, setRunsError] = useState<string | null>(null);

  const runsPage = runsPageState.accountId === selectedAccountId ? runsPageState.page : 1;
  const setRunsPage = useCallback(
    (page: number) => {
      setRunsPageState({ accountId: selectedAccountId, page });
    },
    [selectedAccountId]
  );
  const runsScheduleFilter =
    runsScheduleSelection.accountId === selectedAccountId ? runsScheduleSelection.scheduleId : "";
  const setRunsScheduleFilter = useCallback(
    (scheduleId: string) => {
      setRunsScheduleSelection({ accountId: selectedAccountId, scheduleId });
    },
    [selectedAccountId]
  );

  const drawerDefaultsRef = useRef({ selectedAccountId, accounts });
  drawerDefaultsRef.current = { selectedAccountId, accounts };
  const wasCreateDrawerOpenRef = useRef(false);
  const prevAccountRef = useRef(selectedAccountId);
  const runsReqSeqRef = useRef(0);

  // 新建/编辑抽屉状态
  const [editingPatrol, setEditingPatrol] = useState<PatrolScheduleView | null>(null);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [formDirty, setFormDirty] = useState(false);
  const [discardConfirmOpen, setDiscardConfirmOpen] = useState(false);
  const [dirPickerOpen, setDirPickerOpen] = useState(false);

  const [formName, setFormName] = useState("");
  const [formAccountId, setFormAccountId] = useState(selectedAccountId);
  const [formCron, setFormCron] = useState("0 3 * * *");
  const [formEnabled, setFormEnabled] = useState(true);
  const [formRootCid, setFormRootCid] = useState("0");
  const [formRootDisplay, setFormRootDisplay] = useState("/");
  const [formSnapshotMode, setFormSnapshotMode] = useState<SnapshotMode>("auto");
  const [formSyncJobId, setFormSyncJobId] = useState("");
  const [formLocalRoot, setFormLocalRoot] = useState("");
  const [formExcludeRules, setFormExcludeRules] = useState("");
  const [formRunCompare, setFormRunCompare] = useState(true);
  const [formRunNaming, setFormRunNaming] = useState(true);
  const [formRunStorage, setFormRunStorage] = useState(true);
  const [formNotifyComplete, setFormNotifyComplete] = useState(true);
  const [formNotifyOnlyIssues, setFormNotifyOnlyIssues] = useState(false);
  const [mountProbe, setMountProbe] = useState<MountCheckResult | null>(null);
  const [probingMount, setProbingMount] = useState(false);
  const [mountProbeErr, setMountProbeErr] = useState<string | null>(null);
  const [formErrors, setFormErrors] = useState<Record<string, string | null>>({});
  const [formSubmitErr, setFormSubmitErr] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  const accountNameMap = useMemo(() => {
    const map: Record<string, string> = {};
    for (const acc of accounts) {
      map[acc.id] = acc.name;
    }
    return map;
  }, [accounts]);

  const accountSyncJobs = useMemo(
    () => syncJobs.filter((j) => !formAccountId || j.account_id === formAccountId),
    [syncJobs, formAccountId]
  );

  const loadPatrols = useCallback(
    async (silent = false) => {
      if (!silent) setPatrolsLoading(true);
      setPatrolsError(null);
      try {
        const res = await api.listPatrols(selectedAccountId || undefined);
        setPatrols(res.items ?? []);
      } catch (err) {
        setPatrolsError(err instanceof Error ? err.message : "加载定时巡检计划失败");
      } finally {
        setPatrolsLoading(false);
      }
    },
    [selectedAccountId]
  );

  const loadRuns = useCallback(async () => {
    const seq = ++runsReqSeqRef.current;
    setRunsLoading(true);
    setRunsError(null);
    try {
      const res = await api.listPatrolRuns({
        account_id: selectedAccountId || undefined,
        schedule_id: runsScheduleFilter || undefined,
        status: runsStatusFilter || undefined,
        page: runsPage,
        page_size: runsPageSize,
      });
      if (runsReqSeqRef.current !== seq) return;
      setRuns(res.items ?? []);
      setRunsTotal(res.total ?? 0);
    } catch (err) {
      if (runsReqSeqRef.current !== seq) return;
      setRunsError(err instanceof Error ? err.message : "加载巡检历史记录失败");
    } finally {
      if (runsReqSeqRef.current === seq) {
        setRunsLoading(false);
      }
    }
  }, [selectedAccountId, runsScheduleFilter, runsStatusFilter, runsPage, runsPageSize]);

  // 切换顶部 115 账号时同步重置跨账号筛选状态与页码记录
  useEffect(() => {
    if (prevAccountRef.current !== selectedAccountId) {
      prevAccountRef.current = selectedAccountId;
      setRunsScheduleSelection({ accountId: selectedAccountId, scheduleId: "" });
      setRunsPageState({ accountId: selectedAccountId, page: 1 });
    }
  }, [selectedAccountId]);

  useEffect(() => {
    void loadPatrols(false);
  }, [loadPatrols, refreshSignal]);

  useEffect(() => {
    void loadRuns();
  }, [loadRuns, refreshSignal]);

  const refreshRef = useRef({ loadPatrols, loadRuns });
  refreshRef.current = { loadPatrols, loadRuns };

  useEffect(() => {
    if (stream.insightsVersion === 0) return;
    void refreshRef.current.loadPatrols(true);
    void refreshRef.current.loadRuns();
  }, [stream.insightsVersion]);

  const openCreateForm = useCallback(() => {
    const { selectedAccountId: accId, accounts: accList } = drawerDefaultsRef.current;
    setEditingPatrol(null);
    setFormName("");
    setFormAccountId(accId || accList[0]?.id || "");
    setFormCron("0 3 * * *");
    setFormEnabled(true);
    setFormRootCid("0");
    setFormRootDisplay("/");
    setFormSnapshotMode("auto");
    setFormSyncJobId("");
    setFormLocalRoot("");
    setFormExcludeRules("");
    setFormRunCompare(true);
    setFormRunNaming(true);
    setFormRunStorage(true);
    setFormNotifyComplete(true);
    setFormNotifyOnlyIssues(false);
    setMountProbe(null);
    setMountProbeErr(null);
    setFormErrors({});
    setFormSubmitErr(null);
    setFormDirty(false);
    setDrawerOpen(true);
  }, []);

  // 仅在新建抽屉由关闭变为打开（false -> true）瞬间初始化表单，避免后台 SSE 刷新 accounts 清空草稿
  useEffect(() => {
    const justOpened = createDrawerOpen && !wasCreateDrawerOpenRef.current;
    wasCreateDrawerOpenRef.current = createDrawerOpen;
    if (justOpened) {
      openCreateForm();
    }
  }, [createDrawerOpen, openCreateForm]);

  const openEditForm = (p: PatrolScheduleView) => {
    setEditingPatrol(p);
    setFormName(p.name);
    setFormAccountId(p.account_id);
    setFormCron(p.schedule_cron);
    setFormEnabled(p.enabled);
    setFormRootCid(p.root_cid || "0");
    setFormRootDisplay(p.root_path_display || "/");
    setFormSnapshotMode((p.snapshot_mode as SnapshotMode) || "auto");
    setFormSyncJobId(p.sync_job_id || "");
    setFormLocalRoot(p.local_root || "");
    setFormExcludeRules((p.exclude_rules ?? []).join("\n"));
    setFormRunCompare(p.run_compare);
    setFormRunNaming(p.run_naming_audit);
    setFormRunStorage(p.run_storage_insights);
    setFormNotifyComplete(p.notify_on_complete);
    setFormNotifyOnlyIssues(p.notify_only_on_issues);
    setMountProbe(p.source_mount ?? null);
    setMountProbeErr(null);
    setFormErrors({});
    setFormSubmitErr(null);
    setFormDirty(false);
    setDrawerOpen(true);
  };

  const closeDrawerImmediately = () => {
    setDrawerOpen(false);
    setFormDirty(false);
    onCloseCreateDrawer();
  };

  const requestCloseDrawer = () => {
    if (saving) return;
    if (formDirty) {
      setDiscardConfirmOpen(true);
      return;
    }
    closeDrawerImmediately();
  };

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

  const handleSavePatrol = async (e: FormEvent) => {
    e.preventDefault();
    setFormSubmitErr(null);
    const errs: Record<string, string | null> = {};

    const trimmedName = formName.trim();
    const trimmedCron = formCron.trim();
    if (!trimmedName) {
      errs.name = "请输入定时巡检计划名称。";
    }
    if (!editingPatrol && !formAccountId) {
      errs.account = "请选择所属 115 账号。";
    }
    if (!trimmedCron) {
      errs.cron = "请输入标准 5 字段 Cron 表达式或 @daily / @weekly 预设。";
    }

    setFormErrors(errs);
    if (errs.name) {
      focusInvalidField("patrol-name");
      return;
    }
    if (errs.account) {
      focusInvalidField("patrol-account");
      return;
    }
    if (errs.cron) {
      focusInvalidField("patrol-cron");
      return;
    }

    const excludeList = formExcludeRules
      .split(/\r?\n/)
      .map((l) => l.trim())
      .filter(Boolean);

    setSaving(true);
    try {
      if (editingPatrol) {
        // 严守后端契约：PUT /patrols/{id} 绝不携带 account_id
        const res = await api.updatePatrol(editingPatrol.id, {
          name: trimmedName,
          enabled: formEnabled,
          schedule_cron: trimmedCron,
          root_cid: formRootCid.trim() || "0",
          root_path_display: formRootDisplay.trim() || "/",
          snapshot_mode: formSnapshotMode,
          sync_job_id: formSyncJobId.trim(),
          local_root: formLocalRoot.trim(),
          exclude_rules: excludeList,
          run_compare: formRunCompare,
          run_naming_audit: formRunNaming,
          run_storage_insights: formRunStorage,
          notify_on_complete: formNotifyComplete,
          notify_only_on_issues: formNotifyOnlyIssues,
        });
        setPatrols((prev) => prev.map((item) => (item.id === res.patrol.id ? res.patrol : item)));
        pushToast(`定时巡检计划「${res.patrol.name}」已更新并即时热重载排程。`, "success");
      } else {
        const res = await api.createPatrol({
          account_id: formAccountId,
          name: trimmedName,
          enabled: formEnabled,
          schedule_cron: trimmedCron,
          root_cid: formRootCid.trim() || "0",
          root_path_display: formRootDisplay.trim() || "/",
          snapshot_mode: formSnapshotMode,
          sync_job_id: formSyncJobId.trim() || undefined,
          local_root: formLocalRoot.trim() || undefined,
          exclude_rules: excludeList,
          run_compare: formRunCompare,
          run_naming_audit: formRunNaming,
          run_storage_insights: formRunStorage,
          notify_on_complete: formNotifyComplete,
          notify_only_on_issues: formNotifyOnlyIssues,
        });
        setPatrols((prev) => [res.patrol, ...prev]);
        pushToast(`定时巡检计划「${res.patrol.name}」已创建。`, "success");
      }
      closeDrawerImmediately();
      onDataChanged();
    } catch (err) {
      setFormSubmitErr(err instanceof Error ? err.message : "保存定时巡检计划失败");
      window.requestAnimationFrame(() => focusInvalidField("patrol-form-error"));
    } finally {
      setSaving(false);
    }
  };

  const handleToggleEnabled = async (patrol: PatrolScheduleView) => {
    setBusyPatrolId(patrol.id);
    try {
      const res = await api.updatePatrol(patrol.id, { enabled: !patrol.enabled });
      setPatrols((prev) => prev.map((item) => (item.id === res.patrol.id ? res.patrol : item)));
      pushToast(`巡检计划「${patrol.name}」已${res.patrol.enabled ? "启用" : "停用"}。`, "success");
      onDataChanged();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "更新计划启停状态失败", "danger");
    } finally {
      setBusyPatrolId(null);
    }
  };

  const handleTriggerPatrol = async (patrol: PatrolScheduleView) => {
    setBusyPatrolId(patrol.id);
    try {
      await api.triggerPatrol(patrol.id);
      pushToast(`已异步触发定时巡检「${patrol.name}」（HTTP 202），进度将通过 SSE 实时更新。`, "success");
      await Promise.all([loadPatrols(true), loadRuns()]);
      onDataChanged();
    } catch (err) {
      if (err instanceof ApiError && err.code === "upstream_auth_expired") {
        pushToast("该 115 账号上游凭据已过期（HTTP 409），请先前往「连接与凭证」重新扫码授权。", "warning");
      } else if (err instanceof ApiError && (err.code === "risk_circuit_open" || err.code === "upstream_rate_limited")) {
        pushToast("该账号正处于风控熔断或限流退避窗口（HTTP 429），请稍后再试。", "warning");
      } else {
        pushToast(err instanceof Error ? err.message : "立即触发巡检失败", "danger");
      }
    } finally {
      setBusyPatrolId(null);
    }
  };

  const handleDeletePatrol = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await api.deletePatrol(deleteTarget.id);
      setPatrols((prev) => prev.filter((item) => item.id !== deleteTarget.id));
      pushToast(`已删除定时巡检计划「${deleteTarget.name}」。`, "success");
      setDeleteTarget(null);
      onDataChanged();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "删除巡检计划失败", "danger");
    } finally {
      setDeleting(false);
    }
  };

  return (
    <section
      id="insights-panel-patrols"
      role="tabpanel"
      aria-labelledby="insights-tab-patrols"
      className="flex flex-col gap-5"
    >
      {/* 巡检计划列表 */}
      <div className="flex flex-col gap-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="deck-section-title">定时盘库巡检计划</h2>
          <span className="deck-small-text deck-text-muted">
            按序自动执行：云端快照 → 离线比对 → 命名深度体检 → 查重空间汇总 → 脱敏通知
          </span>
        </div>

        {patrolsError ? (
          <AlertBanner
            tone="danger"
            title="加载巡检计划失败"
            actions={
              <Button variant="secondary" compact onClick={() => void loadPatrols(false)}>
                重试
              </Button>
            }
          >
            {patrolsError}
          </AlertBanner>
        ) : null}

        {patrolsLoading && patrols.length === 0 ? (
          <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
            <span className="deck-spinner" aria-hidden="true" />
            <span className="deck-text-muted">正在加载定时巡检计划…</span>
          </div>
        ) : patrols.length === 0 ? (
          <EmptyState
            icon={<IconClock size={32} />}
            title="尚未创建定时盘库巡检计划"
            description="配置 Cron 定时自动刷新云端元数据快照，联动离线比对、命名体检与 SHA-1 查重汇总，并在发现异常时向飞书或 Webhook 推送脱敏统计摘要。"
            action={
              <Button variant="primary" disabled={accounts.length === 0} onClick={onOpenCreateDrawer}>
                <IconPlus size={16} />
                <span>新建定时巡检计划</span>
              </Button>
            }
          />
        ) : (
          <div className="flex flex-col gap-4">
            {patrols.map((p) => {
              const lastStatus = p.last_run ? runStatusBadge(p.last_run.status) : null;
              return (
                <article key={p.id} className="deck-card flex flex-col gap-3">
                  <div className="flex flex-wrap items-start justify-between gap-3">
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <h3 className="deck-card-title">{p.name}</h3>
                        <Badge tone={p.enabled ? "success" : "neutral"}>{p.enabled ? "已启用" : "已停用"}</Badge>
                        {p.running ? <Badge tone="info">巡检运行中</Badge> : null}
                        {p.source_mount ? (
                          <Badge
                            tone={
                              p.source_mount.status === "ro"
                                ? "success"
                                : p.source_writable_warning
                                  ? "danger"
                                  : "warning"
                            }
                          >
                            {p.source_mount.status === "ro"
                              ? "本地源只读 (:ro)"
                              : p.source_writable_warning
                                ? "本地源可写告警 (:rw)"
                                : `挂载态：${p.source_mount.status}`}
                          </Badge>
                        ) : null}
                      </div>
                      <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                        账号：{accountNameMap[p.account_id] ?? p.account_id} · Cron：
                        <span className="font-mono-code font-medium">{p.schedule_cron}</span> · 云端范围：
                        <span className="font-mono-code">
                          {p.root_path_display || "/"}（CID: {p.root_cid || "0"}）
                        </span>{" "}
                        · 策略：{snapshotModeLabel(p.snapshot_mode)}
                      </p>
                    </div>

                    <div className="flex flex-wrap items-center gap-2">
                      <Button
                        variant="secondary"
                        compact
                        loading={busyPatrolId === p.id}
                        loadingText="执行中…"
                        disabled={p.running}
                        onClick={() => void handleTriggerPatrol(p)}
                      >
                        <IconPlay size={16} />
                        <span>立即执行</span>
                      </Button>
                      <Button
                        variant="secondary"
                        compact
                        disabled={busyPatrolId === p.id}
                        onClick={() => void handleToggleEnabled(p)}
                      >
                        {p.enabled ? "停用" : "启用"}
                      </Button>
                      <Button variant="ghost" compact onClick={() => openEditForm(p)}>
                        <IconEdit size={16} />
                        <span>编辑</span>
                      </Button>
                      <Button variant="danger-secondary" compact onClick={() => setDeleteTarget(p)}>
                        <IconTrash size={16} />
                        <span>删除</span>
                      </Button>
                    </div>
                  </div>

                  {p.source_writable_warning ? (
                    <AlertBanner tone="warning" title="巡检关联本地源目录可写挂载告警">
                      {p.source_mount?.message ||
                        "检测到关联本地源目录处于可写 (:rw) 挂载态，建议在容器卷配置中追加 :ro。"}
                    </AlertBanner>
                  ) : null}

                  <div className="flex flex-wrap items-center gap-2 deck-small-text">
                    <span className="deck-text-muted">联动模块：</span>
                    <Badge tone={p.run_compare ? "info" : "neutral"}>
                      离线比对：{p.run_compare ? "开启" : "关闭"}
                    </Badge>
                    <Badge tone={p.run_naming_audit ? "info" : "neutral"}>
                      命名体检：{p.run_naming_audit ? "开启" : "关闭"}
                    </Badge>
                    <Badge tone={p.run_storage_insights ? "info" : "neutral"}>
                      查重空间：{p.run_storage_insights ? "开启" : "关闭"}
                    </Badge>
                    <Badge tone={p.notify_on_complete ? "success" : "neutral"}>
                      {p.notify_on_complete
                        ? p.notify_only_on_issues
                          ? "脱敏通知（仅存在异常时发送）"
                          : "脱敏通知（每次完成发送）"
                        : "不发送巡检通知"}
                    </Badge>
                  </div>

                  {p.local_root || p.last_run ? (
                    <div className="flex flex-wrap items-center justify-between gap-2 pt-2 border-t border-[var(--color-border)] deck-small-text">
                      <span className="deck-text-muted font-mono-code break-all">
                        {p.local_root ? `本地源：${p.local_root}` : "仅云端只读巡检（未配置本地源目录）"}
                      </span>
                      {p.last_run && lastStatus ? (
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="deck-text-muted">最近执行：</span>
                          <Badge tone={lastStatus.tone}>{lastStatus.label}</Badge>
                          <span className="font-mono-code deck-text-muted">
                            {formatDateTime(p.last_run.started_at)}
                          </span>
                        </div>
                      ) : (
                        <span className="deck-text-muted">尚未执行</span>
                      )}
                    </div>
                  ) : null}
                </article>
              );
            })}
          </div>
        )}
      </div>

      {/* 巡检执行历史表 */}
      <section className="flex flex-col gap-3" aria-labelledby="patrol-runs-heading">
        <div className="deck-toolbar">
          <div className="deck-filter-group">
            <h2 id="patrol-runs-heading" className="deck-section-title">
              巡检执行历史（脱敏汇总）
            </h2>
            <select
              className="deck-select deck-select-compact deck-select-auto"
              aria-label="按巡检计划筛选"
              value={runsScheduleFilter}
              onChange={(e) => {
                setRunsScheduleFilter(e.target.value);
                setRunsPage(1);
              }}
            >
              <option value="">全部巡检计划</option>
              {patrols.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
            </select>
            <select
              className="deck-select deck-select-compact deck-select-auto"
              aria-label="按巡检状态筛选"
              value={runsStatusFilter}
              onChange={(e) => {
                setRunsStatusFilter(e.target.value);
                setRunsPage(1);
              }}
            >
              <option value="">全部状态</option>
              <option value="running">运行中</option>
              <option value="completed">已完成</option>
              <option value="paused_risk">风控暂停</option>
              <option value="failed">执行失败</option>
              <option value="interrupted">重启中断</option>
              <option value="cancelled">已取消</option>
            </select>
            {runsScheduleFilter || runsStatusFilter ? (
              <Button
                variant="ghost"
                compact
                onClick={() => {
                  setRunsScheduleFilter("");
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
            title="加载巡检历史失败"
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
            <span className="deck-text-muted">正在加载巡检历史记录…</span>
          </div>
        ) : runs.length === 0 ? (
          <div className="deck-card deck-text-muted">
            暂无符合条件的巡检执行记录；创建计划并点击「立即执行」或等待 Cron 触发后将在此展示脱敏汇总指标。
          </div>
        ) : (
          <>
            <div className="deck-table-wrap">
              <table className="deck-table">
                <caption className="deck-table-caption-sr">定时盘库巡检执行历史脱敏汇总表</caption>
                <thead>
                  <tr>
                    <th scope="col">巡检计划 / 触发方式</th>
                    <th scope="col">状态</th>
                    <th scope="col" className="num">
                      总文件 / 总容量
                    </th>
                    <th scope="col" className="num">
                      重复组 / 可回收冗余
                    </th>
                    <th scope="col" className="num">
                      本地独有 / 冲突 / 命名异常
                    </th>
                    <th scope="col">开始 / 完成时间</th>
                  </tr>
                </thead>
                <tbody>
                  {runs.map((run) => {
                    const st = runStatusBadge(run.status);
                    return (
                      <tr key={run.id}>
                        <td>
                          <div className="font-medium">{run.schedule_name || run.schedule_id}</div>
                          <div className="deck-small-text deck-text-muted">{triggerTypeLabel(run.trigger_type)}</div>
                        </td>
                        <td>
                          <div className="flex flex-col items-start gap-1">
                            <Badge tone={st.tone}>{st.label}</Badge>
                            {run.error_message ? (
                              <span className="deck-small-text deck-text-danger break-words max-w-xs">
                                {run.error_message}
                              </span>
                            ) : null}
                          </div>
                        </td>
                        <td className="num font-mono-code">
                          {run.total_files} / {formatBytes(run.total_bytes)}
                        </td>
                        <td className="num font-mono-code">
                          {run.duplicate_groups} / {formatBytes(run.reclaimable_bytes)}
                        </td>
                        <td className="num font-mono-code">
                          <span>{run.local_only_count}</span> /{" "}
                          <span className={run.conflict_count > 0 ? "deck-text-danger font-semibold" : ""}>
                            {run.conflict_count}
                          </span>{" "}
                          /{" "}
                          <span className={run.naming_issue_count > 0 ? "deck-text-warning font-semibold" : ""}>
                            {run.naming_issue_count}
                          </span>
                        </td>
                        <td className="deck-small-text deck-text-muted font-mono-code whitespace-nowrap">
                          <div>{formatDateTime(run.started_at)}</div>
                          <div>{run.finished_at ? formatDateTime(run.finished_at) : "进行中"}</div>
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

      {/* 新建 / 编辑巡检计划抽屉 */}
      <Drawer
        open={drawerOpen}
        title={editingPatrol ? `编辑巡检计划 · ${editingPatrol.name}` : "新建定时盘库巡检计划"}
        description="按 Cron 定时编排云端元数据快照、离线比对、命名体检、空间查重与脱敏摘要通知。"
        onClose={requestCloseDrawer}
        footer={
          <>
            <Button variant="secondary" disabled={saving} onClick={requestCloseDrawer}>
              取消
            </Button>
            <Button
              type="submit"
              form="deck-patrol-form"
              variant="primary"
              loading={saving}
              loadingText="保存中…"
            >
              {editingPatrol ? "保存修改" : "创建计划"}
            </Button>
          </>
        }
      >
        <form
          id="deck-patrol-form"
          onSubmit={(e) => void handleSavePatrol(e)}
          noValidate
          className="flex flex-col gap-4"
        >
          {formSubmitErr ? (
            <div id="patrol-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title="保存巡检计划失败">
                {formSubmitErr}
              </AlertBanner>
            </div>
          ) : null}

          <Field id="patrol-name" label="计划名称" required error={formErrors.name}>
            <input
              id="patrol-name"
              type="text"
              className="deck-input"
              placeholder="例如：每周全盘空间与命名巡检"
              value={formName}
              onChange={(e) => {
                setFormName(e.target.value);
                setFormDirty(true);
                if (formErrors.name) setFormErrors((prev) => ({ ...prev, name: null }));
              }}
              aria-invalid={formErrors.name ? "true" : "false"}
              aria-describedby={fieldDescribedBy("patrol-name", false, Boolean(formErrors.name))}
              disabled={saving}
              required
            />
          </Field>

          <Field
            id="patrol-account"
            label="所属 115 账号"
            required={!editingPatrol}
            help={editingPatrol ? "巡检计划创建后不可变更所属账号。" : undefined}
            error={formErrors.account}
          >
            <select
              id="patrol-account"
              className="deck-select"
              value={formAccountId}
              onChange={(e) => {
                setFormAccountId(e.target.value);
                setFormSyncJobId("");
                setFormDirty(true);
                if (formErrors.account) setFormErrors((prev) => ({ ...prev, account: null }));
              }}
              aria-invalid={formErrors.account ? "true" : "false"}
              aria-describedby={fieldDescribedBy("patrol-account", Boolean(editingPatrol), Boolean(formErrors.account))}
              disabled={saving || Boolean(editingPatrol)}
              required={!editingPatrol}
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
            id="patrol-cron"
            label="Cron 调度表达式"
            required
            help="支持标准 5 字段（分 时 日 月 周）及 @daily / @weekly 预设；点击下方常用预设可一键填充。"
            error={formErrors.cron}
          >
            <input
              id="patrol-cron"
              type="text"
              className="deck-input font-mono-code"
              placeholder="0 3 * * *"
              value={formCron}
              onChange={(e) => {
                setFormCron(e.target.value);
                setFormDirty(true);
                if (formErrors.cron) setFormErrors((prev) => ({ ...prev, cron: null }));
              }}
              aria-invalid={formErrors.cron ? "true" : "false"}
              aria-describedby={fieldDescribedBy("patrol-cron", true, Boolean(formErrors.cron))}
              disabled={saving}
              required
            />
            <div className="flex flex-wrap gap-1.5 mt-1">
              {CRON_PRESETS.map((preset) => (
                <Button
                  key={preset.expr}
                  variant="ghost"
                  compact
                  disabled={saving}
                  onClick={() => {
                    setFormCron(preset.expr);
                    setFormDirty(true);
                    if (formErrors.cron) setFormErrors((prev) => ({ ...prev, cron: null }));
                  }}
                >
                  {preset.label}
                </Button>
              ))}
            </div>
          </Field>

          <Field id="patrol-root-display" label="云端巡检根目录" help="默认全盘根目录 /（CID: 0）。">
            <div className="flex flex-wrap items-center gap-2">
              <input
                id="patrol-root-display"
                type="text"
                readOnly
                className="deck-input font-mono-code flex-1 min-w-0"
                value={`${formRootDisplay || "/"}（CID: ${formRootCid || "0"}）`}
                aria-describedby="patrol-root-display-help"
              />
              <Button
                variant="secondary"
                disabled={saving || !formAccountId}
                onClick={() => setDirPickerOpen(true)}
              >
                <IconFolder size={16} />
                <span>选择云端目录</span>
              </Button>
            </div>
          </Field>

          <Field id="patrol-snapshot-mode" label="云端快照策略">
            <select
              id="patrol-snapshot-mode"
              className="deck-select"
              value={formSnapshotMode}
              onChange={(e) => {
                setFormSnapshotMode(e.target.value as SnapshotMode);
                setFormDirty(true);
              }}
              disabled={saving}
            >
              <option value="auto">自动推荐（默认，低风控分页递归）</option>
              <option value="paged_bfs">低风控分页递归（paged_bfs）</option>
              <option value="export_dir">尝试目录树导出（自动回退）</option>
            </select>
          </Field>

          <Field
            id="patrol-sync-job"
            label="可选关联同步任务"
            help="关联后巡检将自动继承该同步任务的本地 :ro 路径与排除规则以执行离线比对与本地命名体检。"
          >
            <select
              id="patrol-sync-job"
              className="deck-select"
              value={formSyncJobId}
              onChange={(e) => {
                const jid = e.target.value;
                setFormSyncJobId(jid);
                setFormDirty(true);
                const job = syncJobs.find((j) => j.id === jid);
                if (job) {
                  setFormLocalRoot(job.local_root);
                  setFormRootCid(job.remote_cid || "0");
                  setFormRootDisplay(job.remote_path_display || "/");
                  setFormExcludeRules((job.exclude_rules ?? []).join("\n"));
                  setMountProbe(job.source_mount);
                  setMountProbeErr(null);
                }
              }}
              disabled={saving}
            >
              <option value="">不关联同步任务</option>
              {accountSyncJobs.map((job) => (
                <option key={job.id} value={job.id}>
                  {job.name}（{job.local_root}）
                </option>
              ))}
            </select>
          </Field>

          <Field
            id="patrol-local-root"
            label="可选本地 :ro 源路径"
            help="留空则仅执行云端快照、云端命名体检与空间查重；配置后可同步执行本地 vs 云端离线比对。"
          >
            <div className="flex flex-wrap items-center gap-2">
              <input
                id="patrol-local-root"
                type="text"
                className="deck-input font-mono-code flex-1 min-w-0"
                placeholder="/sources/photos（留空表示仅云端巡检）"
                value={formLocalRoot}
                onChange={(e) => {
                  setFormLocalRoot(e.target.value);
                  setFormDirty(true);
                }}
                onBlur={() => void probeLocalMount(formLocalRoot)}
                disabled={saving}
              />
              <Button
                variant="secondary"
                loading={probingMount}
                loadingText="探测中…"
                disabled={saving || !formLocalRoot.trim()}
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
            >
              {mountProbe.message || `挂载状态：${mountProbe.status}`}
            </AlertBanner>
          ) : null}

          <fieldset className="border border-[var(--color-border)] rounded-lg p-3 m-0">
            <legend className="px-1 font-medium">联动盘库治理模块</legend>
            <div className="flex flex-col gap-1 mt-1">
              <label className="deck-check-label">
                <input
                  type="checkbox"
                  className="deck-checkbox"
                  checked={formRunCompare}
                  onChange={(e) => {
                    setFormRunCompare(e.target.checked);
                    setFormDirty(true);
                  }}
                  disabled={saving}
                />
                <span>执行本地 vs 云端离线比对（配置本地源路径或关联同步任务时生效）</span>
              </label>
              <label className="deck-check-label">
                <input
                  type="checkbox"
                  className="deck-checkbox"
                  checked={formRunNaming}
                  onChange={(e) => {
                    setFormRunNaming(e.target.checked);
                    setFormDirty(true);
                  }}
                  disabled={saving}
                />
                <span>执行 115 命名兼容性深度体检</span>
              </label>
              <label className="deck-check-label">
                <input
                  type="checkbox"
                  className="deck-checkbox"
                  checked={formRunStorage}
                  onChange={(e) => {
                    setFormRunStorage(e.target.checked);
                    setFormDirty(true);
                  }}
                  disabled={saving}
                />
                <span>执行云端 SHA-1 查重与空间冗余统计</span>
              </label>
            </div>
          </fieldset>

          <fieldset className="border border-[var(--color-border)] rounded-lg p-3 m-0">
            <legend className="px-1 font-medium">脱敏告警通知与启停</legend>
            <div className="flex flex-col gap-1 mt-1">
              <label className="deck-check-label">
                <input
                  type="checkbox"
                  className="deck-checkbox"
                  checked={formNotifyComplete}
                  onChange={(e) => {
                    setFormNotifyComplete(e.target.checked);
                    setFormDirty(true);
                  }}
                  disabled={saving}
                />
                <span>巡检完成/失败时发送脱敏摘要通知（订阅 insights_patrol 事件）</span>
              </label>
              <label className={`deck-check-label ${!formNotifyComplete ? "deck-check-label-disabled" : ""}`}>
                <input
                  type="checkbox"
                  className="deck-checkbox"
                  checked={formNotifyOnlyIssues}
                  onChange={(e) => {
                    setFormNotifyOnlyIssues(e.target.checked);
                    setFormDirty(true);
                  }}
                  disabled={saving || !formNotifyComplete}
                />
                <span>仅在存在异常（冲突、重复冗余、命名异常或巡检失败）时发送通知</span>
              </label>
              <label className="deck-check-label">
                <input
                  type="checkbox"
                  className="deck-checkbox"
                  checked={formEnabled}
                  onChange={(e) => {
                    setFormEnabled(e.target.checked);
                    setFormDirty(true);
                  }}
                  disabled={saving}
                />
                <span>立即启用此 Cron 定时巡检计划</span>
              </label>
            </div>
          </fieldset>

          <Field id="patrol-excludes" label="自定义排除规则（可选，每行一条）">
            <textarea
              id="patrol-excludes"
              className="deck-textarea font-mono-code"
              placeholder={"*.tmp\n.DS_Store"}
              value={formExcludeRules}
              onChange={(e) => {
                setFormExcludeRules(e.target.value);
                setFormDirty(true);
              }}
              disabled={saving}
            />
          </Field>
        </form>
      </Drawer>

      <ConfirmDialog
        open={discardConfirmOpen}
        title="放弃未保存的巡检计划修改？"
        description="当前表单包含尚未保存的改动，关闭抽屉后这些改动将会丢失。"
        confirmLabel="放弃并关闭"
        cancelLabel="继续编辑"
        danger
        onCancel={() => setDiscardConfirmOpen(false)}
        onConfirm={() => {
          setDiscardConfirmOpen(false);
          closeDrawerImmediately();
        }}
      />

      <ConfirmDialog
        open={Boolean(deleteTarget)}
        title={`删除定时巡检计划「${deleteTarget?.name ?? ""}」`}
        description="删除后将注销该计划的 Cron 排程并移除计划配置（已生成的云端缓存不受影响），操作不可恢复。"
        confirmLabel="删除巡检计划"
        danger
        loading={deleting}
        onCancel={() => setDeleteTarget(null)}
        onConfirm={() => void handleDeletePatrol()}
      />

      <RemoteDirPickerModal
        open={dirPickerOpen}
        accountId={formAccountId}
        initialCid={formRootCid}
        initialPathDisplay={formRootDisplay}
        onClose={() => setDirPickerOpen(false)}
        onSelect={(cid, display) => {
          setFormRootCid(cid);
          setFormRootDisplay(display);
          setFormDirty(true);
        }}
      />
    </section>
  );
}
