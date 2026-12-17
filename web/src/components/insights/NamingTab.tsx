import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import {
  api,
  type AccountView,
  type MountCheckResult,
  type NamingAuditItem,
  type NamingAuditRun,
  type NamingFixScript,
  type NamingSourceType,
  type SyncJobView,
  type TreeSnapshot,
} from "../../api";
import { useLiveStream } from "../../sse";
import {
  formatDateTime,
  NAMING_RULES,
  namingRuleLabel,
  namingSeverityBadge,
  namingSourceTypeLabel,
  runStatusBadge,
  triggerBlobDownload,
} from "../../utils/format";
import {
  IconCopy,
  IconDownload,
  IconFileText,
  IconFolder,
  IconPlus,
  IconSearch,
  IconShield,
  IconTerminal,
} from "../Icons";
import { Drawer, Modal } from "../Overlay";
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

export function NamingTab({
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

  const [runs, setRuns] = useState<NamingAuditRun[]>([]);
  const [runsLoading, setRunsLoading] = useState(true);
  const [runsError, setRunsError] = useState<string | null>(null);
  const [sourceTypeFilter, setSourceTypeFilter] = useState<"" | NamingSourceType>("");
  const [selectedRunId, setSelectedRunId] = useState("");

  // 问题明细筛选与分页（页码与当前账号绑定，切换顶部账号立即归零避免新账号请求越界空页）
  const [items, setItems] = useState<NamingAuditItem[]>([]);
  const [itemsTotal, setItemsTotal] = useState(0);
  const [itemsPageState, setItemsPageState] = useState<{ accountId: string; page: number }>({
    accountId: selectedAccountId,
    page: 1,
  });
  const [itemsPageSize, setItemsPageSize] = useState(20);
  const [severityFilter, setSeverityFilter] = useState<"" | "error" | "warning">("");
  const [ruleCodeFilter, setRuleCodeFilter] = useState("");
  const [fixableFilter, setFixableFilter] = useState<"" | "true" | "false">("");
  const [searchInput, setSearchInput] = useState("");
  const [searchApplied, setSearchApplied] = useState("");
  const [itemsLoading, setItemsLoading] = useState(false);
  const [itemsError, setItemsError] = useState<string | null>(null);

  const itemsPage = itemsPageState.accountId === selectedAccountId ? itemsPageState.page : 1;
  const setItemsPage = useCallback(
    (page: number) => setItemsPageState({ accountId: selectedAccountId, page }),
    [selectedAccountId]
  );

  // 修复脚本预览弹窗（严格仅限 local 体检）
  const [scriptModalOpen, setScriptModalOpen] = useState(false);
  const [scriptLoading, setScriptLoading] = useState(false);
  const [scriptError, setScriptError] = useState<string | null>(null);
  const [fixScript, setFixScript] = useState<NamingFixScript | null>(null);
  const [downloadingScript, setDownloadingScript] = useState(false);

  // 发起深度体检抽屉状态
  const [completedSnapshots, setCompletedSnapshots] = useState<TreeSnapshot[]>([]);
  const [formSourceType, setFormSourceType] = useState<NamingSourceType>("local");
  const [formAccountId, setFormAccountId] = useState(selectedAccountId);
  const [formSyncJobId, setFormSyncJobId] = useState("");
  const [formLocalRoot, setFormLocalRoot] = useState("");
  const [formRemoteCid, setFormRemoteCid] = useState("0");
  const [formRemoteDisplay, setFormRemoteDisplay] = useState("/");
  const [formSnapshotId, setFormSnapshotId] = useState("");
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

  const visibleRuns = useMemo(
    () => (selectedAccountId ? runs.filter((r) => !r.account_id || r.account_id === selectedAccountId) : runs),
    [runs, selectedAccountId]
  );

  const selectedRun = useMemo(
    () => visibleRuns.find((r) => r.id === selectedRunId) ?? visibleRuns[0] ?? null,
    [visibleRuns, selectedRunId]
  );

  const isLocalRun = selectedRun?.source_type === "local";
  const effectiveFixableFilter = isLocalRun ? fixableFilter : "";
  const hasActiveFilters = Boolean(
    severityFilter || ruleCodeFilter || effectiveFixableFilter || searchApplied
  );

  const loadRuns = useCallback(
    async (silent = false) => {
      if (!silent) setRunsLoading(true);
      setRunsError(null);
      try {
        // 本地独立体检可能未绑定 account_id，因此不过滤 account_id 而在列表同时保留所选账号及独立本地体检
        const res = await api.listNamingAudits({
          source_type: sourceTypeFilter || undefined,
          limit: 50,
          offset: 0,
        });
        const all = res.items ?? [];
        const filtered = selectedAccountId
          ? all.filter((r) => !r.account_id || r.account_id === selectedAccountId)
          : all;
        setRuns(filtered);
        setSelectedRunId((prev) => {
          if (prev && filtered.some((r) => r.id === prev)) return prev;
          return filtered[0]?.id ?? "";
        });
      } catch (err) {
        setRunsError(err instanceof Error ? err.message : "加载命名深度体检历史失败");
      } finally {
        setRunsLoading(false);
      }
    },
    [selectedAccountId, sourceTypeFilter]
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
      const fixableParam =
        selectedRun.source_type === "local" && effectiveFixableFilter !== ""
          ? effectiveFixableFilter === "true"
          : undefined;
      const res = await api.listNamingAuditItems(selectedRun.id, {
        severity: severityFilter || undefined,
        rule_code: ruleCodeFilter || undefined,
        fixable: fixableParam,
        search: searchApplied || undefined,
        page: itemsPage,
        page_size: itemsPageSize,
      });
      if (itemsReqSeqRef.current !== seq) return;
      setItems(res.items ?? []);
      setItemsTotal(res.total ?? 0);
    } catch (err) {
      if (itemsReqSeqRef.current !== seq) return;
      setItemsError(err instanceof Error ? err.message : "加载命名异常明细失败");
    } finally {
      if (itemsReqSeqRef.current === seq) {
        setItemsLoading(false);
      }
    }
  }, [selectedRun, severityFilter, ruleCodeFilter, effectiveFixableFilter, searchApplied, itemsPage, itemsPageSize]);

  // 当选中的批次变为非本地（云端快照）时自动清空隐藏的 fixable 筛选，防止静默筛空云端异常
  useEffect(() => {
    if (selectedRun && selectedRun.source_type !== "local" && fixableFilter !== "") {
      setFixableFilter("");
    }
  }, [selectedRun, fixableFilter]);

  // 切换顶部 115 账号时重置分页页码与隐藏筛选，防止新账号直接请求越界空页
  useEffect(() => {
    if (prevAccountRef.current !== selectedAccountId) {
      prevAccountRef.current = selectedAccountId;
      setItemsPageState({ accountId: selectedAccountId, page: 1 });
      setFixableFilter("");
      setSelectedRunId("");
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

  // 仅在抽屉由关闭变为打开（false -> true）瞬间初始化表单，避免后台 SSE 刷新 accounts 清空用户草稿
  useEffect(() => {
    const justOpened = createDrawerOpen && !wasCreateDrawerOpenRef.current;
    wasCreateDrawerOpenRef.current = createDrawerOpen;
    if (!justOpened) return;
    const { selectedAccountId: accId, accounts: accList } = drawerDefaultsRef.current;
    setFormSourceType("local");
    setFormAccountId(accId || accList[0]?.id || "");
    setFormSyncJobId("");
    setFormLocalRoot("");
    setFormRemoteCid("0");
    setFormRemoteDisplay("/");
    setFormSnapshotId("");
    setFormExcludeRules("");
    setMountProbe(null);
    setMountProbeErr(null);
    setFormErrors({});
    setFormSubmitErr(null);
  }, [createDrawerOpen]);

  useEffect(() => {
    if (!createDrawerOpen || formSourceType !== "remote_snapshot" || !formAccountId) {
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
  }, [createDrawerOpen, formSourceType, formAccountId]);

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

  const handleStartAudit = async (e: FormEvent) => {
    e.preventDefault();
    setFormSubmitErr(null);
    const errs: Record<string, string | null> = {};

    if (formSourceType === "local") {
      if (!formSyncJobId && !formLocalRoot.trim()) {
        errs.localRoot = "请输入需要深度体检的本地源目录路径，或快捷关联同步任务。";
      }
    } else {
      if (!formAccountId) {
        errs.account = "请选择目标 115 账号以读取其云端快照缓存。";
      }
    }

    setFormErrors(errs);
    if (errs.localRoot) {
      focusInvalidField("naming-local-root");
      return;
    }
    if (errs.account) {
      focusInvalidField("naming-account");
      return;
    }

    const excludes = formExcludeRules
      .split(/\r?\n/)
      .map((l) => l.trim())
      .filter(Boolean);

    setSubmitting(true);
    try {
      const payload =
        formSourceType === "local"
          ? {
              source_type: "local" as const,
              account_id: formAccountId || undefined,
              sync_job_id: formSyncJobId || undefined,
              local_root: formLocalRoot.trim() || undefined,
              ...(excludes.length > 0 ? { exclude_rules: excludes } : {}),
            }
          : {
              source_type: "remote_snapshot" as const,
              account_id: formAccountId,
              snapshot_id: formSnapshotId || undefined,
              remote_cid: formRemoteCid.trim() || "0",
              remote_path_display: formRemoteDisplay.trim() || "/",
              ...(excludes.length > 0 ? { exclude_rules: excludes } : {}),
            };
      const res = await api.startNamingAudit(payload);
      pushToast("已发起 115 命名兼容性深度体检。", "success");
      setSelectedRunId(res.run.id);
      setItemsPage(1);
      onCloseCreateDrawer();
      await loadRuns(true);
      onDataChanged();
    } catch (err) {
      setFormSubmitErr(err instanceof Error ? err.message : "启动命名深度体检失败");
      window.requestAnimationFrame(() => focusInvalidField("naming-form-error"));
    } finally {
      setSubmitting(false);
    }
  };

  const openFixScriptPreview = async () => {
    if (!selectedRun || selectedRun.source_type !== "local") return;
    setScriptModalOpen(true);
    setScriptLoading(true);
    setScriptError(null);
    setFixScript(null);
    try {
      const res = await api.previewNamingFixScript(selectedRun.id);
      setFixScript(res);
    } catch (err) {
      setScriptError(err instanceof Error ? err.message : "生成安全修复脚本预览失败");
    } finally {
      setScriptLoading(false);
    }
  };

  const handleCopyScript = async () => {
    if (!fixScript?.script) return;
    try {
      await navigator.clipboard.writeText(fixScript.script);
      pushToast("修复脚本内容已复制到剪贴板（默认 --dry-run 预演模式）。", "success");
    } catch {
      pushToast("剪贴板不可用，请手动选中代码预览区复制或点击下载 .sh 脚本。", "warning");
    }
  };

  const handleDownloadScript = async () => {
    if (!selectedRun || selectedRun.source_type !== "local") return;
    setDownloadingScript(true);
    try {
      const { blob, filename } = await api.downloadNamingFixScript(selectedRun.id);
      triggerBlobDownload(blob, filename);
      pushToast(`安全修复脚本已下载：${filename}，请先在宿主机核对并以默认 --dry-run 预演。`, "success");
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "下载修复脚本失败", "danger");
    } finally {
      setDownloadingScript(false);
    }
  };

  return (
    <section
      id="insights-panel-naming"
      role="tabpanel"
      aria-labelledby="insights-tab-naming"
      className="flex flex-col gap-4"
    >
      {runsError ? (
        <AlertBanner
          tone="danger"
          title="加载命名深度体检历史失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadRuns(false)}>
              重试
            </Button>
          }
        >
          {runsError}
        </AlertBanner>
      ) : null}

      {/* 来源筛选与批次选择 */}
      <div className="deck-toolbar">
        <div className="deck-filter-group">
          <select
            className="deck-select deck-select-compact deck-select-auto"
            aria-label="按体检来源筛选"
            value={sourceTypeFilter}
            onChange={(e) => {
              const nextSrc = e.target.value as "" | NamingSourceType;
              setSourceTypeFilter(nextSrc);
              if (nextSrc === "remote_snapshot") {
                setFixableFilter("");
              }
              setItemsPage(1);
            }}
          >
            <option value="">全部来源</option>
            <option value="local">本地 :ro 源目录体检</option>
            <option value="remote_snapshot">云端快照体检</option>
          </select>

          {visibleRuns.length > 0 && selectedRun ? (
            <select
              className="deck-select deck-select-compact deck-select-auto min-w-[260px]"
              aria-label="选择命名体检批次"
              value={selectedRun.id}
              onChange={(e) => {
                const nextId = e.target.value;
                setSelectedRunId(nextId);
                const nextRun = visibleRuns.find((r) => r.id === nextId);
                if (nextRun && nextRun.source_type !== "local") {
                  setFixableFilter("");
                }
                setItemsPage(1);
              }}
            >
              {visibleRuns.map((run) => (
                <option key={run.id} value={run.id}>
                  {formatDateTime(run.started_at)} · {namingSourceTypeLabel(run.source_type)} · 发现{" "}
                  {run.issue_count} 项
                </option>
              ))}
            </select>
          ) : null}
        </div>
      </div>

      {runsLoading && visibleRuns.length === 0 ? (
        <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
          <span className="deck-spinner" aria-hidden="true" />
          <span className="deck-text-muted">正在加载命名体检历史…</span>
        </div>
      ) : visibleRuns.length === 0 ? (
        <EmptyState
          icon={<IconFileText size={32} />}
          title="尚未执行 115 命名兼容性深度体检"
          description="全面扫描首尾空格、单段超长（>255B）、8.3 短名、非法控制字符、跨平台保留名与同目录大小写碰撞。源盘全程零写入，本地体检可导出默认 --dry-run 的安全 POSIX 修复脚本。"
          action={
            <Button variant="primary" onClick={onOpenCreateDrawer}>
              <IconPlus size={16} />
              <span>发起命名深度体检</span>
            </Button>
          }
        />
      ) : selectedRun ? (
        <>
          {/* 批次头部与安全边界说明 */}
          <div className="deck-card flex flex-col gap-3">
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div className="min-w-0 flex-1">
                <div className="flex flex-wrap items-center gap-2">
                  <h2 className="deck-card-title">
                    {isLocalRun ? "本地 :ro 源目录深度体检" : "云端快照命名体检（纯只读审计）"}
                  </h2>
                  <Badge tone={runStatusBadge(selectedRun.status).tone}>
                    {runStatusBadge(selectedRun.status).label}
                  </Badge>
                  {isLocalRun ? (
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
                        ? "只读挂载 (:ro)"
                        : selectedRun.source_writable_warning
                          ? "可写挂载告警 (:rw)"
                          : `挂载态：${selectedRun.source_mount_status || "unknown"}`}
                    </Badge>
                  ) : (
                    <Badge tone="info">云端只读审计 · 零流量</Badge>
                  )}
                </div>
                <p className="mt-1 mb-0 deck-small-text deck-text-muted font-mono-code break-all">
                  体检范围：
                  {isLocalRun
                    ? selectedRun.local_root || "—"
                    : `${selectedRun.remote_path_display || "/"}（CID: ${selectedRun.remote_cid || "0"}）`}{" "}
                  · 开始时间：{formatDateTime(selectedRun.started_at)}
                </p>
              </div>

              {/* 严格仅对本地体检展示修复脚本入口；云端体检绝不渲染脚本或修改按钮 */}
              {isLocalRun ? (
                <div className="flex flex-col items-end gap-1">
                  <Button
                    variant="secondary"
                    compact
                    disabled={selectedRun.status !== "completed" || selectedRun.fixable_count === 0}
                    onClick={() => void openFixScriptPreview()}
                  >
                    <IconTerminal size={16} />
                    <span>预览并导出修复脚本 (.sh)</span>
                  </Button>
                  {selectedRun.status === "completed" && selectedRun.fixable_count === 0 ? (
                    <span className="deck-small-text deck-text-muted">当前无可自动生成脚本的重命名项</span>
                  ) : null}
                </div>
              ) : null}
            </div>

            {isLocalRun ? (
              <AlertBanner tone={selectedRun.source_writable_warning ? "warning" : "info"}>
                <strong>源盘零写入承诺：</strong>
                115Deck 仅只读扫描本地目录并生成修复建议，绝不直接改名或写入源盘；安全修复脚本默认{" "}
                <span className="font-mono-code">--dry-run</span> 预演且含目标防覆盖检查，须由用户在宿主机人工核对后执行。
              </AlertBanner>
            ) : (
              <AlertBanner tone="info">
                <strong>云端只读审计红线：</strong>
                云端快照命名体检仅读取本地 <span className="font-mono-code">remote_tree_cache</span> 离线排查风险项，不提供任何重命名、移动或删除云端文件的脚本或按钮。
              </AlertBanner>
            )}

            {selectedRun.error_message ? (
              <AlertBanner tone="danger" title="体检执行异常">
                {selectedRun.error_message}
              </AlertBanner>
            ) : null}

            {/* 汇总指标卡 */}
            <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-5">
              <div className="deck-subpanel flex flex-col gap-1">
                <span className="deck-small-text deck-text-muted">已扫节点（目录+文件）</span>
                <span className="text-xl font-semibold font-mono-code tabular-nums">
                  {selectedRun.scanned_entries}
                </span>
              </div>
              <div className="deck-subpanel flex flex-col gap-1">
                <span className="deck-small-text deck-text-muted">发现异常总数</span>
                <span
                  className={`text-xl font-semibold font-mono-code tabular-nums ${
                    selectedRun.issue_count > 0 ? "deck-text-warning" : ""
                  }`}
                >
                  {selectedRun.issue_count}
                </span>
              </div>
              <div className="deck-subpanel flex flex-col gap-1">
                <span className="deck-small-text deck-text-muted">错误（高风险阻断）</span>
                <span
                  className={`text-xl font-semibold font-mono-code tabular-nums ${
                    selectedRun.error_count > 0 ? "deck-text-danger" : ""
                  }`}
                >
                  {selectedRun.error_count}
                </span>
              </div>
              <div className="deck-subpanel flex flex-col gap-1">
                <span className="deck-small-text deck-text-muted">警告（跨平台兼容）</span>
                <span
                  className={`text-xl font-semibold font-mono-code tabular-nums ${
                    selectedRun.warning_count > 0 ? "deck-text-warning" : ""
                  }`}
                >
                  {selectedRun.warning_count}
                </span>
              </div>
              <div className="deck-subpanel flex flex-col gap-1">
                <span className="deck-small-text deck-text-muted">
                  {isLocalRun ? "可生成修复建议数" : "云端自动修复（禁用）"}
                </span>
                <span className="text-xl font-semibold font-mono-code tabular-nums">
                  {isLocalRun ? selectedRun.fixable_count : "—"}
                </span>
              </div>
            </div>
          </div>

          {/* 明细筛选栏 */}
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
                aria-label="按严重度筛选"
                value={severityFilter}
                onChange={(e) => {
                  setSeverityFilter(e.target.value as "" | "error" | "warning");
                  setItemsPage(1);
                }}
              >
                <option value="">全部严重度</option>
                <option value="error">仅错误（阻断风险）</option>
                <option value="warning">仅警告（兼容提醒）</option>
              </select>

              <select
                className="deck-select deck-select-compact deck-select-auto"
                aria-label="按命名规则筛选"
                value={ruleCodeFilter}
                onChange={(e) => {
                  setRuleCodeFilter(e.target.value);
                  setItemsPage(1);
                }}
              >
                <option value="">全部命名规则</option>
                {NAMING_RULES.map((rule) => (
                  <option key={rule.code} value={rule.code}>
                    {rule.group} · {rule.label}
                  </option>
                ))}
              </select>

              {isLocalRun ? (
                <select
                  className="deck-select deck-select-compact deck-select-auto"
                  aria-label="按是否可生成修复建议筛选"
                  value={fixableFilter}
                  onChange={(e) => {
                    setFixableFilter(e.target.value as "" | "true" | "false");
                    setItemsPage(1);
                  }}
                >
                  <option value="">全部修复态</option>
                  <option value="true">可生成安全修复建议</option>
                  <option value="false">需人工核对</option>
                </select>
              ) : null}

              <input
                type="search"
                className="deck-input deck-input-compact deck-search-input"
                placeholder="搜索路径或文件名…"
                aria-label="搜索命名异常路径"
                value={searchInput}
                onChange={(e) => setSearchInput(e.target.value)}
              />

              <Button type="submit" variant="secondary" compact>
                <IconSearch size={16} />
                <span>查询</span>
              </Button>

              {hasActiveFilters ? (
                <Button
                  variant="ghost"
                  compact
                  onClick={() => {
                    setSeverityFilter("");
                    setRuleCodeFilter("");
                    setFixableFilter("");
                    setSearchInput("");
                    setSearchApplied("");
                    setItemsPage(1);
                  }}
                >
                  重置筛选
                </Button>
              ) : null}
            </form>
          </div>

          {itemsError ? (
            <AlertBanner
              tone="danger"
              title="加载命名异常明细失败"
              actions={
                <Button variant="secondary" compact onClick={() => void loadItems()}>
                  重试
                </Button>
              }
            >
              {itemsError}
            </AlertBanner>
          ) : null}

          {/* 异常明细表 */}
          {itemsLoading && items.length === 0 ? (
            <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在加载命名异常明细…</span>
            </div>
          ) : items.length === 0 ? (
            <EmptyState
              icon={<IconShield size={32} />}
              title={
                hasActiveFilters
                  ? "当前筛选条件下无匹配命名异常"
                  : selectedRun.issue_count === 0
                    ? "未检出命名兼容性异常"
                    : "正在体检或暂无明细"
              }
              description={
                hasActiveFilters
                  ? "可清除筛选条件查看全部命名异常项。"
                  : "所有已扫描的目录和文件名均符合 115 与跨平台命名兼容规范。"
              }
              action={
                hasActiveFilters ? (
                  <Button
                    variant="secondary"
                    onClick={() => {
                      setSeverityFilter("");
                      setRuleCodeFilter("");
                      setFixableFilter("");
                      setSearchInput("");
                      setSearchApplied("");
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
              <div className="deck-table-wrap">
                <table className="deck-table">
                  <caption className="deck-table-caption-sr">115 命名兼容性深度体检问题明细表</caption>
                  <thead>
                    <tr>
                      <th scope="col">严重度</th>
                      <th scope="col">原相对路径</th>
                      <th scope="col">命中规则</th>
                      <th scope="col">违规原因与修复建议</th>
                      <th scope="col">拟修复路径</th>
                    </tr>
                  </thead>
                  <tbody>
                    {items.map((item) => {
                      const sev = namingSeverityBadge(item.severity);
                      return (
                        <tr key={item.id}>
                          <td>
                            <div className="flex flex-col items-start gap-1">
                              <Badge tone={sev.tone}>{sev.label}</Badge>
                              <Badge tone="neutral">{item.is_dir ? "目录" : "文件"}</Badge>
                            </div>
                          </td>
                          <td>
                            <div className="deck-path-code">{item.rel_path}</div>
                          </td>
                          <td>
                            <div className="flex flex-wrap gap-1">
                              {(item.rule_codes ?? []).map((code) => (
                                <Badge key={code} tone={item.severity === "error" ? "danger" : "warning"}>
                                  {namingRuleLabel(code)}
                                </Badge>
                              ))}
                            </div>
                          </td>
                          <td className="max-w-md">
                            <ul
                              className={
                                (item.reasons ?? []).length > 1
                                  ? "m-0 pl-4 list-disc flex flex-col gap-0.5 deck-small-text"
                                  : "m-0 p-0 list-none flex flex-col gap-0.5 deck-small-text"
                              }
                            >
                              {(item.reasons ?? []).map((reason, idx) => (
                                <li key={idx}>{reason}</li>
                              ))}
                            </ul>
                            {item.suggestion ? (
                              <div className="deck-small-text deck-text-muted mt-1">建议：{item.suggestion}</div>
                            ) : null}
                          </td>
                          <td>
                            {item.fixable && item.proposed_rel_path ? (
                              <div className="flex flex-col gap-1">
                                <span className="deck-path-code deck-text-success">{item.proposed_rel_path}</span>
                                <Badge tone="success">可入脚本</Badge>
                              </div>
                            ) : (
                              <span className="deck-text-muted">—</span>
                            )}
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

      {/* 发起深度体检抽屉 */}
      <Drawer
        open={createDrawerOpen}
        title="发起 115 命名兼容性深度体检"
        description="支持对本地 :ro 源目录或云端快照缓存执行 5 大类命名兼容深度检测，源盘零写入、云端零修改。"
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
              form="deck-naming-start-form"
              variant="primary"
              loading={submitting}
              loadingText="启动中…"
            >
              开始深度体检
            </Button>
          </>
        }
      >
        <form
          id="deck-naming-start-form"
          onSubmit={(e) => void handleStartAudit(e)}
          noValidate
          className="flex flex-col gap-4"
        >
          {formSubmitErr ? (
            <div id="naming-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title="无法发起命名体检">
                {formSubmitErr}
              </AlertBanner>
            </div>
          ) : null}

          <fieldset className="border border-[var(--color-border)] rounded-lg p-3 m-0">
            <legend className="px-1 font-medium">体检来源</legend>
            <div className="flex flex-col gap-2 mt-1">
              <label className="deck-check-label">
                <input
                  type="radio"
                  name="naming-source-type"
                  className="deck-radio"
                  checked={formSourceType === "local"}
                  onChange={() => {
                    setFormSourceType("local");
                    setFormErrors({});
                  }}
                  disabled={submitting}
                />
                <span>本地 :ro 源目录深度体检（可导出安全修复脚本，源盘零写入）</span>
              </label>
              <label className="deck-check-label">
                <input
                  type="radio"
                  name="naming-source-type"
                  className="deck-radio"
                  checked={formSourceType === "remote_snapshot"}
                  onChange={() => {
                    setFormSourceType("remote_snapshot");
                    setFormErrors({});
                  }}
                  disabled={submitting}
                />
                <span>云端快照命名体检（纯离线分析缓存，云端只读审计）</span>
              </label>
            </div>
          </fieldset>

          {formSourceType === "local" ? (
            <>
              <AlertBanner tone="info" title="源盘零写入声明">
                本地深度体检仅通过只读系统调用扫描目录与文件名，不会创建、修改或重命名任何源盘文件。
              </AlertBanner>

              <Field
                id="naming-sync-job"
                label="快捷引用已有同步任务源目录（可选）"
                help="选中后自动填入该任务的本地源路径与排除规则。"
              >
                <select
                  id="naming-sync-job"
                  className="deck-select"
                  value={formSyncJobId}
                  onChange={(e) => {
                    const jid = e.target.value;
                    setFormSyncJobId(jid);
                    const job = syncJobs.find((j) => j.id === jid);
                    if (job) {
                      setFormAccountId(job.account_id);
                      setFormLocalRoot(job.local_root);
                      setFormExcludeRules((job.exclude_rules ?? []).join("\n"));
                      setMountProbe(job.source_mount);
                      setMountProbeErr(null);
                      setFormErrors((prev) => ({ ...prev, localRoot: null }));
                    }
                  }}
                  disabled={submitting}
                >
                  <option value="">不关联，手动输入本地源目录</option>
                  {syncJobs.map((job) => (
                    <option key={job.id} value={job.id}>
                      {job.name}（{job.local_root}）
                    </option>
                  ))}
                </select>
              </Field>

              <Field
                id="naming-local-root"
                label="本地源目录路径"
                required={!formSyncJobId}
                help="例如 /sources/photos；支持通过下方按钮即时探测 :ro 只读挂载状态。"
                error={formErrors.localRoot}
              >
                <div className="flex flex-wrap items-center gap-2">
                  <input
                    id="naming-local-root"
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
                    aria-describedby={fieldDescribedBy("naming-local-root", true, Boolean(formErrors.localRoot))}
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
                          ? "只读挂载检测通过 (:ro)"
                          : mountProbe.source_writable_warning
                            ? "可写挂载告警 (:rw)"
                            : `挂载状态：${mountProbe.status}`
                  }
                >
                  {mountProbe.message || "已通过只读 /proc/self/mountinfo 完成探测。"}
                </AlertBanner>
              ) : null}
            </>
          ) : (
            <>
              <AlertBanner tone="info" title="云端离线只读体检说明">
                基于本地 SQLite <span className="font-mono-code">remote_tree_cache</span> 缓存分析云端目录树命名兼容性，零网络请求，且严格禁止生成或执行云端修改脚本。
              </AlertBanner>

              <Field id="naming-account" label="目标 115 账号" required error={formErrors.account}>
                <select
                  id="naming-account"
                  className="deck-select"
                  value={formAccountId}
                  onChange={(e) => {
                    setFormAccountId(e.target.value);
                    setFormSnapshotId("");
                    if (formErrors.account) setFormErrors((prev) => ({ ...prev, account: null }));
                  }}
                  aria-invalid={formErrors.account ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("naming-account", false, Boolean(formErrors.account))}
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

              <Field id="naming-remote-display" label="云端体检范围目录">
                <div className="flex flex-wrap items-center gap-2">
                  <input
                    id="naming-remote-display"
                    type="text"
                    readOnly
                    className="deck-input font-mono-code flex-1 min-w-0"
                    value={`${formRemoteDisplay || "/"}（CID: ${formRemoteCid || "0"}）`}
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

              <Field id="naming-snapshot-id" label="基准快照（可选）">
                <select
                  id="naming-snapshot-id"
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
                  <option value="">自动使用当前最新云端缓存</option>
                  {completedSnapshots.map((snap) => (
                    <option key={snap.id} value={snap.id}>
                      {formatDateTime(snap.finished_at ?? snap.started_at)} · {snap.root_path_display || "/"}
                    </option>
                  ))}
                </select>
              </Field>
            </>
          )}

          <Field
            id="naming-excludes"
            label="自定义排除规则（可选，每行一条）"
            help="内置自动跳过常见 NAS 系统垃圾目录，可在此补充需跳过的路径或文件名模式。"
          >
            <textarea
              id="naming-excludes"
              className="deck-textarea font-mono-code"
              placeholder={"*.tmp\n@eaDir"}
              value={formExcludeRules}
              onChange={(e) => setFormExcludeRules(e.target.value)}
              disabled={submitting}
            />
          </Field>
        </form>
      </Drawer>

      {/* 本地安全 POSIX 修复脚本只读预览与导出弹窗（严格仅 local 可打开） */}
      <Modal
        open={scriptModalOpen && isLocalRun}
        large
        title="本地安全 POSIX 修复脚本预览与导出"
        description="源盘零写入：本脚本不会在容器内自动执行，请下载并在宿主机人工核对后使用。"
        onClose={() => setScriptModalOpen(false)}
        footer={
          <>
            <Button variant="secondary" onClick={() => setScriptModalOpen(false)}>
              关闭
            </Button>
            <Button
              variant="secondary"
              disabled={!fixScript || scriptLoading}
              onClick={() => void handleCopyScript()}
            >
              <IconCopy size={16} />
              <span>复制脚本</span>
            </Button>
            <Button
              variant="primary"
              loading={downloadingScript}
              loadingText="下载中…"
              disabled={!fixScript || scriptLoading}
              onClick={() => void handleDownloadScript()}
            >
              <IconDownload size={16} />
              <span>下载 .sh 脚本</span>
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          <AlertBanner tone="warning" title="安全使用声明（源盘零写入 · 默认预演 · 防覆盖保护）">
            <p className="m-0">
              源盘零写入，由用户在宿主机核对后人工执行；脚本默认{" "}
              <span className="font-mono-code">--dry-run</span> 预演且含逐条目标防覆盖检查（
              <span className="font-mono-code">mv -n --</span>），不硬编码宿主机路径。请先在宿主机执行{" "}
              <span className="font-mono-code">sh ./脚本.sh --root /你的源目录</span> 核对预演输出，确认无误后再追加{" "}
              <span className="font-mono-code">--apply</span>。
            </p>
          </AlertBanner>

          {scriptError ? (
            <AlertBanner tone="danger" title="脚本生成失败">
              {scriptError}
            </AlertBanner>
          ) : scriptLoading ? (
            <div className="deck-subpanel flex items-center gap-2" role="status" aria-live="polite">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在生成按路径深度倒序的安全 POSIX 修复脚本…</span>
            </div>
          ) : fixScript ? (
            <>
              <div className="flex flex-wrap items-center justify-between gap-2 deck-small-text">
                <span>
                  拟重命名操作总数：
                  <strong className="font-mono-code tabular-nums">{fixScript.operations_count}</strong> 条（已按路径深度倒序排列，先子项后父目录）
                </span>
                <span className="font-mono-code deck-text-muted">{fixScript.filename}</span>
              </div>

              {fixScript.warning ? (
                <p className="m-0 deck-small-text deck-text-muted">{fixScript.warning}</p>
              ) : null}

              <pre className="deck-code-preview" aria-label="安全 POSIX Shell 修复脚本代码预览">
                <code>{fixScript.script}</code>
              </pre>
            </>
          ) : null}
        </div>
      </Modal>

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
