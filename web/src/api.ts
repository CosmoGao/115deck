export interface HealthResponse {
  status: string;
  version: string;
  commit: string;
  build_date: string;
  go_version: string;
  db: {
    status: string;
    journal_mode?: string;
    foreign_keys?: boolean;
    synchronous?: number;
    schema_version?: number;
  };
  lock: {
    held: boolean;
    status: string;
  };
}

export interface AuthUser {
  id: string;
  username: string;
}

export interface AuthStatusResponse {
  initialized: boolean;
  authenticated: boolean;
  user: AuthUser | null;
  allow_insecure_http: boolean;
}

export interface ModuleMeta {
  id: string;
  name: string;
  version: string;
  enabled: boolean;
  description: string;
  required_capabilities: string[];
  provided_capabilities: string[];
}

export interface CapabilitiesResponse {
  version: string;
  modules: ModuleMeta[];
  capabilities: string[];
}

interface ApiErrorPayload {
  error?: {
    code?: string;
    message?: string;
  };
}

async function requestJSON<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, {
    credentials: "same-origin",
    headers: {
      "Content-Type": "application/json",
      ...(init?.headers ?? {}),
    },
    ...init,
  });

  const text = await res.text();
  let parsed: unknown = null;
  if (text) {
    try {
      parsed = JSON.parse(text);
    } catch {
      parsed = null;
    }
  }

  if (!res.ok) {
    const errBody = parsed as ApiErrorPayload | null;
    const msg = errBody?.error?.message ?? `请求失败（HTTP ${res.status}）`;
    throw new Error(msg);
  }

  return parsed as T;
}

export const api = {
  getHealth: () => requestJSON<HealthResponse>("/api/v1/health"),
  getAuthStatus: () => requestJSON<AuthStatusResponse>("/api/v1/auth/status"),
  setupAdmin: (username: string, password: string) =>
    requestJSON<{ user: AuthUser }>("/api/v1/auth/setup", {
      method: "POST",
      body: JSON.stringify({ username, password }),
    }),
  login: (username: string, password: string) =>
    requestJSON<{ user: AuthUser }>("/api/v1/auth/login", {
      method: "POST",
      body: JSON.stringify({ username, password }),
    }),
  logout: () =>
    requestJSON<{ ok: boolean }>("/api/v1/auth/logout", {
      method: "POST",
    }),
  getCapabilities: () => requestJSON<CapabilitiesResponse>("/api/v1/capabilities"),
};
