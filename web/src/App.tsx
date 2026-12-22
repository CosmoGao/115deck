import { lazy, Suspense, useCallback, useEffect, useMemo, useState, type ReactNode } from "react";
import {
  api,
  onSessionUnauthorized,
  type AuthStatusResponse,
  type CapabilitiesResponse,
  type HealthResponse,
  type ThemePreference,
} from "./api";
import { BRAND } from "./brand";
import {
  IconCloudDownload,
  IconDashboard,
  IconInsights,
  IconLink,
  IconLogout,
  IconMenu,
  IconMoon,
  IconSettings,
  IconSun,
  IconSync,
} from "./components/Icons";
import { Drawer } from "./components/Overlay";
import { ToastProvider, useToast } from "./components/Toast";
import { Button } from "./components/ui";
import { AuthPage } from "./pages/AuthPage";
import { ConnectionsPage } from "./pages/ConnectionsPage";
import { DashboardPage } from "./pages/DashboardPage";
import { SettingsPage } from "./pages/SettingsPage";
import { SyncPage } from "./pages/SyncPage";

const InsightsPage = lazy(() =>
  import("./pages/InsightsPage").then((mod) => ({ default: mod.InsightsPage }))
);
const TasksPage = lazy(() =>
  import("./pages/TasksPage").then((mod) => ({ default: mod.TasksPage }))
);
import { routeToPath, useAppRouter, type AppRoute } from "./router";
import { LiveStreamProvider } from "./sse";

function resolveTheme(pref: ThemePreference): "light" | "dark" {
  if (pref === "dark" || pref === "light") return pref;
  if (typeof window !== "undefined" && window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches) {
    return "dark";
  }
  return "light";
}

function readStoredThemePreference(): ThemePreference {
  try {
    const saved = localStorage.getItem("115deck.theme");
    if (saved === "light" || saved === "dark" || saved === "system") {
      return saved;
    }
  } catch {
    // 忽略存储受限环境
  }
  const attr = document.documentElement.getAttribute("data-theme");
  return attr === "dark" ? "dark" : "light";
}

function applyThemeToDOM(pref: ThemePreference): "light" | "dark" {
  const effective = resolveTheme(pref);
  document.documentElement.setAttribute("data-theme", effective);
  try {
    localStorage.setItem("115deck.theme", pref);
  } catch {
    // 忽略受限存储环境错误
  }
  return effective;
}

interface NavItemDef {
  route: AppRoute;
  label: string;
  icon: ReactNode;
}

function AppInner() {
  const { pushToast } = useToast();
  const { location, navigate } = useAppRouter();

  const [themePref, setThemePref] = useState<ThemePreference>(readStoredThemePreference);
  const [effectiveTheme, setEffectiveTheme] = useState<"light" | "dark">(() =>
    resolveTheme(readStoredThemePreference())
  );

  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [authStatus, setAuthStatus] = useState<AuthStatusResponse | null>(null);
  const [capabilities, setCapabilities] = useState<CapabilitiesResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [loggingOut, setLoggingOut] = useState(false);
  const [mobileNavOpen, setMobileNavOpen] = useState(false);

  // 跟随系统主题变化
  useEffect(() => {
    setEffectiveTheme(applyThemeToDOM(themePref));
    if (themePref !== "system" || !window.matchMedia) return;
    const mq = window.matchMedia("(prefers-color-scheme: dark)");
    const listener = () => {
      setEffectiveTheme(applyThemeToDOM("system"));
    };
    mq.addEventListener("change", listener);
    return () => mq.removeEventListener("change", listener);
  }, [themePref]);

  const loadBootstrap = useCallback(async () => {
    setLoading(true);
    setLoadError(null);
    try {
      const [h, a] = await Promise.all([api.getHealth(), api.getAuthStatus()]);
      let nextCaps: CapabilitiesResponse | null = null;
      let nextTheme: ThemePreference | null = null;
      if (a.authenticated) {
        const [caps, settingsRes] = await Promise.all([
          api.getCapabilities(),
          api.getSettings().catch(() => null),
        ]);
        nextCaps = caps;
        const serverTheme = settingsRes?.settings?.theme;
        if (serverTheme === "light" || serverTheme === "dark" || serverTheme === "system") {
          nextTheme = serverTheme;
        }
      }
      setHealth(h);
      setCapabilities(nextCaps);
      if (nextTheme) {
        setThemePref(nextTheme);
      }
      setAuthStatus(a);
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : "无法连接到 115Deck 服务端");
    } finally {
      setLoading(false);
    }
  }, []);

  const refreshCapabilities = useCallback(async () => {
    try {
      const caps = await api.getCapabilities();
      setCapabilities(caps);
    } catch {
      // 忽略静默刷新异常
    }
  }, []);

  useEffect(() => {
    void loadBootstrap();
  }, [loadBootstrap]);

  // 仅当管理员会话 cookie 失效（HTTP 401）时返回登录页；115 上游凭据失效返回 409 不会触发此处
  useEffect(() => {
    return onSessionUnauthorized(() => {
      setAuthStatus((prev) => (prev ? { ...prev, authenticated: false, user: null } : prev));
      setCapabilities(null);
      pushToast("管理员会话已过期，请重新登录。", "warning");
    });
  }, [pushToast]);

  const handlePersistTheme = useCallback(
    async (next: ThemePreference) => {
      setThemePref(next);
      setEffectiveTheme(applyThemeToDOM(next));
      if (authStatus?.authenticated) {
        await api.updateSettings({ theme: next });
      }
    },
    [authStatus?.authenticated]
  );

  const handleQuickToggleTheme = useCallback(() => {
    const next: ThemePreference = effectiveTheme === "dark" ? "light" : "dark";
    setThemePref(next);
    setEffectiveTheme(applyThemeToDOM(next));
    if (authStatus?.authenticated) {
      void api.updateSettings({ theme: next }).catch(() => {});
    }
  }, [effectiveTheme, authStatus?.authenticated]);

  const handleLogout = async () => {
    setLoggingOut(true);
    try {
      await api.logout();
      setMobileNavOpen(false);
      await loadBootstrap();
    } finally {
      setLoggingOut(false);
    }
  };

  // 按 /api/v1/capabilities 动态判定启用模块，严禁空壳死菜单
  const syncEnabled = useMemo(() => {
    if (!capabilities) return false;
    return (
      capabilities.modules.some((m) => m.id === "sync" && m.enabled) ||
      capabilities.capabilities.includes("upload")
    );
  }, [capabilities]);

  const insightsEnabled = useMemo(() => {
    if (!capabilities) return false;
    return (
      capabilities.modules.some((m) => m.id === "insights" && m.enabled) ||
      capabilities.capabilities.includes("insights")
    );
  }, [capabilities]);

  const downloadEnabled = useMemo(() => {
    if (!capabilities) return false;
    return (
      capabilities.modules.some((m) => m.id === "download" && m.enabled) ||
      capabilities.capabilities.includes("download_url")
    );
  }, [capabilities]);

  const offlineEnabled = useMemo(() => {
    if (!capabilities) return false;
    return (
      capabilities.modules.some((m) => m.id === "offline" && m.enabled) ||
      capabilities.capabilities.includes("offline_task")
    );
  }, [capabilities]);

  const fileOpsEnabled = capabilities?.fileops_enabled === true;
  const tasksEnabled = downloadEnabled || offlineEnabled || capabilities?.fileops_enabled !== undefined;

  const notifyEnabled = useMemo(() => {
    if (!capabilities) return false;
    return (
      capabilities.modules.some((m) => m.id === "notify" && m.enabled) ||
      capabilities.capabilities.includes("notify")
    );
  }, [capabilities]);

  const navItems: NavItemDef[] = useMemo(() => {
    const list: NavItemDef[] = [
      { route: "dashboard", label: "总览", icon: <IconDashboard size={20} /> },
    ];
    if (syncEnabled) {
      list.push({ route: "sync", label: "同步备份", icon: <IconSync size={20} /> });
    }
    if (insightsEnabled) {
      list.push({ route: "insights", label: "盘库与治理", icon: <IconInsights size={20} /> });
    }
    if (tasksEnabled) {
      list.push({ route: "tasks", label: "下载与云端任务", icon: <IconCloudDownload size={20} /> });
    }
    list.push({ route: "connections", label: "连接与凭证", icon: <IconLink size={20} /> });
    list.push({ route: "settings", label: "通知与设置", icon: <IconSettings size={20} /> });
    return list;
  }, [syncEnabled, insightsEnabled, tasksEnabled]);

  const activeRoute: AppRoute =
    (location.route === "sync" && !syncEnabled) ||
    (location.route === "insights" && !insightsEnabled) ||
    (location.route === "tasks" && !tasksEnabled)
      ? "dashboard"
      : location.route;

  const logoSrc = effectiveTheme === "dark" ? BRAND.logoDark : BRAND.logoLight;
  const toggleLabel = effectiveTheme === "dark" ? "切换浅色主题" : "切换深色主题";

  if (loading && !authStatus) {
    return (
      <div id="deck-app-shell" className="deck-shell deck-shell-auth">
        <div className="deck-main-column">
          <main className="deck-main-scroll deck-main-scroll-centered">
            <div className="deck-card w-full max-w-md m-auto flex flex-col gap-2" role="status" aria-live="polite">
              <div className="flex items-center gap-2 font-medium">
                <span className="deck-spinner" aria-hidden="true" />
                <span>正在检查 115Deck 服务状态…</span>
              </div>
              <p className="m-0 deck-text-muted">正在读取运行底座健康检查与管理员认证初始化状态。</p>
            </div>
          </main>
        </div>
      </div>
    );
  }

  if (loadError && !authStatus) {
    return (
      <div id="deck-app-shell" className="deck-shell deck-shell-auth">
        <div className="deck-main-column">
          <main className="deck-main-scroll deck-main-scroll-centered">
            <div className="deck-card w-full max-w-md m-auto" role="alert">
              <h1 className="deck-page-title">无法连接服务</h1>
              <p className="mt-2 mb-4 deck-text-danger">{loadError}</p>
              <Button variant="primary" onClick={() => void loadBootstrap()}>
                重新检查
              </Button>
            </div>
          </main>
        </div>
      </div>
    );
  }

  if (!authStatus?.authenticated) {
    return (
      <AuthPage
        authStatus={authStatus!}
        health={health}
        effectiveTheme={effectiveTheme}
        onToggleTheme={handleQuickToggleTheme}
        onSuccess={loadBootstrap}
      />
    );
  }

  const renderNavLinks = (closeOnSelect: boolean) => (
    <nav className="deck-sidebar-nav" aria-label="主导航">
      {navItems.map((item) => {
        const isCurrent = activeRoute === item.route;
        return (
          <a
            key={item.route}
            href={routeToPath(item.route)}
            className="deck-nav-item"
            aria-current={isCurrent ? "page" : undefined}
            onClick={(e) => {
              e.preventDefault();
              navigate(item.route);
              if (closeOnSelect) setMobileNavOpen(false);
            }}
          >
            {item.icon}
            <span>{item.label}</span>
          </a>
        );
      })}
    </nav>
  );

  return (
    <LiveStreamProvider enabled={Boolean(authStatus.authenticated)}>
      <div id="deck-app-shell" className="deck-shell">
        <a href="#main-content" className="deck-skip-link">
          跳到主内容
        </a>

        {/* 固定左侧边栏（桌面 >= 1024px 常驻；导航区独立滚动，品牌与底部不动） */}
        <aside className="deck-sidebar deck-sidebar-desktop" aria-label="侧边导航栏">
          <div className="deck-sidebar-brand">
            <img src={logoSrc} alt="" width={32} height={32} />
            <span className="text-base font-semibold whitespace-nowrap">{BRAND.nameEn}</span>
          </div>
          {renderNavLinks(false)}
          <div className="deck-sidebar-footer">
            <div className="deck-small-text deck-text-muted font-mono-code">
              {BRAND.shortName} · v{health?.version ?? capabilities?.version ?? "0.1.0"}
            </div>
          </div>
        </aside>

        {/* 主列：固定 56px 顶栏 + 唯一主内容滚动容器 */}
        <div className="deck-main-column">
          <header className="deck-header">
            <div className="deck-header-left">
              <Button
                variant="ghost"
                iconOnly
                className="deck-menu-trigger"
                aria-label="打开导航菜单"
                aria-expanded={mobileNavOpen}
                onClick={() => setMobileNavOpen(true)}
              >
                <IconMenu size={20} />
              </Button>
              <div className="deck-header-brand-mobile">
                <img src={logoSrc} alt="" width={24} height={24} />
                <span className="text-base font-semibold whitespace-nowrap">{BRAND.nameEn}</span>
              </div>
              <div className="deck-header-user">
                <span className="deck-text-muted deck-header-user-label">管理员：</span>
                <span className="font-medium deck-header-user-name">{authStatus.user?.username ?? "—"}</span>
              </div>
            </div>

            <div className="deck-header-actions">
              <Button
                variant="secondary"
                onClick={handleQuickToggleTheme}
                aria-label={toggleLabel}
                title={toggleLabel}
              >
                {effectiveTheme === "dark" ? <IconSun size={16} /> : <IconMoon size={16} />}
                <span className="deck-header-btn-text">{effectiveTheme === "dark" ? "浅色" : "深色"}</span>
              </Button>
              <Button
                variant="secondary"
                loading={loggingOut}
                loadingText="退出中…"
                onClick={() => void handleLogout()}
                aria-label="退出登录"
                title="退出登录"
              >
                <IconLogout size={16} />
                <span className="deck-header-btn-text">退出登录</span>
              </Button>
            </div>
          </header>

          <main id="main-content" tabIndex={-1} className="deck-main-scroll">
            {activeRoute === "dashboard" ? (
              <DashboardPage
                health={health}
                syncEnabled={syncEnabled}
                insightsEnabled={insightsEnabled}
                downloadEnabled={downloadEnabled}
                offlineEnabled={offlineEnabled}
                onNavigate={navigate}
              />
            ) : activeRoute === "sync" && syncEnabled ? (
              <SyncPage
                initialParams={location.params}
                onNavigateTab={(query) => navigate("sync", query)}
              />
            ) : activeRoute === "insights" && insightsEnabled ? (
              <Suspense
                fallback={
                  <div className="deck-main-inner">
                    <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
                      <span className="deck-spinner" aria-hidden="true" />
                      <span className="deck-text-muted">正在加载盘库与治理模块…</span>
                    </div>
                  </div>
                }
              >
                <InsightsPage
                  fileOpsEnabled={fileOpsEnabled}
                  initialParams={location.params}
                  syncEnabled={syncEnabled}
                  downloadEnabled={downloadEnabled}
                  onNavigateTab={(query) => navigate("insights", query)}
                  onNavigate={navigate}
                />
              </Suspense>
            ) : activeRoute === "tasks" && tasksEnabled ? (
              <Suspense
                fallback={
                  <div className="deck-main-inner">
                    <div className="deck-card flex items-center gap-2" role="status" aria-live="polite">
                      <span className="deck-spinner" aria-hidden="true" />
                      <span className="deck-text-muted">正在加载任务模块…</span>
                    </div>
                  </div>
                }
              >
                <TasksPage
                  fileOpsEnabled={fileOpsEnabled}
                  initialParams={location.params}
                  downloadEnabled={downloadEnabled}
                  offlineEnabled={offlineEnabled}
                  onNavigateTab={(query) => navigate("tasks", query)}
                  onNavigate={navigate}
                />
              </Suspense>
            ) : activeRoute === "connections" ? (
              <ConnectionsPage onAccountsChanged={() => void refreshCapabilities()} />
            ) : (
              <SettingsPage
                isAdmin={capabilities?.auth?.is_admin === true}
                fileOpsEnabled={fileOpsEnabled}
                notifyEnabled={notifyEnabled}
                initialParams={location.params}
                onNavigateTab={(query) => navigate("settings", query)}
                themePreference={themePref}
                onChangeThemePreference={handlePersistTheme}
              />
            )}
          </main>
        </div>
      </div>

      {/* 窄屏 / 折叠断点抽屉导航（<= 1023px） */}
      <Drawer
        open={mobileNavOpen}
        side="left"
        title={BRAND.nameEn}
        description={`管理员：${authStatus.user?.username ?? "—"} · v${health?.version ?? "0.1.0"}`}
        onClose={() => setMobileNavOpen(false)}
      >
        <div className="-mx-4 -my-3">{renderNavLinks(true)}</div>
      </Drawer>
    </LiveStreamProvider>
  );
}

export function App() {
  return (
    <ToastProvider>
      <AppInner />
    </ToastProvider>
  );
}
