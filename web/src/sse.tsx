import { createContext, useContext, useEffect, useState, type ReactNode } from "react";
import type { RiskAccountState, SyncRun } from "./api";

export interface TransferProgressPayload {
  job_id: string;
  run_id: string;
  account_id: string;
  file_index_id: string;
  rel_path: string;
  phase: "hashing" | "init" | "uploading" | "rapid_hit" | "completed" | string;
  channel?: string;
  bytes_transferred: number;
  total_bytes: number;
  bytes_per_second: number;
  current_part?: number;
  total_parts?: number;
  completed_parts?: number;
  resumed?: boolean;
  timestamp: string;
}

export interface RunUpdatedPayload {
  account_id?: string;
  job_id?: string;
  job_name?: string;
  run?: SyncRun;
}

export interface LiveEventRecord {
  id: string;
  type: string;
  timestamp: string;
  summary: string;
}

export interface LiveStreamState {
  status: "connecting" | "connected" | "reconnecting" | "disconnected";
  lastHeartbeatAt: string | null;
  transfersByJob: Record<string, TransferProgressPayload>;
  activeTransfer: TransferProgressPayload | null;
  recentEvents: LiveEventRecord[];
  /** 单调递增的版本号，供页面按需触发轻量局部刷新 */
  syncVersion: number;
  accountVersion: number;
}

const initialStreamState: LiveStreamState = {
  status: "disconnected",
  lastHeartbeatAt: null,
  transfersByJob: {},
  activeTransfer: null,
  recentEvents: [],
  syncVersion: 0,
  accountVersion: 0,
};

const LiveStreamContext = createContext<LiveStreamState>(initialStreamState);

const BUS_EVENT_TYPES = [
  "sync.transfer_progress",
  "sync.run_updated",
  "sync.run_failed",
  "sync.run_conflict",
  "sync.issue_detected",
  "provider.status_changed",
  "auth.token_refreshed",
  "auth.token_reconciled",
  "auth.expired",
  "auth.cookie_expired",
  "risk.circuit_opened",
  "risk.circuit_resumed",
] as const;

interface Envelope {
  id?: string;
  type?: string;
  timestamp?: string;
  payload?: unknown;
}

function summarizeEvent(type: string, payload: unknown): string {
  const p = (payload ?? {}) as Record<string, unknown>;
  switch (type) {
    case "sync.transfer_progress": {
      const tp = payload as TransferProgressPayload;
      const phaseMap: Record<string, string> = {
        hashing: "哈希计算中",
        init: "秒传初始化",
        uploading: "分片上传中",
        rapid_hit: "秒传命中",
        completed: "上传完成",
      };
      return `${phaseMap[tp.phase] ?? tp.phase}：${tp.rel_path}`;
    }
    case "sync.run_updated": {
      const rp = payload as RunUpdatedPayload;
      return `批次状态更新：${rp.job_name ?? rp.job_id ?? "任务"}（${rp.run?.status ?? "更新"}）`;
    }
    case "sync.run_failed":
      return `同步失败：${String(p.job_name ?? p.job_id ?? "任务")} ${String(p.error_message ?? "")}`.trim();
    case "sync.run_conflict":
      return `发现冲突/命名异常：${String(p.job_name ?? p.job_id ?? "任务")}`;
    case "sync.issue_detected":
      return `拦截项：${String(p.rel_path ?? "")}（${String(p.issue_type ?? "")}）`;
    case "provider.status_changed":
      return `连接通道状态变更：${String(p.from ?? "—")} → ${String(p.to ?? "—")}`;
    case "auth.token_refreshed":
      return `OpenAPI 滚动令牌已续期（版本 v${String(p.token_version ?? "?")}）`;
    case "auth.token_reconciled":
      return `OpenAPI 令牌备份自愈完成`;
    case "auth.expired":
      return `OpenAPI 凭据已过期，请重新扫码授权`;
    case "auth.cookie_expired":
      return `独立端 Cookie 凭据已失效，请重新扫码或导入`;
    case "risk.circuit_opened": {
      const rs = payload as RiskAccountState;
      return `触发风控熔断（${rs.trigger ?? "限流"}）：${rs.reason ?? "已进入退避窗口"}`;
    }
    case "risk.circuit_resumed":
      return `风控熔断已解除，通道恢复调度`;
    default:
      return type;
  }
}

export function LiveStreamProvider({ enabled, children }: { enabled: boolean; children: ReactNode }) {
  const [state, setState] = useState<LiveStreamState>(initialStreamState);

  useEffect(() => {
    if (!enabled) {
      setState(initialStreamState);
      return;
    }

    let closed = false;
    let source: EventSource | null = null;
    let reconnectTimer: number | null = null;

    const connect = (isReconnect: boolean) => {
      if (closed) return;
      setState((prev) => ({
        ...prev,
        status: isReconnect ? "reconnecting" : "connecting",
      }));

      const es = new EventSource("/api/v1/events", { withCredentials: true });
      source = es;

      es.addEventListener("connected", (evt) => {
        const msg = evt as MessageEvent<string>;
        let ts = new Date().toISOString();
        try {
          const parsed = JSON.parse(msg.data) as { timestamp?: string };
          if (parsed.timestamp) ts = parsed.timestamp;
        } catch {
          // 忽略解析异常
        }
        setState((prev) => ({
          ...prev,
          status: "connected",
          lastHeartbeatAt: ts,
        }));
      });

      es.addEventListener("heartbeat", (evt) => {
        const msg = evt as MessageEvent<string>;
        let ts = new Date().toISOString();
        try {
          const parsed = JSON.parse(msg.data) as { timestamp?: string };
          if (parsed.timestamp) ts = parsed.timestamp;
        } catch {
          // 忽略解析异常
        }
        setState((prev) => ({
          ...prev,
          status: "connected",
          lastHeartbeatAt: ts,
        }));
      });

      const handleBusEvent = (eventType: string) => (evt: Event) => {
        const msg = evt as MessageEvent<string>;
        let env: Envelope;
        try {
          env = JSON.parse(msg.data) as Envelope;
        } catch {
          return;
        }
        const timestamp = env.timestamp ?? new Date().toISOString();
        const id = env.id ?? `${eventType}-${Date.now()}`;
        const payload = env.payload;

        setState((prev) => {
          const nextTransfers = { ...prev.transfersByJob };
          let activeTransfer = prev.activeTransfer;
          let syncVersion = prev.syncVersion;
          let accountVersion = prev.accountVersion;
          let pushRecord = true;

          if (eventType === "sync.transfer_progress" && payload && typeof payload === "object") {
            const tp = payload as TransferProgressPayload;
            if (tp.job_id) {
              nextTransfers[tp.job_id] = tp;
            }
            activeTransfer = tp;
            if (tp.phase === "uploading" || tp.phase === "hashing") {
              pushRecord = false;
            }
            if (tp.phase === "completed" || tp.phase === "rapid_hit") {
              syncVersion += 1;
            }
          } else if (eventType.startsWith("sync.")) {
            syncVersion += 1;
            if (eventType === "sync.run_updated" && payload && typeof payload === "object") {
              const rp = payload as RunUpdatedPayload;
              const runStatus = rp.run?.status;
              if (
                rp.job_id &&
                runStatus &&
                ["completed", "failed", "cancelled", "paused", "paused_risk", "interrupted"].includes(runStatus)
              ) {
                delete nextTransfers[rp.job_id];
                if (activeTransfer?.job_id === rp.job_id) {
                  activeTransfer = Object.values(nextTransfers)[0] ?? null;
                }
              }
            }
          } else if (
            eventType.startsWith("provider.") ||
            eventType.startsWith("auth.") ||
            eventType.startsWith("risk.")
          ) {
            accountVersion += 1;
          }

          const recentEvents = pushRecord
            ? [
                {
                  id,
                  type: eventType,
                  timestamp,
                  summary: summarizeEvent(eventType, payload),
                },
                ...prev.recentEvents,
              ].slice(0, 12)
            : prev.recentEvents;

          return {
            ...prev,
            status: "connected",
            transfersByJob: nextTransfers,
            activeTransfer,
            recentEvents,
            syncVersion,
            accountVersion,
          };
        });
      };

      for (const t of BUS_EVENT_TYPES) {
        es.addEventListener(t, handleBusEvent(t));
      }

      es.onerror = () => {
        if (closed) return;
        es.close();
        source = null;
        setState((prev) => ({
          ...prev,
          status: "reconnecting",
        }));
        if (reconnectTimer !== null) {
          window.clearTimeout(reconnectTimer);
        }
        reconnectTimer = window.setTimeout(() => {
          connect(true);
        }, 3000);
      };
    };

    connect(false);

    return () => {
      closed = true;
      if (reconnectTimer !== null) {
        window.clearTimeout(reconnectTimer);
      }
      if (source) {
        source.close();
      }
    };
  }, [enabled]);

  return <LiveStreamContext.Provider value={state}>{children}</LiveStreamContext.Provider>;
}

export function useLiveStream(): LiveStreamState {
  return useContext(LiveStreamContext);
}
