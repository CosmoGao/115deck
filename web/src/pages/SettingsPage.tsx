import { useCallback, useEffect, useState, type FormEvent } from "react";
import {
  api,
  ApiError,
  type GlobalSettings,
  type NotifyChannelType,
  type NotifyChannelView,
  type NotifyDeliveryResult,
  type ThemePreference,
} from "../api";
import {
  IconBell,
  IconDownload,
  IconEdit,
  IconPlus,
  IconRefresh,
  IconShield,
  IconTrash,
} from "../components/Icons";
import { ConfirmDialog, Drawer } from "../components/Overlay";
import { ApiKeysTab } from "../components/settings/ApiKeysTab";
import { useToast } from "../components/Toast";
import {
  AlertBanner,
  Badge,
  Button,
  EmptyState,
  Field,
  fieldDescribedBy,
  focusInvalidField,
} from "../components/ui";
import { ALL_NOTIFY_EVENTS, formatDateTime, notifyEventLabel } from "../utils/format";

type SettingsTab = "notify" | "api-keys" | "risk" | "security" | "diagnostics";

function parseSettingsTab(raw: string | null, notifyEnabled: boolean): SettingsTab {
  if (raw === "api-keys" || raw === "risk" || raw === "security" || raw === "diagnostics") {
    return raw;
  }
  if (raw === "notify" && notifyEnabled) {
    return "notify";
  }
  return notifyEnabled ? "notify" : "api-keys";
}

interface HeaderPair {
  key: string;
  value: string;
}

export function SettingsPage({
  notifyEnabled,
  initialParams,
  onNavigateTab,
  themePreference,
  onChangeThemePreference,
}: {
  notifyEnabled: boolean;
  initialParams?: URLSearchParams;
  onNavigateTab?: (query: Record<string, string | undefined>) => void;
  themePreference: ThemePreference;
  onChangeThemePreference: (pref: ThemePreference) => Promise<void>;
}) {
  const { pushToast } = useToast();
  const [activeTab, setActiveTab] = useState<SettingsTab>(() =>
    parseSettingsTab(initialParams?.get("tab") ?? null, notifyEnabled)
  );
  const [apiKeysRefreshSignal, setApiKeysRefreshSignal] = useState(0);
  const [apiKeyCreateOpen, setApiKeyCreateOpen] = useState(false);
  const [apiKeysCount, setApiKeysCount] = useState<number | undefined>(undefined);

  // 通知渠道状态
  const [channels, setChannels] = useState<NotifyChannelView[]>([]);
  const [channelsLoading, setChannelsLoading] = useState(notifyEnabled);
  const [channelsError, setChannelsError] = useState<string | null>(null);
  const [testingChannelId, setTestingChannelId] = useState<string | null>(null);
  const [testResults, setTestResults] = useState<Record<string, NotifyDeliveryResult>>({});
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [editingChannel, setEditingChannel] = useState<NotifyChannelView | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<NotifyChannelView | null>(null);
  const [deletingChannel, setDeletingChannel] = useState(false);

  // 渠道抽屉表单
  const [chName, setChName] = useState("");
  const [chType, setChType] = useState<NotifyChannelType>("feishu");
  const [chEnabled, setChEnabled] = useState(true);
  const [chUrl, setChUrl] = useState("");
  const [chSecret, setChSecret] = useState("");
  const [chClearSecret, setChClearSecret] = useState(false);
  const [chEvents, setChEvents] = useState<string[]>([]);
  const [chHeaders, setChHeaders] = useState<HeaderPair[]>([]);
  const [chNameErr, setChNameErr] = useState<string | null>(null);
  const [chUrlErr, setChUrlErr] = useState<string | null>(null);
  const [chFormErr, setChFormErr] = useState<string | null>(null);
  const [savingChannel, setSavingChannel] = useState(false);

  // 全局风控设置状态
  const [settings, setSettings] = useState<GlobalSettings | null>(null);
  const [allowInsecureHttp, setAllowInsecureHttp] = useState(false);
  const [settingsLoading, setSettingsLoading] = useState(true);
  const [settingsError, setSettingsError] = useState<string | null>(null);
  const [rps, setRps] = useState("1");
  const [burst, setBurst] = useState("1");
  const [intervalMs, setIntervalMs] = useState("2000");
  const [jitterMs, setJitterMs] = useState("500");
  const [densityThreshold, setDensityThreshold] = useState("500");
  const [riskFieldErrors, setRiskFieldErrors] = useState<Record<string, string | null>>({});
  const [riskSaveError, setRiskSaveError] = useState<string | null>(null);
  const [savingRisk, setSavingRisk] = useState(false);

  // 主题与密码状态
  const [savingTheme, setSavingTheme] = useState(false);
  const [currentPwd, setCurrentPwd] = useState("");
  const [newPwd, setNewPwd] = useState("");
  const [confirmPwd, setConfirmPwd] = useState("");
  const [currentPwdErr, setCurrentPwdErr] = useState<string | null>(null);
  const [newPwdErr, setNewPwdErr] = useState<string | null>(null);
  const [confirmPwdErr, setConfirmPwdErr] = useState<string | null>(null);
  const [pwdSubmitErr, setPwdSubmitErr] = useState<string | null>(null);
  const [changingPwd, setChangingPwd] = useState(false);

  // 诊断导出状态
  const [exportingDiag, setExportingDiag] = useState(false);
  const [exportMessage, setExportMessage] = useState<string | null>(null);
  const [exportError, setExportError] = useState<string | null>(null);

  const loadChannels = useCallback(async () => {
    if (!notifyEnabled) return;
    setChannelsLoading(true);
    setChannelsError(null);
    try {
      const res = await api.listNotifyChannels();
      setChannels(res.items ?? []);
    } catch (err) {
      setChannelsError(err instanceof Error ? err.message : "读取通知渠道列表失败");
    } finally {
      setChannelsLoading(false);
    }
  }, [notifyEnabled]);

  const loadSettings = useCallback(async () => {
    setSettingsLoading(true);
    setSettingsError(null);
    try {
      const res = await api.getSettings();
      setSettings(res.settings);
      setAllowInsecureHttp(Boolean(res.system?.allow_insecure_http));
      setRps(String(res.settings.risk_requests_per_second));
      setBurst(String(res.settings.risk_burst));
      setIntervalMs(String(res.settings.default_file_interval_ms));
      setJitterMs(String(res.settings.default_jitter_ms));
      setDensityThreshold(String(res.settings.small_file_density_threshold));
    } catch (err) {
      setSettingsError(err instanceof Error ? err.message : "读取全局设置失败");
    } finally {
      setSettingsLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadSettings();
    if (notifyEnabled) {
      void loadChannels();
    }
  }, [loadSettings, loadChannels, notifyEnabled]);

  useEffect(() => {
    const paramTab = initialParams?.get("tab");
    if (paramTab) {
      setActiveTab(parseSettingsTab(paramTab, notifyEnabled));
    }
  }, [initialParams, notifyEnabled]);

  useEffect(() => {
    if (!notifyEnabled && activeTab === "notify") {
      setActiveTab("api-keys");
    }
  }, [notifyEnabled, activeTab]);

  const switchTab = (nextId: SettingsTab) => {
    setActiveTab(nextId);
    onNavigateTab?.({ tab: nextId });
  };

  const openNewChannelDrawer = () => {
    setEditingChannel(null);
    setChName("");
    setChType("feishu");
    setChEnabled(true);
    setChUrl("");
    setChSecret("");
    setChClearSecret(false);
    setChEvents([]);
    setChHeaders([]);
    setChNameErr(null);
    setChUrlErr(null);
    setChFormErr(null);
    setDrawerOpen(true);
  };

  const openEditChannelDrawer = (ch: NotifyChannelView) => {
    setEditingChannel(ch);
    setChName(ch.name);
    setChType(ch.channel_type);
    setChEnabled(ch.enabled);
    setChUrl("");
    setChSecret("");
    setChClearSecret(false);
    setChEvents(ch.events ?? []);
    setChHeaders([]);
    setChNameErr(null);
    setChUrlErr(null);
    setChFormErr(null);
    setDrawerOpen(true);
  };

  const handleSaveChannel = async (e: FormEvent) => {
    e.preventDefault();
    setChFormErr(null);
    let firstInvalidId: string | null = null;

    const trimmedName = chName.trim();
    if (!trimmedName) {
      setChNameErr("请输入通知渠道名称。");
      firstInvalidId = firstInvalidId ?? "ch-name";
    } else {
      setChNameErr(null);
    }

    const trimmedUrl = chUrl.trim();
    if (!editingChannel && !trimmedUrl) {
      setChUrlErr("请填写有效的 http 或 https Webhook 地址。");
      firstInvalidId = firstInvalidId ?? "ch-url";
    } else if (trimmedUrl && !/^https?:\/\/\S+$/i.test(trimmedUrl)) {
      setChUrlErr("Webhook 地址必须以 http:// 或 https:// 开头。");
      firstInvalidId = firstInvalidId ?? "ch-url";
    } else {
      setChUrlErr(null);
    }

    if (firstInvalidId) {
      focusInvalidField(firstInvalidId);
      return;
    }

    const customHeaders: Record<string, string> = {};
    for (const pair of chHeaders) {
      const k = pair.key.trim();
      const v = pair.value.trim();
      if (k) {
        customHeaders[k] = v;
      }
    }

    setSavingChannel(true);
    try {
      if (editingChannel) {
        const res = await api.updateNotifyChannel(editingChannel.id, {
          name: trimmedName,
          channel_type: chType,
          enabled: chEnabled,
          ...(trimmedUrl ? { webhook_url: trimmedUrl } : {}),
          ...(chSecret.trim() ? { secret: chSecret.trim() } : {}),
          ...(chClearSecret ? { clear_secret: true } : {}),
          ...(Object.keys(customHeaders).length > 0 ? { custom_headers: customHeaders } : {}),
          events: chEvents,
        });
        setChannels((prev) => prev.map((c) => (c.id === res.channel.id ? res.channel : c)));
        pushToast(`通知渠道「${res.channel.name}」已更新。`, "success");
      } else {
        const res = await api.createNotifyChannel({
          name: trimmedName,
          channel_type: chType,
          enabled: chEnabled,
          webhook_url: trimmedUrl,
          ...(chSecret.trim() ? { secret: chSecret.trim() } : {}),
          ...(Object.keys(customHeaders).length > 0 ? { custom_headers: customHeaders } : {}),
          events: chEvents,
        });
        setChannels((prev) => [...prev, res.channel]);
        pushToast(`通知渠道「${res.channel.name}」已创建。`, "success");
      }
      setDrawerOpen(false);
    } catch (err) {
      setChFormErr(err instanceof Error ? err.message : "保存通知渠道失败");
      window.requestAnimationFrame(() => focusInvalidField("notify-channel-form-error"));
    } finally {
      setSavingChannel(false);
    }
  };

  const handleTestChannel = async (ch: NotifyChannelView) => {
    setTestingChannelId(ch.id);
    try {
      const res = await api.testNotifyChannel(ch.id);
      setTestResults((prev) => ({ ...prev, [ch.id]: res.result }));
      if (res.result.ok) {
        pushToast(`测试告警已成功发送至「${ch.name}」（HTTP ${res.result.status_code ?? 200}）。`, "success");
      } else {
        pushToast(`测试告警发送失败：${res.result.error || "远端返回非 2xx"}`, "warning");
      }
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "触发测试告警失败", "danger");
    } finally {
      setTestingChannelId(null);
    }
  };

  const handleDeleteChannel = async () => {
    if (!deleteTarget) return;
    setDeletingChannel(true);
    try {
      await api.deleteNotifyChannel(deleteTarget.id);
      setChannels((prev) => prev.filter((c) => c.id !== deleteTarget.id));
      pushToast(`已删除通知渠道「${deleteTarget.name}」。`, "success");
      setDeleteTarget(null);
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "删除通知渠道失败", "danger");
    } finally {
      setDeletingChannel(false);
    }
  };

  const handleSaveRiskSettings = async (e: FormEvent) => {
    e.preventDefault();
    setRiskSaveError(null);
    const errs: Record<string, string | null> = {};

    const numRps = Number(rps);
    const numBurst = Number(burst);
    const numInterval = Number(intervalMs);
    const numJitter = Number(jitterMs);
    const numDensity = Number(densityThreshold);

    if (!Number.isFinite(numRps) || numRps <= 0 || numRps > 20) {
      errs.rps = "单账号请求速率须在 (0, 20] req/s 范围内。";
    }
    if (!Number.isInteger(numBurst) || numBurst < 1 || numBurst > 50) {
      errs.burst = "令牌桶突发容量须为 1–50 的整数。";
    }
    if (!Number.isInteger(numInterval) || numInterval < 0 || numInterval > 300000) {
      errs.interval = "默认单文件间隔须为 0–300000 ms 的整数。";
    }
    if (!Number.isInteger(numJitter) || numJitter < 0 || numJitter > 60000) {
      errs.jitter = "默认随机抖动须为 0–60000 ms 的整数。";
    }
    if (!Number.isInteger(numDensity) || numDensity < 10 || numDensity > 100000) {
      errs.density = "小文件密度预警阈值须为 10–100000 的整数。";
    }

    setRiskFieldErrors(errs);
    const riskOrder: Array<[string, string]> = [
      ["rps", "settings-rps"],
      ["burst", "settings-burst"],
      ["interval", "settings-interval"],
      ["jitter", "settings-jitter"],
      ["density", "settings-density"],
    ];
    for (const [key, fieldId] of riskOrder) {
      if (errs[key]) {
        focusInvalidField(fieldId);
        return;
      }
    }

    setSavingRisk(true);
    try {
      const res = await api.updateSettings({
        risk_requests_per_second: numRps,
        risk_burst: numBurst,
        default_file_interval_ms: numInterval,
        default_jitter_ms: numJitter,
        small_file_density_threshold: numDensity,
      });
      setSettings(res.settings);
      pushToast("全局风控默认阈值已保存并立即热生效于风控守卫。", "success");
    } catch (err) {
      setRiskSaveError(err instanceof Error ? err.message : "保存全局风控阈值失败");
      window.requestAnimationFrame(() => focusInvalidField("risk-form-error"));
    } finally {
      setSavingRisk(false);
    }
  };

  const handleThemeSelect = async (next: ThemePreference) => {
    setSavingTheme(true);
    try {
      await onChangeThemePreference(next);
      pushToast(
        `主题偏好已切换为「${next === "light" ? "浅色" : next === "dark" ? "深色" : "跟随系统"}」并持久化保存。`,
        "success"
      );
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "保存主题偏好失败", "danger");
    } finally {
      setSavingTheme(false);
    }
  };

  const handleChangePassword = async (e: FormEvent) => {
    e.preventDefault();
    setPwdSubmitErr(null);
    let firstInvalidId: string | null = null;

    if (!currentPwd) {
      setCurrentPwdErr("请输入当前管理员密码。");
      firstInvalidId = firstInvalidId ?? "settings-cur-pwd";
    } else {
      setCurrentPwdErr(null);
    }
    if (newPwd.length < 8) {
      setNewPwdErr("新密码至少需要 8 个字符。");
      firstInvalidId = firstInvalidId ?? "settings-new-pwd";
    } else {
      setNewPwdErr(null);
    }
    if (confirmPwd !== newPwd) {
      setConfirmPwdErr("两次输入的新密码不一致。");
      firstInvalidId = firstInvalidId ?? "settings-confirm-pwd";
    } else {
      setConfirmPwdErr(null);
    }

    if (firstInvalidId) {
      focusInvalidField(firstInvalidId);
      return;
    }

    setChangingPwd(true);
    try {
      await api.changePassword(currentPwd, newPwd);
      setCurrentPwd("");
      setNewPwd("");
      setConfirmPwd("");
      pushToast("管理员密码已修改，其他活跃会话已自动注销。", "success");
    } catch (err) {
      if (err instanceof ApiError && err.code === "invalid_current_password") {
        setCurrentPwdErr("当前密码不正确，请核对后重试。");
        focusInvalidField("settings-cur-pwd");
      } else {
        setPwdSubmitErr(err instanceof Error ? err.message : "修改管理员密码失败");
      }
    } finally {
      setChangingPwd(false);
    }
  };

  const handleExportDiagnostics = async () => {
    setExportingDiag(true);
    setExportError(null);
    setExportMessage(null);
    try {
      const { blob, filename } = await api.exportDiagnostics();
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = filename;
      document.body.appendChild(a);
      a.click();
      a.remove();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
      setExportMessage(`已生成并下载脱敏诊断快照：${filename}`);
      pushToast(`脱敏诊断日志已导出：${filename}`, "success");
    } catch (err) {
      setExportError(err instanceof Error ? err.message : "导出脱敏诊断日志失败");
    } finally {
      setExportingDiag(false);
    }
  };

  const tabs: Array<{ id: SettingsTab; label: string; count?: number }> = [
    ...(notifyEnabled ? [{ id: "notify" as const, label: "通知告警渠道", count: channels.length }] : []),
    { id: "api-keys", label: "API Key 与 CLI / MCP", count: apiKeysCount },
    { id: "risk", label: "全局风控阈值" },
    { id: "security", label: "安全与外观" },
    { id: "diagnostics", label: "脱敏诊断导出" },
  ];

  return (
    <div className="deck-main-inner">
      <div className="deck-page-header">
        <div className="deck-page-header-copy">
          <h1 className="deck-page-title">通知与设置</h1>
          <p className="deck-page-desc">
            配置飞书/Webhook 脱敏告警渠道、分级 API Key 与 CLI / MCP 最小权限接入、全局风控阈值、管理员安全设置与诊断快照导出。
          </p>
        </div>
        {activeTab === "notify" && notifyEnabled ? (
          <div className="deck-page-actions">
            <Button variant="secondary" loading={channelsLoading} loadingText="刷新中…" onClick={() => void loadChannels()}>
              <IconRefresh size={16} />
              <span>刷新</span>
            </Button>
            <Button variant="primary" onClick={openNewChannelDrawer}>
              <IconPlus size={16} />
              <span>新增通知渠道</span>
            </Button>
          </div>
        ) : activeTab === "api-keys" ? (
          <div className="deck-page-actions">
            <Button
              variant="secondary"
              onClick={() => setApiKeysRefreshSignal((prev) => prev + 1)}
            >
              <IconRefresh size={16} />
              <span>刷新</span>
            </Button>
            <Button variant="primary" onClick={() => setApiKeyCreateOpen(true)}>
              <IconPlus size={16} />
              <span>创建 API Key</span>
            </Button>
          </div>
        ) : null}
      </div>

      {/* 标签栏 */}
      <div
        className="deck-tabs"
        role="tablist"
        aria-label="设置分类"
        onKeyDown={(e) => {
          const idx = tabs.findIndex((t) => t.id === activeTab);
          if (idx === -1) return;
          let nextIdx: number | null = null;
          if (e.key === "ArrowRight") nextIdx = (idx + 1) % tabs.length;
          else if (e.key === "ArrowLeft") nextIdx = (idx - 1 + tabs.length) % tabs.length;
          else if (e.key === "Home") nextIdx = 0;
          else if (e.key === "End") nextIdx = tabs.length - 1;
          if (nextIdx !== null) {
            e.preventDefault();
            const nextId = tabs[nextIdx].id;
            switchTab(nextId);
            document.getElementById(`settings-tab-${nextId}`)?.focus();
          }
        }}
      >
        {tabs.map((tab) => (
          <button
            key={tab.id}
            type="button"
            role="tab"
            id={`settings-tab-${tab.id}`}
            tabIndex={activeTab === tab.id ? 0 : -1}
            aria-selected={activeTab === tab.id}
            aria-controls={`settings-panel-${tab.id}`}
            className="deck-tab"
            onClick={() => switchTab(tab.id)}
          >
            <span>{tab.label}</span>
            {tab.count !== undefined ? <Badge tone="neutral">{tab.count}</Badge> : null}
          </button>
        ))}
      </div>

      {/* 1. 通知渠道 */}
      {activeTab === "notify" && notifyEnabled ? (
        <section
          id="settings-panel-notify"
          role="tabpanel"
          aria-labelledby="settings-tab-notify"
          className="flex flex-col gap-4"
        >
          {channelsError ? (
            <AlertBanner
              tone="danger"
              title="读取通知渠道失败"
              actions={
                <Button variant="secondary" compact onClick={() => void loadChannels()}>
                  重试
                </Button>
              }
            >
              {channelsError}
            </AlertBanner>
          ) : null}

          {channelsLoading && channels.length === 0 ? (
            <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在加载通知渠道…</span>
            </div>
          ) : channels.length === 0 ? (
            <EmptyState
              icon={<IconBell size={32} />}
              title="尚未配置通知告警渠道"
              description="支持飞书自定义机器人（含 v2 HMAC-SHA256 加签）与通用 Webhook，在凭据过期、风控熔断、同步冲突或定时盘库巡检时自动发送脱敏告警。"
              action={
                <Button variant="primary" onClick={openNewChannelDrawer}>
                  <IconPlus size={16} />
                  <span>新增通知渠道</span>
                </Button>
              }
            />
          ) : (
            <div className="flex flex-col gap-4">
              {channels.map((ch) => {
                const testRes = testResults[ch.id];
                return (
                  <article key={ch.id} className="deck-card flex flex-col gap-3">
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      <div className="min-w-0 flex-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <h2 className="deck-card-title">{ch.name}</h2>
                          <Badge tone="info">{ch.channel_type === "feishu" ? "飞书机器人" : "通用 Webhook"}</Badge>
                          <Badge tone={ch.enabled ? "success" : "neutral"}>{ch.enabled ? "已启用" : "已停用"}</Badge>
                          {ch.has_secret ? <Badge tone="neutral">已配置加签密钥</Badge> : null}
                        </div>
                        <p className="mt-1 mb-0 deck-small-text deck-text-muted font-mono-code break-all">
                          脱敏地址：{ch.webhook_url_masked || "—"}
                        </p>
                      </div>

                      <div className="flex flex-wrap items-center gap-2">
                        <Button
                          variant="secondary"
                          compact
                          loading={testingChannelId === ch.id}
                          loadingText="发送中…"
                          onClick={() => void handleTestChannel(ch)}
                        >
                          发送测试
                        </Button>
                        <Button variant="ghost" compact onClick={() => openEditChannelDrawer(ch)}>
                          <IconEdit size={16} />
                          <span>编辑</span>
                        </Button>
                        <Button variant="danger-secondary" compact onClick={() => setDeleteTarget(ch)}>
                          <IconTrash size={16} />
                          <span>删除</span>
                        </Button>
                      </div>
                    </div>

                    <div className="flex flex-wrap items-center gap-2 deck-small-text">
                      <span className="deck-text-muted">订阅事件：</span>
                      {ch.events && ch.events.length > 0 ? (
                        ch.events.map((ev) => (
                          <Badge key={ev} tone="neutral">
                            {notifyEventLabel(ev)}
                          </Badge>
                        ))
                      ) : (
                        <Badge tone="neutral">全部告警事件</Badge>
                      )}
                      {ch.custom_header_keys && ch.custom_header_keys.length > 0 ? (
                        <span className="deck-text-muted ml-2">
                          自定义 Header：<span className="font-mono-code">{ch.custom_header_keys.join(", ")}</span>
                        </span>
                      ) : null}
                    </div>

                    {testRes ? (
                      <AlertBanner
                        tone={testRes.ok ? "success" : "danger"}
                        title={
                          testRes.ok
                            ? `测试发送成功（HTTP ${testRes.status_code ?? 200}）`
                            : `测试发送失败${testRes.status_code ? `（HTTP ${testRes.status_code}）` : ""}`
                        }
                      >
                        {testRes.ok
                          ? `投递时间：${formatDateTime(testRes.sent_at)}，消息已按脱敏模板发送。`
                          : `${testRes.error || "目标接口返回错误"}（时间：${formatDateTime(testRes.sent_at)}）`}
                      </AlertBanner>
                    ) : null}
                  </article>
                );
              })}
            </div>
          )}
        </section>
      ) : null}

      {/* 2. API Key 与 CLI / MCP 接入 */}
      {activeTab === "api-keys" ? (
        <ApiKeysTab
          refreshSignal={apiKeysRefreshSignal}
          createDrawerOpen={apiKeyCreateOpen}
          onOpenCreateDrawer={() => setApiKeyCreateOpen(true)}
          onCloseCreateDrawer={() => setApiKeyCreateOpen(false)}
          onCountChange={setApiKeysCount}
        />
      ) : null}

      {/* 3. 全局风控默认阈值 */}
      {activeTab === "risk" ? (
        <section
          id="settings-panel-risk"
          role="tabpanel"
          aria-labelledby="settings-tab-risk"
          className="deck-card deck-form-box"
        >
          <h2 className="deck-section-title mb-1">全局风控默认阈值</h2>
          <p className="mt-0 mb-5 deck-text-muted">
            保存后将持久化至 SQLite 并立即热更新运行中的单账号令牌桶守卫与扫描小文件密度预警阈值。
          </p>

          {settingsError ? (
            <div className="mb-4">
              <AlertBanner
                tone="danger"
                title="读取设置失败"
                actions={
                  <Button variant="secondary" compact onClick={() => void loadSettings()}>
                    重试
                  </Button>
                }
              >
                {settingsError}
              </AlertBanner>
            </div>
          ) : null}

          {riskSaveError ? (
            <div id="risk-form-error" tabIndex={-1} className="mb-4">
              <AlertBanner tone="danger" title="保存失败">
                {riskSaveError}
              </AlertBanner>
            </div>
          ) : null}

          {settingsLoading && !settings ? (
            <div className="flex items-center gap-2 py-4" role="status">
              <span className="deck-spinner" aria-hidden="true" />
              <span className="deck-text-muted">正在加载风控参数…</span>
            </div>
          ) : (
            <form onSubmit={(e) => void handleSaveRiskSettings(e)} noValidate className="flex flex-col gap-4">
              {Number(rps) > 2 ? (
                <AlertBanner tone="warning" title="高频请求风控提示">
                  当前设置的单账号请求速率大于 2 req/s，在批量同步期间可能更容易触发 115 上游 405/429 限流或验证码，建议保持在 1–2 req/s。
                </AlertBanner>
              ) : null}

              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                <Field
                  id="settings-rps"
                  label="单账号请求速率上限（req/s）"
                  required
                  help="默认 1 req/s，合法范围 (0, 20]。"
                  error={riskFieldErrors.rps}
                >
                  <input
                    id="settings-rps"
                    type="number"
                    step="0.1"
                    min="0.1"
                    max="20"
                    className="deck-input font-mono-code tabular-nums"
                    value={rps}
                    onChange={(e) => setRps(e.target.value)}
                    aria-invalid={riskFieldErrors.rps ? "true" : "false"}
                    aria-describedby={fieldDescribedBy("settings-rps", true, Boolean(riskFieldErrors.rps))}
                    disabled={savingRisk}
                    required
                  />
                </Field>

                <Field
                  id="settings-burst"
                  label="令牌桶突发容量（个）"
                  required
                  help="默认 1，合法范围 1–50。"
                  error={riskFieldErrors.burst}
                >
                  <input
                    id="settings-burst"
                    type="number"
                    step="1"
                    min="1"
                    max="50"
                    className="deck-input font-mono-code tabular-nums"
                    value={burst}
                    onChange={(e) => setBurst(e.target.value)}
                    aria-invalid={riskFieldErrors.burst ? "true" : "false"}
                    aria-describedby={fieldDescribedBy("settings-burst", true, Boolean(riskFieldErrors.burst))}
                    disabled={savingRisk}
                    required
                  />
                </Field>

                <Field
                  id="settings-interval"
                  label="默认单文件基础间隔（ms）"
                  required
                  help="默认 2000 ms，合法范围 0–300000 ms。"
                  error={riskFieldErrors.interval}
                >
                  <input
                    id="settings-interval"
                    type="number"
                    step="100"
                    min="0"
                    max="300000"
                    className="deck-input font-mono-code tabular-nums"
                    value={intervalMs}
                    onChange={(e) => setIntervalMs(e.target.value)}
                    aria-invalid={riskFieldErrors.interval ? "true" : "false"}
                    aria-describedby={fieldDescribedBy("settings-interval", true, Boolean(riskFieldErrors.interval))}
                    disabled={savingRisk}
                    required
                  />
                </Field>

                <Field
                  id="settings-jitter"
                  label="默认随机抖动上限（ms）"
                  required
                  help="默认 500 ms，合法范围 0–60000 ms。"
                  error={riskFieldErrors.jitter}
                >
                  <input
                    id="settings-jitter"
                    type="number"
                    step="50"
                    min="0"
                    max="60000"
                    className="deck-input font-mono-code tabular-nums"
                    value={jitterMs}
                    onChange={(e) => setJitterMs(e.target.value)}
                    aria-invalid={riskFieldErrors.jitter ? "true" : "false"}
                    aria-describedby={fieldDescribedBy("settings-jitter", true, Boolean(riskFieldErrors.jitter))}
                    disabled={savingRisk}
                    required
                  />
                </Field>
              </div>

              <Field
                id="settings-density"
                label="单目录小文件密度预警阈值（个/目录）"
                required
                help="当单个目录内小文件数量超过该阈值时记录风控提示，默认 500，合法范围 10–100000。"
                error={riskFieldErrors.density}
              >
                <input
                  id="settings-density"
                  type="number"
                  step="10"
                  min="10"
                  max="100000"
                  className="deck-input font-mono-code tabular-nums"
                  value={densityThreshold}
                  onChange={(e) => setDensityThreshold(e.target.value)}
                  aria-invalid={riskFieldErrors.density ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("settings-density", true, Boolean(riskFieldErrors.density))}
                  disabled={savingRisk}
                  required
                />
              </Field>

              <div className="deck-form-footer">
                <Button
                  variant="secondary"
                  disabled={savingRisk}
                  onClick={() => {
                    setRps("1");
                    setBurst("1");
                    setIntervalMs("2000");
                    setJitterMs("500");
                    setDensityThreshold("500");
                    setRiskFieldErrors({});
                  }}
                >
                  恢复保守默认值
                </Button>
                <Button type="submit" variant="primary" loading={savingRisk} loadingText="保存并应用…">
                  保存风控阈值
                </Button>
              </div>
            </form>
          )}
        </section>
      ) : null}

      {/* 3. 安全与外观 */}
      {activeTab === "security" ? (
        <section
          id="settings-panel-security"
          role="tabpanel"
          aria-labelledby="settings-tab-security"
          className="flex flex-col gap-5 deck-form-box"
        >
          {/* 主题偏好 */}
          <div className="deck-card flex flex-col gap-3">
            <h2 className="deck-section-title">界面外观主题</h2>
            <p className="m-0 deck-text-muted">
              采用低饱和石板蓝浅/深双主题（以 <span className="font-mono-code">html[data-theme]</span>{" "}
              为唯一主题真源），选择后将同时持久化至浏览器本地存储与服务端数据库。
            </p>

            <div className="flex flex-wrap gap-2" role="group" aria-label="选择主题模式">
              {(
                [
                  { id: "light", label: "浅色主题 (Light)" },
                  { id: "dark", label: "深色主题 (Dark)" },
                  { id: "system", label: "跟随系统 (System)" },
                ] as const
              ).map((opt) => (
                <Button
                  key={opt.id}
                  variant="secondary"
                  aria-pressed={themePreference === opt.id}
                  disabled={savingTheme}
                  onClick={() => void handleThemeSelect(opt.id)}
                >
                  {opt.label}
                </Button>
              ))}
            </div>

            <div className="deck-small-text deck-text-muted">
              当前 HTTPS Cookie 策略：
              {allowInsecureHttp
                ? "已允许明文 HTTP 内网会话（DECK_ALLOW_INSECURE_HTTP=true）"
                : "强制 HTTPS Secure Cookie（默认安全模式）"}
            </div>
          </div>

          {/* 管理员密码修改 */}
          <div className="deck-card flex flex-col gap-4">
            <div>
              <h2 className="deck-section-title">修改管理员密码</h2>
              <p className="mt-1 mb-0 deck-text-muted">
                修改成功后将自动注销除当前浏览器外的全部已登录会话。
              </p>
            </div>

            {pwdSubmitErr ? (
              <AlertBanner tone="danger" title="密码修改失败">
                {pwdSubmitErr}
              </AlertBanner>
            ) : null}

            <form onSubmit={(e) => void handleChangePassword(e)} noValidate className="flex flex-col gap-4">
              <Field id="settings-cur-pwd" label="当前密码" required error={currentPwdErr}>
                <input
                  id="settings-cur-pwd"
                  type="password"
                  autoComplete="current-password"
                  className="deck-input"
                  value={currentPwd}
                  onChange={(e) => {
                    setCurrentPwd(e.target.value);
                    if (currentPwdErr) setCurrentPwdErr(null);
                  }}
                  aria-invalid={currentPwdErr ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("settings-cur-pwd", false, Boolean(currentPwdErr))}
                  disabled={changingPwd}
                  required
                />
              </Field>

              <Field id="settings-new-pwd" label="新密码" required help="至少 8 个字符。" error={newPwdErr}>
                <input
                  id="settings-new-pwd"
                  type="password"
                  autoComplete="new-password"
                  className="deck-input"
                  value={newPwd}
                  onChange={(e) => {
                    setNewPwd(e.target.value);
                    if (newPwdErr) setNewPwdErr(null);
                  }}
                  aria-invalid={newPwdErr ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("settings-new-pwd", true, Boolean(newPwdErr))}
                  disabled={changingPwd}
                  required
                />
              </Field>

              <Field id="settings-confirm-pwd" label="确认新密码" required error={confirmPwdErr}>
                <input
                  id="settings-confirm-pwd"
                  type="password"
                  autoComplete="new-password"
                  className="deck-input"
                  value={confirmPwd}
                  onChange={(e) => {
                    setConfirmPwd(e.target.value);
                    if (confirmPwdErr) setConfirmPwdErr(null);
                  }}
                  aria-invalid={confirmPwdErr ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("settings-confirm-pwd", false, Boolean(confirmPwdErr))}
                  disabled={changingPwd}
                  required
                />
              </Field>

              <div className="deck-form-footer">
                <Button type="submit" variant="primary" loading={changingPwd} loadingText="修改中…">
                  更新管理员密码
                </Button>
              </div>
            </form>
          </div>
        </section>
      ) : null}

      {/* 4. 脱敏诊断导出 */}
      {activeTab === "diagnostics" ? (
        <section
          id="settings-panel-diagnostics"
          role="tabpanel"
          aria-labelledby="settings-tab-diagnostics"
          className="deck-card deck-form-box flex flex-col gap-4"
        >
          <div className="flex items-start gap-3">
            <IconShield size={24} className="deck-text-info shrink-0 mt-0.5" />
            <div>
              <h2 className="deck-section-title">脱敏诊断日志一键导出</h2>
              <p className="mt-1 mb-0 deck-text-muted">
                生成可用于排查问题或提交反馈的结构化 JSON 诊断快照。导出引擎会在服务端执行全量脱敏擦除，确保不包含任何个人敏感凭据。
              </p>
            </div>
          </div>

          <div className="deck-subpanel grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <h3 className="deck-card-title mb-1">包含的诊断信息</h3>
              <ul className="m-0 pl-5 flex flex-col gap-1 deck-text-muted">
                <li>服务版本、构建信息与 SQLite WAL / PRAGMA 状态</li>
                <li>已启用模块列表与全局风控参数</li>
                <li>账号连接状态机摘要、同步任务策略与盘库治理脱敏汇总</li>
                <li>最近 50 条同步批次、最近 20 条盘库巡检与最近 200 条脱敏审计事件</li>
              </ul>
            </div>
            <div>
              <h3 className="deck-card-title mb-1">严格剔除的敏感内容</h3>
              <ul className="m-0 pl-5 flex flex-col gap-1 deck-text-muted">
                <li>全部 115 Access/Refresh Token 与独立端 Cookie</li>
                <li>用户自配 OpenAPI AppID 与主加密密钥</li>
                <li>通知渠道 Webhook URL、加签密钥与自定义请求头</li>
                <li>宿主机本地源目录绝对路径（local_root）</li>
              </ul>
            </div>
          </div>

          {exportMessage ? <AlertBanner tone="success">{exportMessage}</AlertBanner> : null}
          {exportError ? <AlertBanner tone="danger">{exportError}</AlertBanner> : null}

          <div className="flex flex-wrap items-center gap-3">
            <Button
              variant="primary"
              loading={exportingDiag}
              loadingText="正在生成脱敏快照…"
              onClick={() => void handleExportDiagnostics()}
            >
              <IconDownload size={16} />
              <span>一键导出脱敏诊断日志 (.json)</span>
            </Button>
          </div>
        </section>
      ) : null}

      {/* 新增 / 编辑通知渠道抽屉 */}
      <Drawer
        open={drawerOpen}
        title={editingChannel ? `编辑通知渠道 · ${editingChannel.name}` : "新增通知渠道"}
        description="所有 Webhook 地址、加签密钥与自定义请求头均在服务端加密存储，界面仅显示脱敏摘要。"
        onClose={() => {
          if (!savingChannel) setDrawerOpen(false);
        }}
        footer={
          <>
            <Button variant="secondary" disabled={savingChannel} onClick={() => setDrawerOpen(false)}>
              取消
            </Button>
            <Button
              type="submit"
              form="deck-notify-channel-form"
              variant="primary"
              loading={savingChannel}
              loadingText="保存中…"
            >
              {editingChannel ? "保存修改" : "创建渠道"}
            </Button>
          </>
        }
      >
        <form id="deck-notify-channel-form" onSubmit={(e) => void handleSaveChannel(e)} noValidate className="flex flex-col gap-4">
          {chFormErr ? (
            <div id="notify-channel-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title="保存失败">
                {chFormErr}
              </AlertBanner>
            </div>
          ) : null}

          <Field id="ch-name" label="渠道名称" required error={chNameErr}>
            <input
              id="ch-name"
              type="text"
              className="deck-input"
              placeholder="例如：家庭 NAS 运维飞书群"
              value={chName}
              onChange={(e) => {
                setChName(e.target.value);
                if (chNameErr) setChNameErr(null);
              }}
              aria-invalid={chNameErr ? "true" : "false"}
              aria-describedby={fieldDescribedBy("ch-name", false, Boolean(chNameErr))}
              disabled={savingChannel}
              required
            />
          </Field>

          <Field id="ch-type" label="渠道类型" required>
            <select
              id="ch-type"
              className="deck-select"
              value={chType}
              onChange={(e) => setChType(e.target.value as NotifyChannelType)}
              disabled={savingChannel}
            >
              <option value="feishu">飞书自定义机器人 (feishu)</option>
              <option value="webhook">通用 Webhook (webhook)</option>
            </select>
          </Field>

          <label className="deck-check-label">
            <input
              type="checkbox"
              className="deck-checkbox"
              checked={chEnabled}
              onChange={(e) => setChEnabled(e.target.checked)}
              disabled={savingChannel}
            />
            <span>启用此通知渠道</span>
          </label>

          <Field
            id="ch-url"
            label="Webhook 地址"
            required={!editingChannel}
            help={
              editingChannel
                ? `当前已保存：${editingChannel.webhook_url_masked}；留空表示保留原加密地址。`
                : chType === "feishu"
                  ? "填写飞书群自定义机器人 Webhook URL。"
                  : "填写接收 JSON 告警载荷的 HTTP/HTTPS 接口地址。"
            }
            error={chUrlErr}
          >
            <input
              id="ch-url"
              type="url"
              className="deck-input font-mono-code"
              placeholder={
                chType === "feishu"
                  ? "https://open.feishu.cn/open-apis/bot/v2/hook/..."
                  : "https://example.com/webhook/115deck"
              }
              value={chUrl}
              onChange={(e) => {
                setChUrl(e.target.value);
                if (chUrlErr) setChUrlErr(null);
              }}
              aria-invalid={chUrlErr ? "true" : "false"}
              aria-describedby={fieldDescribedBy("ch-url", true, Boolean(chUrlErr))}
              disabled={savingChannel}
              required={!editingChannel}
            />
          </Field>

          <Field
            id="ch-secret"
            label="加签密钥（可选）"
            help={
              chType === "feishu"
                ? "对应飞书机器人安全设置中的「签名校验」密钥（HMAC-SHA256）。"
                : "填写后请求将附带 X-115Deck-Signature 与 X-115Deck-Timestamp 签名头。"
            }
          >
            <input
              id="ch-secret"
              type="password"
              autoComplete="new-password"
              className="deck-input font-mono-code"
              placeholder={editingChannel?.has_secret ? "留空则保持原有密钥不变" : "留空表示不启用签名"}
              value={chSecret}
              onChange={(e) => {
                setChSecret(e.target.value);
                if (e.target.value) setChClearSecret(false);
              }}
              disabled={savingChannel || chClearSecret}
            />
          </Field>

          {editingChannel?.has_secret ? (
            <label className="deck-check-label">
              <input
                type="checkbox"
                className="deck-checkbox"
                checked={chClearSecret}
                onChange={(e) => {
                  setChClearSecret(e.target.checked);
                  if (e.target.checked) setChSecret("");
                }}
                disabled={savingChannel}
              />
              <span>清空已保存的加签密钥</span>
            </label>
          ) : null}

          {chType === "webhook" ? (
            <div className="deck-field">
              <div className="flex items-center justify-between gap-2">
                <span className="deck-label">自定义请求头（可选）</span>
                <Button
                  variant="ghost"
                  compact
                  onClick={() => setChHeaders((prev) => [...prev, { key: "", value: "" }])}
                >
                  <IconPlus size={16} />
                  <span>添加 Header</span>
                </Button>
              </div>
              {editingChannel && editingChannel.custom_header_keys.length > 0 && chHeaders.length === 0 ? (
                <p className="deck-help-text">
                  已配置请求头键名：{editingChannel.custom_header_keys.join(", ")}（不添加新行时保留原值）。
                </p>
              ) : null}
              {chHeaders.map((pair, idx) => (
                <div key={idx} className="grid grid-cols-[minmax(0,1fr)_minmax(0,1fr)_auto] gap-2 items-center">
                  <input
                    type="text"
                    className="deck-input deck-input-compact font-mono-code"
                    placeholder="Header 名称"
                    aria-label={`自定义请求头名称 ${idx + 1}`}
                    value={pair.key}
                    onChange={(e) =>
                      setChHeaders((prev) =>
                        prev.map((item, i) => (i === idx ? { ...item, key: e.target.value } : item))
                      )
                    }
                  />
                  <input
                    type="text"
                    className="deck-input deck-input-compact font-mono-code"
                    placeholder="Header 值"
                    aria-label={`自定义请求头值 ${idx + 1}`}
                    value={pair.value}
                    onChange={(e) =>
                      setChHeaders((prev) =>
                        prev.map((item, i) => (i === idx ? { ...item, value: e.target.value } : item))
                      )
                    }
                  />
                  <Button
                    variant="ghost"
                    compact
                    iconOnly
                    aria-label={`移除第 ${idx + 1} 个请求头`}
                    onClick={() => setChHeaders((prev) => prev.filter((_, i) => i !== idx))}
                  >
                    <IconTrash size={16} />
                  </Button>
                </div>
              ))}
            </div>
          ) : null}

          <fieldset className="border border-[var(--color-border)] rounded-lg p-3 m-0">
            <legend className="px-1 font-medium">订阅告警事件（全部不选表示订阅全部）</legend>
            <div className="flex flex-col gap-2 mt-1">
              {ALL_NOTIFY_EVENTS.map((ev) => {
                const checked = chEvents.includes(ev.value);
                return (
                  <label key={ev.value} className="deck-check-label items-start">
                    <input
                      type="checkbox"
                      className="deck-checkbox mt-1"
                      checked={checked}
                      onChange={(e) => {
                        setChEvents((prev) =>
                          e.target.checked
                            ? [...prev, ev.value]
                            : prev.filter((item) => item !== ev.value)
                        );
                      }}
                      disabled={savingChannel}
                    />
                    <span className="flex flex-col">
                      <span>{ev.label}</span>
                      <span className="deck-small-text deck-text-muted">{ev.description}</span>
                    </span>
                  </label>
                );
              })}
            </div>
          </fieldset>
        </form>
      </Drawer>

      {/* 删除渠道确认 */}
      <ConfirmDialog
        open={Boolean(deleteTarget)}
        title={`删除通知渠道「${deleteTarget?.name ?? ""}」`}
        description="删除后该渠道将立即停止接收 115Deck 告警，且加密保存的 Webhook 配置将被移除，操作不可恢复。"
        confirmLabel="删除渠道"
        danger
        loading={deletingChannel}
        onCancel={() => setDeleteTarget(null)}
        onConfirm={() => void handleDeleteChannel()}
      />
    </div>
  );
}
