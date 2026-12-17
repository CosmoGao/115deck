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
    default:
      return ev;
  }
}

export const ALL_NOTIFY_EVENTS: ReadonlyArray<{ value: string; label: string; description: string }> = [
  { value: "auth_expired", label: "凭据过期", description: "OpenAPI 或独立端 Cookie 失效需要重新授权" },
  { value: "risk_circuit", label: "风控熔断", description: "触发 405/429 限流或验证码进入退避窗口" },
  { value: "sync_failed", label: "同步失败", description: "同步批次扫描或上传发生异常失败" },
  { value: "sync_conflict", label: "冲突与命名拦截", description: "发现同名异 SHA-1 冲突或命名兼容问题" },
];
