import { useCallback, useEffect, useState, type FormEvent } from "react";
import {
  api,
  type AccountView,
  type CookieClientChannel,
  type RoutingMode,
} from "../api";
import { CookieImportModal } from "../components/CookieImportModal";
import {
  IconEdit,
  IconKey,
  IconLink,
  IconPlus,
  IconQrCode,
  IconRefresh,
  IconTrash,
} from "../components/Icons";
import { ConfirmDialog, Modal } from "../components/Overlay";
import { QRAuthModal, type QRAuthMode } from "../components/QRAuthModal";
import { useToast } from "../components/Toast";
import {
  AlertBanner,
  Badge,
  Button,
  EmptyState,
  Field,
  fieldDescribedBy,
  focusInvalidField,
  ProgressBar,
} from "../components/ui";
import { useLiveStream } from "../sse";
import {
  accountStatusBadge,
  formatBytes,
  formatChannelName,
  formatCookieClientChannel,
  formatCountdownTo,
  formatDateTime,
  formatRoutingMode,
} from "../utils/format";

interface AccountDraft {
  appId: string;
  clientChannel: CookieClientChannel;
  routingMode: RoutingMode;
  allowCookieFallback: boolean;
}

const VALID_COOKIE_CHANNELS: CookieClientChannel[] = ["alipaymini", "wechatmini", "tv", "qandroid"];

function normalizeCookieChannel(ch?: string): CookieClientChannel {
  if (ch && VALID_COOKIE_CHANNELS.includes(ch as CookieClientChannel)) {
    return ch as CookieClientChannel;
  }
  return "alipaymini";
}

export function ConnectionsPage({ onAccountsChanged }: { onAccountsChanged?: () => void }) {
  const { pushToast } = useToast();
  const stream = useLiveStream();

  const [accounts, setAccounts] = useState<AccountView[]>([]);
  const [drafts, setDrafts] = useState<Record<string, AccountDraft>>({});
  const [appIdErrors, setAppIdErrors] = useState<Record<string, string | null>>({});
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState(() => Date.now());

  // 操作态
  const [probingId, setProbingId] = useState<string | null>(null);
  const [savingRoutingId, setSavingRoutingId] = useState<string | null>(null);
  const [savingAppId, setSavingAppId] = useState<string | null>(null);
  const [resumingId, setResumingId] = useState<string | null>(null);

  // 弹层态
  const [createOpen, setCreateOpen] = useState(false);
  const [renameTarget, setRenameTarget] = useState<AccountView | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<AccountView | null>(null);
  const [deleting, setDeleting] = useState(false);
  const [qrMode, setQrMode] = useState<QRAuthMode | null>(null);
  const [cookieImportTarget, setCookieImportTarget] = useState<{
    account: AccountView;
    channel: CookieClientChannel;
  } | null>(null);

  // 新增账号表单
  const [newName, setNewName] = useState("");
  const [newAppId, setNewAppId] = useState("");
  const [newRouting, setNewRouting] = useState<RoutingMode>("openapi_preferred");
  const [newFallback, setNewFallback] = useState(false);
  const [newNameError, setNewNameError] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [createError, setCreateError] = useState<string | null>(null);

  // 重命名表单
  const [editName, setEditName] = useState("");
  const [editNameError, setEditNameError] = useState<string | null>(null);
  const [renaming, setRenaming] = useState(false);

  const syncDraftsFromAccounts = useCallback((list: AccountView[]) => {
    setDrafts((prev) => {
      const next: Record<string, AccountDraft> = {};
      for (const acc of list) {
        const existing = prev[acc.id];
        next[acc.id] = {
          appId: existing ? existing.appId : acc.app_id ?? acc.openapi.app_id ?? "",
          clientChannel: existing
            ? existing.clientChannel
            : normalizeCookieChannel(acc.cookie.client_channel),
          routingMode: acc.routing_mode,
          allowCookieFallback: acc.allow_cookie_fallback,
        };
      }
      return next;
    });
  }, []);

  const loadAccounts = useCallback(
    async (silent = false) => {
      if (silent) {
        setRefreshing(true);
      } else {
        setLoading(true);
      }
      setError(null);
      try {
        const res = await api.listAccounts();
        const items = res.items ?? [];
        setAccounts(items);
        syncDraftsFromAccounts(items);
      } catch (err) {
        setError(err instanceof Error ? err.message : "读取 115 账号列表失败");
      } finally {
        setLoading(false);
        setRefreshing(false);
      }
    },
    [syncDraftsFromAccounts]
  );

  useEffect(() => {
    void loadAccounts(false);
  }, [loadAccounts]);

  useEffect(() => {
    if (stream.accountVersion > 0) {
      void loadAccounts(true);
    }
  }, [stream.accountVersion, loadAccounts]);

  useEffect(() => {
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  const updateDraft = (id: string, patch: Partial<AccountDraft>) => {
    setDrafts((prev) => {
      const base: AccountDraft = prev[id] ?? {
        appId: "",
        clientChannel: "alipaymini",
        routingMode: "openapi_preferred",
        allowCookieFallback: false,
      };
      return {
        ...prev,
        [id]: {
          ...base,
          ...patch,
        },
      };
    });
  };

  const replaceAccount = (updated: AccountView) => {
    setAccounts((prev) => prev.map((a) => (a.id === updated.id ? updated : a)));
    setDrafts((prev) => ({
      ...prev,
      [updated.id]: {
        appId: updated.app_id ?? updated.openapi.app_id ?? prev[updated.id]?.appId ?? "",
        clientChannel: normalizeCookieChannel(updated.cookie.client_channel || prev[updated.id]?.clientChannel),
        routingMode: updated.routing_mode,
        allowCookieFallback: updated.allow_cookie_fallback,
      },
    }));
    onAccountsChanged?.();
  };

  const handleCreateAccount = async (e: FormEvent) => {
    e.preventDefault();
    const trimmed = newName.trim();
    if (!trimmed) {
      setNewNameError("请输入账号名称，例如「家庭主账号」。");
      focusInvalidField("create-account-name");
      return;
    }
    setNewNameError(null);
    setCreateError(null);
    setCreating(true);
    try {
      const res = await api.createAccount({
        name: trimmed,
        app_id: newAppId.trim() || undefined,
        routing_mode: newRouting,
        allow_cookie_fallback: newRouting === "openapi_preferred" ? newFallback : false,
      });
      setAccounts((prev) => [...prev, res.account]);
      setDrafts((prev) => ({
        ...prev,
        [res.account.id]: {
          appId: res.account.app_id ?? "",
          clientChannel: "alipaymini",
          routingMode: res.account.routing_mode,
          allowCookieFallback: res.account.allow_cookie_fallback,
        },
      }));
      setCreateOpen(false);
      setNewName("");
      setNewAppId("");
      setNewRouting("openapi_preferred");
      setNewFallback(false);
      pushToast(`已创建 115 账号「${res.account.name}」。`, "success");
      onAccountsChanged?.();
    } catch (err) {
      setCreateError(err instanceof Error ? err.message : "创建账号失败");
    } finally {
      setCreating(false);
    }
  };

  const handleRenameSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!renameTarget) return;
    const trimmed = editName.trim();
    if (!trimmed) {
      setEditNameError("账号名称不能为空。");
      focusInvalidField("rename-account-input");
      return;
    }
    setEditNameError(null);
    setRenaming(true);
    try {
      const res = await api.updateAccount(renameTarget.id, { name: trimmed });
      replaceAccount(res.account);
      setRenameTarget(null);
      pushToast("账号名称已更新。", "success");
    } catch (err) {
      setEditNameError(err instanceof Error ? err.message : "更新账号名称失败");
    } finally {
      setRenaming(false);
    }
  };

  const handleDeleteAccount = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await api.deleteAccount(deleteTarget.id);
      setAccounts((prev) => prev.filter((a) => a.id !== deleteTarget.id));
      pushToast(`已删除账号「${deleteTarget.name}」并清理对应加密令牌备份。`, "success");
      setDeleteTarget(null);
      onAccountsChanged?.();
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "删除账号失败", "danger");
    } finally {
      setDeleting(false);
    }
  };

  const handleSaveAppId = async (acc: AccountView) => {
    const appId = (drafts[acc.id]?.appId ?? "").trim();
    setSavingAppId(acc.id);
    setAppIdErrors((prev) => ({ ...prev, [acc.id]: null }));
    try {
      const res = await api.updateAccount(acc.id, { app_id: appId });
      replaceAccount(res.account);
      pushToast(appId ? `已保存账号「${acc.name}」的 OpenAPI AppID。` : "已清空该账号的 OpenAPI AppID。", "success");
    } catch (err) {
      setAppIdErrors((prev) => ({
        ...prev,
        [acc.id]: err instanceof Error ? err.message : "保存 AppID 失败",
      }));
      focusInvalidField(`account-appid-${acc.id}`);
    } finally {
      setSavingAppId(null);
    }
  };

  const handleStartOpenAPIQR = (acc: AccountView) => {
    const appId = (drafts[acc.id]?.appId ?? "").trim();
    if (!appId) {
      setAppIdErrors((prev) => ({
        ...prev,
        [acc.id]: "请先填写您自行申请的 115 开放平台 AppID（115Deck 严禁内置第三方公共 AppID）。",
      }));
      focusInvalidField(`account-appid-${acc.id}`);
      return;
    }
    setAppIdErrors((prev) => ({ ...prev, [acc.id]: null }));
    setQrMode({
      kind: "openapi",
      accountId: acc.id,
      accountName: acc.name,
      appId,
    });
  };

  const handleSaveRouting = async (acc: AccountView) => {
    const draft = drafts[acc.id];
    if (!draft) return;
    setSavingRoutingId(acc.id);
    try {
      const fallback = draft.routingMode === "openapi_preferred" ? draft.allowCookieFallback : false;
      const res = await api.updateAccountRouting(acc.id, draft.routingMode, fallback);
      replaceAccount(res.account);
      pushToast(`账号「${acc.name}」的双模路由策略已保存。`, "success");
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "更新路由策略失败", "danger");
    } finally {
      setSavingRoutingId(null);
    }
  };

  const handleProbe = async (acc: AccountView) => {
    setProbingId(acc.id);
    try {
      const res = await api.probeAccount(acc.id);
      replaceAccount(res.account);
      pushToast(
        `账号「${acc.name}」探活成功（活跃通道：${formatChannelName(res.account.active_channel)}）。`,
        "success"
      );
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "探活失败", "danger");
      void loadAccounts(true);
    } finally {
      setProbingId(null);
    }
  };

  const handleResumeRisk = async (acc: AccountView) => {
    setResumingId(acc.id);
    try {
      const res = await api.resumeAccountRisk(acc.id);
      replaceAccount(res.account);
      pushToast(`已解除账号「${acc.name}」的风控熔断状态。`, "success");
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "解除风控失败", "danger");
    } finally {
      setResumingId(null);
    }
  };

  const handleCloseQRModal = useCallback(() => {
    setQrMode(null);
  }, []);

  const handleQRAuthorized = useCallback(() => {
    pushToast("扫码授权成功，凭据已安全落盘。", "success");
    void loadAccounts(true);
    onAccountsChanged?.();
  }, [pushToast, loadAccounts, onAccountsChanged]);

  return (
    <div className="deck-main-inner">
      <div className="deck-page-header">
        <div className="deck-page-header-copy">
          <h1 className="deck-page-title">连接与凭证</h1>
          <p className="deck-page-desc">
            管理 115 账号的双模认证（自配 AppID 的 OpenAPI PKCE 扫码 + 独立端扫码/应急 Cookie）、双模路由策略与空间配额探活。
          </p>
        </div>
        <div className="deck-page-actions">
          <Button
            variant="secondary"
            loading={loading || refreshing}
            loadingText="刷新中…"
            onClick={() => void loadAccounts(true)}
          >
            <IconRefresh size={16} />
            <span>刷新</span>
          </Button>
          <Button variant="primary" onClick={() => setCreateOpen(true)}>
            <IconPlus size={16} />
            <span>新增 115 账号</span>
          </Button>
        </div>
      </div>

      {error ? (
        <AlertBanner
          tone="danger"
          title="读取账号列表失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadAccounts(false)}>
              重试
            </Button>
          }
        >
          {error}
        </AlertBanner>
      ) : null}

      {loading && accounts.length === 0 ? (
        <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
          <span className="deck-spinner" aria-hidden="true" />
          <span className="deck-text-muted">正在加载已配置的 115 账号…</span>
        </div>
      ) : accounts.length === 0 ? (
        <EmptyState
          icon={<IconLink size={32} />}
          title="暂无 115 账号"
          description="添加首个 115 账号后，可配置 OpenAPI（自申请 AppID + PKCE 扫码）和独立端 Cookie（推荐 alipaymini），开启高可靠双模秒传与分片续传。"
          action={
            <Button variant="primary" onClick={() => setCreateOpen(true)}>
              <IconPlus size={16} />
              <span>新增第一个 115 账号</span>
            </Button>
          }
        />
      ) : (
        <div className="flex flex-col gap-5">
          {accounts.map((acc) => {
            const st = accountStatusBadge(acc.status);
            const draft = drafts[acc.id] ?? {
              appId: acc.app_id ?? acc.openapi.app_id ?? "",
              clientChannel: normalizeCookieChannel(acc.cookie.client_channel),
              routingMode: acc.routing_mode,
              allowCookieFallback: acc.allow_cookie_fallback,
            };
            const routingDirty =
              draft.routingMode !== acc.routing_mode ||
              (draft.routingMode === "openapi_preferred" &&
                draft.allowCookieFallback !== acc.allow_cookie_fallback);
            const spacePct =
              acc.space_total > 0 ? Math.min(100, Math.round((acc.space_used / acc.space_total) * 100)) : 0;

            return (
              <article key={acc.id} className="deck-card flex flex-col gap-5" aria-labelledby={`account-title-${acc.id}`}>
                {/* 账号顶栏 */}
                <div className="flex flex-wrap items-start justify-between gap-3 pb-4 border-b border-[var(--color-border)]">
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <h2 id={`account-title-${acc.id}`} className="deck-section-title">
                        {acc.name}
                      </h2>
                      <Badge tone={st.tone}>{st.label}</Badge>
                      <Badge tone="info">活跃通道：{formatChannelName(acc.active_channel)}</Badge>
                      {acc.degraded ? <Badge tone="warning">已降级至 Cookie</Badge> : null}
                    </div>
                    <p className="mt-1 mb-0 deck-small-text deck-text-muted">
                      115 UID：<span className="font-mono-code">{acc.user_id_115 || "未绑定"}</span> · 路由模式：
                      {formatRoutingMode(acc.routing_mode)} · 最近探活：{formatDateTime(acc.last_probed_at)}
                    </p>
                  </div>

                  <div className="flex flex-wrap items-center gap-2">
                    <Button
                      variant="secondary"
                      compact
                      loading={probingId === acc.id}
                      loadingText="探活中…"
                      onClick={() => void handleProbe(acc)}
                    >
                      <IconRefresh size={16} />
                      <span>立即探活</span>
                    </Button>
                    {acc.risk.paused || acc.status === "risk_paused" ? (
                      <Button
                        variant="danger"
                        compact
                        loading={resumingId === acc.id}
                        loadingText="解除中…"
                        onClick={() => void handleResumeRisk(acc)}
                      >
                        人工解除风控
                      </Button>
                    ) : null}
                    <Button
                      variant="ghost"
                      compact
                      onClick={() => {
                        setRenameTarget(acc);
                        setEditName(acc.name);
                        setEditNameError(null);
                      }}
                    >
                      <IconEdit size={16} />
                      <span>改名</span>
                    </Button>
                    <Button
                      variant="danger-secondary"
                      compact
                      onClick={() => setDeleteTarget(acc)}
                    >
                      <IconTrash size={16} />
                      <span>删除</span>
                    </Button>
                  </div>
                </div>

                {/* 风控熔断告警 */}
                {acc.risk.paused || acc.status === "risk_paused" ? (
                  <AlertBanner tone="danger" title="该账号当前处于风控熔断退避窗口">
                    触发原因：{acc.risk.reason || acc.risk_reason || "上游 405/429 限流或验证码"} · 剩余退避：
                    <span className="font-mono-code tabular-nums">
                      {formatCountdownTo(acc.risk.paused_until ?? acc.risk_paused_until, nowMs)}
                    </span>
                    （累计熔断 {acc.risk.trip_count} 次）。
                  </AlertBanner>
                ) : null}

                {/* 空间配额条 */}
                <div className="flex flex-col gap-1">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="deck-text-muted font-medium">115 云端空间配额</span>
                    <span className="font-mono-code tabular-nums">
                      {acc.space_total > 0
                        ? `${formatBytes(acc.space_used)} / ${formatBytes(acc.space_total)}（已用 ${spacePct}%）`
                        : "—（授权并探活后自动刷新）"}
                    </span>
                  </div>
                  <ProgressBar
                    value={acc.space_used}
                    max={Math.max(1, acc.space_total)}
                    label={`${acc.name} 空间配额`}
                    tone={spacePct >= 90 ? "warning" : "primary"}
                  />
                </div>

                {/* 双模认证通道卡片：OpenAPI + 独立端 Cookie */}
                <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
                  {/* OpenAPI PKCE */}
                  <section className="deck-subpanel flex flex-col gap-3" aria-label={`${acc.name} OpenAPI 授权`}>
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <h3 className="deck-card-title">OpenAPI 授权（官方 PKCE）</h3>
                      <Badge tone={acc.openapi.configured ? "success" : "neutral"}>
                        {acc.openapi.configured ? `已授权 · v${acc.openapi.token_version ?? 1}` : "未授权"}
                      </Badge>
                    </div>

                    <div className="deck-kv-grid deck-small-text">
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">令牌过期倒计时</span>
                        <span className="deck-kv-value font-mono-code tabular-nums">
                          {acc.openapi.configured ? formatCountdownTo(acc.openapi.access_expires_at, nowMs) : "—"}
                        </span>
                      </div>
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">刷新守护状态</span>
                        <span className="deck-kv-value">{acc.openapi.refresh_status || "—"}</span>
                      </div>
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">最近刷新时间</span>
                        <span className="deck-kv-value font-mono-code">
                          {formatDateTime(acc.openapi.last_refreshed_at)}
                        </span>
                      </div>
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">令牌版本号</span>
                        <span className="deck-kv-value font-mono-code">
                          {acc.openapi.token_version ? `v${acc.openapi.token_version}` : "—"}
                        </span>
                      </div>
                    </div>

                    {acc.openapi.last_error ? (
                      <p className="m-0 deck-small-text deck-text-danger" role="alert">
                        最近错误：{acc.openapi.last_error}
                      </p>
                    ) : null}

                    <Field
                      id={`account-appid-${acc.id}`}
                      label="用户自配 AppID"
                      help="请填写您在 115 开放平台自行申请的 AppID；严禁使用或内置第三方公共 AppID。"
                      error={appIdErrors[acc.id]}
                    >
                      <input
                        id={`account-appid-${acc.id}`}
                        type="text"
                        className="deck-input font-mono-code"
                        placeholder="请输入您自行申请的 115 开放平台 AppID"
                        value={draft.appId}
                        onChange={(e) => {
                          updateDraft(acc.id, { appId: e.target.value });
                          if (appIdErrors[acc.id]) {
                            setAppIdErrors((prev) => ({ ...prev, [acc.id]: null }));
                          }
                        }}
                        aria-invalid={appIdErrors[acc.id] ? "true" : "false"}
                        aria-describedby={fieldDescribedBy(
                          `account-appid-${acc.id}`,
                          true,
                          Boolean(appIdErrors[acc.id])
                        )}
                      />
                    </Field>

                    <div className="flex flex-wrap items-center gap-2 pt-1">
                      <Button variant="primary" compact onClick={() => handleStartOpenAPIQR(acc)}>
                        <IconQrCode size={16} />
                        <span>发起 PKCE 扫码授权</span>
                      </Button>
                      <Button
                        variant="secondary"
                        compact
                        loading={savingAppId === acc.id}
                        loadingText="保存中…"
                        onClick={() => void handleSaveAppId(acc)}
                      >
                        仅保存 AppID
                      </Button>
                    </div>
                  </section>

                  {/* 独立端 Cookie */}
                  <section className="deck-subpanel flex flex-col gap-3" aria-label={`${acc.name} 独立端 Cookie 授权`}>
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <h3 className="deck-card-title">独立端 Cookie 授权</h3>
                      <Badge tone={acc.cookie.configured ? "success" : "neutral"}>
                        {acc.cookie.configured ? "已保存加密凭据" : "未配置"}
                      </Badge>
                    </div>

                    <div className="deck-kv-grid deck-small-text">
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">当前已绑定端</span>
                        <span className="deck-kv-value">
                          {acc.cookie.configured ? formatCookieClientChannel(acc.cookie.client_channel) : "—"}
                        </span>
                      </div>
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">探活守护状态</span>
                        <span className="deck-kv-value">{acc.cookie.refresh_status || "—"}</span>
                      </div>
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">最近更新时间</span>
                        <span className="deck-kv-value font-mono-code">{formatDateTime(acc.cookie.updated_at)}</span>
                      </div>
                      <div className="deck-kv-item">
                        <span className="deck-kv-label">凭据安全存储</span>
                        <span className="deck-kv-value">AES-256-GCM 密文</span>
                      </div>
                    </div>

                    {acc.cookie.last_error ? (
                      <p className="m-0 deck-small-text deck-text-danger" role="alert">
                        最近错误：{acc.cookie.last_error}
                      </p>
                    ) : null}

                    <Field
                      id={`account-cookie-channel-${acc.id}`}
                      label="独立端扫码通道"
                      help="默认推荐支付宝小程序（alipaymini），独立会话不与网页端/桌面端互踢。"
                    >
                      <select
                        id={`account-cookie-channel-${acc.id}`}
                        className="deck-select"
                        value={draft.clientChannel}
                        onChange={(e) =>
                          updateDraft(acc.id, { clientChannel: e.target.value as CookieClientChannel })
                        }
                      >
                        <option value="alipaymini">支付宝小程序 (alipaymini，推荐)</option>
                        <option value="wechatmini">微信小程序 (wechatmini)</option>
                        <option value="tv">电视端 (tv)</option>
                        <option value="qandroid">安卓平板端 (qandroid)</option>
                      </select>
                    </Field>

                    <div className="flex flex-wrap items-center gap-2 pt-1">
                      <Button
                        variant="secondary"
                        compact
                        onClick={() =>
                          setQrMode({
                            kind: "cookie",
                            accountId: acc.id,
                            accountName: acc.name,
                            clientChannel: draft.clientChannel,
                          })
                        }
                      >
                        <IconQrCode size={16} />
                        <span>独立端扫码授权</span>
                      </Button>
                      <Button
                        variant="ghost"
                        compact
                        onClick={() =>
                          setCookieImportTarget({
                            account: acc,
                            channel: draft.clientChannel,
                          })
                        }
                      >
                        <IconKey size={16} />
                        <span>应急 Cookie 导入</span>
                      </Button>
                    </div>
                  </section>
                </div>

                {/* 双模路由策略配置区 */}
                <div className="deck-subpanel flex flex-col gap-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <h3 className="deck-card-title">双模路由策略</h3>
                    {routingDirty ? <Badge tone="warning">有未保存更改</Badge> : null}
                  </div>

                  <div className="grid grid-cols-1 gap-4 md:grid-cols-2 items-start">
                    <Field
                      id={`account-routing-${acc.id}`}
                      label="路由模式"
                      help="推荐「OpenAPI 优先」，兼顾官方稳定性与独立端兜底能力。"
                    >
                      <select
                        id={`account-routing-${acc.id}`}
                        className="deck-select"
                        value={draft.routingMode}
                        onChange={(e) => {
                          const nextMode = e.target.value as RoutingMode;
                          updateDraft(acc.id, {
                            routingMode: nextMode,
                            allowCookieFallback:
                              nextMode === "openapi_preferred" ? draft.allowCookieFallback : false,
                          });
                        }}
                      >
                        <option value="openapi_preferred">OpenAPI 优先 (openapi_preferred)</option>
                        <option value="openapi_only">仅使用 OpenAPI (openapi_only)</option>
                        <option value="cookie_only">仅使用独立端 Cookie (cookie_only)</option>
                      </select>
                    </Field>

                    <div className="deck-field">
                      <span className="deck-label">降级保护开关</span>
                      <label
                        className={`deck-check-label ${
                          draft.routingMode !== "openapi_preferred" ? "deck-check-label-disabled" : ""
                        }`}
                      >
                        <input
                          type="checkbox"
                          className="deck-checkbox"
                          checked={draft.routingMode === "openapi_preferred" && draft.allowCookieFallback}
                          disabled={draft.routingMode !== "openapi_preferred"}
                          onChange={(e) => updateDraft(acc.id, { allowCookieFallback: e.target.checked })}
                        />
                        <span>允许 OpenAPI 异常时自动降级到独立端 Cookie</span>
                      </label>
                      <p className="deck-help-text">
                        {draft.routingMode === "openapi_preferred"
                          ? "开启后，当 OpenAPI 连续不可用时自动切换至独立端 Cookie，并定期探测 OpenAPI 恢复。"
                          : "仅在「OpenAPI 优先」模式下可用；当前单通道模式已锁定禁用该项。"}
                      </p>
                    </div>
                  </div>

                  <div className="flex flex-wrap items-center justify-between gap-3 pt-2 border-t border-[var(--color-border)]">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="deck-small-text deck-text-muted mr-1">当前通道能力：</span>
                      <Badge tone={acc.capabilities.list_dir ? "info" : "neutral"}>目录列举</Badge>
                      <Badge tone={acc.capabilities.upload_init ? "info" : "neutral"}>秒传初始化</Badge>
                      <Badge tone={acc.capabilities.upload_sign_check ? "info" : "neutral"}>区间二次校验</Badge>
                      <Badge tone={acc.capabilities.upload_oss ? "info" : "neutral"}>OSS 分片上传</Badge>
                      <Badge tone={acc.capabilities.upload_resume ? "info" : "neutral"}>断点续传</Badge>
                    </div>
                    <Button
                      variant="secondary"
                      compact
                      disabled={!routingDirty}
                      loading={savingRoutingId === acc.id}
                      loadingText="保存中…"
                      onClick={() => void handleSaveRouting(acc)}
                    >
                      保存路由策略
                    </Button>
                  </div>
                </div>
              </article>
            );
          })}
        </div>
      )}

      {/* 新增 115 账号弹窗 */}
      <Modal
        open={createOpen}
        title="新增 115 账号"
        description="创建本地账号槽位后，可分别为其配置 OpenAPI（自申请 AppID）和独立端 Cookie 凭据。"
        onClose={() => {
          if (!creating) setCreateOpen(false);
        }}
        footer={
          <>
            <Button variant="secondary" disabled={creating} onClick={() => setCreateOpen(false)}>
              取消
            </Button>
            <Button
              type="submit"
              form="deck-create-account-form"
              variant="primary"
              loading={creating}
              loadingText="创建中…"
            >
              创建账号
            </Button>
          </>
        }
      >
        <form id="deck-create-account-form" onSubmit={(e) => void handleCreateAccount(e)} noValidate className="flex flex-col gap-4">
          {createError ? (
            <AlertBanner tone="danger" title="创建失败">
              {createError}
            </AlertBanner>
          ) : null}

          <Field id="create-account-name" label="账号显示名称" required help="用于区分多个 115 账号，例如「家庭主账号」。" error={newNameError}>
            <input
              id="create-account-name"
              type="text"
              className="deck-input"
              placeholder="例如：家庭主账号"
              value={newName}
              onChange={(e) => {
                setNewName(e.target.value);
                if (newNameError) setNewNameError(null);
              }}
              aria-invalid={newNameError ? "true" : "false"}
              aria-describedby={fieldDescribedBy("create-account-name", true, Boolean(newNameError))}
              disabled={creating}
              required
            />
          </Field>

          <Field
            id="create-account-appid"
            label="OpenAPI AppID（可选，创建后亦可填写）"
            help="必须由您在 115 开放平台自行申请；115Deck 绝不预填任何第三方公共 AppID。"
          >
            <input
              id="create-account-appid"
              type="text"
              className="deck-input font-mono-code"
              placeholder="留空或输入您自申请的 AppID"
              value={newAppId}
              onChange={(e) => setNewAppId(e.target.value)}
              disabled={creating}
            />
          </Field>

          <Field id="create-account-routing" label="默认路由策略">
            <select
              id="create-account-routing"
              className="deck-select"
              value={newRouting}
              onChange={(e) => {
                const mode = e.target.value as RoutingMode;
                setNewRouting(mode);
                if (mode !== "openapi_preferred") setNewFallback(false);
              }}
              disabled={creating}
            >
              <option value="openapi_preferred">OpenAPI 优先 (openapi_preferred)</option>
              <option value="openapi_only">仅使用 OpenAPI (openapi_only)</option>
              <option value="cookie_only">仅使用独立端 Cookie (cookie_only)</option>
            </select>
          </Field>

          <label
            className={`deck-check-label ${newRouting !== "openapi_preferred" ? "deck-check-label-disabled" : ""}`}
          >
            <input
              type="checkbox"
              className="deck-checkbox"
              checked={newRouting === "openapi_preferred" && newFallback}
              disabled={creating || newRouting !== "openapi_preferred"}
              onChange={(e) => setNewFallback(e.target.checked)}
            />
            <span>允许 OpenAPI 不可用时自动降级到独立端 Cookie</span>
          </label>
        </form>
      </Modal>

      {/* 重命名弹窗 */}
      <Modal
        open={Boolean(renameTarget)}
        title={`修改账号名称 · ${renameTarget?.name ?? ""}`}
        onClose={() => {
          if (!renaming) setRenameTarget(null);
        }}
        footer={
          <>
            <Button variant="secondary" disabled={renaming} onClick={() => setRenameTarget(null)}>
              取消
            </Button>
            <Button
              type="submit"
              form="deck-rename-account-form"
              variant="primary"
              loading={renaming}
              loadingText="保存中…"
            >
              保存名称
            </Button>
          </>
        }
      >
        <form id="deck-rename-account-form" onSubmit={(e) => void handleRenameSubmit(e)} noValidate>
          <Field id="rename-account-input" label="新账号名称" required error={editNameError}>
            <input
              id="rename-account-input"
              type="text"
              className="deck-input"
              value={editName}
              onChange={(e) => {
                setEditName(e.target.value);
                if (editNameError) setEditNameError(null);
              }}
              aria-invalid={editNameError ? "true" : "false"}
              aria-describedby={fieldDescribedBy("rename-account-input", false, Boolean(editNameError))}
              disabled={renaming}
              required
            />
          </Field>
        </form>
      </Modal>

      {/* 删除账号二次确认（初始聚焦于取消） */}
      <ConfirmDialog
        open={Boolean(deleteTarget)}
        title={`删除账号「${deleteTarget?.name ?? ""}」`}
        description="删除后将永久移除本地数据库中的该 115 账号记录、加密凭据及对应 .enc 备份文件（不会影响 115 云端上的任何文件）。关联的同步任务也将一并清理，操作不可恢复。"
        confirmLabel="删除账号"
        danger
        loading={deleting}
        onCancel={() => setDeleteTarget(null)}
        onConfirm={() => void handleDeleteAccount()}
      />

      {/* OpenAPI PKCE / 独立端 Cookie 扫码弹窗 */}
      <QRAuthModal
        mode={qrMode}
        onClose={handleCloseQRModal}
        onAuthorized={handleQRAuthorized}
      />

      {/* 应急 Cookie 导入弹窗 */}
      <CookieImportModal
        account={cookieImportTarget?.account ?? null}
        defaultChannel={cookieImportTarget?.channel ?? "alipaymini"}
        onClose={() => setCookieImportTarget(null)}
        onImported={(updated) => {
          replaceAccount(updated);
          pushToast(`账号「${updated.name}」应急 Cookie 已验证并加密导入。`, "success");
        }}
      />
    </div>
  );
}
