import { useCallback, useState, type FormEvent } from "react";
import { api, type FileOpsPolicy } from "../../api";
import { actionLabel, fileOpsReason, organizeActions } from "../../utils/fileOps";
import { ConfirmDialog, Drawer } from "../Overlay";
import { useDraftGuard } from "../useDraftGuard";
import { useTaskQuery } from "../tasks/useTaskQuery";
import { AlertBanner, Badge, Button, Field, fieldDescribedBy, focusInvalidField } from "../ui";
import { AccountSelect, RootSelection } from "./CloudGrant";

export function FileOpsPolicyTab({ isAdmin, enabled, initialAccount }: {
  isAdmin: boolean; enabled: boolean; initialAccount: string | null;
}) {
  const [account, setAccount] = useState(initialAccount ?? "");
  const query = useCallback(() => api.getFileOpsPolicy(account), [account]);
  const { data, loading, error, retry } = useTaskQuery(isAdmin && account ? query : null, 0);
  return (
    <section id="settings-panel-fileops" role="tabpanel" aria-labelledby="settings-tab-fileops"
      className="deck-card flex flex-col gap-4 wrap-anywhere">
      <h2 className="deck-section-title">账号目录与动作授权</h2>
      {!isAdmin ? <AlertBanner tone="warning">请使用管理员会话管理账号策略。</AlertBanner> : <>
        <p className="m-0 deck-text-muted">仅管理员会话可修改。源目录和目标目录都须在授权范围内。API Key 的权限还受自身绑定限制。</p>
        {!enabled && <AlertBanner tone="warning">云端文件管理默认关闭。配置 <code>DECK_ENABLE_CLOUD_FILEOPS=true</code> 后可修改策略。</AlertBanner>}
        <div className="max-w-lg">
          <AccountSelect id="policy-account" value={account} onChange={setAccount} />
        </div>
        {loading && <p role="status" aria-busy="true">正在读取策略…</p>}
        {error && <AlertBanner tone="danger" actions={<Button onClick={retry}>重试</Button>}>{fileOpsReason(error)}</AlertBanner>}
        {data && <PolicySummary key={account} initialPolicy={data} enabled={enabled} />}
      </>}
    </section>
  );
}

function PolicySummary({ initialPolicy, enabled }: { initialPolicy: FileOpsPolicy; enabled: boolean }) {
  const [policy, setPolicy] = useState(initialPolicy);
  const [mode, setMode] = useState<"view" | "edit" | "saved">("view");

  // PUT 返回完整策略。直接更新当前账号，避免重新加载时禁用编辑按钮导致抽屉无法回焦。
  function saved(updated: FileOpsPolicy) {
    setPolicy(updated);
    setMode("saved");
  }

  return <>
    <div className="flex flex-wrap gap-2 items-center">
      <Badge tone={policy.enabled ? "success" : "neutral"}>{policy.enabled ? "策略已启用" : "策略未启用"}</Badge>
      <Badge tone={policy.allow_recycle ? "warning" : "neutral"}>{policy.allow_recycle ? "允许回收" : "禁止回收"}</Badge>
      <span>每批最多 {policy.max_batch_items} 项</span>
    </div>
    <div>授权根 CID　{policy.allowed_root_cids.join("、") || "未授权"}</div>
    <div>整理动作　{policy.allowed_actions.map((a) => actionLabel[a]).join("、") || "未授权"}</div>
    <div className="flex flex-wrap items-center gap-2">
      <Button variant="primary" disabled={!enabled} aria-describedby={mode === "saved" ? "policy-status" : undefined}
        onClick={() => setMode("edit")}>编辑策略</Button>
      <span id="policy-status" role="status" className="deck-text-success">{mode === "saved" && "策略已保存"}</span>
    </div>
    {mode === "edit" && <PolicyEditor policy={policy} onClose={() => setMode("view")} onSaved={saved} />}
  </>;
}

function PolicyEditor({ policy, onClose, onSaved }: {
  policy: FileOpsPolicy; onClose: () => void; onSaved: (updated: FileOpsPolicy) => void;
}) {
  const [value, setValue] = useState(policy);
  const [limit, setLimit] = useState(String(policy.max_batch_items));
  const [busy, setBusy] = useState(false);
  const [confirmRoot, setConfirmRoot] = useState(false);
  const [submitted, setSubmitted] = useState(false);
  const [error, setError] = useState("");
  const draft = useDraftGuard(true, busy, onClose);
  const rootError = value.enabled && !value.allowed_root_cids.length ? "启用前请至少添加一个授权目录。" : "";
  const limitError = !/^[1-9]\d*$/.test(limit) || Number(limit) > 2000 ? "请输入 1 至 2000 的整数。" : "";

  async function save() {
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      const updated = await api.updateFileOpsPolicy(value.account_id, {
        ...value, updated_at: undefined, max_batch_items: Number(limit), confirm_root_cid_zero: confirmRoot,
      });
      onSaved(updated);
    } catch (err) {
      setConfirmRoot(false);
      setError(fileOpsReason(err));
      requestAnimationFrame(() => focusInvalidField("policy-error"));
    } finally {
      setBusy(false);
    }
  }

  function submit(e: FormEvent) {
    e.preventDefault();
    setSubmitted(true);
    if (rootError || limitError) return focusInvalidField(rootError ? "cloud-roots" : "policy-limit");
    if (value.allowed_root_cids.includes("0")) setConfirmRoot(true);
    else void save();
  }

  return <>
    <Drawer open title="编辑云端整理策略" description="更改会影响此账号的管理员操作和已签发的云端密钥。"
      onClose={draft.requestClose} footer={<>
        <Button disabled={busy} onClick={draft.requestClose}>取消</Button>
        <Button type="submit" form="policy-edit" variant="primary" loading={busy} loadingText="保存中…" reserveLoadingWidth>
          保存策略
        </Button>
      </>}>
      <form id="policy-edit" onSubmit={submit} noValidate onChangeCapture={draft.markDirty}
        className="flex flex-col gap-4 wrap-anywhere">
        {error && <div id="policy-error" tabIndex={-1}><AlertBanner tone="danger">{error}</AlertBanner></div>}
        <div>账号 ID　<code>{value.account_id}</code></div>
        <label className="deck-check-label">
          <input type="checkbox" className="deck-checkbox" checked={value.enabled} disabled={busy}
            onChange={(e) => setValue({ ...value, enabled: e.target.checked })} />
          启用此账号的云端文件管理
        </label>
        <RootSelection grant={value} required={value.enabled} disabled={busy} error={submitted ? rootError : ""}
          onChange={(roots) => {
            draft.markDirty();
            setValue({ ...value, allowed_root_cids: roots });
          }} />
        <fieldset disabled={busy} className="min-w-0">
          <legend className="deck-label">允许的整理动作</legend>
          <div className="flex flex-wrap gap-x-4 gap-y-2">
            {organizeActions.map((action) => (
              <label key={action} className="deck-check-label">
                <input type="checkbox" className="deck-checkbox" checked={value.allowed_actions.includes(action)}
                  onChange={(e) => setValue({ ...value, allowed_actions: e.target.checked
                    ? [...value.allowed_actions, action] : value.allowed_actions.filter((a) => a !== action) })} />
                {actionLabel[action]}
              </label>
            ))}
          </div>
        </fieldset>
        <label className="deck-check-label">
          <input type="checkbox" className="deck-checkbox" checked={value.allow_recycle} disabled={busy}
            onChange={(e) => setValue({ ...value, allow_recycle: e.target.checked })} />
          允许移入回收站及单条还原
        </label>
        <Field id="policy-limit" label="单批上限（项）" required help="可设置 1 至 2000 项。" error={submitted ? limitError : ""}>
          <input id="policy-limit" className="deck-input" inputMode="numeric" required disabled={busy}
            value={limit} onChange={(e) => setLimit(e.target.value)}
            aria-invalid={submitted && !!limitError} aria-describedby={fieldDescribedBy("policy-limit", true, submitted && !!limitError)} />
        </Field>
      </form>
    </Drawer>
    {draft.confirmation}
    <ConfirmDialog open={confirmRoot} title="确认整盘授权？" description="根目录 CID 0 包含所有现有和未来的目录。"
      confirmLabel="确认保存整盘策略" loading={busy} reserveLoadingWidth onCancel={() => setConfirmRoot(false)} onConfirm={() => void save()}>
      <p className="wrap-anywhere">策略启用时，账号 {value.account_id} 的全部目录都允许所选动作，{value.allow_recycle ? "包括回收和还原" : "不含回收"}。仅需管理部分文件时，请取消并改选子目录。</p>
    </ConfirmDialog>
  </>;
}
