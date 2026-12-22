import type { FileOpsAction, FileOpsItemInput, FileOpsPolicy, OrganizeAction, ProviderCapabilities } from "../api";

export const organizeActions: OrganizeAction[] = ["mkdir", "rename", "move", "move_and_rename"];
export const fileActions: FileOpsAction[] = [...organizeActions, "recycle"];
export const actionLabel: Record<FileOpsAction, string> = {
  mkdir: "建目录", rename: "改名", move: "移动", move_and_rename: "移动并改名", recycle: "移入回收站",
};

export function validCID(id: string) {
  return /^(0|[1-9]\d{0,19})$/.test(id) && BigInt(id) <= 18446744073709551615n;
}

export function actionEnabled(policy: FileOpsPolicy | null, action: FileOpsAction) {
  return !!policy?.enabled && (action === "recycle" ? policy.allow_recycle : policy.allowed_actions.includes(action));
}

export function channelSupports(c: ProviderCapabilities, action: FileOpsAction) {
  if (!c.file_info || !c.list_dir) return false;
  if (action === "move_and_rename") return c.move && c.rename;
  if (action === "recycle") return c.recycle && c.recycle_list && c.recycle_revert;
  return c[action];
}

const reasons: Record<string, string> = {
  fileops_disabled: "云端文件管理默认关闭，请检查部署开关",
  policy_disabled: "账号策略未启用，请在设置中开启",
  admin_session_required: "需要管理员会话",
  insufficient_scope: "权限不足，请使用创建计划的身份并检查授权",
  out_of_authorized_scope: "源目录或目标目录不在授权范围内",
  ancestor_verification_unavailable: "无法核实完整祖先目录，请检查原目录",
  channel_capability_unsupported: "当前通道缺少所需能力，无法自动切换",
  channel_not_configured: "请先在账号连接中配置通道",
  action_not_allowed: "账号策略未允许此动作，请检查动作白名单",
  incompatible_file_type: "不适用于此类型",
  recycle_not_authorized: "账号未授权回收",
  recycle_recoverability_unconfirmed: "无法确认可恢复性，请先检查回收站",
  recycle_bin_password_locked: "回收站有密码锁，无法核对可恢复性",
  recycle_confirmation_required: "请单独确认回收数量",
  recycle_warning: "上游提示回收风险，请在官方客户端核实",
  invalid_input: "请检查文件 ID、目录 CID、相对路径和重复条目",
  invalid_name: "名称或路径无效，请检查各级名称",
  not_found: "找不到记录，请检查 ID 或刷新",
  idempotency_conflict: "请求与先前提交不一致，请刷新计划",
  plan_digest_mismatch: "计划摘要不匹配，请重新预览",
  plan_expired: "计划已过期，请重新预览",
  invalid_plan_state: "计划状态已变化，请刷新后核对",
  directory_exists: "目标目录已存在，无需重复创建",
  target_name_exists: "目标已存在同名条目，跳过以免覆盖",
  double_name_collision: "两种执行顺序都会重名，请手动调整",
  batch_duplicate_target: "同一批次目标路径冲突，请调整",
  source_changed: "源文件已变化，请重新核对",
  target_changed: "目标已变化，请重新核对",
  result_unconfirmed: "无法确认执行结果，请在官方客户端核对",
  revert_unconfirmed: "还原结果待核实，请在官方客户端核对",
  risk_circuit_open: "账号触发风控，等待恢复后再试",
  upstream_auth_expired: "115 授权已失效，请重新授权",
  batch_limit_exceeded: "超出账号单批上限，请分批预览",
  operation_failed: "操作失败，请刷新状态后再试",
};

export function fileOpsReason(value: unknown) {
  const code = value instanceof Error ? value.message : String(value || "");
  return reasons[code] ?? (code ? `请核对请求或刷新后重试（${code}）` : "请核对请求或刷新后重试");
}

export type FileOpsRow = { id: number; action: FileOpsAction; file: string; root: string; path: string };

export function toItem({ action, file, root, path }: FileOpsRow): FileOpsItemInput {
  switch (action) {
    case "recycle": return { action, file_id: file };
    case "rename": return { action, file_id: file, target_name: path };
    case "move": return { action, file_id: file, target_parent_cid: root };
    case "mkdir": return { action, target_root_cid: root, target_rel_path: path };
    case "move_and_rename": return { action, file_id: file, target_root_cid: root, target_rel_path: path };
  }
}

export function validateRows(rows: FileOpsRow[], fromCompare = false) {
  const errors: Record<string, string> = {};
  const seen = new Set<string>();
  for (const { id, action, file, root, path } of rows) {
    if (!fromCompare && action !== "mkdir") {
      if (!validCID(file) || file === "0") errors["file-" + id] = "请输入非零十进制文件 ID，不能有前导零。";
      else if (seen.has(file)) errors["file-" + id] = "同一文件只能选择一次。";
      seen.add(file);
    }
    if (action !== "rename" && action !== "recycle" && !validCID(root)) {
      errors["root-" + id] = "请选择目录或填写有效的十进制 CID。";
    }
    if (!fromCompare && action !== "move" && action !== "recycle") {
      const parts = path.split("/");
      if ((action === "rename" && parts.length > 1) || parts.some((n) => !n || n !== n.trim() || n === "." || n === ".." || n.includes("\\"))) {
        errors["path-" + id] = action === "rename" ? "请只填写新文件名。" : "请填写包含最终名称的相对路径，各段用 / 分隔。";
      }
    }
  }
  return errors;
}
