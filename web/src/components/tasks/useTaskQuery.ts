import { useCallback, useEffect, useReducer, useState } from "react";

type Query<T> = () => Promise<T>;

// 查询函数用 useCallback 绑定账号、页码等条件。仅同一查询刷新时保留旧数据，
// 切换条件的首次渲染就隐藏旧结果，清理后到达的成功和失败响应均不再更新界面。
export function useTaskQuery<T>(query: Query<T> | null, refreshSignal: number, version = 0) {
  const [revision, retry] = useReducer((n: number) => n + 1, 0);
  const [result, setResult] = useState<{
    query: Query<T>;
    data: T | null;
    error: string | null;
    loading: boolean;
  } | null>(null);

  useEffect(() => {
    if (!query) {
      setResult(null);
      return;
    }
    let current = true;
    setResult((prev) => ({
      query,
      data: prev?.query === query ? prev.data : null,
      error: null,
      loading: true,
    }));
    void query().then(
      (data) => {
        if (current) setResult({ query, data, error: null, loading: false });
      },
      (err) => {
        if (!current) return;
        const error = err instanceof Error && err.message ? err.message : "读取失败，请重试。";
        setResult({ query, data: null, error, loading: false });
      }
    );
    return () => {
      current = false;
    };
  }, [query, refreshSignal, version, revision]);

  const match = result?.query === query ? result : null;
  return {
    data: match?.data ?? null,
    error: match?.error ?? null,
    loading: match?.loading ?? Boolean(query),
    retry,
  };
}

// 切换账号时在发出任何查询前重置页码，避免用上一个账号的页码请求新账号。
export function useAccountPage(accountId: string) {
  const [position, setPosition] = useState({ accountId, page: 1 });
  if (position.accountId !== accountId) {
    setPosition({ accountId, page: 1 });
  }
  const setPage = useCallback((page: number) => setPosition({ accountId, page }), [accountId]);
  return [position.page, setPage] as const;
}

export function useTaskList<T>(
  list: (params: { account_id?: string; status?: string; page: number; page_size: number }) =>
    Promise<{ items: T[]; total: number }>,
  accountId: string,
  status: string,
  refreshSignal: number,
  version: number
) {
  const [page, setPage] = useAccountPage(accountId);
  const [pageSize, setPageSize] = useState(20);

  const query = useCallback(
    () => list({ account_id: accountId || undefined, status: status || undefined, page, page_size: pageSize }),
    [list, accountId, status, page, pageSize]
  );
  const { data, loading, error, retry } = useTaskQuery(query, refreshSignal, version);

  // 删除、筛选或其他客户端操作都可能让当前页越界，以服务端最新总数为准。
  const lastPage = data ? Math.max(1, Math.ceil(data.total / pageSize)) : page;
  useEffect(() => {
    if (page > lastPage) setPage(lastPage);
  }, [page, lastPage, setPage]);

  return {
    page, setPage, pageSize, setPageSize,
    items: data?.items ?? [],
    total: data?.total ?? 0,
    loading: loading || page > lastPage,
    error, retry,
  };
}
