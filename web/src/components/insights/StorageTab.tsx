import { Fragment, useCallback, useEffect, useRef, useState } from "react";
import {
  api,
  type StorageDuplicatesPage,
  type StorageOverview,
  type StorageTemperatureResult,
  type StorageTopDirsResult,
  type StorageTypeBreakdownResult,
} from "../../api";
import { useLiveStream } from "../../sse";
import {
  formatBytes,
  formatChannelName,
  formatDateTime,
  formatPercent,
  snapshotStrategyLabel,
  storageCategoryLabel,
  temperatureBucketLabel,
} from "../../utils/format";
import {
  IconChevronDown,
  IconChevronRight,
  IconDatabase,
  IconFolder,
  IconSearch,
  IconShield,
} from "../Icons";
import { RemoteDirPickerModal } from "../RemoteDirPickerModal";
import { AlertBanner, Badge, Button, CopyButton, EmptyState, Pagination } from "../ui";

interface DirCrumb {
  cid: string;
  name: string;
}

const DUP_MIN_SIZE_OPTIONS: ReadonlyArray<{ label: string; bytes: number }> = [
  { label: "全部非空文件 (>= 1 B)", bytes: 1 },
  { label: ">= 1 MiB", bytes: 1024 * 1024 },
  { label: ">= 10 MiB", bytes: 10 * 1024 * 1024 },
  { label: ">= 100 MiB", bytes: 100 * 1024 * 1024 },
  { label: ">= 1 GiB", bytes: 1024 * 1024 * 1024 },
];

const CHART_FILL_CLASSES = [
  "deck-chart-fill-1",
  "deck-chart-fill-2",
  "deck-chart-fill-3",
  "deck-chart-fill-4",
  "deck-chart-fill-5",
  "deck-chart-fill-6",
] as const;

function chartFillClass(index: number): string {
  return CHART_FILL_CLASSES[index % CHART_FILL_CLASSES.length];
}

export function StorageTab({
  selectedAccountId,
  initialRootCid,
  refreshSignal,
  onJumpToSnapshots,
}: {
  selectedAccountId: string;
  initialRootCid?: string;
  refreshSignal: number;
  onJumpToSnapshots: () => void;
}) {
  const stream = useLiveStream();

  // 分析子树范围（默认全盘根目录 "0"）
  const [rootCid, setRootCid] = useState(initialRootCid || "0");
  const [rootDisplay, setRootDisplay] = useState(initialRootCid && initialRootCid !== "0" ? `CID: ${initialRootCid}` : "/");
  const [dirPickerOpen, setDirPickerOpen] = useState(false);

  // 总览、类别、冷热数据
  const [overview, setOverview] = useState<StorageOverview | null>(null);
  const [typesData, setTypesData] = useState<StorageTypeBreakdownResult | null>(null);
  const [tempData, setTempData] = useState<StorageTemperatureResult | null>(null);
  const [summaryLoading, setSummaryLoading] = useState(false);
  const [summaryError, setSummaryError] = useState<string | null>(null);

  // 目录容量 Top-N 与下钻面包屑
  const [dirCrumbs, setDirCrumbs] = useState<DirCrumb[]>([{ cid: initialRootCid || "0", name: "/" }]);
  const [dirMaxDepth, setDirMaxDepth] = useState(2);
  const [dirLimit, setDirLimit] = useState(20);
  const [topDirs, setTopDirs] = useState<StorageTopDirsResult | null>(null);
  const [topDirsLoading, setTopDirsLoading] = useState(false);
  const [topDirsError, setTopDirsError] = useState<string | null>(null);

  // SHA-1 重复文件分组列表
  const [dupSearchInput, setDupSearchInput] = useState("");
  const [dupSearchApplied, setDupSearchApplied] = useState("");
  const [dupMinSize, setDupMinSize] = useState(1);
  const [dupPage, setDupPage] = useState(1);
  const [dupPageSize, setDupPageSize] = useState(20);
  const [dupData, setDupData] = useState<StorageDuplicatesPage | null>(null);
  const [dupLoading, setDupLoading] = useState(false);
  const [dupError, setDupError] = useState<string | null>(null);
  const [expandedSha1s, setExpandedSha1s] = useState<Record<string, boolean>>({});

  // 当从快照列表跳转并指定 rootCid 时同步分析范围
  useEffect(() => {
    if (!initialRootCid) return;
    setRootCid(initialRootCid);
    const label = initialRootCid === "0" ? "/" : `CID: ${initialRootCid}`;
    setRootDisplay(label);
    setDirCrumbs([{ cid: initialRootCid, name: label }]);
    setDupPage(1);
  }, [initialRootCid]);

  // 切换账号时重置下钻面包屑与范围
  const prevAccountRef = useRef(selectedAccountId);
  useEffect(() => {
    if (prevAccountRef.current !== selectedAccountId) {
      prevAccountRef.current = selectedAccountId;
      setRootCid("0");
      setRootDisplay("/");
      setDirCrumbs([{ cid: "0", name: "/" }]);
      setDupPage(1);
      setExpandedSha1s({});
    }
  }, [selectedAccountId]);

  const currentParentCid = dirCrumbs[dirCrumbs.length - 1]?.cid ?? rootCid;

  const loadSummaryAndBreakdowns = useCallback(async () => {
    if (!selectedAccountId) {
      setOverview(null);
      setTypesData(null);
      setTempData(null);
      return;
    }
    setSummaryLoading(true);
    setSummaryError(null);
    try {
      const [ov, ty, tp] = await Promise.all([
        api.getStorageOverview({
          account_id: selectedAccountId,
          root_cid: rootCid,
          min_duplicate_size: dupMinSize,
        }),
        api.getStorageTypes({
          account_id: selectedAccountId,
          root_cid: rootCid,
          ext_limit: 12,
        }),
        api.getStorageTemperature({
          account_id: selectedAccountId,
          root_cid: rootCid,
        }),
      ]);
      setOverview(ov);
      setTypesData(ty);
      setTempData(tp);
    } catch (err) {
      setSummaryError(err instanceof Error ? err.message : "加载离线空间洞察失败");
    } finally {
      setSummaryLoading(false);
    }
  }, [selectedAccountId, rootCid, dupMinSize]);

  const loadTopDirs = useCallback(async () => {
    if (!selectedAccountId) {
      setTopDirs(null);
      return;
    }
    setTopDirsLoading(true);
    setTopDirsError(null);
    try {
      const res = await api.getStorageTopDirs({
        account_id: selectedAccountId,
        root_cid: rootCid,
        parent_cid: currentParentCid,
        max_depth: dirMaxDepth,
        limit: dirLimit,
      });
      setTopDirs(res);
    } catch (err) {
      setTopDirsError(err instanceof Error ? err.message : "加载目录容量排行失败");
    } finally {
      setTopDirsLoading(false);
    }
  }, [selectedAccountId, rootCid, currentParentCid, dirMaxDepth, dirLimit]);

  const loadDuplicates = useCallback(async () => {
    if (!selectedAccountId) {
      setDupData(null);
      return;
    }
    setDupLoading(true);
    setDupError(null);
    try {
      const res = await api.listStorageDuplicates({
        account_id: selectedAccountId,
        root_cid: rootCid,
        search: dupSearchApplied || undefined,
        min_size: dupMinSize,
        page: dupPage,
        page_size: dupPageSize,
      });
      setDupData(res);
    } catch (err) {
      setDupError(err instanceof Error ? err.message : "加载 SHA-1 重复文件分组失败");
    } finally {
      setDupLoading(false);
    }
  }, [selectedAccountId, rootCid, dupSearchApplied, dupMinSize, dupPage, dupPageSize]);

  useEffect(() => {
    void loadSummaryAndBreakdowns();
  }, [loadSummaryAndBreakdowns, refreshSignal]);

  useEffect(() => {
    void loadTopDirs();
  }, [loadTopDirs, refreshSignal]);

  useEffect(() => {
    void loadDuplicates();
  }, [loadDuplicates, refreshSignal]);

  const refreshRef = useRef({ loadSummaryAndBreakdowns, loadTopDirs, loadDuplicates });
  refreshRef.current = { loadSummaryAndBreakdowns, loadTopDirs, loadDuplicates };

  useEffect(() => {
    if (stream.insightsVersion === 0) return;
    void refreshRef.current.loadSummaryAndBreakdowns();
    void refreshRef.current.loadTopDirs();
    void refreshRef.current.loadDuplicates();
  }, [stream.insightsVersion]);

  const drillIntoDir = (fileId: string, name: string) => {
    setDirCrumbs((prev) => {
      if (prev[prev.length - 1]?.cid === fileId) return prev;
      return [...prev, { cid: fileId, name }];
    });
  };

  const jumpDirCrumb = (idx: number) => {
    setDirCrumbs((prev) => prev.slice(0, idx + 1));
  };

  const toggleGroupExpand = (sha1: string) => {
    setExpandedSha1s((prev) => ({ ...prev, [sha1]: !prev[sha1] }));
  };

  if (!selectedAccountId) {
    return (
      <section
        id="insights-panel-storage"
        role="tabpanel"
        aria-labelledby="insights-tab-storage"
        className="flex flex-col gap-4"
      >
        <EmptyState
          icon={<IconDatabase size={32} />}
          title="请先选择 115 账号"
          description="查重与空间洞察基于选定账号的本地云端元数据快照缓存进行零流量离线分析。"
        />
      </section>
    );
  }

  const hasCachedData = Boolean(overview && (overview.total_files > 0 || overview.total_dirs > 0));

  return (
    <section
      id="insights-panel-storage"
      role="tabpanel"
      aria-labelledby="insights-tab-storage"
      className="flex flex-col gap-5"
    >
      {/* 醒目云端只读审计提示横幅（严守云端零删改红线） */}
      <AlertBanner tone="info" title="云端只读审计模式 · 零下载流量离线分析">
        本页全部 SHA-1 查重、目录容量排行、文件类别与冷热分布统计均直接读取本地 SQLite{" "}
        <span className="font-mono-code">remote_tree_cache</span> 元数据缓存，不产生任何 115 网络请求或下载流量。115Deck 恪守云端只读审计红线，此处不提供任何删除、移动、覆盖或重命名云端文件的操作。
      </AlertBanner>

      {/* 子树分析范围工具栏 */}
      <div className="deck-toolbar">
        <div className="deck-filter-group">
          <span className="deck-label whitespace-nowrap">分析子树范围：</span>
          <span className="font-mono-code deck-small-text px-2 py-1 rounded border border-[var(--color-border)] bg-[var(--color-surface)]">
            {rootDisplay}（CID: {rootCid}）
          </span>
          <Button variant="secondary" compact onClick={() => setDirPickerOpen(true)}>
            <IconFolder size={16} />
            <span>切换分析目录</span>
          </Button>
          {rootCid !== "0" ? (
            <Button
              variant="ghost"
              compact
              onClick={() => {
                setRootCid("0");
                setRootDisplay("/");
                setDirCrumbs([{ cid: "0", name: "/" }]);
                setDupPage(1);
              }}
            >
              回到全盘 (/)
            </Button>
          ) : null}
        </div>
        {overview?.snapshot_finished_at ? (
          <div className="flex flex-wrap items-center gap-2 deck-small-text deck-text-muted">
            <span>基准快照：{formatDateTime(overview.snapshot_finished_at)}</span>
            {overview.strategy_used ? (
              <Badge tone="neutral">{snapshotStrategyLabel(overview.strategy_used)}</Badge>
            ) : null}
            {overview.channel_used ? (
              <Badge tone="info">{formatChannelName(overview.channel_used)}</Badge>
            ) : null}
          </div>
        ) : null}
      </div>

      {summaryError ? (
        <AlertBanner
          tone="danger"
          title="读取空间洞察总览失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadSummaryAndBreakdowns()}>
              重试
            </Button>
          }
        >
          {summaryError}
        </AlertBanner>
      ) : null}

      {/* 顶部关键指标卡 */}
      <section aria-label="空间与查重关键指标" className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
        <div className="deck-card flex flex-col gap-2">
          <span className="deck-text-muted font-medium">分析范围文件与目录</span>
          <div className="text-2xl font-semibold font-mono-code tabular-nums">
            {summaryLoading && !overview ? "—" : overview?.total_files ?? 0}
          </div>
          <p className="m-0 deck-small-text deck-text-muted tabular-nums">
            包含 {overview?.total_dirs ?? 0} 个目录（统计口径：本地快照缓存）
          </p>
        </div>

        <div className="deck-card flex flex-col gap-2">
          <span className="deck-text-muted font-medium">分析范围总容量</span>
          <div className="text-2xl font-semibold font-mono-code tabular-nums">
            {summaryLoading && !overview ? "—" : formatBytes(overview?.total_bytes)}
          </div>
          <p className="m-0 deck-small-text deck-text-muted">
            基准时间：{overview?.snapshot_finished_at ? formatDateTime(overview.snapshot_finished_at) : "尚未完成快照"}
          </p>
        </div>

        <div className="deck-card flex flex-col gap-2">
          <div className="flex items-center justify-between gap-2">
            <span className="deck-text-muted font-medium">SHA-1 重复文件组</span>
            {(overview?.duplicate_groups ?? 0) > 0 ? (
              <Badge tone="warning">发现冗余</Badge>
            ) : (
              <Badge tone="neutral">无重复</Badge>
            )}
          </div>
          <div className="text-2xl font-semibold font-mono-code tabular-nums">
            {summaryLoading && !overview ? "—" : overview?.duplicate_groups ?? 0}
          </div>
          <p className="m-0 deck-small-text deck-text-muted tabular-nums">
            涉及 {overview?.duplicate_files ?? 0} 个重复副本（不含 0 字节文件）
          </p>
        </div>

        <div className="deck-card flex flex-col gap-2">
          <span className="deck-text-muted font-medium">可回收冗余空间</span>
          <div
            className={`text-2xl font-semibold font-mono-code tabular-nums ${
              (overview?.reclaimable_bytes ?? 0) > 0 ? "deck-text-warning" : ""
            }`}
          >
            {summaryLoading && !overview ? "—" : formatBytes(overview?.reclaimable_bytes)}
          </div>
          <p className="m-0 deck-small-text deck-text-muted">按每组保留 1 份计算 · 需在 115 官方客户端人工清理</p>
        </div>
      </section>

      {!summaryLoading && overview && !hasCachedData ? (
        <EmptyState
          icon={<IconDatabase size={32} />}
          title="当前账号尚未采集云端目录树快照"
          description="请先前往「云端快照」标签页发起一次零下载流量的元数据快照扫描，完成后即可离线查看全部 SHA-1 重复文件、目录容量排行与冷热分布。"
          action={
            <Button variant="primary" onClick={onJumpToSnapshots}>
              前往采集云端快照
            </Button>
          }
        />
      ) : (
        <>
          {/* 目录容量 Top-N 层级聚合（支持点击下钻与面包屑返回） */}
          <section className="deck-card flex flex-col gap-4" aria-labelledby="storage-topdirs-heading">
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div>
                <h2 id="storage-topdirs-heading" className="deck-section-title">
                  目录容量 Top-N 层级聚合
                </h2>
                <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                  自底向上递归聚合子树容量；点击任意目录可逐层下钻查看内部大目录分布。
                </p>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <label className="inline-flex items-center gap-1.5 deck-small-text">
                  <span className="deck-text-muted">展示深度</span>
                  <select
                    className="deck-select deck-select-compact deck-select-auto"
                    aria-label="目录聚合展示深度"
                    value={dirMaxDepth}
                    onChange={(e) => setDirMaxDepth(Number(e.target.value))}
                  >
                    <option value={1}>1 层直属子目录</option>
                    <option value={2}>2 层目录</option>
                    <option value={3}>3 层目录</option>
                  </select>
                </label>
                <label className="inline-flex items-center gap-1.5 deck-small-text">
                  <span className="deck-text-muted">条数</span>
                  <select
                    className="deck-select deck-select-compact deck-select-auto"
                    aria-label="目录排行展示条数"
                    value={dirLimit}
                    onChange={(e) => setDirLimit(Number(e.target.value))}
                  >
                    <option value={10}>Top 10</option>
                    <option value={20}>Top 20</option>
                    <option value={50}>Top 50</option>
                  </select>
                </label>
              </div>
            </div>

            {/* 仅在已发生多层下钻时显示局部目录面包屑 */}
            {dirCrumbs.length > 1 ? (
              <nav aria-label="目录容量下钻路径" className="flex flex-wrap items-center gap-1">
                {dirCrumbs.map((crumb, idx) => (
                  <span key={`${crumb.cid}-${idx}`} className="inline-flex items-center gap-1">
                    {idx > 0 ? <IconChevronRight size={16} className="deck-text-muted" /> : null}
                    <Button
                      variant={idx === dirCrumbs.length - 1 ? "secondary" : "ghost"}
                      compact
                      onClick={() => jumpDirCrumb(idx)}
                      aria-current={idx === dirCrumbs.length - 1 ? "location" : undefined}
                    >
                      {crumb.name}
                    </Button>
                  </span>
                ))}
              </nav>
            ) : null}

            {topDirsError ? (
              <AlertBanner
                tone="danger"
                title="目录容量统计加载失败"
                actions={
                  <Button variant="secondary" compact onClick={() => void loadTopDirs()}>
                    重试
                  </Button>
                }
              >
                {topDirsError}
              </AlertBanner>
            ) : topDirsLoading && !topDirs ? (
              <div className="flex items-center gap-2 py-3" role="status">
                <span className="deck-spinner" aria-hidden="true" />
                <span className="deck-text-muted">正在聚合目录容量…</span>
              </div>
            ) : !topDirs || (topDirs.dirs ?? []).length === 0 ? (
              <div className="deck-subpanel deck-text-muted">
                当前目录层级下无更多子目录（本层总容量：{formatBytes(topDirs?.parent_total_bytes ?? 0)}）。
              </div>
            ) : (
              <div className="deck-table-wrap">
                <table className="deck-table">
                  <caption className="deck-table-caption-sr">云端目录容量 Top-N 排行表</caption>
                  <thead>
                    <tr>
                      <th scope="col">目录路径（点击下钻）</th>
                      <th scope="col" className="num">
                        子树总容量
                      </th>
                      <th scope="col" className="num">
                        直属文件容量
                      </th>
                      <th scope="col" className="num">
                        文件 / 子目录
                      </th>
                      <th scope="col">占比（相对分析范围）</th>
                    </tr>
                  </thead>
                  <tbody>
                    {(topDirs.dirs ?? []).map((dir) => {
                      const pct = Math.max(0, Math.min(100, Math.round(dir.share_ratio * 100)));
                      return (
                        <tr key={dir.file_id}>
                          <td>
                            <button
                              type="button"
                              className="deck-btn deck-btn-ghost deck-btn-compact justify-start max-w-full text-left"
                              onClick={() => drillIntoDir(dir.file_id, dir.name || dir.rel_path)}
                            >
                              <IconFolder size={16} />
                              <span className="font-mono-code break-all">{dir.rel_path || dir.name}</span>
                            </button>
                          </td>
                          <td className="num font-mono-code font-medium">{formatBytes(dir.total_bytes)}</td>
                          <td className="num font-mono-code deck-text-muted">{formatBytes(dir.direct_bytes)}</td>
                          <td className="num font-mono-code">
                            {dir.file_count} / {dir.dir_count}
                          </td>
                          <td className="min-w-[180px]">
                            <div className="flex items-center gap-2">
                              <div className="deck-chart-bar-track flex-1" aria-hidden="true">
                                <div
                                  className="deck-chart-bar-fill deck-chart-fill-1"
                                  style={{ width: `${Math.max(pct, dir.total_bytes > 0 ? 1 : 0)}%` }}
                                />
                              </div>
                              <span className="font-mono-code deck-small-text tabular-nums w-12 text-right">
                                {formatPercent(dir.share_ratio)}
                              </span>
                            </div>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </section>

          {/* 文件类别/扩展名占比 & 修改时间冷热分布并列双栏卡片（小屏自动单栏堆叠） */}
          <div className="grid grid-cols-1 gap-4 xl:grid-cols-2">
            {/* 左栏：文件类别与 Top 扩展名 */}
            <section className="deck-card flex flex-col gap-4" aria-labelledby="storage-types-heading">
              <div>
                <h2 id="storage-types-heading" className="deck-section-title">
                  文件类别与扩展名占比
                </h2>
                <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                  按视频、音频、图片、压缩包、文档、镜像文件与其他 7 大类别聚合容量分布。
                </p>
              </div>

              {typesData && (typesData.categories ?? []).length > 0 ? (
                <>
                  <ul className="m-0 p-0 list-none flex flex-col gap-3">
                    {typesData.categories.map((cat, idx) => {
                      const pct = Math.max(0, Math.min(100, Math.round(cat.share_ratio * 100)));
                      const fill = chartFillClass(idx);
                      return (
                        <li key={cat.category} className="flex flex-col gap-1">
                          <div className="flex flex-wrap items-baseline justify-between gap-2">
                            <span className="inline-flex items-center gap-2 font-medium">
                              <span className={`deck-chart-swatch ${fill}`} aria-hidden="true" />
                              <span>{storageCategoryLabel(cat.category)}</span>
                            </span>
                            <span className="deck-small-text font-mono-code tabular-nums">
                              {formatBytes(cat.total_bytes)} · {cat.file_count} 文件 · {formatPercent(cat.share_ratio)}
                            </span>
                          </div>
                          <div className="deck-chart-bar-track" aria-hidden="true">
                            <div
                              className={`deck-chart-bar-fill ${fill}`}
                              style={{ width: `${Math.max(pct, cat.total_bytes > 0 ? 1 : 0)}%` }}
                            />
                          </div>
                        </li>
                      );
                    })}
                  </ul>

                  {(typesData.extensions ?? []).length > 0 ? (
                    <div className="flex flex-col gap-2 pt-2 border-t border-[var(--color-border)]">
                      <h3 className="deck-card-title">Top 扩展名容量排行</h3>
                      <div className="deck-table-wrap">
                        <table className="deck-table">
                          <caption className="deck-table-caption-sr">Top 扩展名容量占比列表</caption>
                          <thead>
                            <tr>
                              <th scope="col">扩展名</th>
                              <th scope="col">归属类别</th>
                              <th scope="col" className="num">
                                文件数
                              </th>
                              <th scope="col" className="num">
                                容量
                              </th>
                              <th scope="col" className="num">
                                占比
                              </th>
                            </tr>
                          </thead>
                          <tbody>
                            {typesData.extensions.map((ext) => (
                              <tr key={`${ext.ext}-${ext.category}`}>
                                <td className="font-mono-code font-medium">{ext.ext ? `.${ext.ext}` : "（无扩展名）"}</td>
                                <td>
                                  <Badge tone="neutral">{storageCategoryLabel(ext.category)}</Badge>
                                </td>
                                <td className="num font-mono-code">{ext.file_count}</td>
                                <td className="num font-mono-code">{formatBytes(ext.total_bytes)}</td>
                                <td className="num font-mono-code">{formatPercent(ext.share_ratio)}</td>
                              </tr>
                            ))}
                          </tbody>
                        </table>
                      </div>
                    </div>
                  ) : null}
                </>
              ) : (
                <div className="deck-subpanel deck-text-muted">暂无文件类别分布数据。</div>
              )}
            </section>

            {/* 右栏：修改时间冷热分布 */}
            <section className="deck-card flex flex-col gap-4" aria-labelledby="storage-temp-heading">
              <div>
                <h2 id="storage-temp-heading" className="deck-section-title">
                  修改时间冷热分布
                </h2>
                <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                  按云端文件修改时间划分 6 档冷热区间
                  {tempData?.reference_at ? `（基准参考时间：${formatDateTime(tempData.reference_at)}）` : ""}。
                </p>
              </div>

              {tempData && (tempData.buckets ?? []).length > 0 ? (
                <ul className="m-0 p-0 list-none flex flex-col gap-3">
                  {tempData.buckets.map((bucket, idx) => {
                    const pct = Math.max(0, Math.min(100, Math.round(bucket.share_ratio * 100)));
                    const fill = chartFillClass(idx);
                    return (
                      <li key={bucket.bucket} className="flex flex-col gap-1">
                        <div className="flex flex-wrap items-baseline justify-between gap-2">
                          <span className="inline-flex items-center gap-2 font-medium">
                            <span className={`deck-chart-swatch ${fill}`} aria-hidden="true" />
                            <span>{temperatureBucketLabel(bucket.bucket, bucket.label)}</span>
                          </span>
                          <span className="deck-small-text font-mono-code tabular-nums">
                            {formatBytes(bucket.total_bytes)} · {bucket.file_count} 文件 ·{" "}
                            {formatPercent(bucket.share_ratio)}
                          </span>
                        </div>
                        <div className="deck-chart-bar-track" aria-hidden="true">
                          <div
                            className={`deck-chart-bar-fill ${fill}`}
                            style={{ width: `${Math.max(pct, bucket.total_bytes > 0 ? 1 : 0)}%` }}
                          />
                        </div>
                      </li>
                    );
                  })}
                </ul>
              ) : (
                <div className="deck-subpanel deck-text-muted">暂无修改时间冷热分布数据。</div>
              )}

              <div className="deck-subpanel deck-small-text deck-text-muted mt-auto flex items-start gap-2">
                <IconShield size={16} className="shrink-0 mt-0.5" />
                <span>
                  所有统计基于快照元数据中的云端修改时间（<span className="font-mono-code">remote_updated_at</span>），用于辅助识别可归档冷数据与活跃热数据，绝不触碰云端文件。
                </span>
              </div>
            </section>
          </div>

          {/* 按 SHA-1 重复文件分组列表（严格只读，展开查看副本路径与 PickCode） */}
          <section className="deck-card flex flex-col gap-4" aria-labelledby="storage-dups-heading">
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div>
                <h2 id="storage-dups-heading" className="deck-section-title">
                  按 SHA-1 重复文件分组（纯只读排查）
                </h2>
                <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                  按可回收冗余空间降序排列；展开每组可核对全部副本路径与 PickCode，本系统绝不提供云端删改操作。
                </p>
              </div>
              {dupData ? (
                <div className="flex flex-wrap items-center gap-2 deck-small-text">
                  <Badge tone="neutral">命中 {dupData.total_groups} 组</Badge>
                  <Badge tone={dupData.total_reclaimable_bytes > 0 ? "warning" : "neutral"}>
                    筛选范围内可回收：{formatBytes(dupData.total_reclaimable_bytes)}
                  </Badge>
                </div>
              ) : null}
            </div>

            <div className="deck-toolbar">
              <form
                className="deck-filter-group"
                onSubmit={(e) => {
                  e.preventDefault();
                  setDupSearchApplied(dupSearchInput.trim());
                  setDupPage(1);
                }}
              >
                <select
                  className="deck-select deck-select-compact deck-select-auto"
                  aria-label="重复文件最小体积筛选"
                  value={dupMinSize}
                  onChange={(e) => {
                    setDupMinSize(Number(e.target.value));
                    setDupPage(1);
                  }}
                >
                  {DUP_MIN_SIZE_OPTIONS.map((opt) => (
                    <option key={opt.bytes} value={opt.bytes}>
                      {opt.label}
                    </option>
                  ))}
                </select>

                <input
                  type="search"
                  className="deck-input deck-input-compact deck-search-input"
                  placeholder="按文件名或相对路径搜索重复副本…"
                  aria-label="搜索重复文件"
                  value={dupSearchInput}
                  onChange={(e) => setDupSearchInput(e.target.value)}
                />

                <Button type="submit" variant="secondary" compact>
                  <IconSearch size={16} />
                  <span>筛选</span>
                </Button>

                {dupSearchApplied || dupMinSize !== 1 ? (
                  <Button
                    variant="ghost"
                    compact
                    onClick={() => {
                      setDupSearchInput("");
                      setDupSearchApplied("");
                      setDupMinSize(1);
                      setDupPage(1);
                    }}
                  >
                    重置筛选
                  </Button>
                ) : null}
              </form>
            </div>

            {dupError ? (
              <AlertBanner
                tone="danger"
                title="加载重复文件列表失败"
                actions={
                  <Button variant="secondary" compact onClick={() => void loadDuplicates()}>
                    重试
                  </Button>
                }
              >
                {dupError}
              </AlertBanner>
            ) : dupLoading && !dupData ? (
              <div className="flex items-center gap-2 py-3" role="status">
                <span className="deck-spinner" aria-hidden="true" />
                <span className="deck-text-muted">正在分析 SHA-1 重复文件分组…</span>
              </div>
            ) : !dupData || (dupData.groups ?? []).length === 0 ? (
              <EmptyState
                icon={<IconShield size={32} />}
                title={dupSearchApplied || dupMinSize > 1 ? "当前筛选下无匹配重复文件组" : "未发现重复文件"}
                description={
                  dupSearchApplied || dupMinSize > 1
                    ? "可调低最小体积门槛或清空路径关键词重新查询。"
                    : "分析范围内的云端快照缓存中未检出同 SHA-1 多副本文件。"
                }
              />
            ) : (
              <>
                <div className="deck-table-wrap">
                  <table className="deck-table">
                    <caption className="deck-table-caption-sr">按 SHA-1 聚合的云端重复文件分组列表</caption>
                    <thead>
                      <tr>
                        <th scope="col">SHA-1 摘要</th>
                        <th scope="col" className="num">
                          单文件体积
                        </th>
                        <th scope="col" className="num">
                          重复份数
                        </th>
                        <th scope="col" className="num">
                          可回收冗余
                        </th>
                        <th scope="col" className="num">
                          副本明细（只读）
                        </th>
                      </tr>
                    </thead>
                    <tbody>
                      {dupData.groups.map((grp) => {
                        const expanded = Boolean(expandedSha1s[grp.sha1]);
                        return (
                          <Fragment key={grp.sha1}>
                            <tr data-selected={expanded ? "true" : undefined}>
                              <td>
                                <div className="inline-flex items-center gap-2 flex-wrap">
                                  <span className="font-mono-code font-medium" title={grp.sha1}>
                                    {grp.sha1.slice(0, 16)}…
                                  </span>
                                  <CopyButton value={grp.sha1} label="复制 SHA-1" />
                                </div>
                              </td>
                              <td className="num font-mono-code">{formatBytes(grp.file_size)}</td>
                              <td className="num">
                                <Badge tone="warning">{grp.copy_count} 份</Badge>
                              </td>
                              <td className="num font-mono-code font-semibold deck-text-warning">
                                {formatBytes(grp.reclaimable_bytes)}
                              </td>
                              <td className="num">
                                <Button
                                  variant="secondary"
                                  compact
                                  aria-expanded={expanded}
                                  onClick={() => toggleGroupExpand(grp.sha1)}
                                >
                                  {expanded ? <IconChevronDown size={16} /> : <IconChevronRight size={16} />}
                                  <span>{expanded ? "收起副本" : `查看 ${grp.copies?.length ?? grp.copy_count} 个副本`}</span>
                                </Button>
                              </td>
                            </tr>
                            {expanded ? (
                              <tr>
                                <td colSpan={5} className="deck-expand-cell">
                                  <div className="flex flex-col gap-2">
                                    <div className="deck-small-text deck-text-muted">
                                      完整 SHA-1：<span className="font-mono-code break-all">{grp.sha1}</span>
                                    </div>
                                    <div className="deck-table-wrap">
                                      <table className="deck-table">
                                        <caption className="deck-table-caption-sr">
                                          SHA-1 {grp.sha1} 的全部云端副本路径列表
                                        </caption>
                                        <thead>
                                          <tr>
                                            <th scope="col">云端相对路径</th>
                                            <th scope="col">PickCode</th>
                                            <th scope="col">云端修改时间</th>
                                          </tr>
                                        </thead>
                                        <tbody>
                                          {(grp.copies ?? []).map((copy) => (
                                            <tr key={`${copy.file_id}-${copy.rel_path}`}>
                                              <td className="deck-path-code">{copy.rel_path || copy.name}</td>
                                              <td>
                                                {copy.pick_code ? (
                                                  <div className="inline-flex items-center gap-1">
                                                    <span className="font-mono-code deck-small-text">
                                                      {copy.pick_code}
                                                    </span>
                                                    <CopyButton value={copy.pick_code} label="复制 PickCode" />
                                                  </div>
                                                ) : (
                                                  <span className="deck-text-muted">—</span>
                                                )}
                                              </td>
                                              <td className="deck-small-text deck-text-muted font-mono-code whitespace-nowrap">
                                                {formatDateTime(copy.remote_updated_at)}
                                              </td>
                                            </tr>
                                          ))}
                                        </tbody>
                                      </table>
                                    </div>
                                  </div>
                                </td>
                              </tr>
                            ) : null}
                          </Fragment>
                        );
                      })}
                    </tbody>
                  </table>
                </div>

                <Pagination
                  page={dupPage}
                  pageSize={dupPageSize}
                  total={dupData.total_groups}
                  loading={dupLoading}
                  onPageChange={setDupPage}
                  onPageSizeChange={(size) => {
                    setDupPageSize(size);
                    setDupPage(1);
                  }}
                />
              </>
            )}
          </section>
        </>
      )}

      <RemoteDirPickerModal
        open={dirPickerOpen}
        accountId={selectedAccountId}
        initialCid={rootCid}
        initialPathDisplay={rootDisplay}
        onClose={() => setDirPickerOpen(false)}
        onSelect={(cid, display) => {
          setRootCid(cid);
          setRootDisplay(display || "/");
          setDirCrumbs([{ cid, name: display || "/" }]);
          setDupPage(1);
        }}
      />
    </section>
  );
}
