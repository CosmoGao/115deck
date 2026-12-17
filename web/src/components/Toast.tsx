import { createContext, useCallback, useContext, useState, type ReactNode } from "react";
import { IconAlertCircle, IconAlertTriangle, IconCheckCircle, IconClose, IconInfo } from "./Icons";
import { Button } from "./ui";

export type ToastTone = "info" | "success" | "warning" | "danger";

interface ToastItem {
  id: number;
  tone: ToastTone;
  message: string;
}

interface ToastContextValue {
  pushToast: (message: string, tone?: ToastTone) => void;
}

const ToastContext = createContext<ToastContextValue>({
  pushToast: () => {},
});

let nextToastId = 1;

export function ToastProvider({ children }: { children: ReactNode }) {
  const [items, setItems] = useState<ToastItem[]>([]);

  const dismiss = useCallback((id: number) => {
    setItems((prev) => prev.filter((item) => item.id !== id));
  }, []);

  const pushToast = useCallback(
    (message: string, tone: ToastTone = "info") => {
      const id = nextToastId++;
      setItems((prev) => [...prev, { id, tone, message }].slice(-2));
      window.setTimeout(() => {
        dismiss(id);
      }, 5000);
    },
    [dismiss]
  );

  return (
    <ToastContext.Provider value={{ pushToast }}>
      {children}
      <div className="deck-toast-stack" aria-live="polite" aria-atomic="false">
        {items.map((item) => {
          const Icon =
            item.tone === "success"
              ? IconCheckCircle
              : item.tone === "warning"
                ? IconAlertTriangle
                : item.tone === "danger"
                  ? IconAlertCircle
                  : IconInfo;
          const iconClass =
            item.tone === "success"
              ? "deck-text-success"
              : item.tone === "warning"
                ? "deck-text-warning"
                : item.tone === "danger"
                  ? "deck-text-danger"
                  : "deck-text-info";

          return (
            <div key={item.id} className={`deck-toast deck-toast-${item.tone}`} role="status">
              <div className="flex items-start gap-2 min-w-0">
                <span className={`shrink-0 mt-0.5 ${iconClass}`}>
                  <Icon size={20} />
                </span>
                <span className="break-words">{item.message}</span>
              </div>
              <Button
                variant="ghost"
                compact
                iconOnly
                onClick={() => dismiss(item.id)}
                aria-label="关闭通知"
              >
                <IconClose size={16} />
              </Button>
            </div>
          );
        })}
      </div>
    </ToastContext.Provider>
  );
}

export function useToast() {
  return useContext(ToastContext);
}
