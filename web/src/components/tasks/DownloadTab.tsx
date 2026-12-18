import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import {
  api,
  type AccountView,
  type CompareRun,
  type DirEntry,
  type DownloadConflictPolicy,
  type DownloadItem,
  type DownloadSourceType,
  type DownloadStorageStatus,
  type DownloadSummary,
  type DownloadTask,
} from "../../api";
import type { AppRoute } from "../../router";
import { useLiveStream } from "../../sse";
import {
  downloadConflictPolicyLabel,
  downloadItemStatusBadge,
  downloadPhaseLabel,
  downloadSourceTypeLabel,
  downloadTaskStatusBadge,
  formatBytes,
  formatChannelName,
  formatDateTime,
  formatSpeed,
} from "../../utils/format";
import {
  IconChevronRight,
  IconDownload,
  IconFileText,
  IconFolder,
  IconList,
  IconPause,
  IconPlay,
  IconPlus,
  IconRefresh,
  IconSearch,
  IconShield,
  IconStop,
  IconTrash,
} from "../Icons";
import { ConfirmDialog, Drawer, Modal } from "../Overlay";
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

const DOWNLOAD_STATUS_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: "", label: "全部任务状态" },
  { value: "running", label: "下载中" },
  { value: "pending", label: "排队中" },
  { value: "paused", label: "已暂停" },
  { value: "paused_risk", label: "风控暂停" },
  { value: "interrupted", label: "重启中断" },
  { value: "completed", label: "已完成" },
  { value: "completed_with_issues", label: "完成（含冲突/失败）" },
  { value: "failed", label: "执行失败" },
  { value: "cancelled", label: "已取消" },
];

const ITEM_STATUS_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: "", label: "全部文件状态" },
  { value: "pending", label: "等待下载" },
  { value: "downloading", label: "断点下载中" },
  { value: "verifying", label: "SHA-1 校验中" },
  { value: "completed", label: "校验落盘" },
  { value: "skipped_verified", label: "已存在且校验一致" },
  { value: "conflict", label: "同名异哈希冲突" },
  { value: "paused", label: "已暂停" },
  { value: "cancelled", label: "已取消" },
  { value: "failed", label: "失败" },
];

/** 前端相对子目录强校验：严禁绝对路径、Windows 盘符、NUL 字符或 .. 路径穿越。 */
function validateDestSubdirInput(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  if (trimmed.includes("\0")) {
    return "目标子目录不能包含非法控制字符。";
  }
  if (trimmed.startsWith("/") || trimmed.startsWith("\\")) {
    return "仅允许填写相对于 /downloads 的子目录，严禁以 / 或 \\ 开头填写绝对路径。";
  }
  if (/^[A-Za-z]:/.test(trimmed)) {
    return "仅允许填写相对子目录，禁止包含盘符前缀。";
  }
  const segments = trimmed.split(/[\\/]+/);
  for (const seg of segments) {
    if (seg === "..") {
      return "目标子目录严禁包含「..」路径穿越片段，避免逃逸独立 /downloads 卷。";
    }
  }
  return null;
}

interface RemoteFileBreadcrumb {
  cid: string;
  name: string;
}

function RemoteFilePickerModal({
  open,
  accountId,
  onClose,
  onSelectFile,
}: {
  open: boolean;
  accountId: string;
  onClose: () => void;
  onSelectFile: (file: {
    pick_code: string;
    file_id: string;
    file_name: string;
    remote_path: string;
    expected_size: number;
    expected_sha1: string;
  }) => void;
}) {
  const [crumbs, setCrumbs] = useState<RemoteFileBreadcrumb[]>([{ cid: "0", name: "根目录" }]);
  const [entries, setEntries] = useState<DirEntry[]>([]);
  const [loading, setLoading] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [hasMore, setHasMore] = useState(false);
  const [offset, setOffset] = useState(0);
  const [channelUsed, setChannelUsed] = useState<string>("");

  const currentCrumb = crumbs[crumbs.length - 1];
  const currentPath =
    crumbs.length <= 1
      ? "/"
      : "/" +
        crumbs
          .slice(1)
          .map((c) => c.name)
          .join("/");

  const loadEntries = useCallback(
    async (cid: string, nextOffset = 0, append = false) => {
      if (!accountId) return;
      if (append) {
        setLoadingMore(true);
      } else {
        setLoading(true);
      }
      setError(null);
      try {
        const res = await api.listAccountDirs(accountId, cid, nextOffset, 200, false);
        const list = res.entries ?? [];
        setEntries((prev) => (append ? [...prev, ...list] : list));
        setHasMore(Boolean(res.has_more));
        setOffset(nextOffset + list.length);
        setChannelUsed(res.channel_used ?? "");
      } catch (err) {
        setError(err instanceof Error ? err.message : "读取 115 云端目录失败");
      } finally {
        setLoading(false);
        setLoadingMore(false);
      }
    },
    [accountId]
  );

  useEffect(() => {
    if (!open) return;
    setCrumbs([{ cid: "0", name: "根目录" }]);
    if (accountId) {
      void loadEntries("0", 0, false);
    }
  }, [open, accountId, loadEntries]);

  const enterDir = (entry: DirEntry) => {
    setCrumbs((prev) => [...prev, { cid: entry.file_id, name: entry.name }]);
    void loadEntries(entry.file_id, 0, false);
  };

  const jumpCrumb = (idx: number) => {
    const next = crumbs.slice(0, idx + 1);
    const target = next[next.length - 1];
    setCrumbs(next);
    void loadEntries(target.cid, 0, false);
  };

  const dirs = entries.filter((e) => e.is_dir);
  const files = entries.filter((e) => !e.is_dir);
  const orderedEntries = [...dirs, ...files];

  return (
    <Modal
      open={open}
      large
      title="浏览选择 115 云端单文件"
      description="仅以只读方式浏览所选账号的云端目录与文件，点击「选定文件」自动填充 PickCode、文件名与 SHA-1 预期值。"
      onClose={onClose}
      footer={
        <Button variant="secondary" onClick={onClose}>
          关闭
        </Button>
      }
    >
      <div className="flex flex-col gap-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <nav aria-label="115 云端文件路径" className="flex flex-wrap items-center gap-1 min-w-0">
            {crumbs.map((c, idx) => (
              <span key={`${c.cid}-${idx}`} className="inline-flex items-center gap-1">
                {idx > 0 ? <IconChevronRight size={16} className="deck-text-muted" /> : null}
                <Button
                  variant={idx === crumbs.length - 1 ? "secondary" : "ghost"}
                  compact
                  onClick={() => jumpCrumb(idx)}
                  aria-current={idx === crumbs.length - 1 ? "location" : undefined}
                >
                  {c.name}
                </Button>
              </span>
            ))}
          </nav>

          <div className="flex items-center gap-2">
            {channelUsed ? <Badge tone="info">通道：{formatChannelName(channelUsed)}</Badge> : null}
            <Button
              variant="secondary"
              compact
              loading={loading}
              loadingText="加载中…"
              onClick={() => void loadEntries(currentCrumb.cid, 0, false)}
            >
              <IconRefresh size={16} />
              <span>刷新</span>
            </Button>
          </div>
        </div>

        {!accountId ? (
          <AlertBanner tone="warning" title="尚未选择 115 账号">
            请先在下载表单中选择目标 115 账号后再浏览云端文件。
          </AlertBanner>
        ) : error ? (
          <AlertBanner
            tone="danger"
            title="目录读取失败"
            actions={
              <Button variant="secondary" compact onClick={() => void loadEntries(currentCrumb.cid, 0, false)}>
                重试
              </Button>
            }
          >
            {error}
          </AlertBanner>
        ) : loading && orderedEntries.length === 0 ? (
          <div className="deck-subpanel flex items-center gap-2" role="status" aria-live="polite">
            <span className="deck-spinner" aria-hidden="true" />
            <span className="deck-text-muted">正在从 115 拉取目录与文件列表…</span>
          </div>
        ) : orderedEntries.length === 0 ? (
          <div className="deck-subpanel deck-text-muted">当前目录（{currentPath}）为空。</div>
        ) : (
          <div className="deck-table-wrap">
            <table className="deck-table">
              <caption className="deck-table-caption-sr">115 云端目录与可下载单文件列表</caption>
              <thead>
                <tr>
                  <th scope="col">名称</th>
                  <th scope="col" className="num">
                    体积
                  </th>
                  <th scope="col">PickCode</th>
                  <th scope="col" className="num">
                    操作
                  </th>
                </tr>
              </thead>
              <tbody>
                {orderedEntries.map((entry) => (
                  <tr key={`${entry.is_dir ? "d" : "f"}-${entry.file_id || entry.pick_code}-${entry.name}`}>
                    <td>
                      {entry.is_dir ? (
                        <button
                          type="button"
                          className="deck-btn deck-btn-ghost deck-btn-compact w-full justify-start"
                          onClick={() => enterDir(entry)}
                        >
                          <IconFolder size={16} />
                          <span className="break-all text-left">{entry.name}</span>
                        </button>
                      ) : (
                        <div className="flex items-center gap-2">
                          <IconFileText size={16} className="deck-text-muted shrink-0" />
                          <span className="break-all">{entry.name}</span>
                        </div>
                      )}
                    </td>
                    <td className="num font-mono-code">{entry.is_dir ? "—" : formatBytes(entry.size)}</td>
                    <td className="font-mono-code deck-small-text">{entry.pick_code || "—"}</td>
                    <td className="num">
                      {entry.is_dir ? (
                        <Button variant="ghost" compact onClick={() => enterDir(entry)}>
                          打开目录
                        </Button>
                      ) : (
                        <Button
                          variant="secondary"
                          compact
                          disabled={!entry.pick_code}
                          onClick={() => {
                            const remotePath =
                              currentPath === "/" ? `/${entry.name}` : `${currentPath}/${entry.name}`;
                            onSelectFile({
                              pick_code: entry.pick_code,
                              file_id: entry.file_id,
                              file_name: entry.name,
                              remote_path: remotePath,
                              expected_size: entry.size,
                              expected_sha1: entry.sha1 || "",
                            });
                            onClose();
                          }}
                        >
                          选定文件
                        </Button>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}

        {hasMore ? (
          <div className="flex justify-center">
            <Button
              variant="secondary"
              compact
              loading={loadingMore}
              loadingText="加载更多…"
              onClick={() => void loadEntries(currentCrumb.cid, offset, true)}
            >
              加载更多条目
            </Button>
          </div>
        ) : null}
      </div>
    </Modal>
  );
}

export function DownloadTab({
  accounts,
  selectedAccountId,
  storageStatus,
  storageLoading,
  refreshSignal,
  createDrawerOpen,
  initialCompareRunId,
  onClearInitialCompareRunId,
  onOpenCreateDrawer,
  onCloseCreateDrawer,
  onDataChanged,
  onNavigate,
}: {
  accounts: AccountView[];
  selectedAccountId: string;
  storageStatus: DownloadStorageStatus | null;
  storageLoading: boolean;
  refreshSignal: number;
  createDrawerOpen: boolean;
  initialCompareRunId?: string;
  onClearInitialCompareRunId?: () => void;
  onOpenCreateDrawer: () => void;
  onCloseCreateDrawer: () => void;
  onDataChanged: () => void;
  onNavigate: (route: AppRoute, query?: Record<string, string | undefined>) => void;
}) {
  const { pushToast } = useToast();
  const stream = useLiveStream();

  const [summary, setSummary] = useState<DownloadSummary | null>(null);
  const [tasks, setTasks] = useState<DownloadTask[]>([]);
  const [tasksTotal, setTasksTotal] = useState(0);
  const [statusFilter, setStatusFilter] = useState("");
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [actingTaskId, setActingTaskId] = useState<string | null>(null);

  // 删除本地任务记录确认弹窗
  const [deleteTarget, setDeleteTarget] = useState<DownloadTask | null>(null);
  const [deleteCleanupPart, setDeleteCleanupPart] = useState(false);
  const [deleting, setDeleting] = useState(false);

  // 明细抽屉状态
  const [detailTask, setDetailTask] = useState<DownloadTask | null>(null);
  const [items, setItems] = useState<DownloadItem[]>([]);
  const [itemsTotal, setItemsTotal] = useState(0);
  const [itemsPage, setItemsPage] = useState(1);
  const [itemsPageSize, setItemsPageSize] = useState(20);
  const [itemStatusFilter, setItemStatusFilter] = useState("");
  const [itemSearchInput, setItemSearchInput] = useState("");
  const [itemSearchApplied, setItemSearchApplied] = useState("");
  const [itemsLoading, setItemsLoading] = useState(false);
  const [itemsError, setItemsError] = useState<string | null>(null);

  // 新建补全下载抽屉表单状态
  const [formAccountId, setFormAccountId] = useState(selectedAccountId);
  const [formName, setFormName] = useState("");
  const [formSourceType, setFormSourceType] = useState<DownloadSourceType>("dir");
  const [formPickCode, setFormPickCode] = useState("");
  const [formFileId, setFormFileId] = useState("");
  const [formFileName, setFormFileName] = useState("");
  const [formRemotePath, setFormRemotePath] = useState("");
  const [formExpectedSize, setFormExpectedSize] = useState("");
  const [formExpectedSha1, setFormExpectedSha1] = useState("");
  const [formRemoteCid, setFormRemoteCid] = useState("0");
  const [formRemoteDisplay, setFormRemoteDisplay] = useState("/");
  const [formUseCache, setFormUseCache] = useState(true);
  const [formCompareRunId, setFormCompareRunId] = useState("");
  const [compareRuns, setCompareRuns] = useState<CompareRun[]>([]);
  const [compareRunsLoading, setCompareRunsLoading] = useState(false);
  const [formDestSubdir, setFormDestSubdir] = useState("");
  const [formConflictPolicy, setFormConflictPolicy] = useState<DownloadConflictPolicy>("skip_and_record");
  const [formRateLimit, setFormRateLimit] = useState("0");
  const [formConcurrency, setFormConcurrency] = useState("1");
  const [formIntervalMs, setFormIntervalMs] = useState("2000");
  const [formJitterMs, setFormJitterMs] = useState("500");
  const [formErrors, setFormErrors] = useState<Record<string, string | null>>({});
  const [formSubmitErr, setFormSubmitErr] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [dirPickerOpen, setDirPickerOpen] = useState(false);
  const [filePickerOpen, setFilePickerOpen] = useState(false);

  const wasDrawerOpenRef = useRef(false);
  const drawerInitRef = useRef({ selectedAccountId, accounts, initialCompareRunId });
  drawerInitRef.current = { selectedAccountId, accounts, initialCompareRunId };

  const storageReady = Boolean(
    storageStatus &&
      storageStatus.configured &&
      storageStatus.enabled &&
      storageStatus.isolated &&
      storageStatus.mount_status !== "ro"
  );

  const accountNameMap = useMemo(() => {
    const map = new Map<string, string>();
    for (const acc of accounts) {
      map.set(acc.id, acc.name);
    }
    return map;
  }, [accounts]);

  const loadTasks = useCallback(
    async (silent = false) => {
      if (!silent) setLoading(true);
      setError(null);
      try {
        const [sumRes, listRes] = await Promise.all([
          api.getDownloadSummary(selectedAccountId || undefined),
          api.listDownloadTasks({
            account_id: selectedAccountId || undefined,
            status: statusFilter || undefined,
            page,
            page_size: pageSize,
          }),
        ]);
        setSummary(sumRes);
        const list = listRes.items ?? [];
        setTasks(list);
        setTasksTotal(listRes.total ?? 0);
        setDetailTask((prev) => {
          if (!prev) return null;
          return list.find((t) => t.id === prev.id) ?? prev;
        });
      } catch (err) {
        setError(err instanceof Error ? err.message : "加载校验补全下载任务失败");
      } finally {
        setLoading(false);
      }
    },
    [selectedAccountId, statusFilter, page, pageSize]
  );

  const loadDetailItems = useCallback(async () => {
    if (!detailTask) {
      setItems([]);
      setItemsTotal(0);
      return;
    }
    setItemsLoading(true);
    setItemsError(null);
    try {
      const res = await api.listDownloadTaskItems(detailTask.id, {
        status: itemStatusFilter || undefined,
        search: itemSearchApplied || undefined,
        page: itemsPage,
        page_size: itemsPageSize,
      });
      setItems(res.items ?? []);
      setItemsTotal(res.total ?? 0);
    } catch (err) {
      setItemsError(err instanceof Error ? err.message : "加载任务文件明细失败");
    } finally {
      setItemsLoading(false);
    }
  }, [detailTask, itemStatusFilter, itemSearchApplied, itemsPage, itemsPageSize]);

  useEffect(() => {
    setPage(1);
  }, [selectedAccountId]);

  useEffect(() => {
    void loadTasks(false);
  }, [loadTasks, refreshSignal]);

  useEffect(() => {
    void loadDetailItems();
  }, [loadDetailItems]);

  const refreshRef = useRef({ loadTasks, loadDetailItems });
  refreshRef.current = { loadTasks, loadDetailItems };

  useEffect(() => {
    if (stream.tasksVersion === 0) return;
    void refreshRef.current.loadTasks(true);
    void refreshRef.current.loadDetailItems();
  }, [stream.tasksVersion]);

  // 仅在抽屉由关闭切换为打开时初始化默认值，支持从 /insights?tab=compare 携 compare_run_id 预填
  useEffect(() => {
    const justOpened = createDrawerOpen && !wasDrawerOpenRef.current;
    wasDrawerOpenRef.current = createDrawerOpen;
    if (!justOpened) return;

    const { selectedAccountId: accId, accounts: accList, initialCompareRunId: cmpId } = drawerInitRef.current;
    setFormAccountId(accId || accList[0]?.id || "");
    setFormName("");
    setFormSourceType(cmpId ? "compare_remote_only" : "dir");
    setFormPickCode("");
    setFormFileId("");
    setFormFileName("");
    setFormRemotePath("");
    setFormExpectedSize("");
    setFormExpectedSha1("");
    setFormRemoteCid("0");
    setFormRemoteDisplay("/");
    setFormUseCache(true);
    setFormCompareRunId(cmpId ?? "");
    setFormDestSubdir("");
    setFormConflictPolicy("skip_and_record");
    setFormRateLimit("0");
    setFormConcurrency("1");
    setFormIntervalMs("2000");
    setFormJitterMs("500");
    setFormErrors({});
    setFormSubmitErr(null);

    if (cmpId && onClearInitialCompareRunId) {
      onClearInitialCompareRunId();
    }
  }, [createDrawerOpen, onClearInitialCompareRunId]);

  const comparePreselectRef = useRef({ formCompareRunId, formAccountId });
  comparePreselectRef.current = { formCompareRunId, formAccountId };

  // 打开抽屉且选择或切换到 compare_remote_only 时拉取已完成比对批次（避免切换下拉选项时重复拉取闪烁）
  useEffect(() => {
    if (!createDrawerOpen || formSourceType !== "compare_remote_only") return;
    let cancelled = false;
    const preselectedId = comparePreselectRef.current.formCompareRunId;
    const preferredAccId = comparePreselectRef.current.formAccountId;
    setCompareRunsLoading(true);
    void (async () => {
      try {
        const res = await api.listCompares({ status: "completed", limit: 50, offset: 0 });
        let list = (res.items ?? []).filter((r) => r.remote_only_count > 0 || r.id === preselectedId);
        if (preselectedId && !list.some((r) => r.id === preselectedId)) {
          try {
            const single = await api.getCompare(preselectedId);
            if (single.run) {
              list = [single.run, ...list];
            }
          } catch {
            // 忽略单条补查异常
          }
        }
        if (cancelled) return;
        setCompareRuns(list);
        if (preselectedId) {
          const matched = list.find((r) => r.id === preselectedId);
          if (matched) {
            setFormAccountId(matched.account_id);
          }
        } else if (list.length > 0) {
          const preferred = list.find((r) => !preferredAccId || r.account_id === preferredAccId) ?? list[0];
          setFormCompareRunId(preferred.id);
          setFormAccountId(preferred.account_id);
        }
      } catch {
        if (!cancelled) setCompareRuns([]);
      } finally {
        if (!cancelled) setCompareRunsLoading(false);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [createDrawerOpen, formSourceType]);

  const selectedCompareRun = useMemo(
    () => compareRuns.find((r) => r.id === formCompareRunId) ?? null,
    [compareRuns, formCompareRunId]
  );

  const handleCreateTask = async (e: FormEvent) => {
    e.preventDefault();
    setFormSubmitErr(null);

    if (!storageReady) {
      setFormSubmitErr("独立 /downloads 卷未配置或隔离校验未通过，禁止创建下载任务。");
      window.requestAnimationFrame(() => focusInvalidField("dl-form-error"));
      return;
    }

    const errs: Record<string, string | null> = {};
    if (formSourceType !== "compare_remote_only" && !formAccountId) {
      errs.account = "请选择目标 115 账号。";
    }
    if (formSourceType === "file") {
      if (!formPickCode.trim()) {
        errs.pickCode = "请填写目标文件的 PickCode，或点击「浏览云端选择文件」选取。";
      }
      if (!formFileName.trim()) {
        errs.fileName = "请填写保存文件名（不可包含路径分隔符或 ..）。";
      } else if (/[\\/]/.test(formFileName) || formFileName.trim() === "." || formFileName.trim() === "..") {
        errs.fileName = "单文件名称不能包含路径分隔符或相对路径片段。";
      }
      if (formExpectedSha1.trim() && !/^[0-9a-fA-F]{40}$/.test(formExpectedSha1.trim())) {
        errs.expectedSha1 = "预期 SHA-1 须为 40 位十六进制字符串（留空则仅使用上游校验值）。";
      }
    } else if (formSourceType === "dir") {
      if (!formRemoteCid.trim()) {
        errs.remoteCid = "请选择或填写云端目标目录 CID。";
      }
    } else if (formSourceType === "compare_remote_only") {
      if (!formCompareRunId.trim()) {
        errs.compareRun = "请选择一个包含「云端独有（remote_only）」条目的已完成比对批次。";
      }
    }

    const subdirErr = validateDestSubdirInput(formDestSubdir);
    if (subdirErr) {
      errs.destSubdir = subdirErr;
    }

    const numConcurrency = Number(formConcurrency);
    if (!Number.isInteger(numConcurrency) || numConcurrency < 1 || numConcurrency > 4) {
      errs.concurrency = "下载并发数须为 1–4 的整数（默认推荐 1）。";
    }
    const numRate = Number(formRateLimit);
    if (!Number.isInteger(numRate) || numRate < 0) {
      errs.rateLimit = "下行限速须为 >= 0 的整数（0 表示不限速）。";
    }
    const numInterval = Number(formIntervalMs);
    if (!Number.isInteger(numInterval) || numInterval < 0) {
      errs.interval = "单文件间隔须为 >= 0 ms 的整数。";
    }
    const numJitter = Number(formJitterMs);
    if (!Number.isInteger(numJitter) || numJitter < 0) {
      errs.jitter = "随机抖动须为 >= 0 ms 的整数。";
    }

    setFormErrors(errs);
    const fieldOrder: Array<[string, string]> = [
      ["account", "dl-account"],
      ["pickCode", "dl-pick-code"],
      ["fileName", "dl-file-name"],
      ["expectedSha1", "dl-expected-sha1"],
      ["remoteCid", "dl-remote-display"],
      ["compareRun", "dl-compare-run"],
      ["destSubdir", "dl-dest-subdir"],
      ["concurrency", "dl-concurrency"],
      ["rateLimit", "dl-rate-limit"],
      ["interval", "dl-interval"],
      ["jitter", "dl-jitter"],
    ];
    for (const [key, id] of fieldOrder) {
      if (errs[key]) {
        focusInvalidField(id);
        return;
      }
    }

    setSubmitting(true);
    try {
      const parsedSize = formExpectedSize.trim() ? Number(formExpectedSize.trim()) : 0;
      const res = await api.createDownloadTask({
        account_id: formAccountId || undefined,
        name: formName.trim() || undefined,
        source_type: formSourceType,
        ...(formSourceType === "file"
          ? {
              pick_code: formPickCode.trim(),
              file_id: formFileId.trim() || undefined,
              file_name: formFileName.trim(),
              remote_path: formRemotePath.trim() || undefined,
              expected_size: Number.isFinite(parsedSize) && parsedSize > 0 ? parsedSize : undefined,
              expected_sha1: formExpectedSha1.trim() || undefined,
            }
          : {}),
        ...(formSourceType === "dir"
          ? {
              remote_cid: formRemoteCid.trim() || "0",
              remote_path_display: formRemoteDisplay.trim() || "/",
              use_cache: formUseCache,
            }
          : {}),
        ...(formSourceType === "compare_remote_only"
          ? {
              compare_run_id: formCompareRunId.trim(),
            }
          : {}),
        dest_subdir: formDestSubdir.trim() || undefined,
        conflict_policy: formConflictPolicy,
        concurrency: numConcurrency,
        file_interval_ms: numInterval,
        jitter_ms: numJitter,
        rate_limit_kbps: numRate,
      });

      pushToast(`已创建补全下载任务「${res.task.name}」（共 ${res.task.total_files} 个文件）。`, "success");
      onCloseCreateDrawer();
      setPage(1);
      await loadTasks(true);
      onDataChanged();
    } catch (err) {
      setFormSubmitErr(err instanceof Error ? err.message : "创建补全下载任务失败");
      window.requestAnimationFrame(() => focusInvalidField("dl-form-error"));
    } finally {
      setSubmitting(false);
    }
  };

  const handleTaskAction = async (task: DownloadTask, action: "pause" | "resume" | "cancel") => {
    setActingTaskId(task.id);
    try {
      if (action === "pause") {
        await api.pauseDownloadTask(task.id);
        pushToast(`已请求暂停下载任务「${task.name}」，.115deck.part 断点将安全保留。`, "info");
      } else if (action === "resume") {
        await api.resumeDownloadTask(task.id);
        pushToast(`已从断点恢复下载任务「${task.name}」。`, "success");
      } else {
        await api.cancelDownloadTask(task.id);
        pushToast(`已取消下载任务「${task.name}」。`, "info");
      }
      await loadTasks(true);
      onDataChanged();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "操作下载任务失败", "danger");
    } finally {
      setActingTaskId(null);
    }
  };

  const handleConfirmDelete = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      const res = await api.deleteDownloadTask(deleteTarget.id, deleteCleanupPart);
      const partNote =
        res.cleaned_part_files > 0 ? `，并清理了 ${res.cleaned_part_files} 个未完成 .115deck.part 临时文件` : "";
      pushToast(`已删除本地下载记录「${deleteTarget.name}」${partNote}（已落盘文件与云端文件保持不变）。`, "success");
      if (detailTask?.id === deleteTarget.id) {
        setDetailTask(null);
      }
      setDeleteTarget(null);
      setDeleteCleanupPart(false);
      await loadTasks(true);
      onDataChanged();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "删除下载任务记录失败", "danger");
    } finally {
      setDeleting(false);
    }
  };

  const openDetailDrawer = (task: DownloadTask) => {
    setDetailTask(task);
    setItemStatusFilter("");
    setItemSearchInput("");
    setItemSearchApplied("");
    setItemsPage(1);
  };

  return (
    <section
      id="tasks-panel-download"
      role="tabpanel"
      aria-labelledby="tasks-tab-download"
      className="flex flex-col gap-4"
    >
      {/* /downloads 独立卷隔离态横幅 */}
      {storageLoading && !storageStatus ? (
        <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
          <span className="deck-spinner" aria-hidden="true" />
          <span className="deck-text-muted">正在检测独立 /downloads 卷物理隔离与挂载状态…</span>
        </div>
      ) : !storageStatus?.configured ? (
        <AlertBanner tone="warning" title="校验补全下载当前处于安全禁用态（未配置 DECK_DOWNLOAD_DIR）">
          <p className="m-0">
            为严格保护本地只读同步源盘（<span className="font-mono-code">/sources:ro</span>）与{" "}
            <span className="font-mono-code">/data</span> 数据卷，未显式配置独立下载卷时默认禁用下载落盘；页头「新建补全下载」按钮已置为禁用态。
          </p>
          <p className="mt-1 mb-0 deck-small-text">
            启用方式：在 Compose 挂载独立读写卷（如 <span className="font-mono-code">/downloads</span>）并设置环境变量{" "}
            <span className="font-mono-code">DECK_DOWNLOAD_DIR=/downloads</span> 后重启容器，确保与所有同步源目录及{" "}
            <span className="font-mono-code">/data</span> 无任何目录包含或符号链接重叠。
          </p>
        </AlertBanner>
      ) : !storageReady ? (
        <AlertBanner tone="danger" title="独立下载卷隔离异常或处于只读挂载，已禁止提交补全下载">
          <p className="m-0">
            {storageStatus.mount_status === "ro"
              ? "检测到独立下载卷处于只读（ro）挂载态，无法写入 .115deck.part 临时文件与校验落盘。"
              : !storageStatus.isolated
                ? "检测到 DECK_DOWNLOAD_DIR 与 /sources、/data 或已配置同步源目录存在路径重叠/隔离冲突。"
                : "独立下载卷当前不可用，已自动禁用提交。"}
            {storageStatus.reason ? ` 诊断信息：${storageStatus.reason}` : ""}
          </p>
          <p className="mt-1 mb-0 deck-small-text">
            请修正卷挂载配置后刷新本页；在隔离校验恢复就绪前，「新建补全下载」主操作保持禁用。
          </p>
        </AlertBanner>
      ) : (
        <AlertBanner tone="success" title="独立 /downloads 卷隔离就绪">
          <div className="flex flex-col gap-1.5">
            <div className="flex flex-wrap items-center gap-2">
              <Badge tone="neutral">
                <IconShield size={16} />
                <span>与 /sources:ro 及 /data 物理隔离</span>
              </Badge>
              <Badge tone="info">
                挂载态：{storageStatus.mount_status === "rw" ? "读写就绪 (:rw)" : storageStatus.mount_status || "就绪"}
              </Badge>
            </div>
            <p className="m-0 deck-small-text">
              全部文件先写入 <span className="font-mono-code">.115deck.part</span> 临时文件，经全量流式 SHA-1
              校验通过后再原子重命名落盘；同名异哈希文件仅支持跳过记录或冲突后缀保留，绝不静默覆盖，绝不写入只读源盘。
            </p>
          </div>
        </AlertBanner>
      )}

      {/* 紧凑中性汇总指标 */}
      {summary ? (
        <section aria-label="补全下载汇总统计" className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
          <div className="deck-card flex flex-col gap-1">
            <span className="deck-small-text deck-text-muted font-medium">活跃 / 排队任务</span>
            <div className="text-xl font-semibold font-mono-code tabular-nums">
              {summary.active_tasks} / {summary.pending_tasks}
            </div>
            <span className="deck-small-text deck-text-muted tabular-nums">
              暂停/中断 {summary.paused_tasks} · 共 {summary.total_tasks} 个任务
            </span>
          </div>
          <div className="deck-card flex flex-col gap-1">
            <span className="deck-small-text deck-text-muted font-medium">已校验落盘 / 已跳过</span>
            <div className="text-xl font-semibold font-mono-code tabular-nums">
              {summary.completed_files} / {summary.skipped_files}
            </div>
            <span className="deck-small-text deck-text-muted tabular-nums">队列总文件 {summary.total_files} 个</span>
          </div>
          <div className="deck-card flex flex-col gap-1">
            <span className="deck-small-text deck-text-muted font-medium">冲突 / 失败文件</span>
            <div
              className={`text-xl font-semibold font-mono-code tabular-nums ${
                summary.failed_files > 0 ? "deck-text-danger" : summary.conflict_files > 0 ? "deck-text-warning" : ""
              }`}
            >
              {summary.conflict_files} / {summary.failed_files}
            </div>
            <span className="deck-small-text deck-text-muted">同名异哈希冲突均已安全拦截保护</span>
          </div>
          <div className="deck-card flex flex-col gap-1">
            <span className="deck-small-text deck-text-muted font-medium">累计已下载字节</span>
            <div className="text-xl font-semibold font-mono-code tabular-nums">
              {formatBytes(summary.downloaded_bytes)}
            </div>
            <span className="deck-small-text deck-text-muted tabular-nums">
              计划总计 {formatBytes(summary.total_bytes)}
            </span>
          </div>
        </section>
      ) : null}

      {/* 筛选工具栏 */}
      <div className="deck-toolbar">
        <div className="deck-filter-group">
          <select
            className="deck-select deck-select-compact deck-select-auto"
            aria-label="按下载任务状态筛选"
            value={statusFilter}
            onChange={(e) => {
              setStatusFilter(e.target.value);
              setPage(1);
            }}
          >
            {DOWNLOAD_STATUS_OPTIONS.map((opt) => (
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
                setPage(1);
              }}
            >
              重置筛选
            </Button>
          ) : null}
        </div>
      </div>

      {error ? (
        <AlertBanner
          tone="danger"
          title="读取校验补全下载队列失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadTasks(false)}>
              重试
            </Button>
          }
        >
          {error}
        </AlertBanner>
      ) : null}

      {/* 下载任务队列表格 */}
      {loading && tasks.length === 0 ? (
        <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
          <span className="deck-spinner" aria-hidden="true" />
          <span className="deck-text-muted">正在加载校验补全下载任务队列…</span>
        </div>
      ) : tasks.length === 0 ? (
        <EmptyState
          icon={<IconDownload size={32} />}
          title={statusFilter ? "当前筛选条件下无下载任务" : "暂无校验补全下载任务"}
          description={
            statusFilter
              ? "可尝试切换或重置状态筛选条件。"
              : storageReady
                ? "支持单文件、云端目录递归以及联动 v0.2 离线比对「云端独有」条目批量断点补全下载。"
                : "当前尚未就绪独立 /downloads 下载卷；按上方提示挂载并配置 DECK_DOWNLOAD_DIR=/downloads 后即可发起补全下载。"
          }
          action={
            statusFilter ? (
              <Button
                variant="secondary"
                onClick={() => {
                  setStatusFilter("");
                  setPage(1);
                }}
              >
                重置筛选
              </Button>
            ) : (
              <Button variant="secondary" disabled={!storageReady || accounts.length === 0} onClick={onOpenCreateDrawer}>
                <IconPlus size={16} />
                <span>新建补全下载</span>
              </Button>
            )
          }
        />
      ) : (
        <>
          <div className="deck-table-wrap">
            <table className="deck-table">
              <caption className="deck-table-caption-sr">校验补全下载任务队列</caption>
              <thead>
                <tr>
                  <th scope="col">任务名称与来源</th>
                  <th scope="col">状态</th>
                  <th scope="col">实时进度与速率</th>
                  <th scope="col">文件计数（完成/跳过/冲突/失败）</th>
                  <th scope="col" className="num">
                    操作
                  </th>
                </tr>
              </thead>
              <tbody>
                {tasks.map((task) => {
                  const st = downloadTaskStatusBadge(task.status);
                  const live = stream.downloadProgressByTask[task.id];
                  const downloadedBytes = live ? live.task_downloaded_bytes : task.downloaded_bytes;
                  const totalBytes = live && live.task_total_bytes > 0 ? live.task_total_bytes : task.total_bytes;
                  const isRunning = task.running || task.status === "running" || task.status === "pending";
                  const canResume =
                    !isRunning &&
                    (task.resumable ||
                      task.status === "paused" ||
                      task.status === "paused_risk" ||
                      task.status === "interrupted" ||
                      task.status === "failed");
                  const canCancel =
                    isRunning ||
                    task.status === "paused" ||
                    task.status === "paused_risk" ||
                    task.status === "interrupted";
                  const progressTone =
                    task.status === "completed"
                      ? "success"
                      : task.status === "failed" || task.status === "paused_risk"
                        ? "danger"
                        : task.status === "completed_with_issues" || task.status === "paused"
                          ? "warning"
                          : "primary";

                  return (
                    <tr key={task.id}>
                      <td>
                        <div className="flex flex-col gap-1 min-w-[200px]">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="font-medium break-words">{task.name}</span>
                            <Badge tone="neutral">{downloadSourceTypeLabel(task.source_type)}</Badge>
                            {task.channel_used ? (
                              <Badge tone="info">{formatChannelName(task.channel_used)}</Badge>
                            ) : null}
                          </div>
                          <div className="deck-small-text deck-text-muted">
                            账号：{accountNameMap.get(task.account_id) ?? task.account_id} · 目标子目录：
                            <span className="font-mono-code">
                              /downloads{task.dest_subdir ? `/${task.dest_subdir}` : ""}
                            </span>
                          </div>
                          <div className="deck-small-text deck-text-muted">
                            策略：{downloadConflictPolicyLabel(task.conflict_policy)} · 并发 {task.concurrency}
                            {task.rate_limit_kbps > 0 ? ` · 限速 ${task.rate_limit_kbps} KiB/s` : ""} · 创建于{" "}
                            {formatDateTime(task.created_at)}
                          </div>
                          {task.error_message ? (
                            <div className="deck-small-text deck-text-danger break-words">{task.error_message}</div>
                          ) : null}
                        </div>
                      </td>
                      <td>
                        <Badge tone={st.tone}>{st.label}</Badge>
                      </td>
                      <td>
                        <div className="flex flex-col gap-1.5 min-w-[220px]">
                          <ProgressBar
                            value={totalBytes > 0 ? downloadedBytes : task.completed_files + task.skipped_files}
                            max={Math.max(1, totalBytes > 0 ? totalBytes : task.total_files)}
                            label={`任务 ${task.name} 下载进度`}
                            tone={progressTone}
                          />
                          <div className="flex flex-wrap items-center justify-between gap-2 deck-small-text deck-text-muted font-mono-code tabular-nums">
                            <span>
                              {formatBytes(downloadedBytes)} / {formatBytes(totalBytes)}
                            </span>
                            {live ? (
                              <span className="font-semibold">{formatSpeed(live.bytes_per_second)}</span>
                            ) : null}
                          </div>
                          {live ? (
                            <div className="deck-small-text deck-text-muted break-all">
                              <Badge tone="info" className="mr-1">
                                {downloadPhaseLabel(live.phase)}
                              </Badge>
                              <span className="font-mono-code">{live.rel_path}</span>
                            </div>
                          ) : null}
                        </div>
                      </td>
                      <td>
                        <div className="flex flex-wrap items-center gap-1.5 tabular-nums deck-small-text">
                          <Badge tone="success">完成 {task.completed_files}</Badge>
                          {task.skipped_files > 0 ? <Badge tone="neutral">跳过 {task.skipped_files}</Badge> : null}
                          {task.conflict_files > 0 ? <Badge tone="warning">冲突 {task.conflict_files}</Badge> : null}
                          {task.failed_files > 0 ? <Badge tone="danger">失败 {task.failed_files}</Badge> : null}
                          <span className="deck-text-muted font-mono-code">共 {task.total_files}</span>
                        </div>
                      </td>
                      <td className="num">
                        <div className="inline-flex flex-wrap items-center justify-end gap-1.5">
                          <Button variant="secondary" compact onClick={() => openDetailDrawer(task)}>
                            <IconList size={16} />
                            <span>明细</span>
                          </Button>
                          {isRunning ? (
                            <Button
                              variant="secondary"
                              compact
                              loading={actingTaskId === task.id}
                              onClick={() => void handleTaskAction(task, "pause")}
                            >
                              <IconPause size={16} />
                              <span>暂停</span>
                            </Button>
                          ) : null}
                          {canResume ? (
                            <Button
                              variant="secondary"
                              compact
                              disabled={!storageReady}
                              loading={actingTaskId === task.id}
                              onClick={() => void handleTaskAction(task, "resume")}
                            >
                              <IconPlay size={16} />
                              <span>恢复</span>
                            </Button>
                          ) : null}
                          {canCancel ? (
                            <Button
                              variant="ghost"
                              compact
                              loading={actingTaskId === task.id}
                              onClick={() => void handleTaskAction(task, "cancel")}
                            >
                              <IconStop size={16} />
                              <span>取消</span>
                            </Button>
                          ) : null}
                          {!isRunning ? (
                            <Button
                              variant="danger-secondary"
                              compact
                              onClick={() => {
                                setDeleteCleanupPart(false);
                                setDeleteTarget(task);
                              }}
                            >
                              <IconTrash size={16} />
                              <span>删除记录</span>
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

          <Pagination
            page={page}
            pageSize={pageSize}
            total={tasksTotal}
            loading={loading}
            onPageChange={setPage}
            onPageSizeChange={(size) => {
              setPageSize(size);
              setPage(1);
            }}
          />
        </>
      )}

      {/* 新建补全下载抽屉 */}
      <Drawer
        open={createDrawerOpen}
        title="新建校验补全下载任务"
        description="仅写入独立物理隔离的 /downloads 卷，先写 .115deck.part 并完成全量流式 SHA-1 校验后再原子落盘。"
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
              form="deck-download-create-form"
              variant="primary"
              disabled={!storageReady}
              loading={submitting}
              loadingText="创建并启动…"
            >
              创建并开始下载
            </Button>
          </>
        }
      >
        <form
          id="deck-download-create-form"
          onSubmit={(e) => void handleCreateTask(e)}
          noValidate
          className="flex flex-col gap-4"
        >
          {!storageReady ? (
            <AlertBanner tone="danger" title="当前不可创建下载任务">
              独立 /downloads 卷未配置或未通过隔离校验，请先按提示挂载独立下载卷后再创建。
            </AlertBanner>
          ) : null}

          {formSubmitErr ? (
            <div id="dl-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title="创建下载任务失败">
                {formSubmitErr}
              </AlertBanner>
            </div>
          ) : null}

          <fieldset className="border-0 p-0 m-0 flex flex-col gap-2">
            <legend className="deck-label mb-1">
              <span>下载来源模式</span>
              <span className="deck-required-tag">（必填）</span>
            </legend>
            <div className="flex flex-col gap-2">
              {(
                [
                  {
                    value: "dir",
                    title: "云端目录递归补全",
                    desc: "选择 115 云端目录，递归展开全部文件按大文件优先队列断点下载。",
                  },
                  {
                    value: "file",
                    title: "单文件补全下载",
                    desc: "浏览云端选取单个文件，或直接输入 PickCode 与保存文件名。",
                  },
                  {
                    value: "compare_remote_only",
                    title: "联动离线比对「云端独有（remote_only）」",
                    desc: "自动导入已完成离线比对批次中本地缺失的云端独有文件清单批量补全。",
                  },
                ] as const
              ).map((opt) => (
                <label
                  key={opt.value}
                  className="deck-radio-card"
                  data-selected={formSourceType === opt.value ? "true" : "false"}
                >
                  <input
                    type="radio"
                    name="dl-source-type"
                    className="deck-radio mt-0.5"
                    checked={formSourceType === opt.value}
                    onChange={() => {
                      setFormSourceType(opt.value);
                      setFormErrors({});
                    }}
                    disabled={submitting}
                  />
                  <span className="flex flex-col gap-0.5 min-w-0">
                    <span className="font-medium">{opt.title}</span>
                    <span className="deck-small-text deck-text-muted">{opt.desc}</span>
                  </span>
                </label>
              ))}
            </div>
          </fieldset>

          {formSourceType !== "compare_remote_only" ? (
            <Field id="dl-account" label="目标 115 账号" required error={formErrors.account}>
              <select
                id="dl-account"
                className="deck-select"
                value={formAccountId}
                onChange={(e) => {
                  setFormAccountId(e.target.value);
                  if (formErrors.account) setFormErrors((prev) => ({ ...prev, account: null }));
                }}
                aria-invalid={formErrors.account ? "true" : "false"}
                aria-describedby={fieldDescribedBy("dl-account", false, Boolean(formErrors.account))}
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
          ) : null}

          <Field id="dl-name" label="任务名称（可选）" help="留空时由服务端按来源模式自动生成简洁名称。">
            <input
              id="dl-name"
              type="text"
              className="deck-input"
              placeholder="例如：家庭相册缺口补全"
              value={formName}
              onChange={(e) => setFormName(e.target.value)}
              disabled={submitting}
            />
          </Field>

          {/* 来源 1：单文件 */}
          {formSourceType === "file" ? (
            <div className="deck-subpanel flex flex-col gap-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <span className="font-medium">单文件来源参数</span>
                <Button
                  variant="secondary"
                  compact
                  disabled={submitting || !formAccountId}
                  onClick={() => setFilePickerOpen(true)}
                >
                  <IconFolder size={16} />
                  <span>浏览云端选择文件</span>
                </Button>
              </div>

              <Field
                id="dl-pick-code"
                label="文件 PickCode"
                required
                help="115 云端文件的唯一提取码（PickCode），浏览选取时自动填充。"
                error={formErrors.pickCode}
              >
                <input
                  id="dl-pick-code"
                  type="text"
                  className="deck-input font-mono-code"
                  placeholder="例如：ab12cd34ef56"
                  value={formPickCode}
                  onChange={(e) => {
                    setFormPickCode(e.target.value);
                    if (formErrors.pickCode) setFormErrors((prev) => ({ ...prev, pickCode: null }));
                  }}
                  aria-invalid={formErrors.pickCode ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("dl-pick-code", true, Boolean(formErrors.pickCode))}
                  disabled={submitting}
                  required
                />
              </Field>

              <Field
                id="dl-file-name"
                label="落盘文件名"
                required
                help="最终保存在目标子目录下的纯文件名（不含斜杠或相对路径）。"
                error={formErrors.fileName}
              >
                <input
                  id="dl-file-name"
                  type="text"
                  className="deck-input font-mono-code"
                  placeholder="例如：archive-2026.tar.gz"
                  value={formFileName}
                  onChange={(e) => {
                    setFormFileName(e.target.value);
                    if (formErrors.fileName) setFormErrors((prev) => ({ ...prev, fileName: null }));
                  }}
                  aria-invalid={formErrors.fileName ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("dl-file-name", true, Boolean(formErrors.fileName))}
                  disabled={submitting}
                  required
                />
              </Field>

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <Field
                  id="dl-expected-sha1"
                  label="预期 SHA-1（可选）"
                  help="40 位十六进制；提供时将强制全量流式校验一致。"
                  error={formErrors.expectedSha1}
                >
                  <input
                    id="dl-expected-sha1"
                    type="text"
                    className="deck-input font-mono-code"
                    placeholder="40 位 SHA-1（可选）"
                    value={formExpectedSha1}
                    onChange={(e) => {
                      setFormExpectedSha1(e.target.value);
                      if (formErrors.expectedSha1) setFormErrors((prev) => ({ ...prev, expectedSha1: null }));
                    }}
                    aria-invalid={formErrors.expectedSha1 ? "true" : "false"}
                    aria-describedby={fieldDescribedBy("dl-expected-sha1", true, Boolean(formErrors.expectedSha1))}
                    disabled={submitting}
                  />
                </Field>
                <Field id="dl-expected-size" label="预期文件体积（字节，可选）" help="浏览选取时自动填充。">
                  <input
                    id="dl-expected-size"
                    type="number"
                    min="0"
                    step="1"
                    className="deck-input font-mono-code tabular-nums"
                    placeholder="0"
                    value={formExpectedSize}
                    onChange={(e) => setFormExpectedSize(e.target.value)}
                    disabled={submitting}
                  />
                </Field>
              </div>
            </div>
          ) : null}

          {/* 来源 2：云端目录递归 */}
          {formSourceType === "dir" ? (
            <div className="deck-subpanel flex flex-col gap-3">
              <Field
                id="dl-remote-display"
                label="目标 115 云端目录"
                required
                help="点击「选择目录」浏览云端目录树并选定需递归补全下载的目录。"
                error={formErrors.remoteCid}
              >
                <div className="flex flex-wrap items-center gap-2">
                  <input
                    id="dl-remote-display"
                    type="text"
                    readOnly
                    className="deck-input font-mono-code flex-1 min-w-0"
                    value={`${formRemoteDisplay || "/"}（CID: ${formRemoteCid || "0"}）`}
                    aria-invalid={formErrors.remoteCid ? "true" : "false"}
                    aria-describedby={fieldDescribedBy("dl-remote-display", true, Boolean(formErrors.remoteCid))}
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

              <label className="deck-check-label">
                <input
                  type="checkbox"
                  className="deck-checkbox"
                  checked={formUseCache}
                  onChange={(e) => setFormUseCache(e.target.checked)}
                  disabled={submitting}
                />
                <span>优先复用 15 分钟内本地目录树快照缓存（降低上游风控请求）</span>
              </label>
            </div>
          ) : null}

          {/* 来源 3：联动离线比对 remote_only */}
          {formSourceType === "compare_remote_only" ? (
            <div className="deck-subpanel flex flex-col gap-3">
              <Field
                id="dl-compare-run"
                label="选择离线比对批次"
                required
                help="自动拉取该比对批次中的全部「云端独有（remote_only）」条目并按原相对路径结构补全至 /downloads。"
                error={formErrors.compareRun}
              >
                <select
                  id="dl-compare-run"
                  className="deck-select"
                  value={formCompareRunId}
                  onChange={(e) => {
                    const id = e.target.value;
                    setFormCompareRunId(id);
                    const found = compareRuns.find((r) => r.id === id);
                    if (found) setFormAccountId(found.account_id);
                    if (formErrors.compareRun) setFormErrors((prev) => ({ ...prev, compareRun: null }));
                  }}
                  aria-invalid={formErrors.compareRun ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("dl-compare-run", true, Boolean(formErrors.compareRun))}
                  disabled={submitting || compareRunsLoading}
                  required
                >
                  <option value="">
                    {compareRunsLoading ? "正在加载已完成离线比对批次…" : "请选择包含云端独有项的比对批次…"}
                  </option>
                  {compareRuns.map((run) => (
                    <option key={run.id} value={run.id}>
                      {formatDateTime(run.finished_at ?? run.started_at)} · {run.remote_path_display || "/"}（云端独有{" "}
                      {run.remote_only_count} 项 · {formatBytes(run.remote_only_bytes)}）
                    </option>
                  ))}
                </select>
              </Field>

              {selectedCompareRun ? (
                <div className="deck-small-text deck-text-muted flex flex-col gap-1">
                  <span>
                    绑定账号：{accountNameMap.get(selectedCompareRun.account_id) ?? selectedCompareRun.account_id} ·
                    云端范围：<span className="font-mono-code">{selectedCompareRun.remote_path_display || "/"}</span>
                  </span>
                  <span className="font-mono-code tabular-nums">
                    待补全云端独有项：{selectedCompareRun.remote_only_count} 个文件 · 合计{" "}
                    {formatBytes(selectedCompareRun.remote_only_bytes)}
                  </span>
                </div>
              ) : !compareRunsLoading && compareRuns.length === 0 ? (
                <AlertBanner
                  tone="info"
                  title="暂无可补全的比对批次"
                  actions={
                    <Button
                      variant="secondary"
                      compact
                      onClick={() => {
                        onCloseCreateDrawer();
                        onNavigate("insights", { tab: "compare" });
                      }}
                    >
                      前往离线比对
                    </Button>
                  }
                >
                  请先在「盘库与治理 → 离线比对」中完成一次包含云端独有（remote_only）条目的离线比对。
                </AlertBanner>
              ) : null}
            </div>
          ) : null}

          {/* 目标相对子目录（强校验防路径穿越） */}
          <Field
            id="dl-dest-subdir"
            label="目标相对子目录（可选）"
            help="相对于独立 /downloads 卷的子目录，留空则落盘至 /downloads 根目录；严禁填写绝对路径或「..」穿越路径。"
            error={formErrors.destSubdir}
          >
            <input
              id="dl-dest-subdir"
              type="text"
              className="deck-input font-mono-code"
              placeholder="例如：restore/photos-2026"
              value={formDestSubdir}
              onChange={(e) => {
                setFormDestSubdir(e.target.value);
                if (formErrors.destSubdir) {
                  setFormErrors((prev) => ({ ...prev, destSubdir: validateDestSubdirInput(e.target.value) }));
                }
              }}
              onBlur={() => setFormErrors((prev) => ({ ...prev, destSubdir: validateDestSubdirInput(formDestSubdir) }))}
              aria-invalid={formErrors.destSubdir ? "true" : "false"}
              aria-describedby={fieldDescribedBy("dl-dest-subdir", true, Boolean(formErrors.destSubdir))}
              disabled={submitting}
            />
          </Field>

          {/* 冲突处理策略（仅允许 skip_and_record 与 rename_with_suffix，严禁出现覆盖选项） */}
          <fieldset className="border-0 p-0 m-0 flex flex-col gap-2">
            <legend className="deck-label mb-1">
              <span>同名异哈希冲突策略（严禁静默覆盖）</span>
              <span className="deck-required-tag">（必填）</span>
            </legend>
            <div className="flex flex-col gap-2">
              <label
                className="deck-radio-card"
                data-selected={formConflictPolicy === "skip_and_record" ? "true" : "false"}
              >
                <input
                  type="radio"
                  name="dl-conflict-policy"
                  className="deck-radio mt-0.5"
                  checked={formConflictPolicy === "skip_and_record"}
                  onChange={() => setFormConflictPolicy("skip_and_record")}
                  disabled={submitting}
                />
                <span className="flex flex-col gap-0.5 min-w-0">
                  <span className="font-medium">跳过并记录冲突（默认安全）</span>
                  <span className="deck-small-text deck-text-muted">
                    目标路径已存在同名异 SHA-1 文件时安全跳过并记入冲突明细，绝不覆盖既有文件。
                  </span>
                </span>
              </label>

              <label
                className="deck-radio-card"
                data-selected={formConflictPolicy === "rename_with_suffix" ? "true" : "false"}
              >
                <input
                  type="radio"
                  name="dl-conflict-policy"
                  className="deck-radio mt-0.5"
                  checked={formConflictPolicy === "rename_with_suffix"}
                  onChange={() => setFormConflictPolicy("rename_with_suffix")}
                  disabled={submitting}
                />
                <span className="flex flex-col gap-0.5 min-w-0">
                  <span className="font-medium">冲突后缀保留副本</span>
                  <span className="deck-small-text deck-text-muted">
                    校验通过后自动追加安全冲突后缀保存新文件，完整保留原文件不被覆盖。
                  </span>
                </span>
              </label>
            </div>
          </fieldset>

          {/* 低风控调度参数 */}
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field
              id="dl-concurrency"
              label="下载并发数（1–4）"
              help="默认并发 = 1（最低风控风险）。"
              error={formErrors.concurrency}
            >
              <input
                id="dl-concurrency"
                type="number"
                min="1"
                max="4"
                step="1"
                className="deck-input font-mono-code tabular-nums"
                value={formConcurrency}
                onChange={(e) => {
                  setFormConcurrency(e.target.value);
                  if (formErrors.concurrency) setFormErrors((prev) => ({ ...prev, concurrency: null }));
                }}
                aria-invalid={formErrors.concurrency ? "true" : "false"}
                aria-describedby={fieldDescribedBy("dl-concurrency", true, Boolean(formErrors.concurrency))}
                disabled={submitting}
              />
            </Field>

            <Field
              id="dl-rate-limit"
              label="下行限速（KiB/s）"
              help="0 表示不限速；如 10240 表示约 10 MiB/s。"
              error={formErrors.rateLimit}
            >
              <input
                id="dl-rate-limit"
                type="number"
                min="0"
                step="256"
                className="deck-input font-mono-code tabular-nums"
                value={formRateLimit}
                onChange={(e) => {
                  setFormRateLimit(e.target.value);
                  if (formErrors.rateLimit) setFormErrors((prev) => ({ ...prev, rateLimit: null }));
                }}
                aria-invalid={formErrors.rateLimit ? "true" : "false"}
                aria-describedby={fieldDescribedBy("dl-rate-limit", true, Boolean(formErrors.rateLimit))}
                disabled={submitting}
              />
            </Field>

            <Field
              id="dl-interval"
              label="单文件基础间隔（ms）"
              help="默认 2000 ms，降低连续取链频率。"
              error={formErrors.interval}
            >
              <input
                id="dl-interval"
                type="number"
                min="0"
                step="100"
                className="deck-input font-mono-code tabular-nums"
                value={formIntervalMs}
                onChange={(e) => {
                  setFormIntervalMs(e.target.value);
                  if (formErrors.interval) setFormErrors((prev) => ({ ...prev, interval: null }));
                }}
                aria-invalid={formErrors.interval ? "true" : "false"}
                aria-describedby={fieldDescribedBy("dl-interval", true, Boolean(formErrors.interval))}
                disabled={submitting}
              />
            </Field>

            <Field
              id="dl-jitter"
              label="随机抖动上限（ms）"
              help="默认 500 ms，平滑请求节拍。"
              error={formErrors.jitter}
            >
              <input
                id="dl-jitter"
                type="number"
                min="0"
                step="50"
                className="deck-input font-mono-code tabular-nums"
                value={formJitterMs}
                onChange={(e) => {
                  setFormJitterMs(e.target.value);
                  if (formErrors.jitter) setFormErrors((prev) => ({ ...prev, jitter: null }));
                }}
                aria-invalid={formErrors.jitter ? "true" : "false"}
                aria-describedby={fieldDescribedBy("dl-jitter", true, Boolean(formErrors.jitter))}
                disabled={submitting}
              />
            </Field>
          </div>

          {Number(formConcurrency) > 1 ? (
            <AlertBanner tone="warning" title="高并发风控提醒">
              当前并发数设为 {formConcurrency}（高于推荐值 1）。多文件并发取链与下载更容易触发 115 上游 405/429
              限流或验证码熔断，批量补全建议保持默认并发 = 1。
            </AlertBanner>
          ) : null}
        </form>
      </Drawer>

      {/* 任务文件明细抽屉 */}
      <Drawer
        open={Boolean(detailTask)}
        title={detailTask ? `下载任务明细 · ${detailTask.name}` : "下载任务明细"}
        description="展示每文件断点续传字节进度、expected_sha1 / verified_sha1 校验摘要及冲突原因（仅相对路径，绝不泄露签名直链）。"
        onClose={() => setDetailTask(null)}
        footer={
          <Button variant="secondary" onClick={() => setDetailTask(null)}>
            关闭
          </Button>
        }
      >
        {detailTask ? (
          <div className="flex flex-col gap-4">
            <div className="deck-subpanel flex flex-col gap-2">
              <div className="flex flex-wrap items-center gap-2">
                <Badge tone={downloadTaskStatusBadge(detailTask.status).tone}>
                  {downloadTaskStatusBadge(detailTask.status).label}
                </Badge>
                <Badge tone="neutral">{downloadSourceTypeLabel(detailTask.source_type)}</Badge>
                <Badge tone="neutral">{downloadConflictPolicyLabel(detailTask.conflict_policy)}</Badge>
              </div>
              <div className="deck-small-text deck-text-muted font-mono-code tabular-nums">
                落盘子目录：/downloads{detailTask.dest_subdir ? `/${detailTask.dest_subdir}` : ""} · 进度：
                {formatBytes(detailTask.downloaded_bytes)} / {formatBytes(detailTask.total_bytes)}
              </div>
              <ProgressBar
                value={detailTask.total_bytes > 0 ? detailTask.downloaded_bytes : detailTask.completed_files}
                max={Math.max(1, detailTask.total_bytes > 0 ? detailTask.total_bytes : detailTask.total_files)}
                label="当前任务整体进度"
                tone={detailTask.status === "completed" ? "success" : "primary"}
              />
              {detailTask.error_message ? (
                <div className="deck-small-text deck-text-danger break-words">{detailTask.error_message}</div>
              ) : null}
            </div>

            <form
              className="deck-filter-group"
              onSubmit={(e) => {
                e.preventDefault();
                setItemSearchApplied(itemSearchInput.trim());
                setItemsPage(1);
              }}
            >
              <select
                className="deck-select deck-select-compact deck-select-auto"
                aria-label="按单文件下载状态筛选"
                value={itemStatusFilter}
                onChange={(e) => {
                  setItemStatusFilter(e.target.value);
                  setItemsPage(1);
                }}
              >
                {ITEM_STATUS_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
              <input
                type="search"
                className="deck-input deck-input-compact deck-search-input"
                placeholder="搜索相对路径或文件名…"
                aria-label="搜索下载文件明细"
                value={itemSearchInput}
                onChange={(e) => setItemSearchInput(e.target.value)}
              />
              <Button type="submit" variant="secondary" compact>
                <IconSearch size={16} />
                <span>查询</span>
              </Button>
              <Button
                variant="ghost"
                compact
                loading={itemsLoading}
                onClick={() => void loadDetailItems()}
                aria-label="刷新文件明细"
              >
                <IconRefresh size={16} />
              </Button>
            </form>

            {itemsError ? <AlertBanner tone="danger">{itemsError}</AlertBanner> : null}

            {itemsLoading && items.length === 0 ? (
              <div className="deck-subpanel flex items-center gap-2" role="status" aria-live="polite">
                <span className="deck-spinner" aria-hidden="true" />
                <span className="deck-text-muted">正在加载单文件断点与 SHA-1 校验明细…</span>
              </div>
            ) : items.length === 0 ? (
              <div className="deck-subpanel deck-text-muted">当前筛选条件下无文件明细记录。</div>
            ) : (
              <div className="flex flex-col gap-3">
                {items.map((it) => {
                  const itBadge = downloadItemStatusBadge(it.status);
                  const shaMatched =
                    Boolean(it.expected_sha1 && it.verified_sha1) &&
                    it.expected_sha1?.toUpperCase() === it.verified_sha1?.toUpperCase();
                  return (
                    <article key={it.id} className="deck-subpanel flex flex-col gap-2">
                      <div className="flex flex-wrap items-start justify-between gap-2">
                        <div className="deck-path-code font-medium flex-1 min-w-0">{it.rel_path}</div>
                        <Badge tone={itBadge.tone}>{itBadge.label}</Badge>
                      </div>

                      {it.final_rel_path && it.final_rel_path !== it.rel_path ? (
                        <div className="deck-small-text deck-text-muted deck-path-code">
                          落盘路径：{it.final_rel_path}
                        </div>
                      ) : null}

                      <ProgressBar
                        value={it.downloaded_bytes}
                        max={Math.max(1, it.expected_size)}
                        label={`${it.file_name} 断点进度`}
                        tone={
                          it.status === "completed" || it.status === "skipped_verified"
                            ? "success"
                            : it.status === "failed"
                              ? "danger"
                              : it.status === "conflict"
                                ? "warning"
                                : "primary"
                        }
                      />

                      <div className="flex flex-wrap items-center justify-between gap-2 deck-small-text deck-text-muted font-mono-code tabular-nums">
                        <span>
                          断点：{formatBytes(it.downloaded_bytes)} / {formatBytes(it.expected_size)}
                        </span>
                        <span>尝试次数：{it.attempts}</span>
                      </div>

                      <div className="flex flex-col gap-1 deck-small-text font-mono-code">
                        <div className="flex flex-wrap items-center gap-1">
                          <span className="deck-text-muted">预期 SHA-1：</span>
                          <span>{it.expected_sha1 ? `${it.expected_sha1.slice(0, 16)}…` : "—"}</span>
                          {it.expected_sha1 ? (
                            <CopyButton
                              value={it.expected_sha1}
                              label="复制"
                              ariaLabel={`复制 ${it.file_name} 的预期 SHA-1`}
                            />
                          ) : null}
                        </div>
                        <div className="flex flex-wrap items-center gap-1">
                          <span className="deck-text-muted">实算 SHA-1：</span>
                          <span>{it.verified_sha1 ? `${it.verified_sha1.slice(0, 16)}…` : "—"}</span>
                          {it.verified_sha1 ? (
                            <CopyButton
                              value={it.verified_sha1}
                              label="复制"
                              ariaLabel={`复制 ${it.file_name} 的实算 SHA-1`}
                            />
                          ) : null}
                          {shaMatched ? <Badge tone="success">SHA-1 一致</Badge> : null}
                        </div>
                      </div>

                      {it.conflict_reason ? (
                        <div className="deck-small-text deck-text-warning break-words">
                          冲突说明：{it.conflict_reason}
                        </div>
                      ) : null}
                      {it.last_error ? (
                        <div className="deck-small-text deck-text-danger break-words">错误信息：{it.last_error}</div>
                      ) : null}
                    </article>
                  );
                })}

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
              </div>
            )}
          </div>
        ) : null}
      </Drawer>

      {/* 删除非运行态本地下载记录确认弹层 */}
      <ConfirmDialog
        open={Boolean(deleteTarget)}
        title={`删除本地下载记录「${deleteTarget?.name ?? ""}」`}
        description="仅删除本地 SQLite 中的下载任务与文件队列记录，绝不删除已校验落盘的文件，也绝不触碰 115 云端文件。"
        confirmLabel="删除本地记录"
        danger
        loading={deleting}
        onCancel={() => {
          setDeleteTarget(null);
          setDeleteCleanupPart(false);
        }}
        onConfirm={() => void handleConfirmDelete()}
      >
        <div className="flex flex-col gap-3">
          <p className="m-0">
            此操作仅移除 115Deck 数据库中的本地任务历史，<strong>不会删除</strong>已落盘的完整文件，也
            <strong>绝不删除</strong> 115 云端文件。
          </p>
          <label className="deck-check-label">
            <input
              type="checkbox"
              className="deck-checkbox"
              checked={deleteCleanupPart}
              onChange={(e) => setDeleteCleanupPart(e.target.checked)}
              disabled={deleting}
            />
            <span>同时清理该任务遗留的未完成 .115deck.part 临时断点文件</span>
          </label>
        </div>
      </ConfirmDialog>

      <RemoteDirPickerModal
        open={dirPickerOpen}
        accountId={formAccountId}
        initialCid={formRemoteCid}
        initialPathDisplay={formRemoteDisplay}
        onClose={() => setDirPickerOpen(false)}
        onSelect={(cid, display) => {
          setFormRemoteCid(cid);
          setFormRemoteDisplay(display);
          if (formErrors.remoteCid) setFormErrors((prev) => ({ ...prev, remoteCid: null }));
        }}
      />

      <RemoteFilePickerModal
        open={filePickerOpen}
        accountId={formAccountId}
        onClose={() => setFilePickerOpen(false)}
        onSelectFile={(f) => {
          setFormPickCode(f.pick_code);
          setFormFileId(f.file_id);
          setFormFileName(f.file_name);
          setFormRemotePath(f.remote_path);
          setFormExpectedSize(f.expected_size > 0 ? String(f.expected_size) : "");
          setFormExpectedSha1(f.expected_sha1);
          setFormErrors((prev) => ({ ...prev, pickCode: null, fileName: null, expectedSha1: null }));
        }}
      />
    </section>
  );
}
