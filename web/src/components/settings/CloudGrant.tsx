import { useState } from "react";
import { api, type FileOpsGrant } from "../../api";
import { validCID } from "../../utils/fileOps";
import { RemoteDirPickerModal } from "../RemoteDirPickerModal";
import { useTaskQuery } from "../tasks/useTaskQuery";
import { AlertBanner, Button, Field, fieldDescribedBy } from "../ui";

export function AccountSelect({ id, value, disabled, error, onChange }: {
  id: string; value: string; disabled?: boolean; error?: string; onChange: (account: string) => void;
}) {
  const accounts = useTaskQuery(api.listAccounts, 0);
  return (
    <Field id={id} label="115 账号" required error={error}>
      <select className="deck-select" id={id} value={value} required
        aria-invalid={!!error} aria-describedby={fieldDescribedBy(id, false, !!error)}
        disabled={disabled || accounts.loading} onChange={(e) => onChange(e.target.value)}>
        <option value="">{accounts.loading ? "正在加载…" : "请选择一个账号"}</option>
        {accounts.data?.items.map((a) => <option key={a.id} value={a.id}>{a.name} · {a.id}</option>)}
      </select>
      {accounts.error && <AlertBanner tone="danger" actions={<Button onClick={accounts.retry}>重试</Button>}>
        账号读取失败，{accounts.error}
      </AlertBanner>}
      {accounts.data && !accounts.data.items.length && <p>请先在账号连接中添加账号。</p>}
    </Field>
  );
}

export function RootSelection({ grant, disabled, error, required, onChange }: {
  grant: FileOpsGrant; disabled: boolean; error?: string; required: boolean; onChange: (roots: string[]) => void;
}) {
  const [open, setOpen] = useState(false);
  const [invalid, setInvalid] = useState("");
  const roots = grant.allowed_root_cids;
  const message = invalid || error;
  return (
    <fieldset className="min-w-0 flex flex-col gap-2" disabled={disabled || !grant.account_id}>
      <legend className="deck-label">授权根目录 CID{required && "（必填）"}</legend>
      <p id="cloud-roots-help" className="deck-help-text">可多次选择或手动输入 CID。取消勾选可移除目录，授权范围包含子目录。</p>
      <div className="flex flex-wrap gap-2">
        {roots.map((cid) => (
          <label key={cid} className="deck-check-label">
            <input type="checkbox" checked className="deck-checkbox"
              onChange={() => {
                setInvalid("");
                onChange(roots.filter((r) => r !== cid));
              }} />
            <span className="font-mono-code wrap-anywhere">{cid === "0" ? "0 · 整个网盘" : cid}</span>
          </label>
        ))}
      </div>
      <Button id="cloud-roots" className="self-start" aria-invalid={!!message}
        aria-describedby={fieldDescribedBy("cloud-roots", true, !!message)} onClick={() => setOpen(true)}>
        添加授权目录
      </Button>
      {message && <p className="deck-error-text" id="cloud-roots-error" role="alert">{message}</p>}
      {roots.includes("0") && <AlertBanner tone="warning" title="根目录覆盖整个账号">
        CID 0 包含当前及今后新增的所有目录。建议移除根目录，仅授权必要的子目录。
      </AlertBanner>}
      <RemoteDirPickerModal open={open} accountId={grant.account_id} initialCid="0" initialPathDisplay="/"
        onClose={() => setOpen(false)} onSelect={(cid) => {
          if (!validCID(cid)) return setInvalid("请输入不带前导零的有效十进制 CID。");
          if (roots.includes(cid)) return setInvalid("该目录已加入，请选择其他目录。");
          setInvalid("");
          onChange([...roots, cid]);
        }} />
    </fieldset>
  );
}
