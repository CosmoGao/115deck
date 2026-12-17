import { useRef, useState, type FormEvent } from "react";
import { api, type AuthStatusResponse, type HealthResponse } from "../api";
import { BRAND } from "../brand";
import { IconMoon, IconSun } from "../components/Icons";
import { AlertBanner, Badge, Button, Field, fieldDescribedBy } from "../components/ui";

export function AuthPage({
  authStatus,
  health,
  effectiveTheme,
  onToggleTheme,
  onSuccess,
}: {
  authStatus: AuthStatusResponse;
  health: HealthResponse | null;
  effectiveTheme: "light" | "dark";
  onToggleTheme: () => void;
  onSuccess: () => Promise<void>;
}) {
  const isSetup = !authStatus.initialized;
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [userError, setUserError] = useState<string | null>(null);
  const [passwordError, setPasswordError] = useState<string | null>(null);
  const [confirmError, setConfirmError] = useState<string | null>(null);
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);

  const userInputRef = useRef<HTMLInputElement | null>(null);
  const passwordInputRef = useRef<HTMLInputElement | null>(null);
  const confirmInputRef = useRef<HTMLInputElement | null>(null);

  const validateUsername = (val: string): string | null => {
    const trimmed = val.trim();
    if (trimmed.length < 3 || trimmed.length > 64) {
      return "用户名长度须为 3–64 个字符。";
    }
    if (/\s/.test(trimmed)) {
      return "用户名不能包含空白字符。";
    }
    return null;
  };

  const validatePassword = (val: string): string | null => {
    if (val.length < 8) {
      return "密码长度至少需要 8 个字符。";
    }
    return null;
  };

  const validateConfirm = (val: string, pwd: string): string | null => {
    if (!isSetup) return null;
    if (val !== pwd) {
      return "两次输入的密码不一致，请重新核对。";
    }
    return null;
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setSubmitError(null);

    const uErr = validateUsername(username);
    const pErr = validatePassword(password);
    const cErr = validateConfirm(confirmPassword, password);
    setUserError(uErr);
    setPasswordError(pErr);
    setConfirmError(cErr);

    if (uErr) {
      userInputRef.current?.focus();
      return;
    }
    if (pErr) {
      passwordInputRef.current?.focus();
      return;
    }
    if (cErr) {
      confirmInputRef.current?.focus();
      return;
    }

    setSubmitting(true);
    try {
      const trimmedUser = username.trim();
      if (isSetup) {
        await api.setupAdmin(trimmedUser, password);
      } else {
        await api.login(trimmedUser, password);
      }
      setPassword("");
      setConfirmPassword("");
      await onSuccess();
    } catch (err) {
      setSubmitError(err instanceof Error ? err.message : "提交失败，请核对凭据或 Cookie 安全策略。");
    } finally {
      setSubmitting(false);
    }
  };

  const logoSrc = effectiveTheme === "dark" ? BRAND.logoDark : BRAND.logoLight;
  const toggleLabel = effectiveTheme === "dark" ? "切换浅色主题" : "切换深色主题";

  return (
    <div id="deck-app-shell" className="deck-shell deck-shell-auth">
      <a href="#main-content" className="deck-skip-link">
        跳到主内容
      </a>
      <div className="deck-main-column">
        <header className="deck-header">
          <div className="deck-header-brand">
            <img src={logoSrc} alt="" width={28} height={28} />
            <span className="text-base font-semibold whitespace-nowrap">{BRAND.nameEn}</span>
          </div>
          <div className="deck-header-actions">
            {health ? (
              <Badge tone="success" className="deck-header-health-badge">
                服务正常 · v{health.version}
              </Badge>
            ) : null}
            <Button variant="secondary" onClick={onToggleTheme} aria-label={toggleLabel}>
              {effectiveTheme === "dark" ? <IconSun size={16} /> : <IconMoon size={16} />}
              <span className="deck-header-btn-text">{effectiveTheme === "dark" ? "浅色" : "深色"}</span>
            </Button>
          </div>
        </header>

        <main id="main-content" tabIndex={-1} className="deck-main-scroll deck-main-scroll-centered">
          <section className="deck-card w-full max-w-md m-auto" aria-labelledby="auth-page-heading">
            <h1 id="auth-page-heading" className="deck-page-title">
              {isSetup ? "初始化管理员账号" : "登录工作台"}
            </h1>
            <p className="deck-page-desc mb-5">
              {isSetup
                ? "首次启动 115Deck，请创建本地管理员账号以保护内网控制面板与 115 凭据库。"
                : "请输入管理员账号与密码以进入 115Deck 控制台。"}
            </p>

            {!authStatus.allow_insecure_http && window.location.protocol === "http:" ? (
              <div className="mb-4">
                <AlertBanner tone="warning" title="HTTP 安全会话提醒">
                  当前通过明文 HTTP 访问且未开启 <span className="font-mono-code">DECK_ALLOW_INSECURE_HTTP=true</span>
                  ，浏览器可能拒收 Secure Session Cookie。请通过 HTTPS 反向代理访问，或在纯内网显式启用该环境变量。
                </AlertBanner>
              </div>
            ) : null}

            {submitError ? (
              <div className="mb-4">
                <AlertBanner tone="danger" title={isSetup ? "初始化失败" : "登录失败"}>
                  {submitError}
                </AlertBanner>
              </div>
            ) : null}

            <form onSubmit={(e) => void handleSubmit(e)} noValidate className="flex flex-col gap-4">
              <Field
                id="deck-auth-username"
                label="管理员用户名"
                required
                help="3–64 个字符，不可包含空格。"
                error={userError}
              >
                <input
                  ref={userInputRef}
                  id="deck-auth-username"
                  name="username"
                  type="text"
                  autoComplete="username"
                  className="deck-input"
                  placeholder="例如：admin"
                  value={username}
                  onChange={(e) => {
                    setUsername(e.target.value);
                    if (userError) setUserError(validateUsername(e.target.value));
                  }}
                  onBlur={() => setUserError(validateUsername(username))}
                  aria-invalid={userError ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("deck-auth-username", true, Boolean(userError))}
                  disabled={submitting}
                  required
                />
              </Field>

              <Field
                id="deck-auth-password"
                label="密码"
                required
                help="至少 8 个字符；服务端使用 Argon2id 哈希存储。"
                error={passwordError}
              >
                <input
                  ref={passwordInputRef}
                  id="deck-auth-password"
                  name="password"
                  type="password"
                  autoComplete={isSetup ? "new-password" : "current-password"}
                  className="deck-input"
                  placeholder="请输入至少 8 位密码"
                  value={password}
                  onChange={(e) => {
                    setPassword(e.target.value);
                    if (passwordError) setPasswordError(validatePassword(e.target.value));
                    if (isSetup && confirmError) setConfirmError(validateConfirm(confirmPassword, e.target.value));
                  }}
                  onBlur={() => setPasswordError(validatePassword(password))}
                  aria-invalid={passwordError ? "true" : "false"}
                  aria-describedby={fieldDescribedBy("deck-auth-password", true, Boolean(passwordError))}
                  disabled={submitting}
                  required
                />
              </Field>

              {isSetup ? (
                <Field id="deck-auth-confirm" label="确认密码" required error={confirmError}>
                  <input
                    ref={confirmInputRef}
                    id="deck-auth-confirm"
                    name="confirmPassword"
                    type="password"
                    autoComplete="new-password"
                    className="deck-input"
                    placeholder="再次输入管理员密码"
                    value={confirmPassword}
                    onChange={(e) => {
                      setConfirmPassword(e.target.value);
                      if (confirmError) setConfirmError(validateConfirm(e.target.value, password));
                    }}
                    onBlur={() => setConfirmError(validateConfirm(confirmPassword, password))}
                    aria-invalid={confirmError ? "true" : "false"}
                    aria-describedby={fieldDescribedBy("deck-auth-confirm", false, Boolean(confirmError))}
                    disabled={submitting}
                    required
                  />
                </Field>
              ) : null}

              <Button
                type="submit"
                variant="primary"
                className="w-full mt-1"
                loading={submitting}
                loadingText={isSetup ? "正在创建管理员…" : "正在登录…"}
              >
                {isSetup ? "创建管理员并登录" : "登录控制台"}
              </Button>
            </form>
          </section>
        </main>
      </div>
    </div>
  );
}
