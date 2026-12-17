import { useCallback, useEffect, useState } from "react";
import { api, type DirEntry } from "../api";
import { formatChannelName, formatDateTime } from "../utils/format";
import { IconChevronRight, IconFolder, IconRefresh } from "./Icons";
import { Modal } from "./Overlay";
import { AlertBanner, Badge, Button, Field } from "./ui";

interface BreadcrumbItem {
  cid: string;
  name: string;
}

export function RemoteDirPickerModal({
  open,
  accountId,
  initialCid,
  initialPathDisplay,
  onClose,
  onSelect,
}: {
  open: boolean;
  accountId: string;
  initialCid: string;
  initialPathDisplay: string;
  onClose: () => void;
  onSelect: (cid: string, pathDisplay: string) => void;
}) {
  const [crumbs, setCrumbs] = useState<BreadcrumbItem[]>([{ cid: "0", name: "根目录" }]);
  const [entries, setEntries] = useState<DirEntry[]>([]);
  const [loading, setLoading] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [hasMore, setHasMore] = useState(false);
  const [offset, setOffset] = useState(0);
  const [channelUsed, setChannelUsed] = useState<string>("");
  const [manualCid, setManualCid] = useState(initialCid || "0");
  const [manualDisplay, setManualDisplay] = useState(initialPathDisplay || "/");

  const currentCrumb = crumbs[crumbs.length - 1];
  const currentPath =
    crumbs.length <= 1
      ? "/"
      : "/" +
        crumbs
          .slice(1)
          .map((c) => c.name)
          .join("/");

  const loadDir = useCallback(
    async (cid: string, nextOffset = 0, append = false) => {
      if (!accountId) return;
      if (append) {
        setLoadingMore(true);
      } else {
        setLoading(true);
      }
      setError(null);
      try {
        const res = await api.listAccountDirs(accountId, cid, nextOffset, 200, true);
        const dirs = (res.entries ?? []).filter((item) => item.is_dir);
        setEntries((prev) => (append ? [...prev, ...dirs] : dirs));
        setHasMore(Boolean(res.has_more));
        setOffset(nextOffset + (res.entries?.length ?? 0));
        setChannelUsed(res.channel_used ?? "");
      } catch (err) {
        setError(err instanceof Error ? err.message : "无法读取 115 远端目录");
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
    setManualCid(initialCid || "0");
    setManualDisplay(initialPathDisplay || "/");
    if (accountId) {
      void loadDir("0", 0, false);
    }
  }, [open, accountId, initialCid, initialPathDisplay, loadDir]);

  const enterDir = (entry: DirEntry) => {
    const nextCrumbs = [...crumbs, { cid: entry.file_id, name: entry.name }];
    setCrumbs(nextCrumbs);
    setManualCid(entry.file_id);
    setManualDisplay(
      "/" +
        nextCrumbs
          .slice(1)
          .map((c) => c.name)
          .join("/")
    );
    void loadDir(entry.file_id, 0, false);
  };

  const jumpCrumb = (idx: number) => {
    const nextCrumbs = crumbs.slice(0, idx + 1);
    const target = nextCrumbs[nextCrumbs.length - 1];
    setCrumbs(nextCrumbs);
    setManualCid(target.cid);
    setManualDisplay(
      nextCrumbs.length <= 1
        ? "/"
        : "/" +
            nextCrumbs
              .slice(1)
              .map((c) => c.name)
              .join("/")
    );
    void loadDir(target.cid, 0, false);
  };

  return (
    <Modal
      open={open}
      large
      title="选择 115 远端目标目录"
      description="逐级浏览所选 115 账号的云端目录；如账号暂未在线，也可在下方直接输入目标 CID。"
      onClose={onClose}
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            取消
          </Button>
          <Button
            variant="primary"
            onClick={() => {
              const cid = manualCid.trim() || currentCrumb.cid || "0";
              const display = manualDisplay.trim() || currentPath;
              onSelect(cid, display);
              onClose();
            }}
          >
            选择当前目录（CID: {manualCid.trim() || currentCrumb.cid}）
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <nav aria-label="115 远端目录路径" className="flex flex-wrap items-center gap-1 min-w-0">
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
              onClick={() => void loadDir(currentCrumb.cid, 0, false)}
            >
              <IconRefresh size={16} />
              <span>刷新</span>
            </Button>
          </div>
        </div>

        {!accountId ? (
          <AlertBanner tone="warning" title="尚未选择 115 账号">
            请先在同步任务表单中选择目标 115 账号，再浏览远端目录。
          </AlertBanner>
        ) : error ? (
          <AlertBanner
            tone="danger"
            title="目录列举失败"
            actions={
              <Button variant="secondary" compact onClick={() => void loadDir(currentCrumb.cid, 0, false)}>
                重试
              </Button>
            }
          >
            {error}
          </AlertBanner>
        ) : loading && entries.length === 0 ? (
          <div className="deck-subpanel flex items-center gap-2" role="status" aria-live="polite">
            <span className="deck-spinner" aria-hidden="true" />
            <span className="deck-text-muted">正在从 115 拉取子目录…</span>
          </div>
        ) : entries.length === 0 ? (
          <div className="deck-subpanel deck-text-muted">
            当前目录（<span className="font-mono-code">{currentPath}</span>，CID:
            <span className="font-mono-code"> {currentCrumb.cid}</span>）下无子目录，可直接点击右下角确认选择此目录。
          </div>
        ) : (
          <div className="deck-table-wrap">
            <table className="deck-table">
              <caption className="deck-table-caption-sr">115 远端目录列表</caption>
              <thead>
                <tr>
                  <th scope="col">目录名称</th>
                  <th scope="col">CID</th>
                  <th scope="col">更新时间</th>
                  <th scope="col" className="num">
                    操作
                  </th>
                </tr>
              </thead>
              <tbody>
                {entries.map((entry) => (
                  <tr key={entry.file_id}>
                    <td>
                      <button
                        type="button"
                        className="deck-btn deck-btn-ghost deck-btn-compact w-full justify-start"
                        onClick={() => enterDir(entry)}
                      >
                        <IconFolder size={16} />
                        <span className="break-all text-left">{entry.name}</span>
                      </button>
                    </td>
                    <td className="font-mono-code">{entry.file_id}</td>
                    <td className="deck-text-muted whitespace-nowrap">{formatDateTime(entry.updated_at)}</td>
                    <td className="num">
                      <Button
                        variant="secondary"
                        compact
                        onClick={() => {
                          const targetPath = currentPath === "/" ? `/${entry.name}` : `${currentPath}/${entry.name}`;
                          onSelect(entry.file_id, targetPath);
                          onClose();
                        }}
                      >
                        选定此项
                      </Button>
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
              onClick={() => void loadDir(currentCrumb.cid, offset, true)}
            >
              加载更多目录
            </Button>
          </div>
        ) : null}

        <div className="deck-subpanel grid grid-cols-1 gap-3 sm:grid-cols-2">
          <Field id="picker-manual-cid" label="目标目录 CID" help="根目录为 0；也可手动填写已有目录 CID。">
            <input
              id="picker-manual-cid"
              type="text"
              className="deck-input font-mono-code"
              value={manualCid}
              onChange={(e) => setManualCid(e.target.value)}
            />
          </Field>
          <Field id="picker-manual-display" label="显示路径备注" help="仅用于本地展示与核对。">
            <input
              id="picker-manual-display"
              type="text"
              className="deck-input"
              value={manualDisplay}
              onChange={(e) => setManualDisplay(e.target.value)}
            />
          </Field>
        </div>
      </div>
    </Modal>
  );
}
