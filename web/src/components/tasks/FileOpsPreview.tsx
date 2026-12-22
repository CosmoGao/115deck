import { useRef, useState, type FormEvent } from "react";
import { api, type CompareRun, type FileOpsAction, type FileOpsPolicy } from "../../api";
import { actionLabel, fileOpsReason, type FileOpsRow, toItem, validateRows } from "../../utils/fileOps";
import { Drawer } from "../Overlay";
import { RemoteDirPickerModal } from "../RemoteDirPickerModal";
import { useDraftGuard } from "../useDraftGuard";
import { AlertBanner, Button, Field, fieldDescribedBy, focusInvalidField } from "../ui";

type Selection = { run: CompareRun; ids: number[]; action: "organize" | "recycle" };

function TextInput({ id, label, value, error, help, onChange }: {
  id: string; label: string; value: string; error?: string; help?: string; onChange: (value: string) => void;
}) {
  return <Field id={id} label={label} required help={help} error={error}>
    <input className="deck-input" id={id} value={value} onChange={(e) => onChange(e.target.value)}
      inputMode={id.startsWith("path-") ? "text" : "numeric"} required
      aria-invalid={!!error} aria-describedby={fieldDescribedBy(id, !!help, !!error)} />
  </Field>;
}

export function FileOpsPreview({ policy, actions, selection, onClose, onCreated }: {
  policy: FileOpsPolicy;
  actions: FileOpsAction[];
  selection?: Selection;
  onClose: () => void;
  onCreated: (id: string) => void;
}) {
  const nextId = useRef(1);
  const [rows, setRows] = useState<FileOpsRow[]>([{
    id: 0, file: "", root: selection?.run.remote_cid ?? "", path: "",
    action: selection ? (selection.action === "recycle" ? "recycle" : "move_and_rename") : actions[0],
  }]);
  const [picker, setPicker] = useState<FileOpsRow | null>(null);
  const [submitted, setSubmitted] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const draft = useDraftGuard(true, busy, onClose);
  const errors = submitted ? validateRows(rows, !!selection) : {};
  const count = selection?.ids.length ?? rows.length;

  function change(id: number, fields: Partial<FileOpsRow>) {
    draft.markDirty();
    setRows((prev) => prev.map((r) => r.id === id ? { ...r, ...fields } : r));
  }

  async function preview(e: FormEvent) {
    e.preventDefault();
    if (busy) return;
    setError("");
    setSubmitted(true);
    const first = Object.keys(validateRows(rows, !!selection))[0];
    if (first) return focusInvalidField(first);
    setBusy(true);
    try {
      const plan = await api.createFileOpsPlan({
        account_id: policy.account_id,
        ...(selection ? {
          compare_run_id: selection.run.id,
          compare_item_ids: selection.ids,
          action: selection.action,
          target_root_cid: selection.action === "organize" ? rows[0].root : undefined,
        } : { items: rows.map(toItem) }),
      });
      onCreated(plan.plan_id);
    } catch (err) {
      setError(fileOpsReason(err));
      requestAnimationFrame(() => focusInvalidField("preview-error"));
    } finally {
      setBusy(false);
    }
  }

  return <>
    <Drawer open title={selection ? "从比对报告预览" : "新建整理计划"}
      description="预览仅保存到本地。请在下一步核对每项变更，确认后才会写入云端。"
      onClose={draft.requestClose} footer={<>
        <Button disabled={busy} onClick={draft.requestClose}>取消</Button>
        <Button type="submit" form="fileops-preview" variant="primary" loading={busy} loadingText="生成中…" reserveLoadingWidth>
          生成预览（{count}）
        </Button>
      </>}>
      <form id="fileops-preview" onSubmit={preview} noValidate className="flex flex-col gap-4 wrap-anywhere">
        {error && <div id="preview-error" tabIndex={-1}><AlertBanner tone="danger">{error}</AlertBanner></div>}
        <div>账号 {policy.account_id} · 每批最多 {policy.max_batch_items} 项</div>
        {selection && <div>
          <strong>{selection.action === "recycle" ? "移入回收站" : "按本地相对路径整理"}</strong>
          <div>比对批次 {selection.run.id}</div>
          <div>已选明细 ID　{selection.ids.join("、")}</div>
        </div>}
        {rows.map((row, index) => {
          const { id, action } = row;
          return <fieldset key={id} disabled={busy} className="deck-subpanel min-w-0 flex flex-col gap-4">
            {!selection && <>
              <legend className="deck-label">条目 {index + 1}</legend>
              <Field id={`action-${id}`} label="整理动作" required>
                <select id={`action-${id}`} className="deck-select" required value={action}
                  onChange={(e) => change(id, { action: e.target.value as FileOpsAction, root: "", path: "" })}>
                  {actions.map((a) => <option key={a} value={a}>{actionLabel[a]}</option>)}
                </select>
              </Field>
              {action !== "mkdir" && <TextInput id={`file-${id}`} label="源文件 ID" value={row.file}
                error={errors["file-" + id]} onChange={(file) => change(id, { file })} />}
            </>}
            {action !== "rename" && action !== "recycle" && <>
              <TextInput id={`root-${id}`} label={action === "move" ? "目标父目录 CID" : "目标根目录 CID"}
                value={row.root} error={errors["root-" + id]} onChange={(root) => change(id, { root })} />
              <Button className="self-start" compact onClick={() => setPicker(row)}>浏览目标目录</Button>
            </>}
            {!selection && action !== "move" && action !== "recycle" &&
              <TextInput id={`path-${id}`} label={action === "rename" ? "新文件名" : "目标相对路径"}
                value={row.path} error={errors["path-" + id]} onChange={(path) => change(id, { path })}
                help={action === "rename" ? "保留原目录。" : action === "mkdir" ? "包含新目录名，例如 Season 01。" : "包含最终文件名，例如 Season 01/demo.mkv。"} />}
            {action === "recycle" && <p className="m-0">若无法核实可恢复性，系统会拒绝回收。</p>}
            {rows.length > 1 && <Button compact variant="ghost" className="self-start"
              onClick={() => {
                draft.markDirty();
                setRows(rows.filter((r) => r.id !== id));
              }}>移除条目 {index + 1}</Button>}
          </fieldset>;
        })}
        {!selection && <Button disabled={busy || count >= policy.max_batch_items}
          onClick={() => {
            draft.markDirty();
            const id = nextId.current++;
            setRows([...rows, { id, action: actions[0], file: "", root: "", path: "" }]);
            requestAnimationFrame(() => document.getElementById("action-" + id)?.focus());
          }}>添加条目</Button>}
      </form>
    </Drawer>
    {picker && <RemoteDirPickerModal open accountId={policy.account_id} initialCid={picker.root || "0"}
      initialPathDisplay="/" onClose={() => setPicker(null)} onSelect={(root) => change(picker.id, { root })} />}
    {draft.confirmation}
  </>;
}
