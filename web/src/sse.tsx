import { createContext, useContext, useEffect, useState, type ReactNode } from "react";
import type {
  CompareRun,
  DownloadTask,
  OfflineTask,
  PatrolRun,
  RiskAccountState,
  SyncRun,
  TreeSnapshot,
} from "./api";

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

export interface SnapshotProgressPayload {
  snapshot_id: string;
  account_id: string;
  root_cid: string;
  root_path_display: string;
  status: string;
  strategy_used: string;
  channel_used?: string;
  dirs_scanned: number;
  files_scanned: number;
  total_bytes: number;
  pending_dirs: number;
  requests_made: number;
  current_dir?: string;
  timestamp: string;
}

export interface SnapshotUpdatedPayload {
  snapshot_id: string;
  account_id: string;
  status: string;
  snapshot?: TreeSnapshot;
}

export interface CompareUpdatedPayload {
  run_id: string;
  account_id: string;
  status: string;
  run?: CompareRun;
}

export interface NamingUpdatedPayload {
  run_id: string;
  source_type?: string;
  account_id?: string;
  snapshot_id?: string;
  remote_cid?: string;
  remote_path_display?: string;
  source_mount_status?: string;
  source_writable_warning?: boolean;
  status: string;
  scanned_entries?: number;
  issue_count?: number;
  error_count?: number;
  warning_count?: number;
  fixable_count?: number;
  error_message?: string;
}

export interface PatrolUpdatedPayload {
  schedule_id: string;
  schedule_name?: string;
  run_id: string;
  account_id: string;
  status: string;
  run?: PatrolRun;
}

export interface DownloadProgressPayload {
  task_id: string;
  item_id: string;
  account_id: string;
  rel_path: string;
  phase: "fetching_url" | "downloading" | "verifying" | "committing" | "completed" | string;
  channel?: string;
  downloaded_bytes: number;
  expected_size: number;
  task_downloaded_bytes: number;
  task_total_bytes: number;
  bytes_per_second: number;
  resumed?: boolean;
  timestamp: string;
}

export interface DownloadTaskUpdatedPayload {
  task_id: string;
  account_id: string;
  status: string;
  task?: DownloadTask;
}

export interface OfflineTaskUpdatedPayload {
  task_id: string;
  account_id: string;
  status: string;
  task?: OfflineTask;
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
  /** 活跃云端快照 SSE 实时进度（按 snapshot_id 索引） */
  snapshotProgressById: Record<string, SnapshotProgressPayload>;
  /** 每个账号当前运行中的云端快照进度（按 account_id 索引） */
  activeSnapshotByAccount: Record<string, SnapshotProgressPayload>;
  /** 活跃校验补全下载 SSE 实时进度（按 task_id 索引） */
  downloadProgressByTask: Record<string, DownloadProgressPayload>;
  recentEvents: LiveEventRecord[];
  /** 单调递增的版本号，供页面按需触发轻量局部刷新 */
  syncVersion: number;
  accountVersion: number;
  insightsVersion: number;
  tasksVersion: number;
  fileOpsVersion: number;
}

const initialStreamState: LiveStreamState = {
  status: "disconnected",
  lastHeartbeatAt: null,
  transfersByJob: {},
  activeTransfer: null,
  snapshotProgressById: {},
  activeSnapshotByAccount: {},
  downloadProgressByTask: {},
  recentEvents: [],
  syncVersion: 0,
  accountVersion: 0,
  insightsVersion: 0,
  tasksVersion: 0,
  fileOpsVersion: 0,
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
  "insights.snapshot_progress",
  "insights.snapshot_updated",
  "insights.compare_updated",
  "insights.naming_updated",
  "insights.patrol_updated",
  "insights.patrol_completed",
  "insights.patrol_failed",
  "download.progress",
  "download.task_updated",
  "download.task_completed",
  "download.task_failed",
  "offline.task_updated",
  "offline.task_completed",
  "offline.task_failed",
  "fileops.plan_updated",
  "fileops.item_reverted",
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
    case "insights.snapshot_progress": {
      const sp = payload as SnapshotProgressPayload;
      return `云端快照扫描中：已扫 ${sp.dirs_scanned} 目录 / ${sp.files_scanned} 文件`;
    }
    case "insights.snapshot_updated": {
      const su = payload as SnapshotUpdatedPayload;
      const rootLabel = su.snapshot?.root_path_display || "/";
      return `云端快照状态更新：${rootLabel}（${su.status || "更新"}）`;
    }
    case "insights.compare_updated": {
      const cu = payload as CompareUpdatedPayload;
      return `离线比对批次更新（${cu.status || "更新"}）：云端 ${cu.run?.remote_path_display || "/"}`;
    }
    case "insights.naming_updated": {
      const nu = payload as NamingUpdatedPayload;
      const src = nu.source_type === "local" ? "本地源目录" : "云端快照";
      return `命名深度体检更新（${src} · ${nu.status || "更新"}）：发现 ${nu.issue_count ?? 0} 项`;
    }
    case "insights.patrol_updated": {
      const pu = payload as PatrolUpdatedPayload;
      return `定时盘库巡检更新：${pu.schedule_name || pu.schedule_id}（${pu.status || "更新"}）`;
    }
    case "insights.patrol_completed":
      return `定时盘库巡检完成：${String(p.schedule_name ?? p.schedule_id ?? "计划")}（文件 ${String(p.total_files ?? 0)}，异常 ${String(p.naming_issue_count ?? 0)}）`;
    case "insights.patrol_failed":
      return `定时盘库巡检失败：${String(p.schedule_name ?? p.schedule_id ?? "计划")} ${String(p.error_message ?? "")}`.trim();
    case "download.progress": {
      const dp = payload as DownloadProgressPayload;
      const dlPhaseMap: Record<string, string> = {
        fetching_url: "获取下载直链",
        downloading: "断点下载中",
        verifying: "SHA-1 校验中",
        committing: "原子落盘中",
        completed: "校验落盘完成",
      };
      return `${dlPhaseMap[dp.phase] ?? dp.phase}：${dp.rel_path}`;
    }
    case "download.task_updated": {
      const du = payload as DownloadTaskUpdatedPayload;
      return `补全下载任务更新：${du.task?.name ?? du.task_id ?? "下载任务"}（${du.status || "更新"}）`;
    }
    case "download.task_completed":
      return `补全下载完成：${String(p.task_name ?? p.task_id ?? "下载任务")}（完成 ${String(p.completed_files ?? 0)}/${String(p.total_files ?? 0)}，冲突 ${String(p.conflict_files ?? 0)}）`;
    case "download.task_failed":
      return `补全下载失败：${String(p.task_name ?? p.task_id ?? "下载任务")} ${String(p.error_message ?? "")}`.trim();
    case "offline.task_updated": {
      const ou = payload as OfflineTaskUpdatedPayload;
      const label = ou.task?.remote_name || ou.task?.source_url_masked || ou.task_id || "离线任务";
      return `离线任务更新：${label}（${ou.status || "更新"}）`;
    }
    case "offline.task_completed":
      return `离线下载完成（${String(p.url_scheme ?? "link")} · ${String(p.progress_percent ?? 100)}%）`;
    case "offline.task_failed":
      return `离线下载失败（${String(p.url_scheme ?? "link")}）${String(p.error_message ?? "")}`.trim();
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
          const nextSnapById = { ...prev.snapshotProgressById };
          const nextSnapByAcc = { ...prev.activeSnapshotByAccount };
          const nextDownloadByTask = { ...prev.downloadProgressByTask };
          let activeTransfer = prev.activeTransfer;
          let syncVersion = prev.syncVersion;
          let accountVersion = prev.accountVersion;
          let insightsVersion = prev.insightsVersion;
          let tasksVersion = prev.tasksVersion;
          let fileOpsVersion = prev.fileOpsVersion;
          let pushRecord = true;

          const terminalStatuses = [
            "completed",
            "completed_with_issues",
            "failed",
            "cancelled",
            "paused",
            "paused_risk",
            "interrupted",
          ];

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
              if (rp.job_id && runStatus && terminalStatuses.includes(runStatus)) {
                delete nextTransfers[rp.job_id];
                if (activeTransfer?.job_id === rp.job_id) {
                  activeTransfer = Object.values(nextTransfers)[0] ?? null;
                }
              }
            }
          } else if (eventType === "insights.snapshot_progress" && payload && typeof payload === "object") {
            const sp = payload as SnapshotProgressPayload;
            pushRecord = false;
            if (sp.snapshot_id) {
              if (terminalStatuses.includes(sp.status)) {
                delete nextSnapById[sp.snapshot_id];
                if (sp.account_id && nextSnapByAcc[sp.account_id]?.snapshot_id === sp.snapshot_id) {
                  delete nextSnapByAcc[sp.account_id];
                }
              } else {
                nextSnapById[sp.snapshot_id] = sp;
                if (sp.account_id) {
                  nextSnapByAcc[sp.account_id] = sp;
                }
              }
            }
          } else if (eventType.startsWith("insights.")) {
            insightsVersion += 1;
            if (eventType === "insights.snapshot_updated" && payload && typeof payload === "object") {
              const su = payload as SnapshotUpdatedPayload;
              if (su.snapshot_id && terminalStatuses.includes(su.status)) {
                delete nextSnapById[su.snapshot_id];
                if (su.account_id && nextSnapByAcc[su.account_id]?.snapshot_id === su.snapshot_id) {
                  delete nextSnapByAcc[su.account_id];
                }
              } else if (su.snapshot && (su.status === "running" || su.status === "pending")) {
                const snapProgress: SnapshotProgressPayload = {
                  snapshot_id: su.snapshot.id,
                  account_id: su.snapshot.account_id,
                  root_cid: su.snapshot.root_cid,
                  root_path_display: su.snapshot.root_path_display,
                  status: su.snapshot.status,
                  strategy_used: su.snapshot.strategy_used,
                  channel_used: su.snapshot.channel_used,
                  dirs_scanned: su.snapshot.dirs_scanned,
                  files_scanned: su.snapshot.files_scanned,
                  total_bytes: su.snapshot.total_bytes,
                  pending_dirs: su.snapshot.pending_dirs,
                  requests_made: su.snapshot.requests_made,
                  current_dir: nextSnapById[su.snapshot.id]?.current_dir,
                  timestamp,
                };
                nextSnapById[su.snapshot.id] = snapProgress;
                if (su.snapshot.account_id) {
                  nextSnapByAcc[su.snapshot.account_id] = snapProgress;
                }
              }
            }
          } else if (eventType === "download.progress" && payload && typeof payload === "object") {
            const dp = payload as DownloadProgressPayload;
            if (dp.task_id) {
              nextDownloadByTask[dp.task_id] = dp;
            }
            if (dp.phase === "downloading" || dp.phase === "fetching_url" || dp.phase === "verifying") {
              pushRecord = false;
            }
            if (dp.phase === "completed") {
              tasksVersion += 1;
            }
          } else if (eventType.startsWith("download.")) {
            tasksVersion += 1;
            if (payload && typeof payload === "object") {
              const dpObj = payload as Record<string, unknown>;
              const taskId = typeof dpObj.task_id === "string" ? dpObj.task_id : "";
              const status = typeof dpObj.status === "string" ? dpObj.status : "";
              if (
                taskId &&
                (eventType === "download.task_completed" ||
                  eventType === "download.task_failed" ||
                  terminalStatuses.includes(status))
              ) {
                delete nextDownloadByTask[taskId];
              }
            }
          } else if (eventType.startsWith("fileops.")) {
            fileOpsVersion += 1;
            pushRecord = false;
          } else if (eventType.startsWith("offline.")) {
            tasksVersion += 1;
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
            snapshotProgressById: nextSnapById,
            activeSnapshotByAccount: nextSnapByAcc,
            downloadProgressByTask: nextDownloadByTask,
            recentEvents,
            syncVersion,
            accountVersion,
            insightsVersion,
            tasksVersion,
            fileOpsVersion,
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
