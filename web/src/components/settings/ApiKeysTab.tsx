import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { api, type ApiKeyScope, type ApiKeyView, type CreateApiKeyResponse } from "../../api";
import { apiKeyStatusBadge, formatDateTime } from "../../utils/format";
import { IconBan, IconKey, IconPlus, IconShield, IconTerminal, IconTrash } from "../Icons";
import { ConfirmDialog, Drawer, Modal } from "../Overlay";
import { useDraftGuard } from "../useDraftGuard";
import { useToast } from "../Toast";
import {
  AlertBanner,
  Badge,
  Button,
  CopyButton,
  EmptyState,
  Field,
  fieldDescribedBy,
  focusInvalidField,
} from "../ui";

type ExpiryOption = "never" | "7" | "30" | "90" | "365";
type ExampleTier = "read" | "operate";

const EXPIRY_OPTIONS: ReadonlyArray<{ value: ExpiryOption; label: string }> = [
  { value: "never", label: "永不过期" },
  { value: "7", label: "7 天" },
  { value: "30", label: "30 天" },
  { value: "90", label: "90 天（推荐）" },
  { value: "365", label: "365 天" },
];

export function ApiKeysTab({
  refreshSignal,
  createDrawerOpen,
  onOpenCreateDrawer,
  onCloseCreateDrawer,
  onCountChange,
}: {
  refreshSignal: number;
  createDrawerOpen: boolean;
  onOpenCreateDrawer: () => void;
  onCloseCreateDrawer: () => void;
  onCountChange?: (count: number) => void;
}) {
  const { pushToast } = useToast();

  const [keys, setKeys] = useState<ApiKeyView[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  // 创建抽屉表单状态
  const [formName, setFormName] = useState("");
  const [formTier, setFormTier] = useState<ApiKeyScope>("read");
  const [formExpiry, setFormExpiry] = useState<ExpiryOption>("90");
  const [formNameErr, setFormNameErr] = useState<string | null>(null);
  const [formSubmitErr, setFormSubmitErr] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);

  // 一次性明文展示弹窗（关闭后立即清空内存状态）
  const [createdSecret, setCreatedSecret] = useState<CreateApiKeyResponse | null>(null);

  // 吊销 / 删除确认弹窗
  const [revokeTarget, setRevokeTarget] = useState<ApiKeyView | null>(null);
  const [revoking, setRevoking] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<ApiKeyView | null>(null);
  const [deleting, setDeleting] = useState(false);

  // CLI / MCP 示例权限等级切换（默认推荐只读 read）
  const [exampleTier, setExampleTier] = useState<ExampleTier>("read");

  const draft = useDraftGuard(createDrawerOpen, creating, onCloseCreateDrawer);
  const wasCreateOpenRef = useRef(false);

  const loadKeys = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await api.listApiKeys();
      const items = res.items ?? [];
      setKeys(items);
      onCountChange?.(items.length);
    } catch (err) {
      setError(err instanceof Error ? err.message : "读取 API Key 列表失败");
    } finally {
      setLoading(false);
    }
  }, [onCountChange]);

  useEffect(() => {
    void loadKeys();
  }, [loadKeys, refreshSignal]);

  // 组件卸载时确保清理任何驻留内存的明文密钥
  useEffect(() => {
    return () => {
      setCreatedSecret(null);
    };
  }, []);

  useEffect(() => {
    const justOpened = createDrawerOpen && !wasCreateOpenRef.current;
    wasCreateOpenRef.current = createDrawerOpen;
    if (!justOpened) return;
    setFormName("");
    setFormTier("read");
    setFormExpiry("90");
    setFormNameErr(null);
    setFormSubmitErr(null);
  }, [createDrawerOpen]);

  const handleCreate = async (e: FormEvent) => {
    e.preventDefault();
    setFormSubmitErr(null);

    const trimmed = formName.trim();
    if (!trimmed) {
      setFormNameErr("请输入 API Key 名称，便于识别用途（如「MCP 只读盘库助手」）。");
      focusInvalidField("apikey-name");
      return;
    }
    if (trimmed.length > 80) {
      setFormNameErr("API Key 名称长度不能超过 80 个字符。");
      focusInvalidField("apikey-name");
      return;
    }
    setFormNameErr(null);

    setCreating(true);
    try {
      const scopes: ApiKeyScope[] = formTier === "operate" ? ["read", "operate"] : ["read"];
      const expiresInDays = formExpiry === "never" ? undefined : Number(formExpiry);
      const res = await api.createApiKey({
        name: trimmed,
        scopes,
        ...(expiresInDays !== undefined ? { expires_in_days: expiresInDays } : {}),
      });
      setKeys((prev) => {
        const next = [res.api_key, ...prev];
        onCountChange?.(next.length);
        return next;
      });
      onCloseCreateDrawer();
      setCreatedSecret(res);
      pushToast(`已签发 API Key「${res.api_key.name}」，请立即复制保存明文密钥。`, "success");
    } catch (err) {
      setFormSubmitErr(err instanceof Error ? err.message : "创建 API Key 失败");
      window.requestAnimationFrame(() => focusInvalidField("apikey-form-error"));
    } finally {
      setCreating(false);
    }
  };

  const closeSecretModal = () => {
    setCreatedSecret(null);
  };

  const handleConfirmRevoke = async () => {
    if (!revokeTarget) return;
    setRevoking(true);
    try {
      const res = await api.revokeApiKey(revokeTarget.id);
      setKeys((prev) => prev.map((k) => (k.id === res.api_key.id ? res.api_key : k)));
      pushToast(`已立即吊销 API Key「${revokeTarget.name}」，后续请求将立刻被拒绝。`, "success");
      setRevokeTarget(null);
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "吊销 API Key 失败", "danger");
    } finally {
      setRevoking(false);
    }
  };

  const handleConfirmDelete = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await api.deleteApiKey(deleteTarget.id);
      setKeys((prev) => {
        const next = prev.filter((k) => k.id !== deleteTarget.id);
        onCountChange?.(next.length);
        return next;
      });
      pushToast(`已永久删除 API Key 记录「${deleteTarget.name}」。`, "success");
      setDeleteTarget(null);
    } catch (err) {
      pushToast(err instanceof Error ? err.message : "删除 API Key 记录失败", "danger");
    } finally {
      setDeleting(false);
    }
  };

  const cliSnippet = useMemo(() => {
    if (exampleTier === "read") {
      return [
        "# 推荐：使用只读（read）API Key 查询状态、盘库审计与任务队列",
        'export DECK_API_KEY="<YOUR_API_KEY>"',
        "115deck --server http://127.0.0.1:8115 status",
        "115deck --server http://127.0.0.1:8115 accounts list",
        "115deck --server http://127.0.0.1:8115 insights summary",
        "115deck --server http://127.0.0.1:8115 download list",
        "115deck --server http://127.0.0.1:8115 offline list",
      ].join("\n");
    }
    return [
      "# 受控触发：需显式签发 operate API Key（仍禁止改密、凭据管理与云端删改）",
      'export DECK_API_KEY="<YOUR_API_KEY>"',
      '115deck --server http://127.0.0.1:8115 sync run --job "<JOB_ID>"',
      '115deck --server http://127.0.0.1:8115 insights snapshot-start --account "<ACCOUNT_ID>"',
      '115deck --server http://127.0.0.1:8115 download from-compare --run "<COMPARE_RUN_ID>"',
      '115deck --server http://127.0.0.1:8115 offline submit --account "<ACCOUNT_ID>" --url "<OFFLINE_URL>"',
    ].join("\n");
  }, [exampleTier]);

  const mcpStdioSnippet = useMemo(() => {
    const serverName = exampleTier === "read" ? "115deck-readonly" : "115deck-operate";
    return JSON.stringify(
      {
        mcpServers: {
          [serverName]: {
            command: "115deck",
            args: ["mcp", "--server", "http://127.0.0.1:8115"],
            env: {
              DECK_API_KEY: "<YOUR_API_KEY>",
            },
          },
        },
      },
      null,
      2
    );
  }, [exampleTier]);

  const mcpHttpConfigSnippet = useMemo(() => {
    const serverName = exampleTier === "read" ? "115deck-http-readonly" : "115deck-http-operate";
    return JSON.stringify(
      {
        mcpServers: {
          [serverName]: {
            url: "http://127.0.0.1:8115/api/v1/mcp",
            headers: {
              Authorization: "Bearer <YOUR_API_KEY>",
            },
          },
        },
      },
      null,
      2
    );
  }, [exampleTier]);

  const mcpHttpCurlSnippet = useMemo(() => {
    if (exampleTier === "read") {
      return [
        "# 1) 发现当前只读 API Key 可见工具（仅返回 11 个只读/盘库审计工具）",
        "curl -sS -X POST http://127.0.0.1:8115/api/v1/mcp \\",
        "  -H 'Content-Type: application/json' \\",
        "  -H 'Authorization: Bearer <YOUR_API_KEY>' \\",
        '  -d \'{"jsonrpc":"2.0","id":1,"method":"tools/list"}\'',
      ].join("\n");
    }
    return [
      "# 1) 发现 operate API Key 可见工具（返回全部 17 个工具；绝无高敏管理与云端删改工具）",
      "curl -sS -X POST http://127.0.0.1:8115/api/v1/mcp \\",
      "  -H 'Content-Type: application/json' \\",
      "  -H 'Authorization: Bearer <YOUR_API_KEY>' \\",
      '  -d \'{"jsonrpc":"2.0","id":1,"method":"tools/list"}\'',
    ].join("\n");
  }, [exampleTier]);

  return (
    <section
      id="settings-panel-api-keys"
      role="tabpanel"
      aria-labelledby="settings-tab-api-keys"
      className="flex flex-col gap-5"
    >
      {/* 最小权限安全说明横幅 */}
      <AlertBanner tone="info" title="分级 API Key 最小权限与管理员会话隔离红线">
        <ul className="m-0 pl-5 flex flex-col gap-1">
          <li>
            <strong>只读（read · 默认最小权限）</strong>：允许查询系统状态、脱敏账号摘要（自动擦除{" "}
            <span className="font-mono-code">app_id</span>）、同步/盘库/下载/离线报告与{" "}
            <strong>11 个 MCP 只读与盘库审计工具</strong>；调用写操作一律拒绝（HTTP 403 / MCP{" "}
            <span className="font-mono-code">-32003</span>）。
          </li>
          <li>
            <strong>受控触发（operate · 显式授权）</strong>：在只读权限基础上额外开放触发同步、发起快照/比对/命名体检、创建补全下载任务、提交离线下载及{" "}
            <strong>全部 17 个 MCP 工具</strong>。
          </li>
          <li>
            <strong>高敏操作仅限管理员 Session</strong>：任何 API Key（即使持有{" "}
            <span className="font-mono-code">operate</span>）均<strong>不可</strong>修改管理员密码、增删/导入 115
            账号凭据、读取明文 Token/Cookie、修改通知渠道敏感配置或创建/吊销 API Key；全平台<strong>不存在</strong>删除或覆盖 115 云端文件的接口。
          </li>
        </ul>
      </AlertBanner>

      {error ? (
        <AlertBanner
          tone="danger"
          title="读取 API Key 列表失败"
          actions={
            <Button variant="secondary" compact onClick={() => void loadKeys()}>
              重试
            </Button>
          }
        >
          {error}
        </AlertBanner>
      ) : null}

      {/* API Key 列表 */}
      <section className="flex flex-col gap-3" aria-labelledby="apikeys-list-heading">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 id="apikeys-list-heading" className="deck-section-title">
              已签发 API Key 列表
            </h2>
            <p className="mt-1 mb-0 deck-small-text deck-text-muted">
              服务端仅存储前缀与 SHA-256 哈希，不保存可逆明文；支持随时吊销并实时写入安全审计日志。
            </p>
          </div>
          <Badge tone="neutral">共 {keys.length} 条记录</Badge>
        </div>

        {loading && keys.length === 0 ? (
          <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
            <span className="deck-spinner" aria-hidden="true" />
            <span className="deck-text-muted">正在加载 API Key 列表…</span>
          </div>
        ) : keys.length === 0 ? (
          <EmptyState
            icon={<IconKey size={32} />}
            title="尚未创建 API Key"
            description="为 115deck CLI 或桌面 AI 客户端（MCP）签发分级 API Key。建议默认仅授予「只读 read」权限。"
            action={
              <Button variant="secondary" onClick={onOpenCreateDrawer}>
                <IconPlus size={16} />
                <span>创建 API Key</span>
              </Button>
            }
          />
        ) : (
          <div className="deck-table-wrap">
            <table className="deck-table">
              <caption className="deck-table-caption-sr">已签发的分级 API Key 元数据列表</caption>
              <thead>
                <tr>
                  <th scope="col">名称与前缀</th>
                  <th scope="col">权限等级</th>
                  <th scope="col">状态</th>
                  <th scope="col">最近使用</th>
                  <th scope="col">到期时间</th>
                  <th scope="col" className="num">
                    操作
                  </th>
                </tr>
              </thead>
              <tbody>
                {keys.map((item) => {
                  const st = apiKeyStatusBadge(item);
                  const hasOperate = item.scopes.includes("operate");
                  return (
                    <tr key={item.id}>
                      <td>
                        <div className="flex flex-col gap-1 min-w-[180px]">
                          <span className="font-medium break-words">{item.name}</span>
                          <span className="deck-small-text deck-text-muted font-mono-code">
                            {item.key_prefix}… · 创建于 {formatDateTime(item.created_at)}
                          </span>
                        </div>
                      </td>
                      <td>
                        <div className="flex flex-wrap items-center gap-1.5">
                          <Badge tone="info">只读 read</Badge>
                          {hasOperate ? <Badge tone="warning">受控触发 operate</Badge> : null}
                        </div>
                      </td>
                      <td>
                        <div className="flex flex-col gap-0.5">
                          <Badge tone={st.tone}>{st.label}</Badge>
                          {item.revoked_at ? (
                            <span className="deck-small-text deck-text-muted font-mono-code">
                              {formatDateTime(item.revoked_at)}
                            </span>
                          ) : null}
                        </div>
                      </td>
                      <td className="deck-small-text deck-text-muted font-mono-code whitespace-nowrap">
                        {item.last_used_at ? formatDateTime(item.last_used_at) : "尚未使用"}
                      </td>
                      <td className="deck-small-text deck-text-muted font-mono-code whitespace-nowrap">
                        {item.expires_at ? formatDateTime(item.expires_at) : "永不过期"}
                      </td>
                      <td className="num">
                        <div className="inline-flex flex-wrap items-center justify-end gap-1.5">
                          {!item.revoked_at ? (
                            <Button
                              variant="danger-secondary"
                              compact
                              onClick={() => setRevokeTarget(item)}
                            >
                              <IconBan size={16} />
                              <span>吊销</span>
                            </Button>
                          ) : null}
                          <Button
                            variant="ghost"
                            compact
                            onClick={() => setDeleteTarget(item)}
                          >
                            <IconTrash size={16} />
                            <span>删除记录</span>
                          </Button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {/* CLI 与 MCP 接入配置示例卡片 */}
      <section className="deck-card flex flex-col gap-4" aria-labelledby="cli-mcp-guide-heading">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-2">
              <IconTerminal size={20} className="deck-text-muted" />
              <h2 id="cli-mcp-guide-heading" className="deck-section-title">
                CLI 与 MCP 接入配置示例
              </h2>
              <Badge tone="info">
                <IconShield size={16} />
                <span>纯 Go 零额外进程锁冲突</span>
              </Badge>
            </div>
            <p className="mt-1 mb-0 deck-text-muted">
              同二进制 <span className="font-mono-code">115deck</span> CLI 与 MCP Server 均通过 HTTP + Bearer API Key
              与运行中的服务端通信（绝不直连 SQLite 争抢 <span className="font-mono-code">flock</span>）。请将下方{" "}
              <span className="font-mono-code">&lt;YOUR_API_KEY&gt;</span> 替换为您创建的真实密钥。
            </p>
          </div>

          <div className="flex flex-wrap items-center gap-2" role="group" aria-label="选择示例权限档位">
            <Button
              variant="secondary"
              compact
              aria-pressed={exampleTier === "read"}
              onClick={() => setExampleTier("read")}
            >
              只读推荐配置（read）
            </Button>
            <Button
              variant="secondary"
              compact
              aria-pressed={exampleTier === "operate"}
              onClick={() => setExampleTier("operate")}
            >
              受控触发配置（operate）
            </Button>
          </div>
        </div>

        {exampleTier === "read" ? (
          <AlertBanner tone="success" title="当前展示：只读推荐配置（read）">
            推荐日常排查与 AI 盘库问答使用只读 Key。服务端在 <span className="font-mono-code">tools/list</span>{" "}
            中仅暴露 11 个只读/审计工具，任何越权写调用均会被服务端二次强检拒绝。
          </AlertBanner>
        ) : (
          <AlertBanner tone="warning" title="当前展示：受控触发配置（operate）">
            请仅在需要通过脚本或 AI Agent 主动触发同步、盘库、补全下载或离线提交时使用{" "}
            <span className="font-mono-code">operate</span> Key；即便使用此档位，依然不可修改管理员密码、不可管理
            115 账号凭据，也绝无云端删改文件能力。
          </AlertBanner>
        )}

        {/* 示例 1：115deck CLI */}
        <div className="deck-subpanel flex flex-col gap-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 className="deck-card-title">1. 同二进制 115deck CLI 示例命令</h3>
              <p className="m-0 deck-small-text deck-text-muted">
                通过 <span className="font-mono-code">--server http://127.0.0.1:8115</span> 与环境变量{" "}
                <span className="font-mono-code">DECK_API_KEY</span> 连接运行中的 115Deck 服务。
              </p>
            </div>
            <CopyButton value={cliSnippet} label="复制命令" ariaLabel="复制 115deck CLI 示例命令" />
          </div>
          <pre className="deck-code-snippet">{cliSnippet}</pre>
        </div>

        {/* 示例 2：MCP stdio */}
        <div className="deck-subpanel flex flex-col gap-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 className="deck-card-title">2. MCP stdio 接入配置（桌面 AI 客户端 JSON 片段）</h3>
              <p className="m-0 deck-small-text deck-text-muted">
                通过 <span className="font-mono-code">115deck mcp</span> 逐行桥接标准输入输出至服务端{" "}
                <span className="font-mono-code">/api/v1/mcp</span>，权限由所用 API Key 自动裁决。
              </p>
            </div>
            <CopyButton value={mcpStdioSnippet} label="复制 JSON" ariaLabel="复制 MCP stdio 配置 JSON" />
          </div>
          <pre className="deck-code-snippet">{mcpStdioSnippet}</pre>
        </div>

        {/* 示例 3：MCP Streamable HTTP */}
        <div className="deck-subpanel flex flex-col gap-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 className="deck-card-title">3. MCP Streamable HTTP 接入示例（/api/v1/mcp）</h3>
              <p className="m-0 deck-small-text deck-text-muted">
                兼容 MCP 协议版本 <span className="font-mono-code">2025-03-26</span> 与{" "}
                <span className="font-mono-code">2024-11-05</span>，支持直接通过 HTTP POST + Bearer 令牌调用。
              </p>
            </div>
            <CopyButton
              value={mcpHttpConfigSnippet}
              label="复制 HTTP 配置"
              ariaLabel="复制 MCP Streamable HTTP 配置 JSON"
            />
          </div>
          <pre className="deck-code-snippet">{mcpHttpConfigSnippet}</pre>

          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="deck-small-text deck-text-muted font-medium">快速连通性验证（curl）</span>
            <CopyButton
              value={mcpHttpCurlSnippet}
              label="复制 curl"
              ariaLabel="复制 MCP Streamable HTTP curl 验证命令"
            />
          </div>
          <pre className="deck-code-snippet">{mcpHttpCurlSnippet}</pre>
        </div>
      </section>

      {/* 创建 API Key 抽屉 */}
      <Drawer
        open={createDrawerOpen}
        title="创建分级 API Key"
        description="签发仅限单次展示明文的 Bearer API Key，用于 115deck CLI 与 MCP Server 最小权限接入。"
        onClose={draft.requestClose}
        footer={
          <>
            <Button variant="secondary" disabled={creating} onClick={draft.requestClose}>
              取消
            </Button>
            <Button
              type="submit"
              form="deck-apikey-create-form"
              variant="primary"
              loading={creating}
              loadingText="签发中…"
            >
              确认签发 API Key
            </Button>
          </>
        }
      >
        <form
          id="deck-apikey-create-form"
          onChangeCapture={draft.markDirty}
          onSubmit={(e) => void handleCreate(e)}
          noValidate
          className="flex flex-col gap-4"
        >
          {formSubmitErr ? (
            <div id="apikey-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title="创建 API Key 失败">
                {formSubmitErr}
              </AlertBanner>
            </div>
          ) : null}

          <Field
            id="apikey-name"
            label="API Key 名称"
            required
            help="用于标识调用方用途（1–80 字符），例如「桌面 AI 只读盘库」或「NAS 定时巡检脚本」。"
            error={formNameErr}
          >
            <input
              id="apikey-name"
              type="text"
              className="deck-input"
              placeholder="例如：MCP 只读盘库助手"
              value={formName}
              onChange={(e) => {
                setFormName(e.target.value);
                if (formNameErr) setFormNameErr(null);
              }}
              aria-invalid={formNameErr ? "true" : "false"}
              aria-describedby={fieldDescribedBy("apikey-name", true, Boolean(formNameErr))}
              disabled={creating}
              required
            />
          </Field>

          <fieldset className="border-0 p-0 m-0 flex flex-col gap-2">
            <legend className="deck-label mb-1">
              <span>权限等级（最小权限原则）</span>
              <span className="deck-required-tag">（必填）</span>
            </legend>
            <div className="flex flex-col gap-2">
              <label className="deck-radio-card" data-selected={formTier === "read" ? "true" : "false"}>
                <input
                  type="radio"
                  name="apikey-tier"
                  className="deck-radio mt-0.5"
                  checked={formTier === "read"}
                  onChange={() => setFormTier("read")}
                  disabled={creating}
                />
                <span className="flex flex-col gap-0.5 min-w-0">
                  <span className="font-medium">只读（read · 默认推荐）</span>
                  <span className="deck-small-text deck-text-muted">
                    仅允许只读查询状态、脱敏账号摘要、盘库/下载/离线报告及 11 个 MCP 只读工具。
                  </span>
                </span>
              </label>

              <label className="deck-radio-card" data-selected={formTier === "operate" ? "true" : "false"}>
                <input
                  type="radio"
                  name="apikey-tier"
                  className="deck-radio mt-0.5"
                  checked={formTier === "operate"}
                  onChange={() => setFormTier("operate")}
                  disabled={creating}
                />
                <span className="flex flex-col gap-0.5 min-w-0">
                  <span className="font-medium">受控触发（operate · 含只读）</span>
                  <span className="deck-small-text deck-text-muted">
                    额外允许触发同步、发起快照/比对/命名体检、创建补全下载任务、提交离线任务及全部 17 个 MCP 工具。
                  </span>
                </span>
              </label>
            </div>
          </fieldset>

          {formTier === "operate" ? (
            <AlertBanner tone="warning" title="受控触发权限二次风险说明">
              授予 <span className="font-mono-code">operate</span> 权限后，持有该 Key 的 CLI 或 AI Agent
              可主动触发同步、补全下载至 <span className="font-mono-code">/downloads</span> 与提交 115
              离线任务（依然无法改密、管理 115 凭据、修改通知配置或删除云端文件）。请确认确有自动化触发需求并优先设置有限有效期。
            </AlertBanner>
          ) : null}

          <Field
            id="apikey-expiry"
            label="过期策略"
            required
            help="到期后 Key 将自动失效；您随时可在列表中提前吊销任意 Key。"
          >
            <select
              id="apikey-expiry"
              className="deck-select"
              value={formExpiry}
              onChange={(e) => setFormExpiry(e.target.value as ExpiryOption)}
              disabled={creating}
            >
              {EXPIRY_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </Field>
        </form>
      </Drawer>
      {draft.confirmation}

      {/* 一次性明文展示弹窗（关闭后立即清除前端内存中的 secret_key） */}
      <Modal
        open={Boolean(createdSecret)}
        title="API Key 签发成功（仅此一次展示明文）"
        description="请立即复制并妥善保存以下密钥明文；关闭弹窗后将无法再次查看。"
        onClose={closeSecretModal}
        footer={
          <Button variant="primary" onClick={closeSecretModal}>
            我已妥善保存，关闭弹窗
          </Button>
        }
      >
        {createdSecret ? (
          <div className="flex flex-col gap-4">
            <AlertBanner tone="warning" title="密钥明文仅此一次展示，关闭后无法找回">
              服务端仅落盘前 16 位前缀与不可逆 SHA-256 哈希。关闭此窗口后，前端内存中的明文密钥将被立即清除；如遗失请吊销旧密钥并重新签发。
            </AlertBanner>

            <div className="deck-kv-grid deck-small-text">
              <div className="deck-kv-item">
                <span className="deck-kv-label">密钥名称</span>
              <span className="deck-kv-value font-medium wrap-anywhere">{createdSecret.api_key.name}</span>
              </div>
              <div className="deck-kv-item">
                <span className="deck-kv-label">权限等级与有效期</span>
                <span className="deck-kv-value flex flex-wrap items-center gap-1.5">
                  <Badge tone="info">只读 read</Badge>
                  {createdSecret.api_key.scopes.includes("operate") ? (
                    <Badge tone="warning">受控触发 operate</Badge>
                  ) : null}
                  <span className="deck-text-muted">
                    ·{" "}
                    {createdSecret.api_key.expires_at
                      ? `到期：${formatDateTime(createdSecret.api_key.expires_at)}`
                      : "永不过期"}
                  </span>
                </span>
              </div>
            </div>

            <div className="flex flex-col gap-1.5">
              <span className="deck-label">API Key 明文密钥</span>
              <div className="deck-secret-box">
                <code className="font-mono-code select-all flex-1 min-w-0">{createdSecret.secret_key}</code>
                <CopyButton
                  value={createdSecret.secret_key}
                  label="复制密钥"
                  ariaLabel="复制本次签发的 API Key 明文密钥"
                />
              </div>
            </div>
          </div>
        ) : null}
      </Modal>

      {/* 即时吊销确认弹窗 */}
      <ConfirmDialog
        open={Boolean(revokeTarget)}
        title="吊销 API Key"
        description="吊销后该 API Key 将立即失效，使用该密钥的所有 CLI 与 MCP 客户端请求会立刻返回 401 unauthorized，且操作不可撤销。"
        confirmLabel="立即吊销"
        danger
        loading={revoking}
        onCancel={() => setRevokeTarget(null)}
        onConfirm={() => void handleConfirmRevoke()}
      >
        <p className="m-0 wrap-anywhere">确认立即吊销「<strong>{revokeTarget?.name}</strong>」？</p>
      </ConfirmDialog>

      {/* 永久删除记录确认弹窗 */}
      <ConfirmDialog
        open={Boolean(deleteTarget)}
        title="删除 API Key 记录"
        description="删除后该 API Key 记录将从数据库中永久移除（若尚未吊销也会同步立即失效），此操作不可恢复。"
        confirmLabel="删除记录"
        danger
        loading={deleting}
        onCancel={() => setDeleteTarget(null)}
        onConfirm={() => void handleConfirmDelete()}
      >
        <p className="m-0 wrap-anywhere">确认删除「<strong>{deleteTarget?.name}</strong>」的记录？</p>
      </ConfirmDialog>
    </section>
  );
}
