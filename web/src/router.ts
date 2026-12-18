import { useCallback, useEffect, useState } from "react";

export type AppRoute = "dashboard" | "sync" | "insights" | "tasks" | "connections" | "settings";

export interface RouteLocation {
  route: AppRoute;
  pathname: string;
  params: URLSearchParams;
}

const PATH_TO_ROUTE: Record<string, AppRoute> = {
  "/": "dashboard",
  "/dashboard": "dashboard",
  "/sync": "sync",
  "/insights": "insights",
  "/tasks": "tasks",
  "/connections": "connections",
  "/settings": "settings",
};

export function routeToPath(route: AppRoute): string {
  return route === "dashboard" ? "/" : `/${route}`;
}

function parseLocation(): RouteLocation {
  const pathname = window.location.pathname.replace(/\/+$/, "") || "/";
  const route = PATH_TO_ROUTE[pathname] ?? "dashboard";
  const params = new URLSearchParams(window.location.search);
  return { route, pathname, params };
}

export function useAppRouter() {
  const [loc, setLoc] = useState<RouteLocation>(() => parseLocation());

  useEffect(() => {
    const onPopState = () => {
      setLoc(parseLocation());
    };
    window.addEventListener("popstate", onPopState);
    return () => window.removeEventListener("popstate", onPopState);
  }, []);

  const navigate = useCallback((route: AppRoute, query?: Record<string, string | undefined>) => {
    const basePath = routeToPath(route);
    const search = new URLSearchParams();
    if (query) {
      for (const [k, v] of Object.entries(query)) {
        if (v !== undefined && v !== "") {
          search.set(k, v);
        }
      }
    }
    const qs = search.toString();
    const target = qs ? `${basePath}?${qs}` : basePath;
    if (window.location.pathname + window.location.search !== target) {
      window.history.pushState(null, "", target);
    }
    setLoc(parseLocation());
  }, []);

  return { location: loc, navigate };
}
