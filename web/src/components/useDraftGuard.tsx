import { useEffect, useRef, useState } from "react";
import { ConfirmDialog } from "./Overlay";

// 只记录用户编辑和选择器确认，自动预填不算修改。提交成功由调用方直接关闭。
export function useDraftGuard(open: boolean, busy: boolean, onClose: () => void) {
  const dirty = useRef(false);
  const [discard, setDiscard] = useState<(() => void) | null>(null);

  useEffect(() => {
    if (!open) {
      dirty.current = false;
      setDiscard(null);
    }
  }, [open]);

  const requestLeave = (leave: () => void) => {
    if (busy) return;
    if (dirty.current) setDiscard(() => leave);
    else leave();
  };

  return {
    markDirty: () => {
      dirty.current = true;
    },
    requestClose: () => requestLeave(onClose),
    requestLeave,
    confirmation: (
      <ConfirmDialog
        open={open && discard !== null}
        title="放弃未保存的修改？"
        description="关闭后将丢失本次填写的内容，无法恢复。"
        confirmLabel="放弃并关闭"
        cancelLabel="继续编辑"
        onCancel={() => setDiscard(null)}
        onConfirm={() => {
          setDiscard(null);
          discard?.();
        }}
      >
        <p className="m-0">选择「继续编辑」可保留当前输入。</p>
      </ConfirmDialog>
    ),
  };
}
