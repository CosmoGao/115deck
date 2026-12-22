import { useCallback, useEffect, useState } from "react";
import { api, type FileOpsPlan, type FileOpsPlanItem } from "../../api";
import { actionEnabled, actionLabel, fileActions, fileOpsReason } from "../../utils/fileOps";
import { formatBytes, formatChannelName, formatCountdownTo, formatDateTime } from "../../utils/format";
import { ConfirmDialog } from "../Overlay";
import { AlertBanner, Badge, Button, Pagination, ProgressBar, focusInvalidField } from "../ui";
import { useTaskList, useTaskQuery } from "./useTaskQuery";

const states: Record<string, string> = {
  previewed: "待确认", running: "执行中", paused_risk: "风控暂停", cancelled: "已取消", completed: "已完成",
  completed_with_issues: "完成但有异常", interrupted: "已中断", expired: "已过期", planned: "待执行",
  succeeded: "成功", skipped: "已跳过", failed: "失败", needs_manual: "需人工处理", reverted: "已还原",
  created: "已创建", reused_existing: "复用已有目录",
};

export function PlanStatus({ status }: { status: string }) {
  const tone = ["completed", "succeeded", "reverted", "created"].includes(status) ? "success"
    : status === "failed" ? "danger" : ["running", "previewed"].includes(status) ? "info"
    : ["paused_risk", "interrupted", "needs_manual", "completed_with_issues"].includes(status) ? "warning" : "neutral";
  return <Badge tone={tone}>{states[status] ?? status}</Badge>;
}

function PlanSummary({ plan }: { plan: FileOpsPlan }) {
  const finished = plan.succeeded_count + plan.skipped_count + plan.failed_count + plan.needs_manual_count + plan.reverted_count;
  return <>
    <div className="flex flex-wrap gap-2 items-center">
      <span>账号 {plan.account_id}</span>
      <span>· 锁定 {formatChannelName(plan.channel_planned)}</span>
      <span>· 共 {plan.total_items} 项</span>
    </div>
    <div className="flex flex-wrap gap-2">
      {fileActions.map((a) => {
        const count = plan.items?.filter((item) => item.action === a).length;
        return count ? <Badge key={a}>{actionLabel[a]} {count}</Badge> : null;
      })}
      <Badge>拟建目录 {plan.planned_mkdir_count}</Badge>
    </div>
    <div className="wrap-anywhere">计划摘要 <code className="select-all">{plan.plan_digest}</code></div>
    <div role="status" className="flex flex-wrap gap-x-4 gap-y-1 tabular-nums">
      <span>成功 {plan.succeeded_count}</span><span>跳过 {plan.skipped_count}</span>
      <span>失败 {plan.failed_count}</span><span>需人工处理 {plan.needs_manual_count}</span>
      <span>已还原 {plan.reverted_count}</span>
    </div>
    {plan.confirmed_at && <ProgressBar label="计划进度" max={plan.total_items} value={finished} />}
  </>;
}

type Intent = { type: "execute" | "cancel" | "retry" } | { type: "revert"; item: FileOpsPlanItem };

const prompts = {
  execute: ["确认执行这份计划？", "仅绑定本次预览。写入前会重新核对来源、授权范围和目标重名情况。", "确认执行"],
  cancel: ["取消这份计划？", "停止后续步骤，已执行的变更仍会保留。", "取消计划"],
  retry: ["仅重试失败项？", "继续已确认计划的失败或中断步骤，成功和跳过项不会重跑。", "确认重试"],
  revert: ["从回收站还原？", "核验回收记录和原目录授权后仅还原这一项。遇到重名不会覆盖。", "确认还原"],
};

function Confirmation({ intent, plan, blocked, onClose, onSuccess, refresh }: {
  intent: Intent; plan: FileOpsPlan; blocked: boolean; onClose: () => void;
  onSuccess: (message: string) => void; refresh: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [checked, setChecked] = useState(false);
  const [error, setError] = useState("");
  const [title, description, label] = prompts[intent.type];
  const id = plan.plan_id;
  const recycle = (intent.type === "execute" || intent.type === "retry") && plan.has_recycle;
  const disabled = blocked || (recycle && !checked);

  async function submit() {
    if (busy || disabled) return;
    if (intent.type === "execute" && !(Date.parse(plan.expires_at) > Date.now())) {
      setError("计划已过期，请重新预览。");
      return;
    }
    setBusy(true);
    try {
      switch (intent.type) {
        case "execute":
          await api.executeFileOpsPlan(id, {
            plan_digest: plan.plan_digest, idempotency_key: "web-execute-" + id,
            ...(recycle ? { confirm_recycle: checked, expected_recycle_count: plan.recycle_count } : {}),
          });
          break;
        case "cancel": await api.cancelFileOpsPlan(id); break;
        case "retry": await api.retryFileOpsPlanFailed(id, `web-retry-${id}-${plan.updated_at}`); break;
        case "revert": await api.revertFileOpsRecycledItem(id, intent.item.item_id); break;
      }
      onSuccess(intent.type === "revert" ? "已还原该文件。" : intent.type === "cancel" ? "已取消计划。" : "已提交，请查看逐项进度。");
      onClose();
    } catch (err) {
      setError(fileOpsReason(err));
      requestAnimationFrame(() => focusInvalidField("fileops-operation-error"));
    } finally {
      setBusy(false);
      refresh();
    }
  }

  return <ConfirmDialog open title={title} description={description} confirmLabel={label}
    confirmDisabled={disabled} danger={recycle || intent.type === "cancel"} loading={busy} reserveLoadingWidth
    onCancel={onClose} onConfirm={() => void submit()}>
    <div className="flex flex-col gap-3 wrap-anywhere">
      {error && <div id="fileops-operation-error" tabIndex={-1}><AlertBanner tone="danger">{error}</AlertBanner></div>}
      {blocked && !busy && <AlertBanner tone="warning">计划已变化、到期或授权不可用。请关闭并重新核对。</AlertBanner>}
      {intent.type === "revert" ? <>
        <strong>{intent.item.before_name}</strong>
        <div>回收项 ID {intent.item.recycle_item_id} → 原目录 CID {intent.item.before_parent_cid}</div>
      </> : <PlanSummary plan={plan} />}
      {recycle && <>
        <AlertBanner tone="warning" title={`计划含 ${plan.recycle_count} 个回收项`}>
          保留期以 115 回收站显示为准。请在到期前通过计划明细或官方客户端还原。无法确认可恢复性时将拒绝回收。
        </AlertBanner>
        <label className="deck-check-label">
          <input type="checkbox" className="deck-checkbox" checked={checked} required disabled={busy}
            onChange={(e) => setChecked(e.target.checked)} />
          我已核对并单独确认本计划中的 {plan.recycle_count} 个回收项
        </label>
      </>}
    </div>
  </ConfirmDialog>;
}

function ItemDetails({ id, refreshSignal, version, canRevert, onRevert, onReady }: {
  id: string; refreshSignal: number; version: number; canRevert: boolean;
  onRevert: (item: FileOpsPlanItem) => void; onReady: (ready: boolean) => void;
}) {
  const [status, setStatus] = useState("");
  const query = useCallback((params: { status?: string; page: number; page_size: number }) =>
    api.listFileOpsPlanItems(id, params), [id]);
  const list = useTaskList(query, id, status, refreshSignal, version);
  useEffect(() => {
    if (!list.loading) onReady(!list.error);
  }, [list.loading, list.error, onReady]);
  return <section className="flex flex-col gap-3 min-w-0" aria-busy={list.loading}>
    <div className="flex flex-wrap gap-3 justify-between items-center">
      <h3 className="deck-card-title">逐项明细</h3>
      <label className="flex flex-wrap gap-2 items-center">按状态筛选
        <select className="deck-select deck-select-compact deck-select-auto" value={status}
          onChange={(e) => { setStatus(e.target.value); list.setPage(1); }}>
          <option value="">全部状态</option>
          {["planned", "running", "succeeded", "skipped", "failed", "needs_manual", "reverted"].map((s) =>
            <option key={s} value={s}>{states[s]}</option>)}
        </select>
      </label>
    </div>
    {list.loading && <span role="status">正在刷新明细…</span>}
    {list.error ? <AlertBanner tone="danger" actions={<Button onClick={list.retry}>重试</Button>}>
      明细读取失败，{fileOpsReason(list.error)}
    </AlertBanner> : !list.items.length ? !list.loading && <span role="status">没有符合条件的条目，请调整状态筛选。</span> : <>
      <p className="m-0 deck-text-muted lg:hidden">可左右滑动表格核对差异和恢复指引。</p>
      <div className="deck-table-wrap">
        <table className="deck-table">
          <caption className="deck-table-caption-sr">原位置与目标位置对照、执行结果和恢复指引</caption>
          <thead><tr>
            <th scope="col">动作</th><th scope="col">原位置 → 目标位置</th>
            <th scope="col">状态</th><th scope="col">结果与恢复</th>
          </tr></thead>
          <tbody>{list.items.map((item) => (
            <tr key={item.item_id}>
              <td className="min-w-28">{actionLabel[item.action]}{item.file_id && <div>ID {item.file_id}</div>}</td>
              <td className="min-w-52">
                <div>{item.before_path_display || item.before_name || "—"}</div>
                {item.file_id && <div className="deck-text-muted">父目录 {item.before_parent_cid} · {formatBytes(item.before_size)}</div>}
                <strong>→ {item.action === "recycle" ? "回收站" :
                  `CID ${item.target_root_cid || item.target_parent_cid} / ${item.target_rel_path || item.target_name}`}</strong>
                {item.file_id && <div className="deck-text-muted">SHA-1 {item.checksum_available ? item.before_sha1 : "未提供，按四元组复核"}</div>}
              </td>
              <td><PlanStatus status={item.status} /></td>
              <td className="min-w-44">
                {(item.reason_code || item.error_message) && <div>{fileOpsReason(item.reason_code || item.error_message)}</div>}
                {item.actual_name && <div>实际位置　CID {item.actual_parent_cid} / {item.actual_name}</div>}
                {item.executed_at && <div>{formatDateTime(item.executed_at)}</div>}
                {item.recycle_item_id && <div>回收项 ID　<code>{item.recycle_item_id}</code></div>}
                {item.reverted_at ? <div>还原于 {formatDateTime(item.reverted_at)}</div> : item.recovery_hint && <>
                  <p>{item.recovery_hint.instructions}</p>
                  {item.action === "recycle" && item.status === "succeeded" && item.recycle_item_id &&
                    <Button compact disabled={!canRevert} onClick={() => onRevert(item)}>从回收站还原</Button>}
                </>}
                {!item.reason_code && !item.error_message && !item.executed_at && !item.actual_name && !item.recycle_item_id && "—"}
              </td>
            </tr>
          ))}</tbody>
        </table>
      </div>
      <Pagination {...list} onPageChange={list.setPage} onPageSizeChange={(size) => { list.setPageSize(size); list.setPage(1); }} />
    </>}
  </section>;
}

export function FileOpsDetail({ id, enabled, version, refreshSignal, onBack }: {
  id: string; enabled: boolean; version: number; refreshSignal: number; onBack: () => void;
}) {
  const [itemsReady, setItemsReady] = useState(false);
  const [feedback, setFeedback] = useState("");
  const [revision, setRevision] = useState(0);
  const [dialog, setDialog] = useState<{ intent: Intent; snapshot: FileOpsPlan }>();
  const [now, setNow] = useState(Date.now);
  const query = useCallback(() => api.getFileOpsPlan(id), [id]);
  const signal = refreshSignal + revision;
  const { data: plan, loading, error, retry } = useTaskQuery(query, signal, version);
  const account = plan?.account_id;
  const policyQuery = useCallback(() => api.getFileOpsPolicy(account!), [account]);
  const policy = useTaskQuery(account && enabled ? policyQuery : null, signal);
  const preview = plan?.status === "previewed";

  useEffect(() => {
    if (!preview) return;
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, [preview]);

  const expired = preview && !(Date.parse(plan.expires_at) > now);
  const writable = enabled && !!policy.data?.enabled;
  const canRevert = writable && !!policy.data?.allow_recycle;
  const complete = plan && plan.plan_digest && plan.items?.length === plan.total_items &&
    plan.planned_mkdirs?.length === plan.planned_mkdir_count &&
    plan.items.filter((i) => i.action === "recycle").length === plan.recycle_count &&
    plan.has_recycle === (plan.recycle_count > 0);
  const canSubmit = writable && complete && plan.items?.every((i) => actionEnabled(policy.data, i.action)) &&
    (!plan.planned_mkdir_count || actionEnabled(policy.data, "mkdir"));
  const retryable = plan && (["paused_risk", "interrupted"].includes(plan.status) ||
    (plan.failed_count > 0 && ["completed_with_issues", "failed", "completed"].includes(plan.status)));
  function confirm(intent: Intent) {
    setFeedback("");
    if (plan) setDialog({ intent, snapshot: plan });
  }

  return <section className="deck-card flex flex-col gap-4">
    <div className="flex flex-wrap gap-2 items-center justify-between">
      <h2 id="fileops-heading" className="deck-section-title" tabIndex={-1}>计划详情</h2>
      <Button onClick={onBack}>返回工作台</Button>
    </div>
    {loading && <span role="status" aria-busy="true">正在读取计划…</span>}
    {error && <AlertBanner tone="danger" actions={<Button onClick={retry}>重试</Button>}>{fileOpsReason(error)}</AlertBanner>}
    {plan && <>
      <div className="flex flex-wrap gap-2 items-center">
        <PlanStatus status={expired ? "expired" : plan.status} />
        <code>{plan.plan_id}</code>
        {preview && <span>{expired ? "请重新预览" : `剩余 ${formatCountdownTo(plan.expires_at, now)}`}</span>}
      </div>
      {preview && <div>预览尚未写入云端。请核对全部页面，确认将作用于整份计划。</div>}
      <PlanSummary plan={plan} />
      {plan.has_recycle && enabled && !policy.loading && !canRevert &&
        <p className="m-0">还原需要账号策略单独允许回收。</p>}
      {plan.error_message && <AlertBanner tone="warning">{fileOpsReason(plan.error_message)}</AlertBanner>}
      <div className="grid gap-4 md:grid-cols-2">
        <section className="deck-subpanel min-w-0">
          <h3 className="deck-card-title">拟新建目录（{plan.planned_mkdir_count}）</h3>
          {plan.planned_mkdirs?.length ? plan.planned_mkdirs.map((dir) => (
            <div key={dir.id} className="mt-2">CID {dir.root_cid} / {dir.rel_dir} <PlanStatus status={dir.status} />
              {dir.reason_code && fileOpsReason(dir.reason_code)}</div>
          )) : "无需新建目录"}
        </section>
        <section className="deck-subpanel min-w-0">
          <h3 className="deck-card-title">同目录未选项 · 保留原位</h3>
          {plan.preserved_siblings?.length ? plan.preserved_siblings.map((group) => (
            <div className="mt-2" key={group.parent_cid}>
              CID {group.parent_cid} · {group.count} 项
              <div>{group.names?.join("、")}</div>
            </div>
          )) : "无其他同目录文件"}
        </section>
      </div>
      {policy.error && <AlertBanner tone="warning" actions={<Button onClick={policy.retry}>重试</Button>}>
        无法读取账号策略，暂时只读。{fileOpsReason(policy.error)}
      </AlertBanner>}
      {enabled && !policy.loading && !policy.error && !canSubmit &&
        <p className="deck-text-muted m-0">请检查计划是否完整，以及账号是否允许全部计划动作。</p>}
      <ItemDetails id={id} onReady={setItemsReady} refreshSignal={signal} version={version} canRevert={canRevert} onRevert={(item) => confirm({ type: "revert", item })} />
      {feedback && <p role="status" className="m-0">{feedback}</p>}
      <div className="flex flex-wrap gap-2">
        {preview && <Button variant="primary" disabled={expired || !canSubmit || !itemsReady} onClick={() => confirm({ type: "execute" })}>确认并执行</Button>}
        {retryable && <Button disabled={!canSubmit || !itemsReady} onClick={() => confirm({ type: "retry" })}>仅重试失败项</Button>}
        {["previewed", "running", "paused_risk", "interrupted"].includes(plan.status) &&
          <Button variant="danger-secondary" disabled={!canSubmit} onClick={() => confirm({ type: "cancel" })}>取消计划</Button>}
      </div>
    </>}
    {dialog && <Confirmation intent={dialog.intent} plan={dialog.snapshot}
      blocked={((dialog.intent.type === "execute" || dialog.intent.type === "retry") && !itemsReady) ||
        plan?.plan_digest !== dialog.snapshot.plan_digest || plan?.status !== dialog.snapshot.status ||
        (dialog.intent.type === "revert" ? !canRevert : !canSubmit) || (dialog.intent.type === "execute" && expired)}
      onSuccess={setFeedback} onClose={() => setDialog(undefined)} refresh={() => setRevision((v) => v + 1)} />}
  </section>;
}
