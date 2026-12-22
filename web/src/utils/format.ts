import type { AccountStatus, ChannelType, RoutingMode } from "../api";

export function formatBytes(bytes: number | null | undefined): string {
  if (bytes === null || bytes === undefined || Number.isNaN(bytes) || bytes < 0) {
    return "—";
  }
  if (bytes === 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let value = bytes;
  let idx = 0;
  while (value >= 1024 && idx < units.length - 1) {
    value /= 1024;
    idx += 1;
  }
  const fixed = idx === 0 ? 0 : value >= 100 ? 0 : value >= 10 ? 1 : 2;
  return `${value.toFixed(fixed)} ${units[idx]}`;
}

export function formatSpeed(bytesPerSec: number | null | undefined): string {
  if (bytesPerSec === null || bytesPerSec === undefined || Number.isNaN(bytesPerSec) || bytesPerSec < 0) {
    return "—";
  }
  if (bytesPerSec === 0) return "0 B/s";
  return `${formatBytes(bytesPerSec)}/s`;
}

export function formatPercent(ratio: number | null | undefined): string {
  if (ratio === null || ratio === undefined || Number.isNaN(ratio)) {
    return "—";
  }
  return `${(ratio * 100).toFixed(1)}%`;
}

export function formatDateTime(iso: string | null | undefined): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "—";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(
    d.getMinutes()
  )}:${pad(d.getSeconds())}`;
}

export function formatCountdownTo(iso: string | null | undefined, nowMs: number): string {
  if (!iso) return "—";
  const target = new Date(iso).getTime();
  if (Number.isNaN(target)) return "—";
  const diffSec = Math.floor((target - nowMs) / 1000);
  if (diffSec <= 0) return "已到期";
  return formatDurationSeconds(diffSec);
}

export function formatDurationSeconds(totalSec: number): string {
  if (totalSec <= 0) return "0 秒";
  const days = Math.floor(totalSec / 86400);
  const hours = Math.floor((totalSec % 86400) / 3600);
  const mins = Math.floor((totalSec % 3600) / 60);
  const secs = totalSec % 60;
  const parts: string[] = [];
  if (days > 0) parts.push(`${days} 天`);
  if (hours > 0) parts.push(`${hours} 小时`);
  if (mins > 0) parts.push(`${mins} 分`);
  if (days === 0 && (secs > 0 || parts.length === 0)) parts.push(`${secs} 秒`);
  return parts.join(" ");
}

export function formatRoutingMode(mode: RoutingMode | string): string {
  switch (mode) {
    case "openapi_preferred":
      return "OpenAPI 优先";
    case "openapi_only":
      return "仅 OpenAPI";
    case "cookie_only":
      return "仅独立端 Cookie";
    default:
      return mode || "—";
  }
}

export function formatChannelName(ch: ChannelType | string | undefined): string {
  switch (ch) {
    case "openapi":
      return "OpenAPI";
    case "cookie":
      return "独立端 Cookie";
    default:
      return "未激活";
  }
}

export function formatCookieClientChannel(ch: string | undefined): string {
  switch (ch) {
    case "alipaymini":
      return "支付宝小程序 (alipaymini)";
    case "wechatmini":
      return "微信小程序 (wechatmini)";
    case "tv":
      return "电视端 (tv)";
    case "qandroid":
      return "安卓平板端 (qandroid)";
    default:
      return ch || "—";
  }
}

export type BadgeTone = "neutral" | "success" | "warning" | "danger" | "info";

export function accountStatusBadge(status: AccountStatus): { label: string; tone: BadgeTone } {
  switch (status) {
    case "active_openapi":
      return { label: "OpenAPI 在线", tone: "success" };
    case "active_cookie":
      return { label: "Cookie 在线", tone: "success" };
    case "degraded_cookie":
      return { label: "已降级至 Cookie", tone: "warning" };
    case "risk_paused":
      return { label: "风控熔断暂停", tone: "danger" };
    case "auth_expired":
      return { label: "凭据已过期", tone: "danger" };
    case "unconfigured":
    default:
      return { label: "未配置凭据", tone: "neutral" };
  }
}

export function runStatusBadge(status: string): { label: string; tone: BadgeTone } {
  switch (status) {
    case "running":
      return { label: "运行中", tone: "info" };
    case "pending":
      return { label: "排队中", tone: "neutral" };
    case "completed":
      return { label: "已完成", tone: "success" };
    case "paused":
      return { label: "已暂停", tone: "warning" };
    case "paused_risk":
      return { label: "风控暂停", tone: "danger" };
    case "cancelled":
      return { label: "已取消", tone: "neutral" };
    case "interrupted":
      return { label: "重启中断", tone: "warning" };
    case "failed":
      return { label: "执行失败", tone: "danger" };
    default:
      return { label: status || "未知", tone: "neutral" };
  }
}

export function fileStateBadge(state: string): { label: string; tone: BadgeTone } {
  switch (state) {
    case "pending":
      return { label: "待同步", tone: "neutral" };
    case "uploading":
      return { label: "传输中", tone: "info" };
    case "synced":
      return { label: "已同步", tone: "success" };
    case "conflict":
      return { label: "同名异哈希冲突", tone: "warning" };
    case "naming_blocked":
      return { label: "命名兼容拦截", tone: "warning" };
    case "failed":
      return { label: "失败", tone: "danger" };
    case "acknowledged":
      return { label: "已知晓", tone: "neutral" };
    case "skipped":
      return { label: "已跳过", tone: "neutral" };
    default:
      return { label: state || "未知", tone: "neutral" };
  }
}

export function triggerTypeLabel(trigger: string): string {
  switch (trigger) {
    case "manual":
      return "手动触发";
    case "cron":
      return "定时排程";
    case "recovery":
      return "重启恢复";
    default:
      return trigger || "—";
  }
}

export function notifyEventLabel(ev: string): string {
  switch (ev) {
    case "auth_expired":
      return "凭据过期";
    case "risk_circuit":
      return "风控熔断";
    case "sync_failed":
      return "同步失败";
    case "sync_conflict":
      return "冲突/命名拦截";
    case "insights_patrol":
      return "盘库巡检摘要";
    case "download_task":
      return "校验补全下载通知";
    case "fileops":
      return "云端文件整理/回收摘要";
    case "offline_task":
      return "离线下载编排通知";
    default:
      return ev;
  }
}

export const ALL_NOTIFY_EVENTS: ReadonlyArray<{ value: string; label: string; description: string }> = [
  { value: "fileops", label: "云端文件整理/回收摘要", description: "计划完成、失败或还原时发送脱敏计数" },
  { value: "auth_expired", label: "凭据过期", description: "OpenAPI 或独立端 Cookie 失效需要重新授权" },
  { value: "risk_circuit", label: "风控熔断", description: "触发 405/429 限流或验证码进入退避窗口" },
  { value: "sync_failed", label: "同步失败", description: "同步批次扫描或上传发生异常失败" },
  { value: "sync_conflict", label: "冲突与命名拦截", description: "发现同名异 SHA-1 冲突或命名兼容问题" },
  {
    value: "insights_patrol",
    label: "盘库巡检摘要",
    description: "定时盘库巡检完成或失败时发送脱敏聚合指标（不含真实路径或文件名）",
  },
  {
    value: "download_task",
    label: "校验补全下载通知",
    description: "补全下载任务完成或失败时发送脱敏聚合统计（不含本地路径、文件名或签名直链）",
  },
  {
    value: "offline_task",
    label: "离线下载编排通知",
    description: "115 离线下载任务完成或失败时发送脱敏状态通知（不含原始链接或私密参数）",
  },
];

export function snapshotModeLabel(mode: string | undefined): string {
  switch (mode) {
    case "auto":
      return "自动推荐（低风控分页）";
    case "paged_bfs":
      return "低风控分页递归";
    case "export_dir":
      return "尝试目录树导出（自动回退）";
    default:
      return mode || "—";
  }
}

export function snapshotStrategyLabel(strategy: string | undefined): string {
  switch (strategy) {
    case "paged_bfs":
      return "低风控分页递归";
    case "export_dir":
      return "目录树导出";
    case "export_dir_fallback_bfs":
      return "导出回退分页递归";
    default:
      return strategy || "—";
  }
}

export interface CompareCategoryInfo {
  value: "matched" | "local_only" | "remote_only" | "conflict_sha1" | "moved_or_renamed";
  label: string;
  shortLabel: string;
  description: string;
  tone: BadgeTone;
}

export const COMPARE_CATEGORIES: ReadonlyArray<CompareCategoryInfo> = [
  {
    value: "matched",
    label: "完全一致",
    shortLabel: "完全一致",
    description: "本地与云端同路径文件体积及 SHA-1 校验一致",
    tone: "success",
  },
  {
    value: "local_only",
    label: "本地独有（待备份）",
    shortLabel: "本地独有",
    description: "本地存在且云端同路径与同 SHA-1 均未命中",
    tone: "info",
  },
  {
    value: "remote_only",
    label: "云端独有",
    shortLabel: "云端独有",
    description: "云端缓存存在但本地源目录同路径不存在",
    tone: "neutral",
  },
  {
    value: "conflict_sha1",
    label: "同名异 SHA-1（冲突错位）",
    shortLabel: "同名冲突",
    description: "同相对路径存在但文件体积或 SHA-1 不一致",
    tone: "danger",
  },
  {
    value: "moved_or_renamed",
    label: "异路径同 SHA-1（已存在/疑似改名）",
    shortLabel: "疑似改名",
    description: "本地路径在云端不存在，但相同 SHA-1 已存在于云端其他位置",
    tone: "warning",
  },
];

export function compareCategoryMeta(category: string): CompareCategoryInfo {
  const found = COMPARE_CATEGORIES.find((item) => item.value === category);
  if (found) return found;
  return {
    value: "remote_only",
    label: category || "未知分类",
    shortLabel: category || "未知",
    description: "",
    tone: "neutral",
  };
}

export function namingSourceTypeLabel(sourceType: string | undefined): string {
  switch (sourceType) {
    case "local":
      return "本地 :ro 源目录";
    case "remote_snapshot":
      return "云端快照缓存";
    default:
      return sourceType || "—";
  }
}

export function namingSeverityBadge(severity: string): { label: string; tone: BadgeTone } {
  switch (severity) {
    case "error":
      return { label: "错误", tone: "danger" };
    case "warning":
      return { label: "警告", tone: "warning" };
    default:
      return { label: severity || "提示", tone: "neutral" };
  }
}

export interface NamingRuleInfo {
  code: string;
  label: string;
  group: string;
  severity: "error" | "warning";
  description: string;
}

export const NAMING_RULES: ReadonlyArray<NamingRuleInfo> = [
  {
    code: "leading_trailing_space",
    label: "首尾空格",
    group: "首尾空格与撞名",
    severity: "error",
    description: "名称含前导或尾随 ASCII 空格，115 云端会自动裁剪导致错位",
  },
  {
    code: "leading_trailing_space_collision",
    label: "去空格同级撞名",
    group: "首尾空格与撞名",
    severity: "error",
    description: "去除首尾空格后与同目录已有条目重名冲突",
  },
  {
    code: "utf8_length_exceeded",
    label: "单段超长 (>255B)",
    group: "超长与短名风险",
    severity: "error",
    description: "单路径段 UTF-8 字节长度超过 255 字节上限",
  },
  {
    code: "short_name_8dot3_risk",
    label: "8.3 短名截断风险",
    group: "超长与短名风险",
    severity: "warning",
    description: "命中 SMB/FAT 历史 8.3 短名形态（如 NAME~1.EXT）",
  },
  {
    code: "path_too_long",
    label: "全路径超长 (>4096B)",
    group: "超长与短名风险",
    severity: "warning",
    description: "相对全路径 UTF-8 总字节数超过 4096 字节安全上限",
  },
  {
    code: "illegal_control_char",
    label: "非法控制字符",
    group: "控制字符",
    severity: "error",
    description: "包含 0x00–0x1F（换行/制表符等）或 0x7F 不可见控制字符",
  },
  {
    code: "cross_platform_illegal_char",
    label: "跨平台非法字符",
    group: "跨平台兼容",
    severity: "warning",
    description: '包含 Windows/SMB 非法字符 < > : " \\ | ? *',
  },
  {
    code: "trailing_dot",
    label: "尾随点号",
    group: "跨平台兼容",
    severity: "warning",
    description: "名称以点号 . 结尾，Windows/SMB 客户端可能不兼容",
  },
  {
    code: "windows_reserved_name",
    label: "Windows 保留设备名",
    group: "跨平台兼容",
    severity: "warning",
    description: "基名命中 CON/PRN/AUX/NUL/COM1-9/LPT1-9 等系统保留名",
  },
  {
    code: "case_insensitive_collision",
    label: "同目录大小写碰撞",
    group: "大小写碰撞",
    severity: "warning",
    description: "同目录存在仅大小写不同的条目，跨平台挂载易引发覆盖错位",
  },
];

export function namingRuleLabel(code: string): string {
  const found = NAMING_RULES.find((item) => item.code === code);
  return found ? found.label : code;
}

export function storageCategoryLabel(category: string): string {
  switch (category) {
    case "video":
      return "视频";
    case "audio":
      return "音频";
    case "image":
      return "图片";
    case "archive":
      return "压缩包";
    case "document":
      return "文档";
    case "disk_image":
      return "镜像文件";
    case "other":
      return "其他";
    default:
      return category || "其他";
  }
}

export function temperatureBucketLabel(bucket: string, fallbackLabel?: string): string {
  switch (bucket) {
    case "hot_30d":
      return "30 天内";
    case "warm_90d":
      return "30–90 天";
    case "cool_1y":
      return "90 天–1 年";
    case "cold_3y":
      return "1–3 年";
    case "archive_3y_plus":
      return "3 年以上";
    case "unknown":
      return "未知时间";
    default:
      return fallbackLabel || bucket || "未知";
  }
}

export function downloadTaskStatusBadge(status: string): { label: string; tone: BadgeTone } {
  switch (status) {
    case "running":
      return { label: "下载中", tone: "info" };
    case "pending":
      return { label: "排队中", tone: "neutral" };
    case "paused":
      return { label: "已暂停", tone: "warning" };
    case "paused_risk":
      return { label: "风控暂停", tone: "danger" };
    case "interrupted":
      return { label: "重启中断", tone: "warning" };
    case "completed":
      return { label: "已完成", tone: "success" };
    case "completed_with_issues":
      return { label: "完成（含冲突/失败）", tone: "warning" };
    case "failed":
      return { label: "执行失败", tone: "danger" };
    case "cancelled":
      return { label: "已取消", tone: "neutral" };
    default:
      return { label: status || "未知", tone: "neutral" };
  }
}

export function downloadItemStatusBadge(status: string): { label: string; tone: BadgeTone } {
  switch (status) {
    case "pending":
      return { label: "等待下载", tone: "neutral" };
    case "downloading":
      return { label: "断点下载中", tone: "info" };
    case "verifying":
      return { label: "SHA-1 校验中", tone: "info" };
    case "completed":
      return { label: "校验落盘", tone: "success" };
    case "skipped_verified":
      return { label: "已存在且校验一致", tone: "success" };
    case "conflict":
      return { label: "同名异哈希冲突", tone: "warning" };
    case "paused":
      return { label: "已暂停", tone: "warning" };
    case "cancelled":
      return { label: "已取消", tone: "neutral" };
    case "failed":
      return { label: "失败", tone: "danger" };
    default:
      return { label: status || "未知", tone: "neutral" };
  }
}

export function downloadSourceTypeLabel(sourceType: string | undefined): string {
  switch (sourceType) {
    case "file":
      return "单文件";
    case "dir":
      return "云端目录递归";
    case "compare_remote_only":
      return "离线比对云端独有";
    default:
      return sourceType || "—";
  }
}

export function downloadConflictPolicyLabel(policy: string | undefined): string {
  switch (policy) {
    case "skip_and_record":
      return "跳过并记录冲突（默认安全）";
    case "rename_with_suffix":
      return "冲突后缀保留副本";
    default:
      return policy || "—";
  }
}

export function downloadPhaseLabel(phase: string | undefined): string {
  switch (phase) {
    case "fetching_url":
      return "获取直链";
    case "downloading":
      return "Range 下载中";
    case "verifying":
      return "SHA-1 校验中";
    case "committing":
      return "原子落盘中";
    case "completed":
      return "单文件完成";
    default:
      return phase || "处理中";
  }
}

export function offlineStatusBadge(status: string): { label: string; tone: BadgeTone } {
  switch (status) {
    case "submitted":
      return { label: "已提交", tone: "info" };
    case "pending":
      return { label: "云端排队中", tone: "neutral" };
    case "downloading":
      return { label: "云端下载中", tone: "info" };
    case "completed":
      return { label: "已完成", tone: "success" };
    case "failed":
      return { label: "失败", tone: "danger" };
    case "unknown":
    default:
      return { label: status === "unknown" ? "待同步" : status || "未知", tone: "neutral" };
  }
}

export function apiKeyStatusBadge(item: {
  active: boolean;
  revoked_at?: string | null;
  expires_at?: string | null;
}): { label: string; tone: BadgeTone } {
  if (item.revoked_at) {
    return { label: "已吊销", tone: "danger" };
  }
  if (!item.active) {
    return { label: "已过期", tone: "warning" };
  }
  return { label: "生效中", tone: "success" };
}

export function triggerBlobDownload(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}
