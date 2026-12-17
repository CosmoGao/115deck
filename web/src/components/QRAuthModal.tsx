import { useCallback, useEffect, useRef, useState } from "react";
import {
  api,
  type CookieClientChannel,
  type CookieQRStartSession,
  type PKCEStartSession,
  type QRStatus,
} from "../api";
import { formatCookieClientChannel, formatCountdownTo } from "../utils/format";
import { Modal } from "./Overlay";
import { QRCodeSvg } from "./QRCodeSvg";
import { AlertBanner, Badge, Button } from "./ui";

export type QRAuthMode =
  | {
      kind: "openapi";
      accountId: string;
      accountName: string;
      appId: string;
    }
  | {
      kind: "cookie";
      accountId: string;
      accountName: string;
      clientChannel: CookieClientChannel;
    };

const INITIAL_POLL_DELAY_MS = 1200;
const NEXT_POLL_DELAY_MS = 2000;

export function QRAuthModal({
  mode,
  onClose,
  onAuthorized,
}: {
  mode: QRAuthMode | null;
  onClose: () => void;
  onAuthorized: () => void;
}) {
  const [starting, setStarting] = useState(false);
  const [startError, setStartError] = useState<string | null>(null);
  const [session, setSession] = useState<PKCEStartSession | CookieQRStartSession | null>(null);
  const [status, setStatus] = useState<QRStatus>("waiting");
  const [statusMessage, setStatusMessage] = useState<string>("请使用 115 手机客户端扫描二维码");
  const [pollError, setPollError] = useState<string | null>(null);
  const [tokenVersion, setTokenVersion] = useState<number | null>(null);
  const [nowMs, setNowMs] = useState(() => Date.now());

  // 参照 Overlay.tsx 的 onCloseRef 模式：保持最新回调引用，防止父组件倒计时重渲染重置轮询定时器
  const onAuthorizedRef = useRef(onAuthorized);
  onAuthorizedRef.current = onAuthorized;

  const activeSessionRef = useRef<{ kind: "openapi" | "cookie"; accountId: string; sessionId: string } | null>(null);
  const finishedRef = useRef(false);

  const cancelPendingPKCE = useCallback(() => {
    const active = activeSessionRef.current;
    if (active && active.kind === "openapi" && !finishedRef.current) {
      void api.cancelOpenAPIQR(active.accountId, active.sessionId).catch(() => {});
    }
    activeSessionRef.current = null;
  }, []);

  const startSession = useCallback(
    async (target: QRAuthMode) => {
      cancelPendingPKCE();
      finishedRef.current = false;
      setStarting(true);
      setStartError(null);
      setPollError(null);
      setSession(null);
      setStatus("waiting");
      setTokenVersion(null);
      setStatusMessage("正在向 115 申请扫码会话…");

      try {
        if (target.kind === "openapi") {
          const res = await api.startOpenAPIQR(target.accountId, target.appId);
          setSession(res.session);
          activeSessionRef.current = {
            kind: "openapi",
            accountId: target.accountId,
            sessionId: res.session.session_id,
          };
          setStatusMessage("请使用 115 手机客户端扫码并确认 OpenAPI PKCE 授权。");
        } else {
          const res = await api.startCookieQR(target.accountId, target.clientChannel);
          setSession(res.session);
          activeSessionRef.current = {
            kind: "cookie",
            accountId: target.accountId,
            sessionId: res.session.session_id,
          };
          setStatusMessage(
            `请使用 115 手机客户端扫码登录（独立端：${formatCookieClientChannel(target.clientChannel)}）。`
          );
        }
      } catch (err) {
        setStartError(err instanceof Error ? err.message : "发起扫码授权失败");
      } finally {
        setStarting(false);
      }
    },
    [cancelPendingPKCE]
  );

  useEffect(() => {
    if (!mode) {
      cancelPendingPKCE();
      setSession(null);
      return;
    }
    void startSession(mode);
    return () => {
      cancelPendingPKCE();
    };
  }, [mode, startSession, cancelPendingPKCE]);

  useEffect(() => {
    if (!session) return;
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [session]);

  // 串行递归 setTimeout 轮询（不依赖 onAuthorized / status，避免慢响应并发重叠或父组件重渲染饿死定时器）
  useEffect(() => {
    if (!mode || !session) return;

    let cancelled = false;
    let inFlight = false;
    let timer: number | null = null;
    const sessionId = session.session_id;
    const accountId = mode.accountId;
    const kind = mode.kind;

    const scheduleNext = (delayMs: number) => {
      if (cancelled || finishedRef.current) return;
      timer = window.setTimeout(() => {
        void pollOnce();
      }, delayMs);
    };

    const pollOnce = async () => {
      if (cancelled || finishedRef.current || inFlight) return;
      inFlight = true;
      try {
        if (kind === "openapi") {
          const res = await api.pollOpenAPIQR(accountId, sessionId);
          if (cancelled) return;
          const nextStatus = res.result.status;
          setPollError(null);
          setStatus(nextStatus);
          if (res.result.message) {
            setStatusMessage(res.result.message);
          } else if (nextStatus === "scanned") {
            setStatusMessage("已扫码，请在手机端点击确认授权…");
          } else if (nextStatus === "authorized") {
            setStatusMessage("OpenAPI 授权成功，令牌已加密落盘并建立双写备份。");
          } else if (nextStatus === "expired") {
            setStatusMessage("二维码已过期，请点击下方重新生成。");
          } else if (nextStatus === "cancelled") {
            setStatusMessage("授权已取消，如需继续请重新生成二维码。");
          }
          if (res.result.token_version) {
            setTokenVersion(res.result.token_version);
          }
          if (nextStatus === "authorized" || nextStatus === "expired" || nextStatus === "cancelled") {
            finishedRef.current = true;
            if (nextStatus === "authorized") {
              onAuthorizedRef.current();
            }
            return;
          }
        } else {
          const res = await api.pollCookieQR(accountId, sessionId);
          if (cancelled) return;
          const nextStatus = res.result.status;
          setPollError(null);
          setStatus(nextStatus);
          if (res.result.message) {
            setStatusMessage(res.result.message);
          } else if (nextStatus === "scanned") {
            setStatusMessage("已扫码，请在手机端确认独立端登录…");
          } else if (nextStatus === "authorized") {
            setStatusMessage("独立端 Cookie 授权成功，凭据已加密保存。");
          } else if (nextStatus === "expired") {
            setStatusMessage("二维码已过期，请点击下方重新生成。");
          } else if (nextStatus === "cancelled") {
            setStatusMessage("扫码登录已取消，如需继续请重新生成二维码。");
          }
          if (nextStatus === "authorized" || nextStatus === "expired" || nextStatus === "cancelled") {
            finishedRef.current = true;
            if (nextStatus === "authorized") {
              onAuthorizedRef.current();
            }
            return;
          }
        }
      } catch (err) {
        if (cancelled) return;
        setPollError(err instanceof Error ? err.message : "轮询扫码状态失败");
      } finally {
        inFlight = false;
      }
      scheduleNext(NEXT_POLL_DELAY_MS);
    };

    scheduleNext(INITIAL_POLL_DELAY_MS);

    return () => {
      cancelled = true;
      if (timer !== null) {
        window.clearTimeout(timer);
      }
    };
  }, [mode, session]);

  const handleClose = () => {
    cancelPendingPKCE();
    onClose();
  };

  const title = !mode
    ? ""
    : mode.kind === "openapi"
      ? `OpenAPI PKCE 扫码授权 · ${mode.accountName}`
      : `独立端扫码授权 · ${mode.accountName}`;

  const description = !mode
    ? undefined
    : mode.kind === "openapi"
      ? `使用您自配的 AppID（${mode.appId}）完成 RFC 7636 PKCE 扫码授权，code_verifier 仅驻留内存并在换票或关闭后立即擦除。`
      : `独立端渠道：${formatCookieClientChannel(mode.clientChannel)}，避免与网页端或主客户端互踢。`;

  const statusTone =
    status === "authorized"
      ? "success"
      : status === "scanned"
        ? "info"
        : status === "expired" || status === "cancelled"
          ? "warning"
          : "neutral";

  const statusText: Record<QRStatus, string> = {
    waiting: "等待扫码",
    scanned: "已扫码待确认",
    authorized: "授权成功",
    expired: "二维码已过期",
    cancelled: "已取消",
  };

  return (
    <Modal
      open={Boolean(mode)}
      title={title}
      description={description}
      onClose={handleClose}
      footer={
        <>
          {mode && (status === "expired" || status === "cancelled" || startError) ? (
            <Button variant="primary" loading={starting} loadingText="生成中…" onClick={() => void startSession(mode)}>
              重新生成二维码
            </Button>
          ) : null}
          <Button variant={status === "authorized" ? "primary" : "secondary"} onClick={handleClose}>
            {status === "authorized" ? "完成" : "关闭"}
          </Button>
        </>
      }
    >
      <div className="flex flex-col items-center gap-4">
        {starting ? (
          <div className="py-8 flex flex-col items-center gap-3" role="status" aria-live="polite">
            <span className="deck-spinner" aria-hidden="true" />
            <p className="m-0 deck-text-muted">正在生成授权二维码…</p>
          </div>
        ) : startError ? (
          <div className="w-full">
            <AlertBanner tone="danger" title="无法发起扫码授权">
              {startError}
            </AlertBanner>
          </div>
        ) : session ? (
          <>
            <QRCodeSvg
              value={session.qrcode}
              size={220}
              label={mode?.kind === "openapi" ? "115 OpenAPI PKCE 扫码授权二维码" : "115 独立端扫码登录二维码"}
            />

            <div className="flex flex-wrap items-center justify-center gap-2">
              <Badge tone={statusTone}>{statusText[status]}</Badge>
              {status !== "authorized" ? (
                <span className="deck-text-muted tabular-nums">
                  剩余有效期：{formatCountdownTo(session.expires_at, nowMs)}
                </span>
              ) : null}
              {tokenVersion ? (
                <Badge tone="info" className="font-mono-code">
                  token v{tokenVersion}
                </Badge>
              ) : null}
            </div>

            <p className="m-0 text-center" role="status" aria-live="polite">
              {statusMessage}
            </p>

            {pollError ? (
              <div className="w-full">
                <AlertBanner tone="warning" title="状态轮询暂时异常（将自动重试）">
                  {pollError}
                </AlertBanner>
              </div>
            ) : null}
          </>
        ) : null}
      </div>
    </Modal>
  );
}
