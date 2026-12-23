import { useCallback, useEffect, useMemo, useState } from "react";
import { AccountSelect, RootSelection } from "./CloudGrant";
import { api, ApiError, type ApiKeyScope, type FileOpsGrant, type ApiKeyView, type CreateApiKeyResponse } from "../../api";
import { apiKeyStatusBadge, formatDateTime } from "../../utils/format";
import { IconBan, IconEdit, IconKey, IconPlus, IconShield, IconTerminal, IconTrash } from "../Icons";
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
type ExampleTier = "read" | "operate" | "fileops";

const permissions = [
  ["read", "只读（默认）", "包含文件核对、计划历史与盘库报告。所有密钥均含只读权限。"],
  ["operate", "受控触发", "允许触发同步、巡检、补全下载与离线任务。"],
  ["cloud_organize", "云端整理", "允许预览并确认建目录、改名和移动。"],
  ["cloud_recycle", "云端回收", "允许单独确认移入回收站，并按记录还原。"],
] as const;

function GrantSummary({ item }: { item: ApiKeyView }) {
  return <>
    {permissions.map(([scope, label]) => item.scopes.includes(scope) && (
      <Badge key={scope} tone={scope === "read" ? "info" : "warning"}>{label} {scope}</Badge>
    ))}
    {item.fileops_grant && <span className="w-full wrap-anywhere">
      账号 {item.fileops_grant.account_id} · CID {item.fileops_grant.allowed_root_cids.join("、")}
    </span>}
  </>;
}

const EXPIRY_OPTIONS: ReadonlyArray<{ value: ExpiryOption; label: string }> = [
  { value: "never", label: "永不过期" },
  { value: "7", label: "7 天" },
  { value: "30", label: "30 天" },
  { value: "90", label: "90 天（推荐）" },
  { value: "365", label: "365 天" },
];

// 浏览器可能只露出按钮的一部分，连同焦点环一起滚入可视区域。
function revealFocusedAction(table: HTMLTableElement) {
  table.querySelector("button:focus-visible")?.scrollIntoView({ block: "nearest", inline: "nearest" });
}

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
  const [tableOverflows, setTableOverflows] = useState(false);

  // 可用宽度和密钥内容都可能改变表格是否需要横滚。
  const observeTable = useCallback((table: HTMLTableElement | null) => {
    const wrap = table?.parentElement;
    if (!table || !wrap) return;
    const observer = new ResizeObserver(() => {
      setTableOverflows(wrap.scrollWidth > wrap.clientWidth);
      revealFocusedAction(table);
    });
    observer.observe(wrap);
    observer.observe(table);
    return () => observer.disconnect();
  }, []);

  // 签发和修改权限共用同一套授权表单。
  const [editTarget, setEditTarget] = useState<ApiKeyView | null>(null);
  const [formName, setFormName] = useState("");
  const [scopes, setScopes] = useState<ApiKeyScope[]>(["read"]);
  const [grant, setGrant] = useState<FileOpsGrant>({ account_id: "", allowed_root_cids: [] });
  const [checkGrant, setCheckGrant] = useState(false);
  const [confirmRoot, setConfirmRoot] = useState(false);
  const cloud = scopes.includes("cloud_organize") || scopes.includes("cloud_recycle");
  const rootError = !grant.allowed_root_cids.length ? "请选择授权目录。" :
    grant.allowed_root_cids.length > 50 ? "每个密钥最多绑定 50 个目录。" : "";
  const [formExpiry, setFormExpiry] = useState<ExpiryOption>("90");
  const [formNameErr, setFormNameErr] = useState<string | null>(null);
  const [formSubmitErr, setFormSubmitErr] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  // 一次性明文展示弹窗（关闭后立即清空内存状态）
  const [createdSecret, setCreatedSecret] = useState<CreateApiKeyResponse | null>(null);

  // 吊销 / 删除确认弹窗
  const [revokeTarget, setRevokeTarget] = useState<ApiKeyView | null>(null);
  const [revoking, setRevoking] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<ApiKeyView | null>(null);
  const [deleting, setDeleting] = useState(false);

  // CLI / MCP 示例权限等级切换（默认推荐只读 read）
  const [exampleTier, setExampleTier] = useState<ExampleTier>("read");

  const drawerOpen = createDrawerOpen || editTarget !== null;
  const openEdit = (item: ApiKeyView) => {
    setEditTarget(item);
    setScopes(item.scopes);
    setGrant(item.fileops_grant ?? { account_id: "", allowed_root_cids: [] });
  };
  const closeDrawer = () => {
    if (editTarget) setEditTarget(null);
    else onCloseCreateDrawer();
    setFormName("");
    setFormExpiry("90");
    setScopes(["read"]);
    setGrant({ account_id: "", allowed_root_cids: [] });
    setCheckGrant(false);
    setConfirmRoot(false);
    setFormNameErr(null);
    setFormSubmitErr(null);
  };
  const draft = useDraftGuard(drawerOpen, saving, closeDrawer);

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

  const handleSave = async () => {
    if (saving) return;
    setFormSubmitErr(null);

    const trimmed = formName.trim();
    if (!editTarget && !trimmed) {
      setFormNameErr("请输入 API Key 名称，便于识别用途（如「MCP 只读盘库助手」）。");
      focusInvalidField("apikey-name");
      return;
    }
    if (!editTarget && trimmed.length > 80) {
      setFormNameErr("API Key 名称长度不能超过 80 个字符。");
      focusInvalidField("apikey-name");
      return;
    }
    setFormNameErr(null);

    if (cloud) {
      setCheckGrant(true);
      if (!grant.account_id || rootError) {
        focusInvalidField(!grant.account_id ? "grant-account" : "cloud-roots");
        return;
      }
      if (grant.allowed_root_cids.includes("0") && !confirmRoot) {
        setConfirmRoot(true);
        return;
      }
    }
    setSaving(true);
    try {
      const permissionsInput = { scopes, fileops_grant: cloud ? grant : undefined };
      if (editTarget) {
        const { api_key } = await api.updateApiKeyPermissions(editTarget.id, permissionsInput);
        setKeys((prev) => prev.map((key) => key.id === api_key.id ? api_key : key));
        closeDrawer();
        pushToast(`已更新 API Key「${api_key.name}」的权限，下次请求生效。`, "success");
        return;
      }

      const expiresInDays = formExpiry === "never" ? undefined : Number(formExpiry);
      const res = await api.createApiKey({
        name: trimmed,
        ...permissionsInput,
        ...(expiresInDays !== undefined ? { expires_in_days: expiresInDays } : {}),
      });
      setKeys((prev) => [res.api_key, ...prev]);
      onCountChange?.(keys.length + 1);
      closeDrawer();
      setCreatedSecret(res);
      pushToast(`已签发 API Key「${res.api_key.name}」，请立即复制保存明文密钥。`, "success");
    } catch (err) {
      if (editTarget && err instanceof ApiError && (err.code === "api_key_inactive" || err.status === 404)) {
        setFormSubmitErr("该密钥已失效或已删除，无法修改权限。请关闭抽屉并刷新列表。");
      } else if (editTarget && err instanceof ApiError && err.code === "invalid_input") {
        setFormSubmitErr("授权信息无效，请检查所选权限、账号和目录后重试。");
      } else {
        setFormSubmitErr(err instanceof Error ? err.message : "保存失败，请重试。");
      }
      window.requestAnimationFrame(() => focusInvalidField("apikey-form-error"));
    } finally {
      setConfirmRoot(false);
      setSaving(false);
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
    if (exampleTier === "fileops") {
      return [
        "# 使用单账号、目录受限的 cloud_organize 密钥。以下仅核对和预览。",
        'export DECK_API_KEY="<YOUR_API_KEY>"',
        "115deck --server http://127.0.0.1:8115 fileops inspect --account-id demo --file-id 21",
        "115deck --server http://127.0.0.1:8115 fileops preview --account-id demo --compare-run run-demo --item-ids 7 --target-root-cid 10",
      ].join("\n");
    }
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
    const serverName = `115deck-${exampleTier}`;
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
    const serverName = `115deck-http-${exampleTier}`;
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
    return [
      `# 查询 ${exampleTier} 示例密钥的可见工具，实际权限以服务端为准`,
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
      <AlertBanner tone="info" title="按需授权，默认只读">
        所有密钥均含 read。operate 可触发同步、盘库、补全与离线任务。云端整理和回收需分别授权。仅管理员可管理凭据、账号策略和密钥。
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
              生效中的密钥可直接修改权限，无需重新配置客户端。修改权限和吊销都会写入安全审计日志。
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
          <>
          <p className="deck-text-muted" hidden={!tableOverflows}>可左右滑动表格查看全部权限与操作。</p>
          <div className="deck-table-wrap">
            <table ref={observeTable} className="deck-table" onFocus={(event) => revealFocusedAction(event.currentTarget)}>
              <caption className="deck-table-caption-sr">已签发的分级 API Key 元数据列表</caption>
              <thead>
                <tr>
                  <th scope="col">名称与前缀</th>
                  <th scope="col">权限等级</th>
                  <th scope="col">状态</th>
                  <th scope="col">最近使用</th>
                  <th scope="col">到期时间</th>
                  <th scope="col" className="num w-84">
                    操作
                  </th>
                </tr>
              </thead>
              <tbody>
                {keys.map((item) => {
                  const st = apiKeyStatusBadge(item);
                  return (
                    <tr key={item.id}>
                      <td>
                        <div className="flex flex-col gap-1 min-w-[180px]">
                          <span className="font-medium wrap-anywhere">{item.name}</span>
                          <span className="deck-small-text deck-text-muted font-mono-code">
                            {item.key_prefix}… · 创建于 {formatDateTime(item.created_at)}
                          </span>
                        </div>
                      </td>
                      <td>
                        <div className="flex flex-wrap items-center gap-1.5">
                          <GrantSummary item={item} />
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
                        <div className="flex flex-wrap items-center justify-end gap-2 [&>button]:min-w-max [&>button]:scroll-m-2">
                          {item.active && (
                            <Button variant="secondary" compact onClick={() => openEdit(item)}
                              aria-label={`修改权限（${item.name}）`}>
                              <IconEdit size={16} />
                              <span>修改权限</span>
                            </Button>
                          )}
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
          </>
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
            <Button compact aria-pressed={exampleTier === "fileops"} onClick={() => setExampleTier("fileops")}>
              云端整理配置
            </Button>
          </div>
        </div>

        {exampleTier === "read" ? (
          <AlertBanner tone="success" title="当前展示：只读推荐配置（read）">
            推荐日常排查与 AI 盘库问答使用只读 Key。服务端在 <span className="font-mono-code">tools/list</span>{" "}
            中仅展示只读工具，任何越权写调用均会被服务端二次强检拒绝。
          </AlertBanner>
        ) : exampleTier === "fileops" ? (
          <AlertBanner tone="warning" title="云端整理 · 单账号与目录绑定">
            启用管理开关后，使用 cloud_organize 密钥连接下方任一 MCP 配置。先用 deck_preview_cloud_fileops
            预览，再核对全部明细，确认后才调用 deck_execute_cloud_fileops。回收另需 cloud_recycle 和明确的回收数量确认。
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

      <Drawer
        open={drawerOpen}
        title={editTarget ? "修改 API Key 权限" : "创建分级 API Key"}
        description={editTarget
          ? "新权限从下次请求起生效。密钥和有效期不变。"
          : "签发仅限单次展示明文的 Bearer API Key，用于 115deck CLI 与 MCP Server 最小权限接入。"}
        onClose={draft.requestClose}
        footer={
          <>
            <Button variant="secondary" disabled={saving} onClick={draft.requestClose}>
              取消
            </Button>
            <Button
              type="submit"
              form="deck-apikey-form"
              variant="primary"
              loading={saving}
              loadingText={editTarget ? "保存中…" : "签发中…"}
              reserveLoadingWidth
            >
              {editTarget ? "保存权限" : "确认签发 API Key"}
            </Button>
          </>
        }
      >
        <form
          id="deck-apikey-form"
          onChangeCapture={draft.markDirty}
          onSubmit={(e) => {
            e.preventDefault();
            void handleSave();
          }}
          noValidate
          className="flex flex-col gap-4"
        >
          {formSubmitErr ? (
            <div id="apikey-form-error" tabIndex={-1}>
              <AlertBanner tone="danger" title={editTarget ? "修改权限失败" : "创建 API Key 失败"}>
                {formSubmitErr}
              </AlertBanner>
            </div>
          ) : null}

          {editTarget ? (
            <div className="flex flex-col gap-1 wrap-anywhere">
              <strong>{editTarget.name}</strong>
              <span className="deck-text-muted">
                {editTarget.key_prefix}… · {editTarget.expires_at ? `到期 ${formatDateTime(editTarget.expires_at)}` : "永不过期"}
              </span>
            </div>
          ) : (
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
                disabled={saving}
                required
              />
            </Field>
          )}

          <fieldset className="min-w-0 flex flex-col gap-2" disabled={saving}>
            <legend className="deck-label mb-1">权限范围（必填）</legend>
            {permissions.map(([scope, label, help]) => (
              <label key={scope} className="deck-radio-card" data-selected={scopes.includes(scope)}>
                <input type="checkbox" className="deck-checkbox" checked={scopes.includes(scope)}
                  disabled={scope === "read"} onChange={(e) => {
                    const next = e.target.checked ? [...scopes, scope] : scopes.filter((s) => s !== scope);
                    setScopes(next);
                    if (!next.some((s) => s.startsWith("cloud_"))) {
                      setGrant({ account_id: "", allowed_root_cids: [] });
                      setCheckGrant(false);
                    }
                  }} />
                <span className="flex flex-col gap-1 min-w-0 wrap-anywhere">
                  <strong>{label} · {scope}</strong>
                  <span>{help}</span>
                </span>
              </label>
            ))}
          </fieldset>
          {scopes.includes("operate") && <AlertBanner tone="warning">
            受控触发允许脚本和 AI 客户端启动任务，请仅向可信客户端授权。
          </AlertBanner>}
          {cloud && <>
            <AlertBanner tone="warning" title="绑定单个账号及 1 至 50 个目录">
              需开启云端文件管理。账号策略和密钥都必须允许操作源目录和目标目录。
            </AlertBanner>
            <AccountSelect id="grant-account" value={grant.account_id} disabled={saving}
              error={checkGrant && !grant.account_id ? "请选择绑定账号。" : ""}
              onChange={(account_id) => setGrant({ account_id, allowed_root_cids: [] })} />
            <RootSelection key={grant.account_id} grant={grant} disabled={saving} required
              error={checkGrant && grant.account_id ? rootError : ""} onChange={(allowed_root_cids) => {
                draft.markDirty();
                setGrant({ ...grant, allowed_root_cids });
              }} />
          </>}

          {!editTarget && (
            <Field
              id="apikey-expiry"
              label="过期策略"
              required
              help="到期后 Key 将自动失效；您随时可在列表中提前吊销任意 Key。"
            >
              <select
                id="apikey-expiry"
                className="deck-select"
                required
                aria-describedby="apikey-expiry-help"
                value={formExpiry}
                onChange={(e) => setFormExpiry(e.target.value as ExpiryOption)}
                disabled={saving}
              >
                {EXPIRY_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </Field>
          )}
        </form>
      </Drawer>
      {draft.confirmation}
      <ConfirmDialog open={confirmRoot} title="确认密钥绑定整个网盘？"
        description="CID 0 涵盖账号下所有现有及新增目录，写权限仍受账号策略限制。"
        confirmLabel={editTarget ? "确认整盘绑定并保存" : "确认整盘绑定并签发"}
        loading={saving} reserveLoadingWidth onCancel={() => setConfirmRoot(false)}
        onConfirm={() => void handleSave()}>
        <p className="wrap-anywhere">即将为「{editTarget?.name ?? formName}」绑定账号 {grant.account_id} 整盘范围，授予 {scopes.join("、")}。若无必要，请取消并选择子目录。</p>
      </ConfirmDialog>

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
                  <GrantSummary item={createdSecret.api_key} />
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
