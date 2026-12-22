import { useState, type ButtonHTMLAttributes, type ReactNode } from "react";
import type { BadgeTone } from "../utils/format";
import { IconAlertCircle, IconAlertTriangle, IconCheckCircle, IconCopy, IconInfo } from "./Icons";

export type ButtonVariant = "primary" | "secondary" | "ghost" | "link" | "danger" | "danger-secondary";

interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  variant?: ButtonVariant;
  compact?: boolean;
  iconOnly?: boolean;
  loading?: boolean;
  loadingText?: string;
  reserveLoadingWidth?: boolean;
}

export function Button({
  variant = "secondary",
  compact = false,
  iconOnly = false,
  loading = false,
  loadingText,
  reserveLoadingWidth = false,
  disabled,
  className = "",
  children,
  type = "button",
  ...rest
}: ButtonProps) {
  const variantClass = `deck-btn-${variant}`;
  const classes = [
    "deck-btn",
    variantClass,
    compact ? "deck-btn-compact" : "",
    iconOnly ? "deck-btn-icon" : "",
    loading ? "deck-btn-loading" : "",
    className,
  ]
    .filter(Boolean)
    .join(" ");

  const spinner = loading ? <span className="deck-spinner" aria-hidden="true" /> : null;
  return (
    <button
      type={type}
      className={classes}
      disabled={disabled || loading}
      aria-busy={loading ? "true" : undefined}
      {...rest}
    >
      {reserveLoadingWidth && loadingText ? (
        // 两种文案占同一格，按较宽的一种布局。隐藏的内容不参与无障碍名称计算。
        <span className="inline-grid place-items-center">
          <span className={`col-start-1 row-start-1 ${loading ? "invisible" : ""}`}>{children}</span>
          <span className={`col-start-1 row-start-1 inline-flex items-center gap-2 ${loading ? "" : "invisible"}`}>
            {spinner ?? <span className="size-[var(--icon-sm)]" />}
            {loadingText}
          </span>
        </span>
      ) : (
        <>{spinner}{loading && loadingText ? loadingText : children}</>
      )}
    </button>
  );
}

export function Badge({
  tone = "neutral",
  children,
  className = "",
}: {
  tone?: BadgeTone;
  children: ReactNode;
  className?: string;
}) {
  return <span className={`deck-badge deck-badge-${tone} ${className}`.trim()}>{children}</span>;
}

export function AlertBanner({
  tone = "info",
  title,
  children,
  actions,
  role,
}: {
  tone?: "info" | "success" | "warning" | "danger";
  title?: string;
  children: ReactNode;
  actions?: ReactNode;
  role?: "alert" | "status";
}) {
  const Icon =
    tone === "danger"
      ? IconAlertCircle
      : tone === "warning"
        ? IconAlertTriangle
        : tone === "success"
          ? IconCheckCircle
          : IconInfo;

  return (
    <div className={`deck-alert deck-alert-${tone}`} role={role ?? (tone === "danger" ? "alert" : "status")}>
      <div className="deck-alert-content">
        <span className="shrink-0 mt-0.5">
          <Icon size={20} />
        </span>
        <div className="min-w-0 flex-1">
          {title ? <div className="font-semibold">{title}</div> : null}
          <div className={title ? "mt-1" : ""}>{children}</div>
        </div>
      </div>
      {actions ? <div className="flex flex-wrap items-center gap-2 shrink-0">{actions}</div> : null}
    </div>
  );
}

export function ProgressBar({
  value,
  max = 100,
  label,
  tone = "primary",
}: {
  value: number;
  max?: number;
  label: string;
  tone?: "primary" | "success" | "warning" | "danger";
}) {
  const safeMax = max > 0 ? max : 100;
  const pct = Math.max(0, Math.min(100, Math.round((value / safeMax) * 100)));
  const fillClass = tone === "primary" ? "deck-progress-fill" : `deck-progress-fill deck-progress-fill-${tone}`;
  return (
    <div
      className="deck-progress-track"
      role="progressbar"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={pct}
    >
      <div className={fillClass} style={{ width: `${pct}%` }} />
    </div>
  );
}

export function Field({
  id,
  label,
  required = false,
  help,
  error,
  children,
}: {
  id: string;
  label: string;
  required?: boolean;
  help?: string;
  error?: string | null;
  children: ReactNode;
}) {
  return (
    <div className="deck-field">
      <label htmlFor={id} className="deck-label">
        <span>{label}</span>
        {required ? <span className="deck-required-tag">（必填）</span> : null}
      </label>
      {children}
      {help ? (
        <p id={`${id}-help`} className="deck-help-text">
          {help}
        </p>
      ) : null}
      {error ? (
        <p id={`${id}-error`} className="deck-error-text" role="alert">
          <span className="shrink-0 mt-0.5">
            <IconAlertCircle size={16} />
          </span>
          <span>{error}</span>
        </p>
      ) : null}
    </div>
  );
}

export function fieldDescribedBy(id: string, hasHelp: boolean, hasError: boolean): string | undefined {
  const ids: string[] = [];
  if (hasHelp) ids.push(`${id}-help`);
  if (hasError) ids.push(`${id}-error`);
  return ids.length > 0 ? ids.join(" ") : undefined;
}

/**
 * 表单校验失败时立即聚焦首个无效字段并确保其标签、输入与错误说明滚入可视区（Frontend Standard 第 7 节 MUST）。
 */
export function focusInvalidField(id: string): void {
  const focusAndScroll = (block: ScrollLogicalPosition) => {
    const el = document.getElementById(id);
    if (!(el instanceof HTMLElement)) return;
    const container = el.closest<HTMLElement>(".deck-field") ?? el;
    const scrollArea = el.closest<HTMLElement>(".deck-overlay-content");
    // 短视口放不下整个字段时，优先露出输入框和紧随其后的错误提示。
    if (scrollArea?.clientHeight && container.offsetHeight > scrollArea.clientHeight) {
      el.scrollIntoView({ block: "start" });
    } else {
      container.scrollIntoView({ block });
    }
    el.focus({ preventScroll: true });
  };
  focusAndScroll("center");
  window.requestAnimationFrame(() => {
    focusAndScroll("nearest");
  });
}

export function EmptyState({
  icon,
  title,
  description,
  action,
}: {
  icon?: ReactNode;
  title: string;
  description: string;
  action?: ReactNode;
}) {
  return (
    <div className="deck-card flex flex-col items-center justify-center text-center py-8 px-4 gap-3">
      {icon ? <div className="deck-text-muted">{icon}</div> : null}
      <div className="font-semibold text-base">{title}</div>
      <p className="m-0 max-w-md deck-text-muted">{description}</p>
      {action ? <div className="mt-1 flex flex-wrap justify-center gap-2">{action}</div> : null}
    </div>
  );
}

export function CopyButton({
  value,
  label = "复制",
  ariaLabel,
}: {
  value: string;
  label?: string;
  ariaLabel?: string;
}) {
  const [copied, setCopied] = useState(false);

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 2000);
    } catch {
      // 回退不可用剪贴板环境
    }
  };

  return (
    <Button
      variant="ghost"
      compact
      onClick={() => void handleCopy()}
      aria-label={ariaLabel ?? `${label}：${value}`}
      title={copied ? "已复制" : label}
    >
      <IconCopy size={16} />
      <span>{copied ? "已复制" : label}</span>
    </Button>
  );
}

export function Pagination({
  page,
  pageSize,
  total,
  onPageChange,
  onPageSizeChange,
  loading = false,
}: {
  page: number;
  pageSize: number;
  total: number;
  onPageChange: (nextPage: number) => void;
  onPageSizeChange: (nextSize: number) => void;
  loading?: boolean;
}) {
  const totalPages = Math.max(1, Math.ceil(total / pageSize));
  return (
    <div className="deck-pagination" aria-label="分页导航">
      <div className="deck-text-muted tabular-nums">
        共 {total} 条记录 · 第 {page} / {totalPages} 页
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <label className="inline-flex items-center gap-2">
          <span className="deck-text-muted whitespace-nowrap">每页</span>
          <select
            className="deck-select deck-select-compact deck-select-auto"
            value={pageSize}
            onChange={(e) => onPageSizeChange(Number(e.target.value))}
            disabled={loading}
            aria-label="每页显示条数"
          >
            <option value={20}>20 条</option>
            <option value={50}>50 条</option>
            <option value={100}>100 条</option>
          </select>
        </label>
        <Button
          variant="secondary"
          compact
          disabled={loading || page <= 1}
          onClick={() => onPageChange(page - 1)}
        >
          上一页
        </Button>
        <Button
          variant="secondary"
          compact
          disabled={loading || page >= totalPages}
          onClick={() => onPageChange(page + 1)}
        >
          下一页
        </Button>
      </div>
    </div>
  );
}
