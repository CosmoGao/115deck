import { FormEvent, useCallback, useEffect, useState } from "react";
import {
  api,
  type AuthStatusResponse,
  type CapabilitiesResponse,
  type HealthResponse,
} from "./api";
import { BRAND } from "./brand";

type ThemeMode = "light" | "dark";

function readInitialTheme(): ThemeMode {
  const attr = document.documentElement.getAttribute("data-theme");
  return attr === "dark" ? "dark" : "light";
}

function ThemeIcon({ theme }: { theme: ThemeMode }) {
  if (theme === "dark") {
    return (
      <svg
        width="16"
        height="16"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.75"
        strokeLinecap="round"
        strokeLinejoin="round"
        aria-hidden="true"
      >
        <circle cx="12" cy="12" r="4" />
        <path d="M12 2v2" />
        <path d="M12 20v2" />
        <path d="m4.93 4.93 1.41 1.41" />
        <path d="m17.66 17.66 1.41 1.41" />
        <path d="M2 12h2" />
        <path d="M20 12h2" />
        <path d="m6.34 17.66-1.41 1.41" />
        <path d="m19.07 4.93-1.41 1.41" />
      </svg>
    );
  }
  return (
    <svg
      width="16"
      height="16"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.75"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M12 3a6 6 0 0 0 9 9 9 9 0 1 1-9-9Z" />
    </svg>
  );
}

export function App() {
  const [theme, setTheme] = useState<ThemeMode>(readInitialTheme);
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [authStatus, setAuthStatus] = useState<AuthStatusResponse | null>(null);
  const [capabilities, setCapabilities] = useState<CapabilitiesResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<string | null>(null);

  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  const applyTheme = useCallback((next: ThemeMode) => {
    setTheme(next);
    document.documentElement.setAttribute("data-theme", next);
    try {
      localStorage.setItem("115deck.theme", next);
    } catch {
      // 忽略受限存储环境错误
    }
  }, []);

  const refreshState = useCallback(async () => {
    setLoading(true);
    setLoadError(null);
    try {
      const [h, a] = await Promise.all([api.getHealth(), api.getAuthStatus()]);
      setHealth(h);
      setAuthStatus(a);
      if (a.authenticated) {
        const c = await api.getCapabilities();
        setCapabilities(c);
      } else {
        setCapabilities(null);
      }
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : "无法连接到 115Deck 服务端");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void refreshState();
  }, [refreshState]);

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!authStatus) return;

    setFormError(null);
    const trimmedUser = username.trim();
    if (trimmedUser.length < 3) {
      setFormError("用户名至少需要 3 个字符。");
      return;
    }
    if (password.length < 8) {
      setFormError("密码至少需要 8 个字符。");
      return;
    }
    if (!authStatus.initialized && password !== confirmPassword) {
      setFormError("两次输入的密码不一致，请核对后重试。");
      return;
    }

    setSubmitting(true);
    try {
      if (authStatus.initialized) {
        await api.login(trimmedUser, password);
      } else {
        await api.setupAdmin(trimmedUser, password);
      }
      setPassword("");
      setConfirmPassword("");
      await refreshState();
    } catch (err) {
      setFormError(err instanceof Error ? err.message : "提交失败，请检查凭据或 HTTPS 设置");
    } finally {
      setSubmitting(false);
    }
  };

  const handleLogout = async () => {
    setSubmitting(true);
    try {
      await api.logout();
      await refreshState();
    } finally {
      setSubmitting(false);
    }
  };

  const logoSrc = theme === "dark" ? BRAND.logoDark : BRAND.logoLight;
  const toggleLabel = theme === "dark" ? "切换浅色主题" : "切换深色主题";

  if (loading && !authStatus) {
    return (
      <div className="deck-shell">
        <div className="deck-main-column">
          <main className="deck-main-scroll deck-main-scroll-centered">
            <div className="deck-card w-full max-w-md m-auto" role="status" aria-live="polite">
              <p className="m-0 font-medium">正在检查 115Deck 服务状态…</p>
              <p className="mt-2 mb-0 deck-text-muted">正在读取健康检查与认证初始化状态。</p>
            </div>
          </main>
        </div>
      </div>
    );
  }

  if (loadError && !authStatus) {
    return (
      <div className="deck-shell">
        <div className="deck-main-column">
          <main className="deck-main-scroll deck-main-scroll-centered">
            <div className="deck-card w-full max-w-md m-auto" role="alert">
              <h1 className="m-0 text-xl font-semibold">无法连接服务</h1>
              <p className="mt-2 mb-4 deck-text-danger">{loadError}</p>
              <button type="button" className="deck-btn deck-btn-primary" onClick={() => void refreshState()}>
                重新检查
              </button>
            </div>
          </main>
        </div>
      </div>
    );
  }

  // 未登录状态：展示首次管理员初始化或常规登录引导壳
  if (!authStatus?.authenticated) {
    const isSetup = !authStatus?.initialized;
    return (
      <div className="deck-shell">
        <div className="deck-main-column">
          <header className="deck-header">
            <div className="deck-header-brand">
              <img src={logoSrc} alt="" width={28} height={28} />
              <span className="text-base font-semibold whitespace-nowrap">{BRAND.nameEn}</span>
            </div>
            <div className="deck-header-actions">
              {health ? (
                <span className="deck-badge deck-badge-success deck-header-health-badge whitespace-nowrap">
                  服务正常 · {health.version}
                </span>
              ) : null}
              <button
                type="button"
                className="deck-btn deck-btn-secondary"
                onClick={() => applyTheme(theme === "dark" ? "light" : "dark")}
                aria-label={toggleLabel}
              >
                <ThemeIcon theme={theme} />
                <span>{theme === "dark" ? "浅色" : "深色"}</span>
              </button>
            </div>
          </header>

          <main className="deck-main-scroll deck-main-scroll-centered">
            <section className="deck-card w-full max-w-md m-auto" aria-labelledby="auth-heading">
              <h1 id="auth-heading" className="mt-0 mb-2 text-2xl font-semibold">
                {isSetup ? "初始化管理员账号" : "登录工作台"}
              </h1>
              <p className="mt-0 mb-5 deck-text-muted">
                {isSetup
                  ? "首次启动 115Deck，请设置本地管理账号以保护内网控制面板。"
                  : "请输入管理员凭据以访问 115Deck 控制面板。"}
              </p>

              {authStatus && !authStatus.allow_insecure_http && window.location.protocol === "http:" ? (
                <div className="mb-4 rounded-lg p-3 deck-badge-warning block" role="status">
                  当前通过明文 HTTP 访问且未开启 <span className="font-mono-code">DECK_ALLOW_INSECURE_HTTP=true</span>，
                  浏览器可能拒收安全会话 Cookie。建议使用 HTTPS 反向代理，或在纯内网显式启用该开关。
                </div>
              ) : null}

              <form onSubmit={(e) => void handleSubmit(e)} noValidate className="flex flex-col gap-4">
                <div>
                  <label htmlFor="deck-username" className="mb-1 block font-medium">
                    管理员用户名
                  </label>
                  <input
                    id="deck-username"
                    name="username"
                    type="text"
                    autoComplete="username"
                    className="deck-input"
                    placeholder="至少 3 个字符（不含空格）"
                    value={username}
                    onChange={(e) => setUsername(e.target.value)}
                    aria-invalid={formError ? "true" : "false"}
                    aria-describedby={formError ? "auth-form-error" : undefined}
                    disabled={submitting}
                    required
                  />
                </div>

                <div>
                  <label htmlFor="deck-password" className="mb-1 block font-medium">
                    密码
                  </label>
                  <input
                    id="deck-password"
                    name="password"
                    type="password"
                    autoComplete={isSetup ? "new-password" : "current-password"}
                    className="deck-input"
                    placeholder="至少 8 个字符"
                    value={password}
                    onChange={(e) => setPassword(e.target.value)}
                    aria-invalid={formError ? "true" : "false"}
                    aria-describedby={formError ? "auth-form-error" : undefined}
                    disabled={submitting}
                    required
                  />
                </div>

                {isSetup ? (
                  <div>
                    <label htmlFor="deck-confirm-password" className="mb-1 block font-medium">
                      确认密码
                    </label>
                    <input
                      id="deck-confirm-password"
                      name="confirmPassword"
                      type="password"
                      autoComplete="new-password"
                      className="deck-input"
                      placeholder="再次输入管理员密码"
                      value={confirmPassword}
                      onChange={(e) => setConfirmPassword(e.target.value)}
                      aria-invalid={formError ? "true" : "false"}
                      aria-describedby={formError ? "auth-form-error" : undefined}
                      disabled={submitting}
                      required
                    />
                  </div>
                ) : null}

                {formError ? (
                  <p id="auth-form-error" className="m-0 deck-text-danger" role="alert">
                    {formError}
                  </p>
                ) : null}

                <button type="submit" className="deck-btn deck-btn-primary w-full" disabled={submitting}>
                  {submitting ? "正在提交…" : isSetup ? "创建管理员并登录" : "登录"}
                </button>
              </form>
            </section>
          </main>
        </div>
      </div>
    );
  }

  // 已登录状态：固定侧栏 + 独立主内容滚动引导壳
  return (
    <div className="deck-shell">
      <aside className="deck-sidebar" aria-label="主导航">
        <div className="flex items-center gap-3 px-4 py-4 border-b border-[var(--color-border)]">
          <img src={logoSrc} alt="" width={28} height={28} />
          <span className="text-base font-semibold">{BRAND.nameEn}</span>
        </div>
        <nav className="flex flex-col gap-1 p-3">
          <button type="button" className="deck-nav-item" aria-current="page">
            <span>系统健康与基线</span>
          </button>
        </nav>
      </aside>

      <div className="deck-main-column">
        <header className="deck-header">
          <div className="deck-header-user">
            <span className="deck-text-muted deck-header-user-label">当前管理员：</span>
            <span className="font-medium deck-header-user-name">{authStatus.user?.username ?? "—"}</span>
          </div>
          <div className="deck-header-actions">
            <button
              type="button"
              className="deck-btn deck-btn-secondary"
              onClick={() => applyTheme(theme === "dark" ? "light" : "dark")}
              aria-label={toggleLabel}
            >
              <ThemeIcon theme={theme} />
              <span>{theme === "dark" ? "浅色" : "深色"}</span>
            </button>
            <button
              type="button"
              className="deck-btn deck-btn-secondary"
              onClick={() => void handleLogout()}
              disabled={submitting}
            >
              退出登录
            </button>
          </div>
        </header>

        <main className="deck-main-scroll">
          <div className="deck-main-inner">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div>
                <h1 className="m-0 text-2xl font-semibold">系统健康与基线状态</h1>
                <p className="mt-1 mb-0 deck-text-muted">
                  核心运行底座已就绪，完整业务工作台将在后续阶段按模块能力动态接入。
                </p>
              </div>
              <button
                type="button"
                className="deck-btn deck-btn-secondary"
                onClick={() => void refreshState()}
                disabled={loading}
              >
                {loading ? "正在刷新…" : "刷新状态"}
              </button>
            </div>

            <div className="grid grid-cols-1 gap-4 md:grid-cols-3">
              <section className="deck-card">
                <h2 className="mt-0 mb-2 text-base font-semibold">服务与版本</h2>
                <div className="mb-2">
                  <span className="deck-badge deck-badge-success">
                    {health?.status === "ok" ? "运行正常" : health?.status ?? "未知"}
                  </span>
                </div>
                <p className="m-0 deck-text-muted">
                  版本：<span className="font-mono-code">{health?.version ?? "—"}</span>
                </p>
                <p className="mt-1 mb-0 deck-text-muted">
                  Go 运行时：<span className="font-mono-code">{health?.go_version ?? "—"}</span>
                </p>
              </section>

              <section className="deck-card">
                <h2 className="mt-0 mb-2 text-base font-semibold">SQLite 存储基线</h2>
                <div className="mb-2">
                  <span className="deck-badge deck-badge-info">
                    模式：{health?.db.journal_mode?.toUpperCase() ?? "—"}
                  </span>
                </div>
                <p className="m-0 deck-text-muted">
                  迁移版本：<span className="font-mono-code">v{health?.db.schema_version ?? 0}</span>
                </p>
                <p className="mt-1 mb-0 deck-text-muted">
                  外键约束：{health?.db.foreign_keys ? "已开启" : "未开启"} · 同步级别：
                  <span className="font-mono-code">{health?.db.synchronous ?? "—"}</span>
                </p>
              </section>

              <section className="deck-card">
                <h2 className="mt-0 mb-2 text-base font-semibold">单实例锁与会话</h2>
                <div className="mb-2">
                  <span className={health?.lock.held ? "deck-badge deck-badge-success" : "deck-badge deck-badge-danger"}>
                    {health?.lock.held ? "独占锁有效 (flock)" : "未持有锁"}
                  </span>
                </div>
                <p className="m-0 deck-text-muted">
                  非 HTTPS Cookie：{authStatus.allow_insecure_http ? "已允许（内网模式）" : "已禁止（仅 HTTPS）"}
                </p>
              </section>
            </div>

            <section className="deck-card">
              <h2 className="mt-0 mb-2 text-base font-semibold">已注册 DeckModule 与能力清单</h2>
              {capabilities && capabilities.modules.length > 0 ? (
                <ul className="m-0 list-none p-0 flex flex-col gap-2">
                  {capabilities.modules.map((mod) => (
                    <li
                      key={mod.id}
                      className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-[var(--color-border)] px-3 py-2"
                    >
                      <div>
                        <span className="font-medium">{mod.name}</span>
                        <span className="ml-2 font-mono-code deck-text-muted">{mod.id}</span>
                      </div>
                      <span className={mod.enabled ? "deck-badge deck-badge-success" : "deck-badge deck-badge-warning"}>
                        {mod.enabled ? "已启用" : "已停用"}
                      </span>
                    </li>
                  ))}
                </ul>
              ) : (
                <p className="m-0 deck-text-muted">
                  当前为 Stage 1 底座基线，尚未挂载业务模块；随着同步与通知模块注册，此处将自动展示真实可用能力。
                </p>
              )}
            </section>
          </div>
        </main>
      </div>
    </div>
  );
}
