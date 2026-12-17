import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import {
  api,
  ApiError,
  type AccountView,
  type SnapshotMode,
  type TreeSnapshot,
} from "../../api";
import { useLiveStream } from "../../sse";
import {
  formatBytes,
  formatChannelName,
  formatDateTime,
  runStatusBadge,
  snapshotModeLabel,
  snapshotStrategyLabel,
} from "../../utils/format";
import { IconDatabase, IconFolder, IconPlay, IconPlus, IconStop } from "../Icons";
import { Drawer } from "../Overlay";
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
  ProgressBar,
} from "../ui";

const RESUMABLE_STATUSES = new Set(["cancelled", "paused", "paused_risk", "interrupted", "failed"]);

export function SnapshotsTab({
  accounts,
  selectedAccountId,
  refreshSignal,
  createDrawerOpen,
  onOpenCreateDrawer,
  onCloseCreateDrawer,
  onJumpToStorage,
  onDataChanged,
}: {
  accounts: AccountView[];
  selectedAccountId: string;
  refreshSignal: number;
  createDrawerOpen: boolean;
  onOpenCreateDrawer: () => void;
  onCloseCreateDrawer: () => void;
  onJumpToStorage: (rootCid?: string) => void;
  onDataChanged: () => void;
}) {
  const { pushToast } = useToast();
  const stream = useLiveStream();

  const [snapshots, setSnapshots] = useState<TreeSnapshot[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [statusFilter, setStatusFilter] = useState("");
  const [busySnapshotId, setBusySnapshotId] = useState<string | null>(null);

  // 发起快照抽屉表单状态
  const [formAccountId, setFormAccountId] = useState(selectedAccountId);
  const [formRootCid, setFormRootCid] = useState("0");
  const [formRootDisplay, setFormRootDisplay] = useState("/");
  const [formMode, setFormMode] = useState<SnapshotMode>("auto");
  const [formPageSize, setFormPageSize] = useState("1000");
  const [formErrors, setFormErrors] = useState<Record<string, string | null>>({});
  const [formSubmitErr, setFormSubmitErr] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [dirPickerOpen, setDirPickerOpen] = useState(false);

  const drawerDefaultsRef = useRef({ selectedAccountId, accounts });
  drawerDefaultsRef.current = { selectedAccountId, accounts };
  const wasCreateDrawerOpenRef = useRef(false);

  const accountMap = useMemo(() => {
    const map: Record<string, AccountView> = {};
    for (const acc of accounts) {
      map[acc.id] = acc;
    }
    return map;
  }, [accounts]);

  const loadSnapshots = useCallback(
    async (silent = false) => {
      if (!silent) setLoading(true);
      setError(null);
      try {
        const res = await api.listSnapshots({
          account_id: selectedAccountId || undefined,
          status: statusFilter || undefined,
          limit: 50,
          offset: 0,
        });
        setSnapshots(res.items ?? []);
      } catch (err) {
        setError(err instanceof Error ? err.message : "加载云端元数据快照历史失败");
      } finally {
        setLoading(false);
      }
    },
    [selectedAccountId, statusFilter]
  );

  useEffect(() => {
    void loadSnapshots(false);
  }, [loadSnapshots, refreshSignal]);

  const refreshRef = useRef(loadSnapshots);
  refreshRef.current = loadSnapshots;

  useEffect(() => {
    if (stream.insightsVersion === 0) return;
    void refreshRef.current(true);
  }, [stream.insightsVersion]);

  // 仅在抽屉由关闭变为打开（false -> true）瞬间初始化表单，避免后台 SSE 刷新 accounts 清空用户草稿
  useEffect(() => {
    const justOpened = createDrawerOpen && !wasCreateDrawerOpenRef.current;
    wasCreateDrawerOpenRef.current = createDrawerOpen;
    if (!justOpened) return;
    const { selectedAccountId: accId, accounts: accList } = drawerDefaultsRef.current;
    setFormAccountId(accId || accList[0]?.id || "");
    setFormRootCid("0");
    setFormRootDisplay("/");
    setFormMode("auto");
    setFormPageSize("1000");
    setFormErrors({});
    setFormSubmitErr(null);
  }, [createDrawerOpen]);

  // 合并 SSE 实时进度与持久化的活跃快照
  const activeSnapshots = useMemo(() => {
    const byId = new Map<
      string,
      {
        id: string;
        account_id: string;
        root_cid: string;
        root_path_display: string;
        status: string;
        strategy_used: string;
        channel_used?: string;
        dirs_scanned: number;
        files_scanned: number;
        total_bytes: number;
        pending_dirs: number;
        requests_made: number;
        current_dir?: string;
        timestamp?: string;
      }
    >();

    for (const snap of snapshots) {
      if (snap.running || snap.status === "running" || snap.status === "pending") {
        byId.set(snap.id, {
          id: snap.id,
          account_id: snap.account_id,
          root_cid: snap.root_cid,
          root_path_display: snap.root_path_display || "/",
          status: snap.status,
          strategy_used: snap.strategy_used,
          channel_used: snap.channel_used,
          dirs_scanned: snap.dirs_scanned,
          files_scanned: snap.files_scanned,
          total_bytes: snap.total_bytes,
          pending_dirs: snap.pending_dirs,
          requests_made: snap.requests_made,
          timestamp: snap.updated_at,
        });
      }
    }

    for (const prog of Object.values(stream.snapshotProgressById)) {
      if (selectedAccountId && prog.account_id !== selectedAccountId) continue;
      byId.set(prog.snapshot_id, {
        id: prog.snapshot_id,
        account_id: prog.account_id,
        root_cid: prog.root_cid,
        root_path_display: prog.root_path_display || "/",
        status: prog.status,
        strategy_used: prog.strategy_used,
        channel_used: prog.channel_used,
        dirs_scanned: prog.dirs_scanned,
        files_scanned: prog.files_scanned,
        total_bytes: prog.total_bytes,
        pending_dirs: prog.pending_dirs,
        requests_made: prog.requests_made,
        current_dir: prog.current_dir,
        timestamp: prog.timestamp,
      });
    }

    return Array.from(byId.values());
  }, [snapshots, stream.snapshotProgressById, selectedAccountId]);

  const handleStartSnapshot = async (e: FormEvent) => {
    e.preventDefault();
    setFormSubmitErr(null);
    const errs: Record<string, string | null> = {};

    const numPageSize = Number(formPageSize);
    if (!formAccountId) {
      errs.account = "请选择目标 115 账号。";
    }
    if (!Number.isInteger(numPageSize) || numPageSize < 50 || numPageSize > 1150) {
      errs.pageSize = "单页条数须为 50–1150 之间的整数（默认 1000）。";
    }

    setFormErrors(errs);
    if (errs.account) {
      focusInvalidField("snap-account");
      return;
    }
    if (errs.pageSize) {
      focusInvalidField("snap-page-size");
      return;
    }

    setSubmitting(true);
    try {
      const res = await api.startSnapshot({
        account_id: formAccountId,
        root_cid: formRootCid.trim() || "0",
        root_path_display: formRootDisplay.trim() || "/",
        mode: formMode,
        page_size: numPageSize,
      });
      pushToast(`已发起云端元数据快照（范围：${res.snapshot.root_path_display || "/"}）。`, "success");
      onCloseCreateDrawer();
      await loadSnapshots(true);
      onDataChanged();
    } catch (err) {
      if (err instanceof ApiError) {
        if (err.code === "upstream_auth_expired") {
          setFormSubmitErr("该 115 账号上游凭据已过期（HTTP 409），请先前往「连接与凭证」重新扫码授权。");
        } else if (err.code === "risk_circuit_open" || err.code === "upstream_rate_limited") {
          setFormSubmitErr("该账号正处于 115 风控熔断或限流退避窗口（HTTP 429），请待窗口结束或人工解除后重试。");
        } else if (err.code === "snapshot_already_running") {
          setFormSubmitErr("该账号当前已有运行中的快照任务，请等待完成或先取消后再发起新快照。");
        } else {
          setFormSubmitErr(err.message);
        }
      } else {
        setFormSubmitErr(err instanceof Error ? err.message : "发起云端快照失败");
      }
      window.requestAnimationFrame(() => focusInvalidField("snap-form-error"));
    } finally {
      setSubmitting(false);
    }
  };

  const handleCancel = async (snapId: string) => {
    setBusySnapshotId(snapId);
    try {
      await api.cancelSnapshot(snapId);
      pushToast("已请求取消云端快照，当前待扫断点队列已保留，后续可一键续扫。", "info");
      await loadSnapshots(true);
      onDataChanged();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "取消快照失败", "danger");
    } finally {
      setBusySnapshotId(null);
    }
  };

  const handleResume = async (snap: TreeSnapshot) => {
    setBusySnapshotId(snap.id);
    try {
      await api.resumeSnapshot(snap.id);
      pushToast(`已从断点恢复云端快照（${snap.root_path_display || "/"}），跳过已扫目录零重复请求。`, "success");
      await loadSnapshots(true);
      onDataChanged();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "断点续扫启动失败", "danger");
    } finally {
      setBusySnapshotId(null);
    }
  };

  const formSelectedAccount = accountMap[formAccountId];

  return (
    <section
      id="insights-panel-snapshots"
      role="tabpanel"
      aria-labelledby="insights-tab-snapshots"
      className="flex flex-col gap-4"
    >
      {error ? (
        <AlertBanner
          tone="danger"
          title="读取云端快照历史失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadSnapshots(false)}>
              重试
            </Button>
          }
        >
          {error}
        </AlertBanner>
      ) : null}

      {/* SSE 实时进度面板 */}
      {activeSnapshots.length > 0 ? (
        <div className="flex flex-col gap-3" aria-live="polite">
          {activeSnapshots.map((prog) => {
            const totalKnownDirs = prog.dirs_scanned + prog.pending_dirs;
            const st = runStatusBadge(prog.status);
            const accName = accountMap[prog.account_id]?.name ?? prog.account_id;
            return (
              <article key={prog.id} className="deck-card flex flex-col gap-3">
                <div className="flex flex-wrap items-start justify-between gap-3">
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="deck-spinner" aria-hidden="true" />
                      <h2 className="deck-card-title">正在采集云端元数据快照 · {prog.root_path_display}</h2>
                      <Badge tone={st.tone}>{st.label}</Badge>
                      <Badge tone="info">策略：{snapshotStrategyLabel(prog.strategy_used)}</Badge>
                      {prog.channel_used ? (
                        <Badge tone="neutral">通道：{formatChannelName(prog.channel_used)}</Badge>
                      ) : null}
                    </div>
                    <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                      账号：{accName} · 根目录 CID：<span className="font-mono-code">{prog.root_cid}</span>
                      {prog.current_dir ? (
                        <>
                          {" "}
                          · 当前扫描目录：<span className="font-mono-code break-all">{prog.current_dir}</span>
                        </>
                      ) : null}
                    </p>
                  </div>
                  <Button
                    variant="danger-secondary"
                    compact
                    loading={busySnapshotId === prog.id}
                    loadingText="取消中…"
                    onClick={() => void handleCancel(prog.id)}
                  >
                    <IconStop size={16} />
                    <span>取消快照</span>
                  </Button>
                </div>

                <ProgressBar
                  value={totalKnownDirs > 0 ? prog.dirs_scanned : 0}
                  max={Math.max(1, totalKnownDirs)}
                  label={`云端快照目录扫描进度：已扫 ${prog.dirs_scanned} 个目录，待扫 ${prog.pending_dirs} 个目录`}
                />

                <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-5">
                  <div className="deck-subpanel flex flex-col gap-1">
                    <span className="deck-small-text deck-text-muted">已扫目录数</span>
                    <span className="font-mono-code font-semibold tabular-nums">{prog.dirs_scanned}</span>
                  </div>
                  <div className="deck-subpanel flex flex-col gap-1">
                    <span className="deck-small-text deck-text-muted">已扫文件数</span>
                    <span className="font-mono-code font-semibold tabular-nums">{prog.files_scanned}</span>
                  </div>
                  <div className="deck-subpanel flex flex-col gap-1">
                    <span className="deck-small-text deck-text-muted">累计容量</span>
                    <span className="font-mono-code font-semibold tabular-nums">{formatBytes(prog.total_bytes)}</span>
                  </div>
                  <div className="deck-subpanel flex flex-col gap-1">
                    <span className="deck-small-text deck-text-muted">待扫队列剩余目录</span>
                    <span className="font-mono-code font-semibold tabular-nums">{prog.pending_dirs}</span>
                  </div>
                  <div className="deck-subpanel flex flex-col gap-1">
                    <span className="deck-small-text deck-text-muted">已发起请求数</span>
                    <span className="font-mono-code font-semibold tabular-nums">{prog.requests_made}</span>
                  </div>
                </div>
              </article>
            );
          })}
        </div>
      ) : null}

      {/* 筛选栏 */}
      <div className="deck-toolbar">
        <div className="deck-filter-group">
          <h2 className="deck-section-title">快照历史记录</h2>
          <select
            className="deck-select deck-select-compact deck-select-auto"
            aria-label="按快照状态筛选"
            value={statusFilter}
            onChange={(e) => setStatusFilter(e.target.value)}
          >
            <option value="">全部状态</option>
            <option value="running">运行中</option>
            <option value="completed">已完成</option>
            <option value="cancelled">已取消</option>
            <option value="paused_risk">风控暂停</option>
            <option value="interrupted">重启中断</option>
            <option value="failed">执行失败</option>
          </select>
          {statusFilter ? (
            <Button variant="ghost" compact onClick={() => setStatusFilter("")}>
              重置筛选
            </Button>
          ) : null}
        </div>
        <span className="deck-small-text deck-text-muted tabular-nums">
          最近 {snapshots.length} 条记录 · 零文件下载流量，全部请求经风控守卫节流
        </span>
      </div>

      {/* 历史列表 */}
      {loading && snapshots.length === 0 ? (
        <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
          <span className="deck-spinner" aria-hidden="true" />
          <span className="deck-text-muted">正在加载云端快照记录…</span>
        </div>
      ) : snapshots.length === 0 ? (
        <EmptyState
          icon={<IconDatabase size={32} />}
          title={statusFilter ? "当前筛选下暂无快照记录" : "尚未采集云端目录树快照"}
          description={
            statusFilter
              ? "可清除状态筛选条件查看全部快照记录。"
              : "云端快照仅拉取目录与文件元数据（SHA-1、体积、修改时间）并缓存至本地 SQLite，零下载流量，用于支撑离线比对、命名体检与查重空间洞察。"
          }
          action={
            statusFilter ? (
              <Button variant="secondary" onClick={() => setStatusFilter("")}>
                清空筛选
              </Button>
            ) : (
              <Button variant="primary" disabled={accounts.length === 0} onClick={onOpenCreateDrawer}>
                <IconPlus size={16} />
                <span>发起首次云端快照</span>
              </Button>
            )
          }
        />
      ) : (
        <div className="deck-table-wrap">
          <table className="deck-table">
            <caption className="deck-table-caption-sr">云端目录树元数据快照历史记录</caption>
            <thead>
              <tr>
                <th scope="col">扫描范围</th>
                <th scope="col">状态</th>
                <th scope="col">实际策略 / 通道</th>
                <th scope="col" className="num">
                  目录 / 文件数
                </th>
                <th scope="col" className="num">
                  总容量
                </th>
                <th scope="col" className="num">
                  请求 / 待扫
                </th>
                <th scope="col">开始 / 完成时间</th>
                <th scope="col" className="num">
                  操作
                </th>
              </tr>
            </thead>
            <tbody>
              {snapshots.map((snap) => {
                const st = runStatusBadge(snap.status);
                const live = stream.snapshotProgressById[snap.id];
                const dirsScanned = live?.dirs_scanned ?? snap.dirs_scanned;
                const filesScanned = live?.files_scanned ?? snap.files_scanned;
                const totalBytes = live?.total_bytes ?? snap.total_bytes;
                const pendingDirs = live?.pending_dirs ?? snap.pending_dirs;
                const requestsMade = live?.requests_made ?? snap.requests_made;
                const canResume =
                  !snap.running &&
                  (snap.resumable || (RESUMABLE_STATUSES.has(snap.status) && pendingDirs > 0));

                return (
                  <tr key={snap.id}>
                    <td>
                      <div className="font-mono-code break-all font-medium">{snap.root_path_display || "/"}</div>
                      <div className="deck-small-text deck-text-muted">
                        {accountMap[snap.account_id]?.name ?? snap.account_id} · CID:{" "}
                        <span className="font-mono-code">{snap.root_cid}</span>
                      </div>
                    </td>
                    <td>
                      <div className="flex flex-col items-start gap-1">
                        <Badge tone={st.tone}>{st.label}</Badge>
                        {snap.error_message ? (
                          <span className="deck-small-text deck-text-danger break-words max-w-xs">
                            {snap.error_message}
                          </span>
                        ) : null}
                      </div>
                    </td>
                    <td>
                      <div className="flex flex-wrap items-center gap-1">
                        <Badge tone="neutral">{snapshotStrategyLabel(snap.strategy_used)}</Badge>
                        {snap.channel_used ? (
                          <Badge tone="info">{formatChannelName(snap.channel_used)}</Badge>
                        ) : null}
                      </div>
                      <div className="deck-small-text deck-text-muted mt-0.5">
                        请求模式：{snapshotModeLabel(snap.mode_requested)} · 单页 {snap.page_size}
                      </div>
                    </td>
                    <td className="num font-mono-code">
                      {dirsScanned} / {filesScanned}
                    </td>
                    <td className="num font-mono-code">{formatBytes(totalBytes)}</td>
                    <td className="num font-mono-code">
                      {requestsMade} / {pendingDirs}
                    </td>
                    <td className="deck-small-text deck-text-muted font-mono-code whitespace-nowrap">
                      <div>{formatDateTime(snap.started_at)}</div>
                      <div>{snap.finished_at ? formatDateTime(snap.finished_at) : "进行中 / 未完成"}</div>
                    </td>
                    <td className="num">
                      <div className="inline-flex flex-wrap justify-end gap-2">
                        {snap.running || snap.status === "running" || snap.status === "pending" ? (
                          <Button
                            variant="danger-secondary"
                            compact
                            loading={busySnapshotId === snap.id}
                            loadingText="取消中…"
                            onClick={() => void handleCancel(snap.id)}
                          >
                            <IconStop size={16} />
                            <span>取消</span>
                          </Button>
                        ) : null}
                        {canResume ? (
                          <Button
                            variant="secondary"
                            compact
                            loading={busySnapshotId === snap.id}
                            loadingText="续扫中…"
                            onClick={() => void handleResume(snap)}
                          >
                            <IconPlay size={16} />
                            <span>断点续扫</span>
                          </Button>
                        ) : null}
                        {snap.status === "completed" ? (
                          <Button
                            variant="ghost"
                            compact
                            onClick={() => onJumpToStorage(snap.root_cid)}
                          >
                            空间洞察
                          </Button>
                        ) : null}
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      {/* 发起快照抽屉 */}
      <Drawer
        open={createDrawerOpen}
        title="发起云端元数据快照"
        description="零下载流量拉取 115 目录树元数据并缓存至本地 SQLite，中断时自动保留待扫队列支持断点续扫。"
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
              form="deck-snapshot-start-form"
              variant="primary"
              loading={submitting}
              loadingText="正在发起…"
            >
              开始采集快照
            </Button>
          </>
        }
      >
        <form
          id="deck-snapshot-start-form"
          onSubmit={(e) => void handleStartSnapshot(e)}
          noValidate
          className="flex flex-col gap-4"
        >
          {formSubmitErr ? (
            <div id="snap-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title="无法发起云端快照">
                {formSubmitErr}
              </AlertBanner>
            </div>
          ) : null}

          <Field id="snap-account" label="目标 115 账号" required error={formErrors.account}>
            <select
              id="snap-account"
              className="deck-select"
              value={formAccountId}
              onChange={(e) => {
                setFormAccountId(e.target.value);
                setFormRootCid("0");
                setFormRootDisplay("/");
                if (formErrors.account) setFormErrors((prev) => ({ ...prev, account: null }));
              }}
              aria-invalid={formErrors.account ? "true" : "false"}
              aria-describedby={fieldDescribedBy("snap-account", false, Boolean(formErrors.account))}
              disabled={submitting}
              required
            >
              <option value="">请选择 115 账号…</option>
              {accounts.map((acc) => (
                <option key={acc.id} value={acc.id}>
                  {acc.name}（{formatChannelName(acc.active_channel)}）
                </option>
              ))}
            </select>
          </Field>

          {formSelectedAccount ? (
            <div className="deck-subpanel flex flex-wrap items-center gap-2 deck-small-text">
              <span className="deck-text-muted">账号通道能力：</span>
              <Badge tone="info">活跃通道：{formatChannelName(formSelectedAccount.active_channel)}</Badge>
              <Badge tone={formSelectedAccount.capabilities?.export_dir ? "success" : "neutral"}>
                {formSelectedAccount.capabilities?.export_dir
                  ? "支持 export_dir"
                  : "不支持 export_dir（使用分页递归）"}
              </Badge>
            </div>
          ) : null}

          <Field
            id="snap-root-display"
            label="云端扫描根目录"
            help="默认全盘根目录 /（CID: 0）；可复用目录选择器限定为指定子目录树。"
          >
            <div className="flex flex-wrap items-center gap-2">
              <input
                id="snap-root-display"
                type="text"
                readOnly
                className="deck-input font-mono-code flex-1 min-w-0"
                value={`${formRootDisplay || "/"}（CID: ${formRootCid || "0"}）`}
                aria-describedby="snap-root-display-help"
              />
              <Button
                variant="secondary"
                disabled={submitting || !formAccountId}
                onClick={() => setDirPickerOpen(true)}
              >
                <IconFolder size={16} />
                <span>选择云端目录</span>
              </Button>
              {formRootCid !== "0" ? (
                <Button
                  variant="ghost"
                  compact
                  disabled={submitting}
                  onClick={() => {
                    setFormRootCid("0");
                    setFormRootDisplay("/");
                  }}
                >
                  重置全盘
                </Button>
              ) : null}
            </div>
          </Field>

          <Field
            id="snap-mode"
            label="采集策略"
            help="推荐保持「自动推荐」：默认采用零云端写入的低风控分页递归，一次采集完整 SHA-1、体积与修改时间。"
          >
            <select
              id="snap-mode"
              className="deck-select"
              value={formMode}
              onChange={(e) => setFormMode(e.target.value as SnapshotMode)}
              disabled={submitting}
            >
              <option value="auto">自动推荐（默认，云端零写入分页递归）</option>
              <option value="paged_bfs">低风控分页递归（paged_bfs）</option>
              <option value="export_dir">尝试目录树导出（export_dir，缺 SHA-1 时自动回退）</option>
            </select>
          </Field>

          {formMode === "export_dir" ? (
            <AlertBanner tone="info" title="export_dir 策略说明">
              115 原生目录树导出仅包含名称层级而不含 SHA-1 与文件体积；若账号未开启支持或导出缺少完整元数据，引擎将自动透明回退为低风控分页递归并标注{" "}
              <span className="font-mono-code">export_dir_fallback_bfs</span>。
            </AlertBanner>
          ) : null}

          <Field
            id="snap-page-size"
            label="单页拉取条数"
            required
            help="默认 1000 条（合法范围 50–1150），较大单页可显著减少总请求次数、降低风控压力。"
            error={formErrors.pageSize}
          >
            <input
              id="snap-page-size"
              type="number"
              min={50}
              max={1150}
              step={50}
              className="deck-input font-mono-code tabular-nums"
              value={formPageSize}
              onChange={(e) => {
                setFormPageSize(e.target.value);
                if (formErrors.pageSize) setFormErrors((prev) => ({ ...prev, pageSize: null }));
              }}
              aria-invalid={formErrors.pageSize ? "true" : "false"}
              aria-describedby={fieldDescribedBy("snap-page-size", true, Boolean(formErrors.pageSize))}
              disabled={submitting}
              required
            />
          </Field>
        </form>
      </Drawer>

      <RemoteDirPickerModal
        open={dirPickerOpen}
        accountId={formAccountId}
        initialCid={formRootCid}
        initialPathDisplay={formRootDisplay}
        onClose={() => setDirPickerOpen(false)}
        onSelect={(cid, display) => {
          setFormRootCid(cid);
          setFormRootDisplay(display);
        }}
      />
    </section>
  );
}
