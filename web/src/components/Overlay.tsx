import { useEffect, useId, useRef, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { IconClose } from "./Icons";
import { Button } from "./ui";

const FOCUSABLE_SELECTOR = [
  'a[href]:not([tabindex="-1"])',
  'button:not([disabled]):not([tabindex="-1"])',
  'input:not([disabled]):not([type="hidden"]):not([tabindex="-1"])',
  'select:not([disabled]):not([tabindex="-1"])',
  'textarea:not([disabled]):not([tabindex="-1"])',
  '[tabindex]:not([tabindex="-1"])',
].join(",");

function getFocusableElements(container: HTMLElement): HTMLElement[] {
  return Array.from(container.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)).filter(
    (el) => el.offsetParent !== null || el.getClientRects().length > 0
  );
}

const overlayStack: { returnFocus: HTMLElement | null }[] = [];

function setAppShellInert(inert: boolean) {
  const shell = document.getElementById("deck-app-shell");
  if (!shell) return;
  if (inert) {
    shell.setAttribute("inert", "");
    shell.setAttribute("aria-hidden", "true");
  } else {
    shell.removeAttribute("inert");
    shell.removeAttribute("aria-hidden");
  }
}

function useOverlayFocusManagement({
  open,
  containerRef,
  initialFocusRef,
  onClose,
}: {
  open: boolean;
  containerRef: React.RefObject<HTMLDivElement | null>;
  initialFocusRef?: React.RefObject<HTMLElement | null>;
  onClose: () => void;
}) {
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;

  useEffect(() => {
    if (!open) return;

    const token = {
      returnFocus: document.activeElement instanceof HTMLElement ? document.activeElement : null,
    };
    overlayStack.push(token);
    setAppShellInert(true);

    const frame = window.requestAnimationFrame(() => {
      if (overlayStack[overlayStack.length - 1] !== token) return;
      if (initialFocusRef?.current) {
        initialFocusRef.current.focus();
        return;
      }
      const root = containerRef.current;
      if (!root) return;
      const focusables = getFocusableElements(root);
      if (focusables.length > 0) {
        focusables[0].focus();
      } else {
        root.focus();
      }
    });

    const onKeyDown = (e: KeyboardEvent) => {
      // 仅由最顶层弹层响应 Escape 与 Tab 焦点闭环，避免嵌套弹层误关下层抽屉
      if (overlayStack[overlayStack.length - 1] !== token) return;

      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        onCloseRef.current();
        return;
      }
      if (e.key === "Tab") {
        const root = containerRef.current;
        if (!root) return;
        const focusables = getFocusableElements(root);
        if (focusables.length === 0) {
          e.preventDefault();
          return;
        }
        const first = focusables[0];
        const last = focusables[focusables.length - 1];
        if (e.shiftKey) {
          if (document.activeElement === first || !root.contains(document.activeElement)) {
            e.preventDefault();
            last.focus();
          }
        } else {
          if (document.activeElement === last || !root.contains(document.activeElement)) {
            e.preventDefault();
            first.focus();
          }
        }
      }
    };

    // 调整视口时，已有焦点不会再次触发 onFocus，需主动避开操作底栏。
    const revealField = () => {
      const field = document.activeElement;
      if (field?.matches("input, textarea, select") && containerRef.current?.contains(field)) {
        field.scrollIntoView({ block: "nearest" });
      }
    };
    window.addEventListener("resize", revealField);
    document.addEventListener("keydown", onKeyDown, true);

    return () => {
      window.cancelAnimationFrame(frame);
      document.removeEventListener("keydown", onKeyDown, true);
      window.removeEventListener("resize", revealField);
      const idx = overlayStack.lastIndexOf(token);
      if (idx === -1) return;
      overlayStack.splice(idx, 1);
      // 抽屉与其确认框同时关闭时，下层可能先卸载。让上层在解除 inert 后负责回焦。
      if (overlayStack[idx]) {
        overlayStack[idx].returnFocus = token.returnFocus;
        return;
      }
      if (overlayStack.length === 0) {
        setAppShellInert(false);
      }
      if (token.returnFocus?.isConnected) {
        token.returnFocus.focus();
      }
    };
  }, [open, containerRef, initialFocusRef]);
}

function OverlayContent({
  titleId,
  title,
  descId,
  description,
  closeLabel,
  onClose,
  children,
}: {
  titleId: string;
  title: string;
  descId: string;
  description?: string;
  closeLabel: string;
  onClose: () => void;
  children: ReactNode;
}) {
  return (
    <div
      className="deck-overlay-content"
      onFocus={(event) => {
        // 短视口中浏览器可能只滚动到插入点，确保字段的整个焦点环可见。
        if (event.currentTarget.clientHeight && event.target.matches("textarea, input, select")) {
          event.target.scrollIntoView({ block: "nearest" });
        }
      }}
    >
      <div className="deck-overlay-header">
        <div className="min-w-0">
          <h2 id={titleId} className="deck-section-title">
            {title}
          </h2>
          {description ? (
            <p id={descId} className="mt-1 mb-0 deck-text-muted">
              {description}
            </p>
          ) : null}
        </div>
        <Button variant="ghost" iconOnly onClick={onClose} aria-label={closeLabel}>
          <IconClose size={20} />
        </Button>
      </div>

      <div className="deck-overlay-body">{children}</div>
    </div>
  );
}

export function Modal({
  open,
  title,
  description,
  onClose,
  children,
  footer,
  large = false,
  initialFocusRef,
}: {
  open: boolean;
  title: string;
  description?: string;
  onClose: () => void;
  children: ReactNode;
  footer?: ReactNode;
  large?: boolean;
  initialFocusRef?: React.RefObject<HTMLElement | null>;
}) {
  const titleId = useId();
  const descId = useId();
  const containerRef = useRef<HTMLDivElement | null>(null);

  useOverlayFocusManagement({ open, containerRef, initialFocusRef, onClose });

  if (!open) return null;

  return createPortal(
    <div
      className="deck-overlay"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) {
          onClose();
        }
      }}
    >
      <div
        ref={containerRef}
        className={`deck-dialog ${large ? "deck-dialog-lg" : ""}`.trim()}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        aria-describedby={description ? descId : undefined}
        tabIndex={-1}
      >
        <OverlayContent
          titleId={titleId}
          title={title}
          descId={descId}
          description={description}
          closeLabel="关闭弹窗"
          onClose={onClose}
        >
          {children}
        </OverlayContent>
        {footer ? <div className="deck-overlay-footer">{footer}</div> : null}
      </div>
    </div>,
    document.body
  );
}

export function ConfirmDialog({
  open,
  title,
  description,
  confirmLabel,
  confirmDisabled = false,
  cancelLabel = "取消",
  danger = true,
  loading = false,
  reserveLoadingWidth,
  onConfirm,
  onCancel,
  children,
}: {
  open: boolean;
  title: string;
  description: string;
  confirmLabel: string;
  confirmDisabled?: boolean;
  cancelLabel?: string;
  danger?: boolean;
  loading?: boolean;
  reserveLoadingWidth?: boolean;
  onConfirm: () => void;
  onCancel: () => void;
  children?: ReactNode;
}) {
  const cancelBtnRef = useRef<HTMLButtonElement | null>(null);

  return (
    <Modal
      open={open}
      title={title}
      description={description}
      onClose={() => {
        if (!loading) onCancel();
      }}
      // 规范第 9 节：破坏性确认弹层初始聚焦于取消按钮，绝不直接聚焦确认删除。
      initialFocusRef={cancelBtnRef}
      footer={
        <>
          <button
            ref={cancelBtnRef}
            type="button"
            className="deck-btn deck-btn-secondary"
            disabled={loading}
            onClick={onCancel}
          >
            {cancelLabel}
          </button>
          <Button
            variant={danger ? "danger" : "primary"}
            disabled={confirmDisabled}
            loading={loading}
            loadingText="处理中…"
            reserveLoadingWidth={reserveLoadingWidth}
            onClick={onConfirm}
          >
            {confirmLabel}
          </Button>
        </>
      }
    >
      {children ? children : <p className="m-0">{description}</p>}
    </Modal>
  );
}

export function Drawer({
  open,
  title,
  description,
  side = "right",
  onClose,
  children,
  footer,
}: {
  open: boolean;
  title: string;
  description?: string;
  side?: "right" | "left";
  onClose: () => void;
  children: ReactNode;
  footer?: ReactNode;
}) {
  const titleId = useId();
  const descId = useId();
  const containerRef = useRef<HTMLDivElement | null>(null);

  useOverlayFocusManagement({ open, containerRef, onClose });

  if (!open) return null;

  return createPortal(
    <div
      className={`deck-drawer-backdrop ${side === "left" ? "deck-drawer-backdrop-left" : ""}`.trim()}
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) {
          onClose();
        }
      }}
    >
      <div
        ref={containerRef}
        className={`deck-drawer ${side === "left" ? "deck-drawer-left" : ""}`.trim()}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        aria-describedby={description ? descId : undefined}
        tabIndex={-1}
      >
        <OverlayContent
          titleId={titleId}
          title={title}
          descId={descId}
          description={description}
          closeLabel="关闭抽屉"
          onClose={onClose}
        >
          {children}
        </OverlayContent>
        {footer ? <div className="deck-overlay-footer">{footer}</div> : null}
      </div>
    </div>,
    document.body
  );
}
