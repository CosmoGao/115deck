import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { api, type AccountView, type CompareRun, type RemoteFileInspection } from "../../api";
import { useLiveStream } from "../../sse";
import { actionEnabled, actionLabel, channelSupports, fileActions, fileOpsReason, validCID } from "../../utils/fileOps";
import { formatBytes, formatChannelName, formatDateTime } from "../../utils/format";
import { AlertBanner, Badge, Button, Field, Pagination, fieldDescribedBy, focusInvalidField } from "../ui";
import { FileOpsPreview } from "./FileOpsPreview";
import { FileOpsDetail, PlanStatus } from "./FileOpsDetail";
import { useTaskList, useTaskQuery } from "./useTaskQuery";

function Inspect({ account }: { account: AccountView }) {
  const [file, setFile] = useState("");
  const [info, setInfo] = useState<RemoteFileInspection>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function inspect(e: FormEvent) {
    e.preventDefault();
    if (busy) return;
    if (!validCID(file)) {
      setError("请输入不带前导零的十进制文件 ID。");
      focusInvalidField("inspect-file");
      return;
    }
    setBusy(true);
    setError("");
    try {
      setInfo(await api.inspectRemoteFile(account.id, file));
    } catch (err) {
      setInfo(undefined);
      setError(fileOpsReason(err));
      focusInvalidField("inspect-file");
    } finally {
      setBusy(false);
    }
  }

  return <section className="deck-card flex flex-col gap-4">
    <h2 className="deck-section-title">实时核对 <Badge tone="neutral">只读</Badge></h2>
    <form className="flex flex-col gap-2 items-start" noValidate onSubmit={inspect}>
      <div className="w-full max-w-lg">
        <Field id="inspect-file" label="文件或目录 ID" required error={error}>
          <input id="inspect-file" className="deck-input" required inputMode="numeric" readOnly={busy}
            value={file} aria-invalid={!!error} aria-describedby={fieldDescribedBy("inspect-file", false, !!error)}
            onChange={(e) => { setFile(e.target.value); setInfo(undefined); setError(""); }} />
        </Field>
      </div>
      <Button type="submit" loading={busy} loadingText="核对中…" reserveLoadingWidth>按 ID 核对</Button>
    </form>
    {info && <div className="deck-subpanel flex flex-col gap-2" aria-busy={busy}>
      <strong role="status">{info.name} · {info.is_dir ? "目录" : "文件"} · {formatBytes(info.size)}</strong>
      <div>路径　{info.ancestors?.map((a) => a.name || a.cid).join(" / ") || "祖先链不可用"} / {info.name}</div>
      <div>父目录 CID　{info.parent_cid} · {formatChannelName(info.channel_used)}</div>
      <div>SHA-1　{info.checksum_available ? <>可用 <code>{info.sha1}</code></> :
        "上游未提供，执行前将按四元组复核（文件 ID、父目录、名称、大小）"}</div>
      <ul className="m-0 flex flex-col gap-1">
        {fileActions.map((a) => <li key={a}>
          {actionLabel[a]}　{info.allowed_operations.includes(a)
            ? <Badge tone="success">可执行</Badge> : fileOpsReason(info.unavailable_reasons[a])}
        </li>)}
      </ul>
    </div>}
  </section>;
}

function PlanHistory({ accounts, accountId, refresh, version, onOpen }: {
  accounts: AccountView[]; accountId: string; refresh: number; version: number; onOpen: (id: string) => void;
}) {
  const list = useTaskList(api.listFileOpsPlans, accountId, "", refresh, version);
  return <section className="deck-card flex flex-col gap-4" aria-busy={list.loading}>
    <h2 className="deck-section-title">计划历史</h2>
    {list.loading && <span role="status">正在刷新计划…</span>}
    {list.error ? <AlertBanner tone="danger" actions={<Button onClick={list.retry}>重试</Button>}>
      历史读取失败，{fileOpsReason(list.error)}
    </AlertBanner> : !list.items.length ? !list.loading && <p className="m-0 deck-text-muted">暂无计划。生成预览后可在这里查看逐项结果。</p> : <>
      <p className="m-0 deck-text-muted lg:hidden">可左右滑动表格查看操作。</p>
      <div className="deck-table-wrap">
        <table className="deck-table">
          <caption className="deck-table-caption-sr">按创建时间倒序排列的整理计划</caption>
          <thead><tr>
            <th scope="col">计划 / 账号</th><th scope="col">状态</th><th scope="col">创建时间</th>
            <th scope="col" className="num">条目</th><th scope="col">通道</th><th scope="col">操作</th>
          </tr></thead>
          <tbody>{list.items.map((p) => <tr key={p.plan_id}>
            <td className="min-w-48"><code>{p.plan_id}</code><div>{accounts.find((a) => a.id === p.account_id)?.name ?? p.account_id}</div></td>
            <td><PlanStatus status={p.status} /></td>
            <td className="whitespace-nowrap">{formatDateTime(p.created_at)}</td>
            <td className="num">{p.total_items}</td>
            <td>{formatChannelName(p.channel_planned)}</td>
            <td><Button compact onClick={() => onOpen(p.plan_id)} aria-label={`查看计划 ${p.plan_id}`}>查看详情</Button></td>
          </tr>)}</tbody>
        </table>
      </div>
      <Pagination {...list} onPageChange={list.setPage} onPageSizeChange={(size) => { list.setPageSize(size); list.setPage(1); }} />
    </>}
  </section>;
}

export function FileOpsTab({ account, accounts, enabled, refreshSignal, compare, params, onClearCompare, onSettings }: {
  account: AccountView | null;
  accounts: AccountView[];
  enabled: boolean;
  refreshSignal: number;
  compare: ReturnType<typeof useTaskQuery<{ run: CompareRun }>>;
  params: URLSearchParams;
  onClearCompare: () => void;
  onSettings: () => void;
}) {
  const [planId, setPlanId] = useState("");
  const [create, setCreate] = useState(false);
  const { fileOpsVersion, status } = useLiveStream();
  const [version, setVersion] = useState(0);
  // 高频进度事件按窗口合并；连续推送时也定期刷新，避免一直等到执行结束。
  const pending = useRef<number | null>(null);
  useEffect(() => {
    if (pending.current !== null) return;
    pending.current = window.setTimeout(() => {
      pending.current = null;
      setVersion((v) => v + 1);
    }, 450);
  }, [fileOpsVersion, status]);
  useEffect(() => () => {
    if (pending.current !== null) window.clearTimeout(pending.current);
    pending.current = null;
  }, []);
  const accountId = account?.id ?? "";
  const getPolicy = useCallback(() => api.getFileOpsPolicy(accountId), [accountId]);
  const policy = useTaskQuery(enabled && accountId ? getPolicy : null, refreshSignal);
  const available = fileActions.filter((a) => account && channelSupports(account.capabilities, a) && actionEnabled(policy.data, a));
  const fromReport = params.has("compare_run_id");
  const run = compare.data?.run;
  const raw = (params.get("item_ids") ?? "").split(",");
  const ids = raw.map(Number);
  const action = params.get("action") ?? "organize";
  const selection = run && (action === "organize" || action === "recycle") ? { run, ids, action } as const : undefined;
  const invalid = fromReport && !compare.loading && (!selection || !run || run.status !== "completed" ||
    run.id !== params.get("compare_run_id") || (params.has("account_id") && params.get("account_id") !== run.account_id) ||
    new Set(ids).size !== ids.length || raw.some((n) => !/^[1-9]\d*$/.test(n) || !Number.isSafeInteger(Number(n))));
  function previewUnavailable() {
    if (!enabled) return "当前只读";
    if (!account) return "请在上方选择一个账号，再按 ID 核对或预览整理计划。";
    if (policy.loading) return "正在读取策略…";
    if (policy.error) return fileOpsReason(policy.error);
    if (!policy.data?.enabled) return "此账号尚未启用云端整理，请先配置策略。";
    if (!available.length) return "账号策略和当前通道没有共同支持的动作。";
    if (!fromReport) return "";
    if (compare.loading || invalid) return "请核对比对批次和已选条目。";
    if (ids.length > policy.data.max_batch_items) return "已超出单批上限，请返回比对报告减少选择。";
    const allowed = action === "recycle" ? available.includes("recycle")
      : available.some((a) => a !== "mkdir" && a !== "recycle");
    return allowed ? "" : "当前策略或通道不支持所选动作。";
  }
  const reason = previewUnavailable();

  function openPlan(id: string) {
    setCreate(false);
    setPlanId(id);
    requestAnimationFrame(() => {
      const heading = document.getElementById("fileops-heading");
      heading?.scrollIntoView({ block: "start" });
      heading?.focus({ preventScroll: true });
    });
  }

  return <section role="tabpanel" id="tasks-panel-fileops" aria-labelledby="tasks-tab-fileops"
    className="deck-fileops flex flex-col gap-6 min-w-0 wrap-anywhere">
    {!enabled && <AlertBanner tone="warning" title="云端文件管理默认关闭">
      仍可按 ID 核对和查阅历史。部署时配置 <code>DECK_ENABLE_CLOUD_FILEOPS=true</code> 并启用账号策略后才能写入。
    </AlertBanner>}
    {planId ? <FileOpsDetail id={planId} enabled={enabled} version={version} refreshSignal={refreshSignal}
      onBack={() => openPlan("")} /> : <>
      <div className={account ? "deck-fileops-tools" : ""}>
        <section className="deck-card flex flex-col gap-3">
          <div className="flex flex-wrap gap-2 justify-between items-center">
            <h2 id="fileops-heading" tabIndex={-1} className="deck-section-title">{fromReport ? "比对报告选项" : "整理计划"}</h2>
            <Button compact disabled={!account} onClick={onSettings}>账号策略</Button>
          </div>
          {account && <>
            <div>账号 {account.id} · {formatChannelName(account.active_channel || account.capabilities.channel)} · 通道能力</div>
            <div className="flex flex-wrap gap-2">
              {([["file_info", "核对"], ["list_dir", "列目录"], ["mkdir", "建目录"], ["rename", "改名"],
                ["move", "移动"], ["recycle", "回收"], ["recycle_list", "回收站查询"], ["recycle_revert", "还原"]] as const)
                .map(([key, label]) => <Badge key={key} tone={account.capabilities[key] ? "neutral" : "warning"}>
                  {label} · {account.capabilities[key] ? "支持" : "通道不支持"}
                </Badge>)}
            </div>
            {policy.data?.enabled && <div>
              可预览　{available.map((a) => actionLabel[a]).join("、") || "无"} · 单批上限 {policy.data.max_batch_items} 项
              <div className="deck-text-muted">授权根 CID　{policy.data.allowed_root_cids.join("、")}。回收须同时支持回收、查询和还原。</div>
            </div>}
          </>}
          {fromReport && (compare.loading ? <p role="status">正在读取比对报告…</p> : invalid ?
            <AlertBanner tone="danger" actions={compare.error && <Button onClick={compare.retry}>重试</Button>}>
              {compare.error || "比对批次或选择无效，请返回报告重新勾选。"}
            </AlertBanner> : <div>
              <strong>{action === "recycle" ? "移入回收站" : "按本地路径整理"} · 已选 {ids.length} 项</strong>
              <div>批次 {run?.id} · 明细 ID {ids.join("、")}</div>
            </div>)}
          {reason && <p className="deck-text-muted m-0" role="status">{reason}</p>}
          <div className="flex flex-wrap gap-2">
            <Button variant="primary" disabled={!!reason} onClick={() => setCreate(true)}>
              {fromReport ? "预览所选条目" : "新建整理计划"}
            </Button>
            {fromReport && <Button onClick={onClearCompare}>清除带入项</Button>}
            {policy.error && <Button onClick={policy.retry}>重试读取策略</Button>}
          </div>
        </section>
        {create && policy.data && !reason && <FileOpsPreview policy={policy.data} actions={available}
          selection={selection} onClose={() => setCreate(false)} onCreated={openPlan} />}
        {account && <Inspect account={account} />}
      </div>
      <PlanHistory accountId={accountId} accounts={accounts} version={version} refresh={refreshSignal} onOpen={openPlan} />
    </>}
  </section>;
}
