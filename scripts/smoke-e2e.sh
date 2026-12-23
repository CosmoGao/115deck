#!/usr/bin/env bash
set -euo pipefail

# 在仓库根目录执行。--image 自动创建临时单容器，包含停机、重启与库表对账。
#   bash scripts/smoke-e2e.sh --image 115deck:ci --mode full|downloads|upgrade-v01|upgrade-v02|upgrade-v03|fileops
# 也可对已启动的测试实例执行 HTTP 检查（跳过需容器的 CLI、stdio 与模拟上游）。
# Usage:
#   bash scripts/smoke-e2e.sh \
#     --base-url http://127.0.0.1:18115 \
#     --source-dir /sources/sample \
#     [--expect-mount-status ro|rw|any] \
#     [--host-source-dir /path/to/verify/zero-writes] \
#     [--expect-naming-issues 0] \
#     [--mode full|downloads|post-restart|upgrade-v0{1,2}[-post-restart]]

BASE_URL="http://127.0.0.1:8115"
SOURCE_DIR="/sources/sample"
EXPECT_MOUNT_STATUS="any"
HOST_SOURCE_DIR=""
EXPECT_NAMING_ISSUES="0"
IMAGE=""
MODE="full"
ADMIN_USER=""
ADMIN_PASS=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --base-url)
      BASE_URL="$2"
      shift 2
      ;;
    --source-dir)
      SOURCE_DIR="$2"
      shift 2
      ;;
    --expect-mount-status)
      EXPECT_MOUNT_STATUS="$2"
      shift 2
      ;;
    --host-source-dir)
      HOST_SOURCE_DIR="$2"
      shift 2
      ;;
    --expect-naming-issues)
      EXPECT_NAMING_ISSUES="$2"
      shift 2
      ;;
    --image)
      IMAGE="$2"
      shift 2
      ;;
    --mode)
      MODE="$2"
      shift 2
      ;;
    --admin-user)
      ADMIN_USER="$2"
      shift 2
      ;;
    --admin-pass)
      ADMIN_PASS="$2"
      shift 2
      ;;
    *)
      echo "Unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

# --image 模式仅使用新建的匿名 /data 卷、随机回环端口和临时源目录。
# CLI / stdio 通过 docker exec 调用正在接受验收的同一二进制。
if [[ -n "$IMAGE" ]]; then
  case "$MODE" in
    full|downloads|upgrade-v01|upgrade-v02|upgrade-v03|fileops) ;;
    *) echo "Unsupported container mode: $MODE" >&2; exit 2 ;;
  esac
  work="$(mktemp -d)"
  cid=""
  network=""
  cleanup() {
    if [[ -n "$cid" ]]; then docker rm -fv "$cid" >/dev/null; fi
    if [[ -n "$network" ]]; then docker network rm "$network" >/dev/null; fi
    rm -rf -- "$work"
  }
  trap cleanup EXIT
  src="$work/source"
  mkdir "$src"
  printf 'hello 115deck\n' > "$src/sample.txt"
  printf 'naming compatibility sample\n' > "$src/naming_warn_sample.txt "
  chmod 755 "$src"
  chmod 644 "$src"/*
  source_digest() {
    tar -cf - -C "$src" . | sha256sum
  }
  original="$(source_digest)"
  args=(--user 10001:10001 --dns 127.0.0.1 --sysctl net.ipv4.ip_unprivileged_port_start=0 -e DECK_ALLOW_INSECURE_HTTP=true
        -v "$src:/sources/sample:ro" --add-host proapi.115.com:127.0.0.1)
  if [[ "$MODE" == upgrade-v03 || "$MODE" == fileops ]]; then
    # Linux 主机直连内部网桥，不发布端口，容器无外网路由。禁止继承代理。
    network="$(docker network create --internal "115deck-smoke-${work##*/}")"
    args+=(--network "$network" --add-host webapi.115.com:127.0.0.1
           -e HTTPS_PROXY= -e https_proxy= -e HTTP_PROXY= -e http_proxy= -e NO_PROXY='*')
    export NO_PROXY='*' no_proxy='*' SMOKE_LEGACY_KEYS="$work/seed.keys"
  else
    args+=(-p 127.0.0.1::8115)
  fi
  export SMOKE_DOWNLOADS=0
  volume_args=()
  if [[ "$MODE" == downloads || "$MODE" == upgrade-v02 ]]; then
    mkdir "$work/downloads"
    chmod 777 "$work/downloads"
    dl_dir=/downloads
    if [[ "$MODE" == downloads ]]; then dl_dir="/custom downloads"; fi
    volume_args=(-v "$work/downloads:$dl_dir" -e "DECK_DOWNLOAD_DIR=$dl_dir")
    export SMOKE_DOWNLOADS=1
  fi
  seed="${MODE#upgrade-}"
  if [[ "$MODE" == fileops ]]; then
    seed=v03
    args+=(-e DECK_ENABLE_CLOUD_FILEOPS=true)
  fi
  if [[ "$MODE" == upgrade-* || "$MODE" == fileops ]]; then
    go run "scripts/seed_${seed}_fixture.go" --data-dir "$work/seed" --host-source-dir "$src"
    test "$(stat -c %a "$work/seed/.master.key")" = 600
  fi
  if [[ "$MODE" == upgrade-v02 || "$MODE" == fileops ]]; then
    # 仅此容器信任临时证书。模拟服务仅在容器回环监听，不发布上游端口。
    mkdir "$work/fixture"
    CGO_ENABLED=0 go build -o "$work/fixture/upstream" "scripts/seed_${seed}_fixture.go"
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
      -subj '/CN=proapi.115.com' -addext 'subjectAltName=DNS:proapi.115.com,DNS:webapi.115.com' \
      -keyout "$work/fixture/key.pem" -out "$work/fixture/cert.pem"
    args+=(-e SSL_CERT_FILE=/fixture/cert.pem)
  fi
  cid="$(docker create "${args[@]}" "${volume_args[@]}" "$IMAGE")"
  if [[ "$MODE" == upgrade-* || "$MODE" == fileops ]]; then
    # 只在复制入容器时指定 UID/GID，保留原始数据库作逐列比对基准。
    tar --owner=10001 --group=10001 -C "$work/seed" -cf - . | docker cp -a - "$cid:/data"
  fi
  if [[ -d "$work/fixture" ]]; then
    tar --owner=10001 --group=10001 -C "$work" -cf - fixture | docker cp -a - "$cid:/"
  fi
  export SMOKE_CONTAINER="$cid" SMOKE_STATE="$work/restart.json"
  start_service() {
    docker start "$cid" >/dev/null
    local ready=0
    for _ in {1..30}; do
      if docker exec "$cid" /usr/local/bin/115deck healthcheck 2>/dev/null; then ready=1; break; fi
      sleep 1
    done
    test "$ready" = 1
    test "$(docker exec "$cid" id -u):$(docker exec "$cid" id -g)" = 10001:10001
    test "$(docker exec "$cid" stat -c %a /data/.master.key)" = 600
    if [[ -n "$network" ]]; then
      BASE_URL="http://$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$cid"):8115"
    else
      BASE_URL="http://$(docker port "$cid" 8115/tcp)"
    fi
  }
  stop_service() {
    docker stop --signal SIGTERM -t 20 "$cid" >/dev/null
    test "$(docker inspect -f '{{.State.ExitCode}}' "$cid")" = 0
    test "$(source_digest)" = "$original"
    echo "[container:$MODE] SIGTERM exit=0, :ro source unchanged"
    if [[ "$MODE" == upgrade-* ]]; then
      docker cp "$cid:/data/115deck.db" "$work/current.db"
      docker cp "$cid:/data/.master.key" "$work/current.key"
      cmp -s "$work/seed/.master.key" "$work/current.key"
      python3 -E - "$work" "${MODE#upgrade-v0}" <<'CHECKDB'
import sqlite3
import sys

root, old_version = sys.argv[1:]
db = sqlite3.connect(f"file:{root}/current.db?mode=ro", uri=True)
db.execute("ATTACH DATABASE ? AS old", (f"file:{root}/seed/115deck.db?mode=ro",))
assert db.execute("PRAGMA integrity_check").fetchone() == ("ok",)
assert not db.execute("PRAGMA foreign_key_check").fetchall()
assert db.execute("SELECT max(version) FROM old.schema_migrations").fetchone() == (int(old_version),)
assert db.execute("SELECT version FROM main.schema_migrations ORDER BY version").fetchall() == [(1,), (2,), (3,), (4,)]
count = 0
for (table,) in db.execute("SELECT name FROM old.sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'"):
    names = [col[1] for col in db.execute(f'PRAGMA old.table_info("{table}")')]
    if table == "accounts":
        # Manager.RefreshRouter 每次启动都会刷新该时间戳，单独验证不回退，状态等其他列仍逐值核对。
        assert not db.execute("SELECT 1 FROM old.accounts o JOIN main.accounts n USING(id) "
                              "WHERE julianday(n.updated_at) IS NULL OR julianday(n.updated_at) < julianday(o.updated_at)").fetchone()
        names.remove("updated_at")
    if table == "api_keys" and old_version == "3":
        # 第一次停机前不使用旧密钥，逐列比对。第二次已验证过两把密钥，只有最近使用时间应改变。
        if db.execute("SELECT count(*) FROM api_keys WHERE last_used_at IS NOT NULL").fetchone()[0]:
            assert db.execute("SELECT count(*) FROM api_keys WHERE julianday(last_used_at)>=julianday(created_at)").fetchone() == (2,)
            names.remove("last_used_at")
        assert not db.execute("SELECT 1 FROM api_key_fileops_grants").fetchone()
        assert not db.execute("SELECT 1 FROM cloud_fileops_policies").fetchone()
    columns = ",".join(f'"{name}"' for name in names)
    missing = db.execute(f'SELECT {columns} FROM old."{table}" EXCEPT SELECT {columns} FROM main."{table}"').fetchone()
    assert missing is None, f"changed/missing legacy row in {table}"
    count += db.execute(f'SELECT count(*) FROM old."{table}"').fetchone()[0]
print(f"[upgrade] all {count} legacy rows and original master key preserved")
CHECKDB
    fi
  }
  run_checks() {
    bash "$0" --base-url "$BASE_URL" --host-source-dir "$src" --expect-mount-status ro \
      --expect-naming-issues 1 --mode "$1"
  }
  start_fixture() {
    docker exec -d "$cid" /fixture/upstream --serve
    for _ in {1..10}; do
      if docker exec "$cid" wget -qO- https://proapi.115.com/audit >/dev/null; then break; fi
      sleep 1
    done
    test "$(docker exec "$cid" wget -qO- https://proapi.115.com/requests)" = 0
  }
  start_service
  if second="$(timeout 10 docker exec "$cid" /usr/local/bin/115deck 2>&1)"; then
    echo "second instance unexpectedly started" >&2
    exit 1
  fi
  grep -qi "already locked" <<<"$second"
  echo "[container:$MODE] non-root, healthcheck, master key and flock OK"
  if [[ -d "$work/fixture" ]]; then start_fixture; fi
  if [[ "$MODE" == upgrade-v02 ]]; then
    docker exec "$cid" sh -ec '
      printf "hello " > /downloads/sample.txt.115deck.part
      printf "wrong " > /downloads/corrupt.txt.115deck.part
      printf "wrong " > /downloads/missing.txt.115deck.part
      printf "hello " > /downloads/explicit.txt.115deck.part
    '
  fi
  if [[ "$SMOKE_DOWNLOADS" == 1 ]]; then
    docker exec "$cid" ln -s /data "$dl_dir/data-link"
    docker exec "$cid" ln -s /sources/sample "$dl_dir/source-link"
  fi
  run_checks "$MODE"
  if [[ "$MODE" == upgrade-v02 ]]; then
    test "$(docker exec "$cid" wget -qO- https://proapi.115.com/audit)" = 0
    test "$(docker exec "$cid" wget -qO- https://proapi.115.com/requests)" -gt 0
    cmp "$work/downloads/sample.txt" "$src/sample.txt"
    cmp "$work/downloads/explicit.txt" "$src/sample.txt"
    test ! -e "$work/downloads/sample.txt.115deck.part"
    test ! -e "$work/downloads/explicit.txt.115deck.part"
    test ! -e "$work/downloads/corrupt.txt"
    test ! -e "$work/downloads/missing.txt"
    printf 'wrong ' | cmp - "$work/downloads/missing.txt.115deck.part"
  fi
  stop_service
  if [[ "$MODE" == upgrade-v03 ]]; then
    # 用已迁移的同一份停机数据开启开关，不重新生成或签发密钥。
    docker cp -a "$cid:/data/." - > "$work/recovery.tar"
    docker rm -fv "$cid" >/dev/null
    cid="$(docker create "${args[@]}" -e DECK_ENABLE_CLOUD_FILEOPS=true "$IMAGE")"
    docker cp -a - "$cid:/data" < "$work/recovery.tar"
    export SMOKE_CONTAINER="$cid"
  fi
  start_service
  if [[ "$MODE" == upgrade-* || "$MODE" == fileops ]]; then
    run_checks "$MODE-post-restart"
  else
    run_checks post-restart
  fi
  stop_service
  if [[ "$MODE" == upgrade-v02 ]]; then
    # 使用同一停机快照中的可恢复任务，检查不可用的挂载及同步源重复绑定。
    docker cp -a "$cid:/data/." - > "$work/recovery.tar"
    mkdir "$work/empty" "$work/volume-check"
    chmod 555 "$work/empty"
    for scenario in unmounted system readonly denied alias; do
      docker rm -fv "$cid" >/dev/null
      volume_args=(-e DECK_DOWNLOAD_DIR=/tmp/volume-check)
      case "$scenario" in
        system) volume_args=(-e DECK_DOWNLOAD_DIR=/dev/shm) ;;
        readonly) volume_args+=(-v "$work/empty:/tmp/volume-check:ro") ;;
        denied) volume_args+=(-v "$work/empty:/tmp/volume-check:rw") ;;
        alias)
          # 同一目录挂到 /sources/sample:ro 和 /downloads:rw。分片可续写，确保权限不会掩盖隔离缺陷。
          chmod 777 "$src"
          printf 'hello ' > "$src/review.txt.115deck.part"
          chmod 666 "$src/review.txt.115deck.part"
          original="$(source_digest)"
          volume_args=(-e DECK_DOWNLOAD_DIR=/downloads -v "$src:/downloads:rw")
          ;;
      esac
      cid="$(docker create "${args[@]}" "${volume_args[@]}" "$IMAGE")"
      docker cp -a - "$cid:/data" < "$work/recovery.tar"
      tar --owner=10001 --group=10001 -C "$work" -cf - fixture | docker cp -a - "$cid:/"
      if [[ "$scenario" == unmounted ]]; then
        tar --owner=10001 --group=10001 -C "$work" -cf - volume-check | docker cp -a - "$cid:/tmp"
      fi
      start_service
      start_fixture
      SMOKE_CONTAINER="$cid" SMOKE_DOWNLOADS=0 run_checks "upgrade-v02-$scenario"
      test "$(docker exec "$cid" wget -qO- https://proapi.115.com/requests)" = 0
      if [[ "$scenario" == alias ]]; then
        printf 'hello ' | cmp - "$src/review.txt.115deck.part"
        test ! -e "$src/review.txt"
      else
        docker exec "$cid" sh -ec 'files=$(ls -A "$DECK_DOWNLOAD_DIR"); test -z "$files"'
      fi
      stop_service
      echo "[container:$scenario] no upstream requests, no partial or final file changes"
    done
  fi
  exit 0
fi

# 双通道写测试及升级授权检查只在上面的隔离容器中运行。
if [[ "$MODE" == fileops* || "$MODE" == upgrade-v03* ]]; then
  test -n "${SMOKE_CONTAINER:-}" && test -f "${SMOKE_LEGACY_KEYS:-}" || exit 2
fi

if [[ -z "$ADMIN_USER" ]]; then
  if [[ "$MODE" == upgrade-v0* || "$MODE" == fileops* ]]; then
    ADMIN_USER="v01admin"
  else
    ADMIN_USER="smokeadmin"
  fi
fi

if [[ -z "$ADMIN_PASS" ]]; then
  if [[ "$MODE" == upgrade-v0* || "$MODE" == fileops* ]]; then
    ADMIN_PASS="UpgradePass123!"
  else
    ADMIN_PASS="SmokePass123!"
  fi
fi

python3 -E - "$BASE_URL" "$SOURCE_DIR" "$EXPECT_MOUNT_STATUS" "$HOST_SOURCE_DIR" "$EXPECT_NAMING_ISSUES" "$MODE" "$ADMIN_USER" "$ADMIN_PASS" <<'PYEOF'
import hashlib
import http.cookiejar
import json
import os
import re
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

(
    base_url,
    source_dir,
    expect_mount,
    host_source_dir,
    expect_naming_issues_raw,
    mode,
    admin_user,
    admin_pass,
) = sys.argv[1:9]
base_url = base_url.rstrip("/")
expect_naming_issues = int(expect_naming_issues_raw)

cj = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(cj))


def req_raw(method: str, path: str, payload=None, use_cookies: bool = True, key=None):
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"Content-Type": "application/json"} if payload is not None else {}
    if key is not None:
        headers["Authorization"] = "Bearer " + key
        use_cookies = False
    request = urllib.request.Request(f"{base_url}{path}", data=data, headers=headers, method=method)
    client = opener if use_cookies else urllib.request.build_opener()
    try:
        with client.open(request, timeout=15) as resp:
            return resp.status, resp.headers, resp.read()
    except urllib.error.HTTPError as err:
        return err.code, err.headers, err.read()


def wait_until(desc: str, fn, timeout_sec: float = 15.0, interval_sec: float = 0.1):
    deadline = time.monotonic() + timeout_sec
    last_val = None
    while time.monotonic() < deadline:
        ok, val = fn()
        last_val = val
        if ok:
            return val
        time.sleep(interval_sec)
    raise AssertionError(f"timed out waiting for {desc}; last={last_val!r}")


def snapshot_host_tree(root_dir: str):
    if not root_dir:
        return None
    snap = {}
    for cur_root, dirs, files in os.walk(root_dir):
        dirs.sort()
        files.sort()
        rel_dir = os.path.relpath(cur_root, root_dir)
        for d in dirs:
            rel = d if rel_dir == "." else os.path.join(rel_dir, d)
            snap[f"D:{rel}"] = None
        for f in files:
            full = os.path.join(cur_root, f)
            rel = f if rel_dir == "." else os.path.join(rel_dir, f)
            st = os.lstat(full)
            h = hashlib.sha1()
            with open(full, "rb") as fp:
                for chunk in iter(lambda: fp.read(65536), b""):
                    h.update(chunk)
            snap[f"F:{rel}"] = (st.st_size, st.st_mtime_ns, h.hexdigest())
    return snap


def verify_health_and_webui():
    # 1. Public health check: WAL mode + schema_version == 4 + flock held
    st, _, body = req_raw("GET", "/api/v1/health", use_cookies=False)
    assert st == 200, f"GET /api/v1/health expected 200, got {st}: {body!r}"
    health = json.loads(body.decode("utf-8"))
    assert health.get("status") == "ok", f"unexpected health status: {health}"
    db_info = health.get("db", {})
    assert db_info.get("journal_mode") == "wal", f"expected WAL mode: {health}"
    assert int(db_info.get("schema_version", 0)) == 4, f"expected schema_version == 4: {health}"
    assert health.get("lock", {}).get("held") is True, f"expected flock held=true: {health}"
    print(
        f"[smoke:{mode}] health OK (version={health.get('version')}, "
        f"schema={db_info.get('schema_version')}, db=wal, lock=held)"
    )

    # 2. Embedded WebUI root, hashed assets, brand icons, SPA fallback (incl. /insights & /tasks) & 404 guards
    st, _, html_bytes = req_raw("GET", "/", use_cookies=False)
    html = html_bytes.decode("utf-8")
    assert st == 200 and "<title>115Deck</title>" in html, f"unexpected root HTML: status={st}"
    assets = re.findall(r'(?:src|href)="(/assets/[^"]+|/brand/[^"]+)"', html)
    assert len(assets) >= 3, f"expected embedded WebUI assets in index.html, got {assets}"
    for asset in assets:
        ast, ahdrs, abody = req_raw("GET", asset, use_cookies=False)
        assert ast == 200 and len(abody) > 0, f"asset {asset} failed: status={ast}"
        if asset.startswith("/assets/"):
            assert "immutable" in ahdrs.get("Cache-Control", ""), f"missing immutable cache header on {asset}"
    for spa_route in ("/sync", "/insights", "/tasks", "/connections", "/settings"):
        rst, _, rbody = req_raw("GET", spa_route, use_cookies=False)
        assert rst == 200 and "<title>115Deck</title>" in rbody.decode("utf-8"), f"SPA fallback failed for {spa_route}"
    for must_404 in ("/.gitkeep", "/assets/nonexistent.js", "/brand/nonexistent.svg", "/api/v1/nonexistent"):
        nst, _, _ = req_raw("GET", must_404, use_cookies=False)
        assert nst == 404, f"expected 404 for {must_404}, got {nst}"
    print(f"[smoke:{mode}] embedded WebUI & SPA routes (incl. /insights & /tasks) OK ({len(assets)} assets verified)")

    # 3. Unauthenticated protected endpoints must return 401
    for unauth_path in ("/api/v1/capabilities", "/api/v1/modules/insights/summary"):
        st, _, _ = req_raw("GET", unauth_path, use_cookies=False)
        assert st == 401, f"expected 401 for unauthenticated {unauth_path}, got {st}"


def verify_capabilities():
    st, _, body = req_raw("GET", "/api/v1/capabilities")
    assert st == 200, f"GET /api/v1/capabilities failed: {st} {body!r}"
    caps = json.loads(body.decode("utf-8"))
    mod_ids = sorted(m["id"] for m in caps.get("modules", []))
    assert mod_ids == ["download", "fileops", "insights", "notify", "offline", "sync"], f"unexpected modules: {caps}"
    cap_set = set(caps.get("capabilities", []))
    required_caps = {"download_url", "export_dir", "insights", "notify", "offline_task", "upload"}
    assert required_caps.issubset(cap_set), f"missing required capabilities {required_caps - cap_set}: {caps}"
    return caps


def verify_storage_endpoints(account_id: str):
    q = urllib.parse.urlencode({"account_id": account_id})
    results = {}
    for key, path in (
        ("summary", f"/api/v1/modules/insights/summary?{q}"),
        ("overview", f"/api/v1/modules/insights/storage/overview?{q}"),
        ("duplicates", f"/api/v1/modules/insights/storage/duplicates?{q}"),
        ("top_dirs", f"/api/v1/modules/insights/storage/top-dirs?{q}&max_depth=2&limit=10"),
        ("types", f"/api/v1/modules/insights/storage/types?{q}"),
        ("temperature", f"/api/v1/modules/insights/storage/temperature?{q}"),
    ):
        st, _, body = req_raw("GET", path)
        assert st == 200, f"GET {path} expected 200, got {st}: {body!r}"
        results[key] = json.loads(body.decode("utf-8"))
    return results


container = os.environ.get("SMOKE_CONTAINER")
state_file = os.environ.get("SMOKE_STATE")
downloads_enabled = mode == "downloads" or os.environ.get("SMOKE_DOWNLOADS") == "1"


def api(path, method="GET", payload=None, key=None, expected=200, code=None):
    status, _, body = req_raw(method, "/api/v1" + path, payload, key=key)
    assert status == expected, f"{method} {path}: expected {expected}, got {status}"
    data = json.loads(body) if body else None
    if code:
        assert data["error"]["code"] == code, f"{method} {path}: expected {code}"
    return data


def check_redaction(data, secrets):
    text = json.dumps(data)
    for field in ("app_id", "secret_key", "key_hash", "password_hash", "encrypted_payload",
                  "access_token", "refresh_token", "encrypted_config", "webhook_url"):
        assert f'"{field}"' not in text, f"unexpected sensitive field: {field}"
    assert not re.search(r"dk_live_[A-Za-z0-9_-]{20,}", text)
    for secret in secrets:
        if secret:
            assert secret not in text and hashlib.sha256(secret.encode()).hexdigest() not in text, "secret or digest leaked"


def cli(key, *args, stdin=""):
    # 仅传递环境变量名，密钥不出现在命令行、日志或失败断言中。
    cmd = ["docker", "exec", "-i", "-e", "DECK_API_KEY", container, "/usr/local/bin/115deck", *args]
    result = subprocess.run(cmd, input=stdin, text=True, capture_output=True,
                            env=dict(os.environ, DECK_API_KEY=key), timeout=30, check=True)
    assert key not in result.stdout and key not in result.stderr
    return result.stdout


READ_TOOLS = {
    "deck_get_status", "deck_list_accounts", "deck_list_remote_dirs", "deck_get_sync_summary",
    "deck_list_sync_issues", "deck_get_insights_summary", "deck_get_storage_insights",
    "deck_inspect_remote_file", "deck_get_fileops_plan",
    "deck_get_compare_report", "deck_get_naming_audit", "deck_list_download_tasks", "deck_list_offline_tasks",
}
WRITE_TOOLS = {
    "deck_trigger_sync", "deck_start_snapshot", "deck_start_compare", "deck_start_naming_audit",
    "deck_create_download_task", "deck_submit_offline_task",
}


def verify_mcp(key, scopes):
    read_only = "operate" not in scopes
    frames = [
        {"jsonrpc": "2.0", "id": 1, "method": "initialize",
         "params": {"protocolVersion": "2025-03-26", "capabilities": {}, "clientInfo": {"name": "smoke", "version": "1"}}},
        {"jsonrpc": "2.0", "method": "notifications/initialized"},
        {"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
        {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "deck_get_status", "arguments": {}}},
    ]
    if read_only:
        frames.append({"jsonrpc": "2.0", "id": 4, "method": "tools/call",
                       "params": {"name": "deck_submit_offline_task", "arguments": {}}})
    http = []
    for frame in frames:
        reply = api("/mcp", "POST", frame, key, 200 if "id" in frame else 202)
        if "id" in frame:
            http.append(reply)
        else:
            assert reply is None
    transports = {"HTTP": http}
    if container:
        output = cli(key, "mcp", stdin="".join(json.dumps(f) + "\n" for f in frames))
        transports["stdio"] = [json.loads(line) for line in output.splitlines()]
    for transport, replies in transports.items():
        assert [r["id"] for r in replies] == [f["id"] for f in frames if "id" in f]
        assert all(r["jsonrpc"] == "2.0" for r in replies)
        assert replies[0]["result"]["protocolVersion"] == "2025-03-26"
        tools = replies[1]["result"]["tools"]
        expected = READ_TOOLS if read_only else READ_TOOLS | WRITE_TOOLS
        assert sorted(t["name"] for t in tools) == sorted(expected)
        for tool in tools:
            assert tool["annotations"]["readOnlyHint"] == (tool["name"] in READ_TOOLS)
            assert tool["annotations"]["destructiveHint"] is False
        result = replies[2]["result"]
        assert not result.get("isError")
        status = json.loads(result["content"][0]["text"])
        assert status["status"] == "ok" and status["db"]["schema_version"] == 4
        assert status["auth"]["scopes"] == scopes and not status["auth"]["is_admin"]
        if read_only:
            denied = replies[3]["error"]
            assert denied["code"] == -32003 and denied["data"]["code"] == "insufficient_scope"
        print(f"[smoke:{mode}] MCP {transport} {scopes}: exact {len(tools)} tools, status and scope checks OK")


def verify_transfers(account_id, read, operate):
    path = "/modules/download/tasks"
    storage = api("/modules/download/storage-status", key=read)
    assert storage == api("/capabilities", key=read)["download_storage"]
    assert storage == api("/modules/download/summary", key=read)["storage"]
    assert storage["configured"] is downloads_enabled and storage["enabled"] is downloads_enabled
    task = {"source_type": "file", "account_id": account_id, "pick_code": "pc-v01-match", "file_name": "sample.txt"}
    if not downloads_enabled:
        assert storage["isolated"] is True and storage["mount_status"] == ""
        api(path, "POST", task, operate, 409, "download_dir_not_configured")
        print(f"[smoke:{mode}] downloads disabled by default OK")
        return {}
    assert storage["isolated"] is True and storage["mount_status"] == "rw"
    forbidden = ["/sources", source_dir, "../escape", "sub/../../escape", "/data"]
    if container:
        forbidden.extend(["data-link", "source-link"])
    for dest in forbidden:
        api(path, "POST", dict(task, dest_subdir=dest), operate, 400, "path_isolation_violation")
    assert api(path, key=read)["total"] == 0
    print(f"[smoke:{mode}] independent download mount, /sources, traversal and /data rejected OK")
    if mode != "upgrade-v02" or not container:
        return {}

    # 只有挂载回环模拟服务的 v0.2 夹具才发起有效上游请求。
    task_id = api(path, "POST", task, operate, 201)["task"]["id"]

    def finished_item(identifier):
        def finished():
            current = api(f"{path}/{identifier}", key=read)["task"]
            return current["status"] not in ("pending", "running"), current["status"]

        status = wait_until("Range download", finished)
        row = api(f"{path}/{identifier}/items", key=read)["items"][0]
        assert status == row["status"], "single-file task and item states differ"
        if row.get("last_error", "").startswith("checksum_mismatch:"):
            # 仅在摘要确实不匹配时清除损坏的断点。
            subprocess.run(["docker", "exec", container, "test", "!", "-e",
                            "/downloads/" + row["part_rel_path"]], check=True)
        return row

    item = finished_item(task_id)
    assert item["status"] == "completed" and item["downloaded_bytes"] == 14
    assert item["verified_sha1"].lower() == hashlib.sha1(b"hello 115deck\n").hexdigest()

    # 两个断点只有前六个字节不同，证明校验包含续传前的旧数据。
    bad_id = api(path, "POST", dict(task, file_name="corrupt.txt"), operate, 201)["task"]["id"]
    bad = finished_item(bad_id)
    assert bad["status"] == "failed" and "checksum_mismatch" in bad["last_error"]
    assert bad["downloaded_bytes"] == 0

    # 上游省略摘要时，缺少任务摘要必须失败，显式提供可信值仍可续传。
    no_digest = dict(task, pick_code="pc-no-sha1", file_name="missing.txt")
    missing = finished_item(api(path, "POST", no_digest, operate, 201)["task"]["id"])
    assert missing["status"] == "failed" and missing["last_error"].startswith("checksum_unavailable:")
    assert missing["downloaded_bytes"] == 6 and not missing.get("completed_at") and not missing.get("verified_sha1")
    expected = hashlib.sha1(b"hello 115deck\n").hexdigest()
    explicit = dict(no_digest, file_name="explicit.txt", expected_sha1=expected)
    supplied = finished_item(api(path, "POST", explicit, operate, 201)["task"]["id"])
    assert supplied["status"] == "completed" and supplied["verified_sha1"].lower() == expected
    print(f"[smoke:{mode}] missing SHA-1 blocked, checkpoint preserved, explicit SHA-1 verified OK")

    root = "/modules/offline"
    urls = ["https://example.com/a?passkey=private-fixture", "https://example.com/b"]
    batch = api(root + "/tasks", "POST", {"account_id": account_id, "urls": urls}, operate, 201)
    assert batch["submitted_count"] == 2 and batch["failed_count"] == 0
    check_redaction(batch, ["private-fixture"])
    first, second = batch["tasks"]
    api(root + "/sync-remote", "POST", {"account_id": account_id}, operate)
    assert api(root + "/tasks/" + second["id"], key=read)["task"]["status"] == "completed"
    remote = root + "/remote-tasks?account_id=" + account_id
    before = api(remote, key=read)["tasks"]
    assert len(before) == 2
    local = root + "/tasks/" + first["id"]
    assert api(local, "DELETE", key=operate) == {"ok": True, "local_only": True}
    api(local, key=read, expected=404)
    assert api(remote, key=read)["tasks"] == before
    for method in ("DELETE", "PUT", "PATCH"):
        status, _, _ = req_raw(method, "/api/v1" + remote, key=operate)
        assert status in (404, 405)
    print(f"[smoke:{mode}] Range 206 + full SHA-1 + corrupt prefix rejected, offline submit/sync/local delete, remote unchanged OK")
    return {"download": task_id, "offline": second["id"]}


def verify_v03(account_id):
    keys = {}
    for scope, scopes in (("read", ["read"]), ("operate", ["read", "operate"])):
        payload = {"name": "Smoke " + scope}
        if scope == "operate":
            payload["scopes"] = ["operate"]
        created = api("/api-keys", "POST", payload, expected=201)
        view, key = created["api_key"], created["secret_key"]
        assert key.startswith(view["key_prefix"]) and re.fullmatch(r"dk_live_[A-Za-z0-9_-]{20,}", key)
        assert view["scopes"] == scopes and view["active"]
        keys[scope] = (view["id"], key)
        check_redaction(view, [key])
        auth = api("/capabilities", key=key)["auth"]
        assert auth["scopes"] == scopes and not auth["is_admin"]
        accounts = api("/accounts", key=key)["items"]
        assert any(a["id"] == account_id for a in accounts)
        check_redaction(accounts, ["987654321", key])
        for route in ("sync/jobs", "insights/summary", "download/tasks", "offline/tasks", "notify/channels"):
            api("/modules/" + route, key=key)
        for path in ("/settings/password", "/api-keys", "/accounts", "/modules/notify/channels"):
            api(path, "POST", {}, key, 403, "admin_session_required")
        api("/api-keys", key=key, expected=403, code="admin_session_required")
        verify_mcp(key, scopes)
    read_id, read = keys["read"]
    operate_id, operate = keys["operate"]
    # 同一密钥增权再收回，HTTP 与 stdio 都应按最新授权列出工具。
    for scopes in (["read", "operate"], ["read"]):
        changed = api("/api-keys/" + read_id, "PATCH", {"scopes": scopes})
        assert set(changed) == {"api_key"} and changed["api_key"]["id"] == read_id
        check_redaction(changed, [read])
        assert api("/capabilities", key=read)["auth"]["scopes"] == scopes
        verify_mcp(read, scopes)
    for path in ("/modules/download/tasks", "/modules/offline/tasks", "/modules/sync/probe-source"):
        api(path, "POST", {}, read, 403, "insufficient_scope")
    probe = api("/modules/sync/probe-source", "POST", {"path": source_dir}, operate)
    assert probe["exists"]
    if container:
        status = json.loads(cli(read, "status", "--json"))
        assert status["health"]["status"] == "ok" and status["capabilities"]["auth"]["scopes"] == ["read"]
        print(f"[smoke:{mode}] container CLI status --json OK")
    tasks = verify_transfers(account_id, read, operate)
    revoked = api("/api-keys/" + operate_id + "/revoke", "POST")
    api("/capabilities", key=operate, expected=401)
    assert not revoked["api_key"]["active"]
    metadata = api("/api-keys")["items"]
    assert {k["id"] for k in metadata} == {read_id, operate_id}
    assert all(k.get("last_used_at") for k in metadata)
    diag = api("/diagnostics/export", key=read)
    assert diag["sanitized"] and diag["api_keys"]["active"] == 1 and diag["api_keys"]["revoked"] == 1
    assert "offline" in diag and "download" in diag
    check_redaction([metadata, revoked, diag], [
        read, operate, source_dir, host_source_dir, admin_pass, "987654321", "private-fixture",
        "/downloads/", "/data/", "v01-smoke-hook-secret", "cid_v01_fixture", "10086_A1_1",
        "at-v01-fixture", "rt-v01-fixture", "seid_v01_fixture", "v01-hmac-signing-secret",
    ])
    if not state_file:
        # 外部测试实例无需重启复验，立即回收本次签发的两个密钥。
        for key_id in (read_id, operate_id):
            api("/api-keys/" + key_id, "DELETE")
    else:
        with os.fdopen(os.open(state_file, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as f:
            json.dump({"keys": keys, "tasks": tasks}, f)
    print(f"[smoke:{mode}] read/operate/admin matrix, immediate revocation and diagnostics redaction OK")


def verify_v03_restart():
    if not state_file:
        return
    with open(state_file) as f:
        state = json.load(f)
    keys = state["keys"]
    read_id, read = keys["read"]
    operate_id, operate = keys["operate"]
    assert api("/capabilities", key=read)["auth"]["scopes"] == ["read"]
    api("/capabilities", key=operate, expected=401)
    items = api("/api-keys")["items"]
    assert {item["id"]: item["active"] for item in items} == {read_id: True, operate_id: False}
    check_redaction(items, [read, operate])
    for module, task_id in state["tasks"].items():
        task = api(f"/modules/{module}/tasks/{task_id}", key=read)["task"]
        assert task["id"] == task_id and task["status"] == "completed"
    print(f"[smoke:{mode}] persisted keys, revocation and task states OK")


def verify_v02_fixture():
    root = "/modules/insights"
    snap = api(root + "/snapshots/snap-v02")["snapshot"]
    assert snap["status"] == "completed" and snap["files_scanned"] == 4
    cmp = api(root + "/compares/cmp-v02")["run"]
    assert cmp["snapshot_id"] == snap["id"] and cmp["matched_count"] == 1 and cmp["remote_only_count"] == 3
    assert api(root + "/compares/cmp-v02/items?category=remote_only")["total"] == 3
    audit = api(root + "/naming/audits/audit-v02")["run"]
    assert audit["issue_count"] == 1 and audit["source_type"] == "remote_snapshot"
    assert api(root + "/naming/audits/audit-v02/items")["total"] == 1
    patrol = api(root + "/patrols/patrol-v02")["patrol"]
    assert patrol["schedule_cron"] == "0 3 * * 1" and not patrol["enabled"]
    assert api(root + "/patrols/runs")["items"][0]["id"] == "run-v02"
    print(f"[smoke:{mode}] original v0.2 snapshot, comparison, naming issues and patrol history OK")


ACCOUNT = "acc-v01"
POLICY = "/modules/fileops/policies/" + ACCOUNT
PLANS = "/modules/fileops/plans"
ORGANIZE_TOOLS = {"deck_preview_cloud_fileops", "deck_execute_cloud_fileops",
                  "deck_retry_cloud_fileops_failed", "deck_cancel_cloud_fileops"}
REVERT_TOOL = "deck_revert_cloud_recycle_item"
CLOUD_TOOLS = ORGANIZE_TOOLS | {REVERT_TOOL, "deck_verify_cloud_recycle_receipt"}


def rpc(key, method, params=None, stdio=False):
    frame = {"jsonrpc": "2.0", "id": 1, "method": method, "params": params or {}}
    if stdio:
        response = json.loads(cli(key, "mcp", stdin=json.dumps(frame) + "\n"))
    else:
        response = api("/mcp", "POST", frame, key)
    assert response["id"] == 1 and response["jsonrpc"] == "2.0"
    return response


def verify_cloud_tools(key, expected, denial="insufficient_scope"):
    tools = rpc(key, "tools/list")["result"]["tools"]
    assert {t["name"] for t in tools} == expected
    for name in sorted(CLOUD_TOOLS - expected):
        error = rpc(key, "tools/call", {"name": name, "arguments": {}})["error"]
        assert error["code"] == -32003 and error["data"]["code"] == denial, name


def verify_upgrade_v03():
    enabled = mode.endswith("-post-restart")
    assert verify_capabilities()["fileops_enabled"] is enabled
    assert api(POLICY)["enabled"] is False and api(PLANS)["total"] == 0
    assert api("/modules/sync/jobs")["items"][0]["id"] == "job-v01"
    verify_v02_fixture()
    assert api("/modules/download/tasks/dl-v03")["task"]["status"] == "completed"
    item = api("/modules/download/tasks/dl-v03/items")["items"][0]
    assert item["verified_sha1"].lower() == hashlib.sha1(b"hello 115deck\n").hexdigest()
    assert api("/modules/offline/tasks/offline-v03")["task"]["status"] == "completed"
    keys = api("/api-keys")["items"]
    assert len(keys) == 2 and all(k["active"] and not k.get("fileops_grant") for k in keys)
    paths = [PLANS] + [PLANS + "/demo/" + op for op in ("execute", "cancel", "retry-failed", "recycle-receipt", "items/item/revert")]
    if not enabled:
        assert all(not k.get("last_used_at") for k in keys)
        api(POLICY, "PUT", {}, expected=409, code="fileops_disabled")
        for path in paths:
            api(path, "POST", {}, expected=409, code="fileops_disabled")
        verify_cloud_tools(None, READ_TOOLS | WRITE_TOOLS, "fileops_disabled")
        print("[upgrade-v03] opt-in unset, all admin writes blocked and cloud tools hidden")
        return

    with open(os.environ["SMOKE_LEGACY_KEYS"]) as f:
        legacy = json.load(f)
    for scope, scopes in (("read", ["read"]), ("operate", ["read", "operate"])):
        key = legacy[scope]
        assert api("/capabilities", key=key)["auth"]["scopes"] == scopes
        for path in paths:
            api(path, "POST", {}, key, 403, "insufficient_scope")
        api(POLICY, "PUT", {}, key, 403, "admin_session_required")
        verify_cloud_tools(key, READ_TOOLS if scope == "read" else READ_TOOLS | WRITE_TOOLS)
        verify_mcp(key, scopes)
    assert all(k.get("last_used_at") for k in api("/api-keys")["items"])
    print("[upgrade-v03] opt-in enabled, both legacy keys usable, REST 403 / MCP -32003, no cloud grants")


def fixture(action=None):
    cmd = ["docker", "exec", container, "wget", "-qO-"]
    if action:
        cmd.append("--post-data=action=" + action)
    data = json.loads(subprocess.check_output(cmd + ["https://proapi.115.com/fixture"], timeout=10))
    if action:
        assert data is True
    else:
        assert data["unexpected"] == 0, "unexpected upstream request or channel"
    return data


def call_tool(key, name, stdio=False, **arguments):
    result = rpc(key, "tools/call", {"name": name, "arguments": arguments}, stdio)["result"]
    data = json.loads(result["content"][0]["text"])
    assert not result.get("isError"), (name, data.get("error", {}).get("code"))
    return data


def file_cli(key, *args, stdin=""):
    return json.loads(cli(key, "fileops", *args, "--json", stdin=stdin))


def confirmation(plan):
    body = {"plan_digest": plan["plan_digest"], "idempotency_key": "confirm-" + plan["plan_id"]}
    if plan["has_recycle"]:
        body.update(confirm_recycle=True, expected_recycle_count=plan["recycle_count"])
    return body


def finished_plan(key, plan, expected="completed"):
    path = PLANS + "/" + plan["plan_id"]

    def poll():
        current = api(path, key=key)
        return current["status"] != "running", current

    final = wait_until("fileops " + expected, poll, timeout_sec=45)
    assert final["status"] == expected, (final["status"], [(i["status"], i["reason_code"]) for i in final["items"]])
    assert final["channel_used"] == plan["channel_planned"] and final["plan_digest"] == plan["plan_digest"]
    return final


def cloud_key(scope):
    binding = {"account_id": ACCOUNT, "allowed_root_cids": ["10"]}
    issued = api("/api-keys", "POST", {"name": scope, "scopes": [scope], "fileops_grant": binding}, expected=201)
    assert issued["api_key"]["scopes"] == ["read", scope]
    return issued["secret_key"]


def rename(fid, name):
    return {"action": "rename", "file_id": fid, "target_name": name}


def preview(key, *items, expected=201, code=None):
    return api(PLANS, "POST", {"account_id": ACCOUNT, "items": items}, key, expected, code)


def verify_boundaries(organize, recycle):
    api(POLICY, "PUT", {}, organize, 403, "admin_session_required")
    preview(organize, {"action": "recycle", "file_id": "2006"}, expected=403, code="insufficient_scope")
    for item in ({"action": "mkdir", "target_parent_cid": "10", "target_name": "new"},
                 rename("1001", "new.mkv"), {"action": "move", "file_id": "1001", "target_parent_cid": "12"},
                 {"action": "move_and_rename", "file_id": "1001", "target_parent_cid": "12", "target_name": "new.mkv"}):
        preview(recycle, item, expected=403, code="insufficient_scope")
    # 策略允许 90，但密钥只授权 10。分别测试来源越界与目标越界。
    for item in (rename("9001", "new.mkv"), {"action": "move", "file_id": "1001", "target_parent_cid": "90"}):
        preview(organize, item, expected=403, code="out_of_authorized_scope")
    # 取消未确认的预览后，即使有摘要也不得执行。
    plan = preview(organize, rename("1001", "cancelled.mkv"))
    pid = plan["plan_id"]
    assert file_cli(organize, "cancel", "--plan-id", pid)["status"] == "cancelled"
    cancelled = file_cli(organize, "list", "--account-id", ACCOUNT, "--status", "cancelled")
    assert pid in {p["plan_id"] for p in cancelled["items"]}
    api(f"{PLANS}/{pid}/execute", "POST", confirmation(plan), organize, 409, "invalid_plan_state")
    assert fixture()["writes"] == []


def verify_selection(key, channel):
    before = fixture()["files"]
    info = file_cli(key, "inspect", "--account-id", ACCOUNT, "--file-id", "1001")
    assert info["name"] == "ep01_cutA.mkv" and info["channel_used"] == channel
    name = "Demo Show - S01E01.mkv"
    item = {"action": "move_and_rename", "file_id": "1001", "target_root_cid": "10",
            "target_rel_path": "Season 01/" + name}
    request = {"account_id": ACCOUNT, "items": [item], "preview_idempotency_key": "preview-" + channel}
    plan = call_tool(key, "deck_preview_cloud_fileops", **request)
    assert api(PLANS, "POST", request, key, 201)["plan_id"] == plan["plan_id"]
    assert plan["channel_planned"] == channel and plan["status"] == "previewed"
    assert re.fullmatch("[0-9a-f]{64}", plan["plan_digest"])
    assert [d["rel_dir"] for d in plan["planned_mkdirs"]] == ["Season 01"]
    siblings = sorted(["ep01_cutB.mkv", "ep01_cutA.srt", "poster.jpg", "tvshow.nfo"])
    assert plan["preserved_siblings"] == [{"parent_cid": "11", "count": 4, "names": siblings}]
    assert [i["file_id"] for i in plan["items"]] == ["1001"]
    pid = plan["plan_id"]
    path = f"{PLANS}/{pid}/execute"
    body = confirmation(plan)
    api(path, "POST", dict(body, plan_digest="0"*64), key, 409, "plan_digest_mismatch")
    assert fixture()["writes"] == []
    # 使用 stdio 确认 HTTP MCP 返回的原始摘要，REST 重放同一次确认。
    result = call_tool(key, "deck_execute_cloud_fileops", stdio=True, plan_id=pid, **body)
    assert result["plan_id"] == pid
    assert api(path, "POST", body, key, 202)["plan_id"] == pid
    final = finished_plan(key, plan)
    assert final["succeeded_count"] == 1 and final["planned_mkdirs"][0]["created_cid"] == "13"
    assert api(path, "POST", body, key, 202)["status"] == "completed"
    status = file_cli(key, "status", "--plan-id", pid, "--items")
    assert status["items"] == final["items"] and status["plan"]["plan_digest"] == plan["plan_digest"]
    detail = call_tool(key, "deck_get_fileops_plan", stdio=True, plan_id=pid)
    assert detail["items"] == status["items"] and not detail["has_more"]
    after = fixture()
    assert after["writes"] == ["mkdir:13", "move:1001", "rename:1001"]
    files = after["files"]
    assert files["13"]["Dir"] and files["13"]["Name"] == "Season 01" and files["13"]["Parent"] == "10"
    assert files["1001"] == dict(before["1001"], Parent="13", Name=name)
    assert {k: v for k, v in files.items() if k not in ("13", "1001")} == {k: v for k, v in before.items() if k != "1001"}
    print(f"[fileops:{channel}] scoped writes, HTTP preview, stdio confirmation, REST replay and sibling isolation OK")


def verify_retry(key, channel):
    items = [rename("2001", "changed.mkv"), rename("2002", "resized.mkv"), rename("2003", "verified.mkv"),
             rename("2004", "occupied.mkv"),
             {"action": "move_and_rename", "file_id": "2005", "target_parent_cid": "13", "target_name": "final.mkv"}]
    before = fixture()["writes"]
    plan = file_cli(key, "preview", "--account-id", ACCOUNT, "--items-file", "/dev/stdin", stdin=json.dumps(items))
    assert plan["channel_planned"] == channel and all(i["status"] == "planned" for i in plan["items"])
    assert [i["checksum_available"] for i in plan["items"][:3]] == [True, False, False]
    assert fixture()["writes"] == before
    fixture("drift")
    pid = plan["plan_id"]
    file_cli(key, "execute", "--plan-id", pid, "--digest", plan["plan_digest"], "--confirm")
    partial = finished_plan(key, plan, "completed_with_issues")
    rows = partial["items"]
    assert [(i["status"], i["reason_code"]) for i in rows[:4]] == [
        ("skipped", "source_changed"), ("skipped", "source_changed"), ("succeeded", ""), ("skipped", "target_name_exists")]
    failed = rows[4]
    assert failed["status"] == "failed" and failed["step_state"] == "moved_pending_rename"
    assert failed["actual_parent_cid"] == "13" and failed["actual_name"] == "two-step.mkv"
    attempted = before + ["rename:2003", "move:2005", "rename:2005"]
    assert fixture()["writes"] == attempted
    file_cli(key, "retry-failed", "--plan-id", pid, "--confirm", "--idempotency-key", "retry-" + pid)
    final = finished_plan(key, plan, "completed_with_issues")
    assert final["items"][:4] == rows[:4]
    assert final["items"][4]["attempts"] == 2 and final["items"][4]["status"] == "succeeded"
    assert (final["succeeded_count"], final["skipped_count"], final["failed_count"]) == (2, 3, 0)
    after = fixture()
    assert after["writes"] == attempted + ["rename:2005"]
    assert after["files"]["2003"]["Name"] == "verified.mkv" and after["files"]["2005"]["Name"] == "final.mkv"
    assert after["files"]["3001"]["Name"] == "occupied.mkv" and after["files"]["3001"]["Size"] == 42
    print(f"[fileops:{channel}] SHA-1/size drift, four-field match, collision, 503 and step-only retry OK")


def verify_recovery(key, organize, channel):
    before = fixture()
    item = {"action": "recycle", "file_id": "2006"}
    locked = preview(key, item)
    fixture("lock")
    preview(key, item, expected=409, code="recycle_bin_password_locked")
    api(f'{PLANS}/{locked["plan_id"]}/execute', "POST", confirmation(locked), key, 202)
    failed = finished_plan(key, locked, "failed")
    assert failed["items"][0]["reason_code"] == "recycle_bin_password_locked"
    assert fixture()["writes"] == before["writes"]

    fixture("unlock")
    plan = preview(key, item)
    assert plan["recycle_count"] == 1 and plan["channel_planned"] == channel
    pid = plan["plan_id"]
    path = f"{PLANS}/{pid}/execute"
    body = confirmation(plan)
    api(path, "POST", dict(body, expected_recycle_count=2), key, 409, "recycle_confirmation_required")
    assert fixture()["writes"] == before["writes"]
    api(path, "POST", body, key, 202)
    final = finished_plan(key, plan)
    row = final["items"][0]
    assert row["recycle_item_id"] == "8001" and row["recovery_hint"]["instructions"]
    assert row["recovery_hint"]["parent_cid"] == "12" and "2006" not in fixture()["files"]
    revert = f'{PLANS}/{pid}/items/{row["item_id"]}/revert'
    assert row["recovery_hint"]["revert_endpoint"] == "/api/v1" + revert
    api(revert, "POST", key=organize, expected=403, code="insufficient_scope")
    restored = file_cli(key, "revert", "--plan-id", pid, "--item-id", row["item_id"], "--confirm")
    assert restored["status"] == "reverted" and restored["actual_parent_cid"] == "12"
    after = fixture()
    assert after["writes"] == before["writes"] + ["recycle:2006", "revert:8001"]
    assert after["files"] == before["files"]
    print(f"[fileops:{channel}] locked bin rejected at preview and execution, confirmed recycle and single revert OK")


def verify_fileops():
    assert verify_capabilities()["fileops_enabled"] is True
    if mode.endswith("-post-restart"):
        with open(state_file) as f:
            pid = json.load(f)["paused"]
        assert api(PLANS + "/" + pid)["status"] == "paused_risk"
        assert api(POLICY)["enabled"] and api("/diagnostics/export")["fileops"]["summary"]["reverted_count"] == 2
        print("[fileops] policy, recovery and paused plan persisted")
        return

    # 仅为内部网桥中的回环模拟调整节流时间，仍通过真实的账号级风控守卫。
    api("/settings", "PATCH", {"risk_requests_per_second": 20, "risk_burst": 20,
                                "default_file_interval_ms": 1, "default_jitter_ms": 0})
    organize, recycle = cloud_key("cloud_organize"), cloud_key("cloud_recycle")
    verify_cloud_tools(organize, READ_TOOLS | ORGANIZE_TOOLS)
    verify_cloud_tools(recycle, READ_TOOLS | CLOUD_TOOLS)
    preview(organize, rename("1001", "new.mkv"), expected=403, code="policy_disabled")
    api(POLICY, "PUT", {"enabled": True, "allowed_root_cids": ["10", "90"], "allow_recycle": True,
                        "allowed_actions": ["mkdir", "move", "rename", "move_and_rename"]})
    for channel, routing in (("cookie", "cookie_only"), ("openapi", "openapi_preferred")):
        api("/accounts/" + ACCOUNT + "/routing", "PUT", {"routing_mode": routing, "allow_cookie_fallback": True})
        fixture(channel)
        verify_boundaries(organize, recycle)
        verify_selection(organize, channel)
        verify_retry(organize, channel)
        verify_recovery(recycle, organize, channel)

    # 保持两个通道都已配置，OpenAPI 限流后禁止切换 Cookie 或继续处理下一项。
    plan = preview(organize, rename("2007", "limited.mkv"), rename("2006", "later.mkv"))
    before = fixture()
    pid = plan["plan_id"]
    api(f"{PLANS}/{pid}/execute", "POST", confirmation(plan), organize, 202)
    paused = finished_plan(organize, plan, "paused_risk")
    assert paused["items"][0]["reason_code"] == "risk_circuit_open" and paused["items"][1]["attempts"] == 0
    after = fixture()
    assert after["writes"] == before["writes"] + ["rename:2007"] and after["files"] == before["files"]
    preview(organize, rename("2006", "again.mkv"), expected=429, code="risk_circuit_open")
    assert fixture()["requests"] == after["requests"]

    diag = api("/diagnostics/export")
    assert diag["sanitized"] and diag["accounts"][0]["risk_paused"]
    assert set(diag["fileops"]) == {"enabled", "summary", "total_plans", "running_plans", "interrupted_plans"}
    assert diag["fileops"]["summary"]["reverted_count"] == 2
    check_redaction(diag, [organize, recycle, admin_pass, "at-v01-fixture", "rt-v01-fixture", "cid_v01_fixture",
                           "seid_v01_fixture", "10086_A1_1", source_dir, host_source_dir, plan["plan_digest"],
                           confirmation(plan)["idempotency_key"], "ep01_cutA", "Season 01", "recover.mkv", "two-step.mkv",
                           "recycle_item_id", "recovery_hint", "allowed_root_cids"])
    with open(state_file, "x") as f:
        json.dump({"paused": pid}, f)
    print("[fileops] 429 opened account circuit without fallback, redacted diagnostics OK")


before_tree = snapshot_host_tree(host_source_dir)
verify_health_and_webui()

if mode in ("upgrade-v03", "upgrade-v03-post-restart", "fileops", "fileops-post-restart"):
    api("/auth/login", "POST", {"username": admin_user, "password": admin_pass})
    if mode.startswith("upgrade-"):
        verify_upgrade_v03()
    else:
        verify_fileops()
    assert snapshot_host_tree(host_source_dir) == before_tree
    sys.exit(0)

if mode in ("upgrade-v02-unmounted", "upgrade-v02-system", "upgrade-v02-readonly", "upgrade-v02-denied", "upgrade-v02-alias"):
    api("/auth/login", "POST", {"username": admin_user, "password": admin_pass})
    storage = api("/modules/download/storage-status")
    assert storage == verify_capabilities()["download_storage"] == api("/modules/download/summary")["storage"]
    assert storage["configured"] and not storage["enabled"] and storage["reason"]
    assert storage["mount_status"] == ("ro" if mode == "upgrade-v02-readonly" else "unknown")
    status, code = 409, "download_dir_unavailable"
    if mode == "upgrade-v02-readonly":
        code = "download_dir_read_only"
    elif mode == "upgrade-v02-alias":
        assert not storage["isolated"]
        assert api("/modules/sync/jobs")["items"][0]["source_mount"]["status"] == "ro"
        status, code = 400, "path_isolation_violation"
    path = "/modules/download/tasks"
    before = api(path)
    task_id = next(t["id"] for t in before["items"] if t["resumable"])
    task = {"source_type": "file", "account_id": "acc-v01", "pick_code": "pc-v01-match", "file_name": "review.txt"}
    create = api(path, "POST", task, expected=status, code=code)
    resume = api(f"{path}/{task_id}/resume", "POST", expected=status, code=code)
    check_redaction([storage, create, resume], ["volume-check", "/dev/shm", "/downloads", source_dir, host_source_dir])
    assert api(path) == before
    assert snapshot_host_tree(host_source_dir) == before_tree
    print(f"[smoke:{mode}] disabled with redacted reason, create and resume rejected, queue unchanged")
    sys.exit(0)

# ==============================================================================
# MODE: post-restart (cold-start container restarted)
# ==============================================================================
if mode == "post-restart":
    st, _, body = req_raw("GET", "/api/v1/auth/status", use_cookies=False)
    assert st == 200
    auth_st = json.loads(body.decode("utf-8"))
    assert auth_st.get("initialized") is True, f"expected initialized=true after restart: {auth_st}"

    st, _, body = req_raw("POST", "/api/v1/auth/login", {"username": admin_user, "password": admin_pass})
    assert st == 200, f"login after restart failed: {st} {body!r}"

    verify_capabilities()
    verify_v03_restart()

    st, _, body = req_raw("GET", "/api/v1/modules/sync/jobs")
    assert st == 200
    jobs = json.loads(body.decode("utf-8")).get("items", [])
    assert len(jobs) == 1, f"expected 1 persisted sync job after restart, got {len(jobs)}"
    job = jobs[0]
    if expect_mount != "any":
        assert job["source_mount"]["status"] == expect_mount, f"unexpected mount status after restart: {job['source_mount']}"

    st, _, body = req_raw("GET", "/api/v1/modules/insights/patrols")
    assert st == 200, f"GET patrols after restart failed: {st} {body!r}"
    patrols = json.loads(body.decode("utf-8")).get("items", [])
    assert len(patrols) == 1, f"expected 1 persisted patrol after restart, got {len(patrols)}: {patrols}"
    patrol = patrols[0]
    assert patrol["name"] == "Smoke Persisted Patrol", f"unexpected persisted patrol: {patrol}"
    assert patrol["schedule_cron"] == "0 3 * * 1", f"unexpected persisted patrol cron: {patrol}"
    if expect_mount != "any":
        assert patrol["source_mount"]["status"] == expect_mount, f"unexpected patrol mount status after restart: {patrol['source_mount']}"

    st, _, body = req_raw("GET", "/api/v1/modules/insights/naming/audits")
    assert st == 200 and len(json.loads(body.decode("utf-8")).get("items", [])) >= 1, "expected persisted naming audit"
    st, _, body = req_raw("GET", "/api/v1/modules/insights/compares")
    assert st == 200 and len(json.loads(body.decode("utf-8")).get("items", [])) >= 1, "expected persisted compare run"
    st, _, _ = req_raw("GET", "/api/v1/modules/insights/summary")
    assert st == 200, f"GET insights summary after restart failed: {st}"

    if before_tree is not None:
        after_tree = snapshot_host_tree(host_source_dir)
        assert before_tree == after_tree, "source directory mutated during post-restart verification"

    print(
        f"[smoke:{mode}] restart recovery OK "
        f"(initialized=true, sync_jobs=1, patrols=1, mount={job['source_mount']['status']})"
    )
    sys.exit(0)

# ==============================================================================
# MODE: upgrade-v01 / upgrade-v02 -> v0.4
# ==============================================================================
if mode in ("upgrade-v01", "upgrade-v02"):
    st, _, body = req_raw("GET", "/api/v1/auth/status", use_cookies=False)
    assert st == 200
    auth_st = json.loads(body.decode("utf-8"))
    assert auth_st.get("initialized") is True, f"expected v0.1 admin preserved (initialized=true): {auth_st}"

    st, _, body = req_raw("POST", "/api/v1/auth/login", {"username": admin_user, "password": admin_pass})
    assert st == 200, f"v0.1 admin login after upgrade failed: {st} {body!r}"

    verify_capabilities()

    # Verify v0.1 accounts & decrypted credentials metadata survived 100% intact
    st, _, body = req_raw("GET", "/api/v1/accounts")
    assert st == 200, f"GET /api/v1/accounts failed: {st} {body!r}"
    acc_items = json.loads(body.decode("utf-8")).get("items", [])
    acc_by_id = {a["id"]: a for a in acc_items}
    assert "acc-v01" in acc_by_id, f"v0.1 account acc-v01 missing after upgrade: {acc_items}"
    acc = acc_by_id["acc-v01"]
    assert acc["name"] == "V01 Family NAS", acc
    assert acc["openapi"]["configured"] is True and acc["openapi"]["token_version"] == 3, acc["openapi"]
    assert acc["cookie"]["configured"] is True and acc["cookie"]["client_channel"] == "alipaymini", acc["cookie"]
    assert acc["space_total"] == 1000000000 and acc["space_used"] == 250000000, acc

    # Verify v0.1 sync job & local_file_index survived 100% intact
    st, _, body = req_raw("GET", "/api/v1/modules/sync/jobs")
    assert st == 200
    jobs = json.loads(body.decode("utf-8")).get("items", [])
    assert len(jobs) == 1 and jobs[0]["id"] == "job-v01" and jobs[0]["name"] == "V01 Photos Backup", jobs
    if expect_mount != "any":
        assert jobs[0]["source_mount"]["status"] == expect_mount, jobs[0]["source_mount"]

    st, _, body = req_raw("GET", "/api/v1/modules/sync/jobs/job-v01/files")
    assert st == 200
    files_page = json.loads(body.decode("utf-8"))
    assert files_page["total"] == 1 and files_page["items"][0]["rel_path"] == "sample.txt", files_page
    assert files_page["items"][0]["sync_state"] == "synced" and files_page["items"][0]["remote_file_id"] == "rf-v01-match", files_page

    # Verify v0.1 encrypted notification channel & global settings survived 100% intact
    st, _, body = req_raw("GET", "/api/v1/modules/notify/channels")
    assert st == 200
    channels = json.loads(body.decode("utf-8")).get("items", [])
    assert len(channels) == 1 and channels[0]["name"] == "V01 Webhook Alert" and channels[0]["has_secret"] is True, channels

    st, _, body = req_raw("GET", "/api/v1/settings")
    assert st == 200 and json.loads(body.decode("utf-8"))["settings"]["theme"] == "dark"
    print(f"[smoke:{mode}] v0.1 data lossless preservation OK (admin, account+creds, sync_job, local_file_index, notify, settings)")

    # Verify v0.2 insights directly reads migrated v0.1 remote_tree_cache (zero network traffic)
    st_res = verify_storage_endpoints("acc-v01")
    ov = st_res["overview"]
    assert ov["total_files"] == 4 and ov["total_dirs"] == 1, f"unexpected migrated storage overview: {ov}"
    assert ov["duplicate_groups"] == 1 and ov["duplicate_files"] == 2 and ov["reclaimable_bytes"] == 1048576, ov
    dups = st_res["duplicates"]
    assert dups["total_groups"] == 1 and dups["total_reclaimable_bytes"] == 1048576, dups
    dup_names = sorted(c["name"] for c in dups["groups"][0]["copies"])
    assert dup_names == ["video_a.mp4", "video_b.mp4"], dup_names
    dir_names = [d["name"] for d in st_res["top_dirs"]["dirs"]]
    assert "Archive" in dir_names, st_res["top_dirs"]
    temp_by_key = {b["bucket"]: b["file_count"] for b in st_res["temperature"]["buckets"]}
    assert temp_by_key.get("archive_3y_plus", 0) >= 1, st_res["temperature"]
    print(f"[smoke:{mode}] v0.2 storage insights over migrated v0.1 remote_tree_cache OK (files=4, dup_groups=1, reclaimable=1MiB)")

    if mode == "upgrade-v02":
        verify_v02_fixture()
    verify_v03("acc-v01")

    # Verify v0.2 remote_snapshot naming audit over migrated v0.1 remote_tree_cache
    st, _, body = req_raw("POST", "/api/v1/modules/insights/naming/audits", {
        "source_type": "remote_snapshot",
        "account_id": "acc-v01",
        "remote_cid": "0",
    })
    assert st == 202, f"start remote naming audit failed: {st} {body!r}"
    remote_audit_id = json.loads(body.decode("utf-8"))["run"]["id"]

    def poll_remote_audit():
        rs, _, rb = req_raw("GET", f"/api/v1/modules/insights/naming/audits/{remote_audit_id}")
        if rs != 200:
            return False, (rs, rb)
        run = json.loads(rb.decode("utf-8"))["run"]
        return run["status"] in ("completed", "failed", "cancelled"), run

    remote_audit = wait_until("migrated remote naming audit completion", poll_remote_audit)
    assert remote_audit["status"] == "completed", remote_audit
    assert remote_audit["issue_count"] >= 1 and remote_audit["fixable_count"] == 0, remote_audit

    # Cloud read-only redline: remote_snapshot audit must reject fix-script export with 400 fix_script_local_only
    st, _, body = req_raw("GET", f"/api/v1/modules/insights/naming/audits/{remote_audit_id}/fix-script")
    assert st == 400 and "fix_script_local_only" in body.decode("utf-8"), f"expected 400 fix_script_local_only, got {st} {body!r}"

    # Verify v0.2 offline compare linking v0.1 sync_job_id matches migrated sample.txt via SHA-1
    st, _, body = req_raw("POST", "/api/v1/modules/insights/compares", {
        "account_id": "acc-v01",
        "sync_job_id": "job-v01",
        "remote_cid": "0",
        "verify_sha1": True,
    })
    assert st == 202, f"start compare on upgraded db failed: {st} {body!r}"
    cmp_id = json.loads(body.decode("utf-8"))["run"]["id"]

    def poll_upgrade_cmp():
        rs, _, rb = req_raw("GET", f"/api/v1/modules/insights/compares/{cmp_id}")
        if rs != 200:
            return False, (rs, rb)
        run = json.loads(rb.decode("utf-8"))["run"]
        return run["status"] in ("completed", "failed", "cancelled"), run

    cmp_run = wait_until("upgraded compare completion", poll_upgrade_cmp)
    assert cmp_run["status"] == "completed", cmp_run
    assert cmp_run["matched_count"] == 1 and cmp_run["remote_only_count"] == 3, cmp_run
    if expect_mount == "ro":
        assert cmp_run["source_mount_status"] == "ro" and cmp_run["source_writable_warning"] is False, cmp_run
    print(f"[smoke:{mode}] v0.2 naming audit & offline compare over migrated v0.1 cache OK (matched=1, remote_only=3)")

    # Verify redacted diagnostics export after upgrade
    st, _, body = req_raw("GET", "/api/v1/diagnostics/export")
    assert st == 200
    diag_text = body.decode("utf-8")
    diag = json.loads(diag_text)
    assert diag.get("sanitized") is True and diag["db"]["schema_version"] == 4
    for secret in (
        source_dir,
        host_source_dir,
        "987654321",
        admin_pass,
        "v01-smoke-hook-secret",
        "v01-hmac-signing-secret",
        "seid_v01_fixture",
        "at-v01-fixture",
        "rt-v01-fixture",
        "legacy trailing .txt",
    ):
        if secret:
            assert secret not in diag_text, "sensitive literal leaked into upgraded diagnostics!"

    if before_tree is not None:
        after_tree = snapshot_host_tree(host_source_dir)
        assert before_tree == after_tree, "source directory mutated during upgrade smoke test"

    print(f"[smoke:{mode}] v0.4 UPGRADE SMOKE ASSERTIONS PASSED.")
    sys.exit(0)

# ==============================================================================
# MODE: upgrade-v01-post-restart (upgraded container restarted)
# ==============================================================================
if mode in ("upgrade-v01-post-restart", "upgrade-v02-post-restart"):
    st, _, body = req_raw("GET", "/api/v1/auth/status", use_cookies=False)
    assert st == 200 and json.loads(body.decode("utf-8")).get("initialized") is True
    st, _, body = req_raw("POST", "/api/v1/auth/login", {"username": admin_user, "password": admin_pass})
    assert st == 200, f"login after upgrade restart failed: {st} {body!r}"
    verify_capabilities()
    verify_v03_restart()
    if mode == "upgrade-v02-post-restart":
        verify_v02_fixture()

    st_res = verify_storage_endpoints("acc-v01")
    assert st_res["overview"]["total_files"] == 4 and st_res["overview"]["duplicate_groups"] == 1, st_res["overview"]
    st, _, body = req_raw("GET", "/api/v1/modules/insights/naming/audits?account_id=acc-v01")
    assert st == 200 and len(json.loads(body.decode("utf-8")).get("items", [])) >= 1
    st, _, body = req_raw("GET", "/api/v1/modules/insights/compares?account_id=acc-v01")
    assert st == 200 and len(json.loads(body.decode("utf-8")).get("items", [])) >= 1

    if before_tree is not None:
        after_tree = snapshot_host_tree(host_source_dir)
        assert before_tree == after_tree, "source directory mutated during upgrade-post-restart"

    print(f"[smoke:{mode}] v0.4 upgraded restart recovery OK.")
    sys.exit(0)

# ==============================================================================
# MODE: full / downloads (fresh v0.4 cold-start end-to-end smoke)
# ==============================================================================
assert mode in ("full", "downloads"), f"unsupported mode: {mode}"

# 4. First-time admin setup -> logout -> login
st, _, body = req_raw("GET", "/api/v1/auth/status", use_cookies=False)
assert st == 200
auth_st = json.loads(body.decode("utf-8"))
assert auth_st.get("initialized") is False, f"expected fresh uninitialized state: {auth_st}"

st, _, body = req_raw("POST", "/api/v1/auth/setup", {"username": admin_user, "password": admin_pass})
assert st == 201, f"setup failed: {st} {body!r}"
st, _, _ = req_raw("POST", "/api/v1/auth/logout")
assert st == 200, f"logout failed: {st}"
st, _, body = req_raw("POST", "/api/v1/auth/login", {"username": admin_user, "password": admin_pass})
assert st == 200, f"login failed: {st} {body!r}"

# 5. Authenticated capabilities check (modules + capabilities)
caps = verify_capabilities()
print(f"[smoke:{mode}] admin setup/login & capabilities OK (modules={[m['id'] for m in caps['modules']]}, caps={caps['capabilities']})")

# 6. Create mock 115 account (with synthetic AppID to verify redaction later)
synthetic_app_id = "987654321"
st, _, body = req_raw("POST", "/api/v1/accounts", {
    "name": "Smoke Demo Account",
    "app_id": synthetic_app_id,
    "routing_mode": "openapi_preferred",
    "allow_cookie_fallback": True,
})
assert st == 201, f"create account failed: {st} {body!r}"
account_id = json.loads(body.decode("utf-8"))["account"]["id"]

# 7. Probe source mount status (:ro check with zero writes)
st, _, body = req_raw("POST", "/api/v1/modules/sync/probe-source", {"path": source_dir})
assert st == 200, f"probe-source failed: {st} {body!r}"
probe = json.loads(body.decode("utf-8"))
assert probe.get("exists") is True and probe.get("is_dir") is True, f"source dir not found: {probe}"
if expect_mount == "ro":
    assert probe.get("status") == "ro" and probe.get("read_only") is True and probe.get("source_writable_warning") is False, f"expected :ro mount status, got {probe}"
elif expect_mount == "rw":
    assert probe.get("status") == "rw" and probe.get("source_writable_warning") is True, f"expected rw mount status, got {probe}"
print(f"[smoke:{mode}] source mount probe OK (status={probe.get('status')}, read_only={probe.get('read_only')}, warning={probe.get('source_writable_warning')})")

# 8. Reject overwrite conflict policy & create valid skip_and_record sync job
st, _, _ = req_raw("POST", "/api/v1/modules/sync/jobs", {
    "account_id": account_id,
    "name": "Disallowed Overwrite Job",
    "local_root": source_dir,
    "conflict_policy": "overwrite",
})
assert st == 400, f"expected 400 rejecting overwrite conflict_policy, got {st}"

st, _, body = req_raw("POST", "/api/v1/modules/sync/jobs", {
    "account_id": account_id,
    "name": "Smoke ReadOnly Sync",
    "local_root": source_dir,
    "remote_cid": "0",
    "concurrency": 1,
    "conflict_policy": "skip_and_record",
})
assert st == 201, f"create sync job failed: {st} {body!r}"
job = json.loads(body.decode("utf-8"))["job"]
assert job["conflict_policy"] == "skip_and_record"
if expect_mount == "ro":
    assert job["source_mount"]["status"] == "ro" and job["source_writable_warning"] is False, job["source_mount"]
print(f"[smoke:{mode}] sync job created OK (id={job['id']}, conflict_policy={job['conflict_policy']}, mount={job['source_mount']['status']})")

# 9. v0.2 Local Naming Deep Audit (:ro) + POSIX Fix Script Preview & Download
st, _, body = req_raw("POST", "/api/v1/modules/insights/naming/audits", {
    "source_type": "local",
    "account_id": account_id,
    "local_root": source_dir,
})
assert st == 202, f"start local naming audit failed: {st} {body!r}"
naming_audit_id = json.loads(body.decode("utf-8"))["run"]["id"]


def poll_local_naming():
    rs, _, rb = req_raw("GET", f"/api/v1/modules/insights/naming/audits/{naming_audit_id}")
    if rs != 200:
        return False, (rs, rb)
    run = json.loads(rb.decode("utf-8"))["run"]
    return run["status"] in ("completed", "failed", "cancelled"), run


naming_run = wait_until("local naming audit completion", poll_local_naming)
assert naming_run["status"] == "completed", f"local naming audit did not complete: {naming_run}"
assert naming_run["scanned_entries"] >= 1, naming_run
if expect_mount == "ro":
    assert naming_run["source_mount_status"] == "ro" and naming_run["source_writable_warning"] is False, naming_run
if expect_naming_issues > 0:
    assert naming_run["issue_count"] >= expect_naming_issues, f"expected >= {expect_naming_issues} naming issues, got {naming_run}"
    assert naming_run["fixable_count"] >= 1, f"expected >= 1 fixable naming issue, got {naming_run}"

st, _, body = req_raw("GET", f"/api/v1/modules/insights/naming/audits/{naming_audit_id}/items?page=1&page_size=50")
assert st == 200, f"list naming audit items failed: {st} {body!r}"
naming_items_page = json.loads(body.decode("utf-8"))
if expect_naming_issues > 0:
    assert naming_items_page["total"] >= expect_naming_issues, naming_items_page

st, _, body = req_raw("GET", f"/api/v1/modules/insights/naming/audits/{naming_audit_id}/fix-script?preview=1")
assert st == 200, f"preview fix script failed: {st} {body!r}"
preview_text = body.decode("utf-8")
preview_obj = json.loads(preview_text)
assert "DRY_RUN=1" in preview_obj.get("script", ""), preview_obj
assert source_dir not in preview_text, "source_dir leaked into fix-script preview!"
if host_source_dir:
    assert host_source_dir not in preview_text, "host_source_dir leaked into fix-script preview!"
if expect_naming_issues > 0:
    assert preview_obj.get("operations_count", 0) >= 1, preview_obj

st, hdrs, body = req_raw("GET", f"/api/v1/modules/insights/naming/audits/{naming_audit_id}/fix-script")
assert st == 200, f"download fix script failed: {st}"
assert "attachment" in hdrs.get("Content-Disposition", "") and ".sh" in hdrs.get("Content-Disposition", ""), hdrs
assert "text/x-shellscript" in hdrs.get("Content-Type", ""), hdrs
script_text = body.decode("utf-8")
assert script_text.startswith("#!/bin/sh\n") and "DRY_RUN=1" in script_text, script_text[:200]
assert source_dir not in script_text, "source_dir leaked into downloaded fix script!"
if host_source_dir:
    assert host_source_dir not in script_text, "host_source_dir leaked into downloaded fix script!"
print(
    f"[smoke:{mode}] v0.2 local naming audit & POSIX fix-script OK "
    f"(mount={naming_run['source_mount_status']}, issues={naming_run['issue_count']}, ops={preview_obj['operations_count']})"
)

# 10. v0.2 Zero-Traffic Offline Compare & Redacted JSON/CSV Export
st, _, body = req_raw("POST", "/api/v1/modules/insights/compares", {
    "account_id": account_id,
    "local_root": source_dir,
    "remote_cid": "0",
    "verify_sha1": True,
})
assert st == 202, f"start offline compare failed: {st} {body!r}"
compare_id = json.loads(body.decode("utf-8"))["run"]["id"]


def poll_compare():
    rs, _, rb = req_raw("GET", f"/api/v1/modules/insights/compares/{compare_id}")
    if rs != 200:
        return False, (rs, rb)
    run = json.loads(rb.decode("utf-8"))["run"]
    return run["status"] in ("completed", "failed", "cancelled"), run


cmp_run = wait_until("offline compare completion", poll_compare)
assert cmp_run["status"] == "completed", f"offline compare did not complete: {cmp_run}"
assert cmp_run["local_files_scanned"] >= 1 and cmp_run["local_only_count"] >= 1, cmp_run
if expect_mount == "ro":
    assert cmp_run["source_mount_status"] == "ro" and cmp_run["source_writable_warning"] is False, cmp_run

st, _, body = req_raw("GET", f"/api/v1/modules/insights/compares/{compare_id}/items?category=local_only&page=1&page_size=50")
assert st == 200, f"list compare items failed: {st} {body!r}"
cmp_items_page = json.loads(body.decode("utf-8"))
assert cmp_items_page["total"] >= 1, cmp_items_page

st, hdrs, body = req_raw("GET", f"/api/v1/modules/insights/compares/{compare_id}/export?format=json")
assert st == 200 and "attachment" in hdrs.get("Content-Disposition", "") and ".json" in hdrs.get("Content-Disposition", ""), hdrs
cmp_json_text = body.decode("utf-8")
cmp_json = json.loads(cmp_json_text)
assert "meta" in cmp_json and "items" in cmp_json and len(cmp_json["items"]) >= 1
assert source_dir not in cmp_json_text, "source_dir leaked into compare JSON export!"
if host_source_dir:
    assert host_source_dir not in cmp_json_text, "host_source_dir leaked into compare JSON export!"

st, hdrs, body = req_raw("GET", f"/api/v1/modules/insights/compares/{compare_id}/export?format=csv")
assert st == 200 and "text/csv" in hdrs.get("Content-Type", "") and ".csv" in hdrs.get("Content-Disposition", ""), hdrs
cmp_csv_text = body.decode("utf-8")
assert cmp_csv_text.startswith("category,rel_path,"), cmp_csv_text[:120]
assert source_dir not in cmp_csv_text, "source_dir leaked into compare CSV export!"
if host_source_dir:
    assert host_source_dir not in cmp_csv_text, "host_source_dir leaked into compare CSV export!"
print(
    f"[smoke:{mode}] v0.2 offline compare & redacted JSON/CSV export OK "
    f"(local_scanned={cmp_run['local_files_scanned']}, local_only={cmp_run['local_only_count']})"
)

# 11. v0.2 Cloud Storage & Deduplication Read-Only Endpoints
verify_storage_endpoints(account_id)
print(f"[smoke:{mode}] v0.2 read-only storage insights endpoints (overview/duplicates/top-dirs/types/temperature/summary) OK")

# 12. v0.2 Patrol Schedule CRUD (create persisted + create/delete temp; persisted verified after restart)
st, _, body = req_raw("POST", "/api/v1/modules/insights/patrols", {
    "account_id": account_id,
    "name": "Smoke Persisted Patrol",
    "schedule_cron": "0 3 * * 1",
    "local_root": source_dir,
    "run_compare": True,
    "run_naming_audit": True,
    "run_storage_insights": True,
})
assert st == 201, f"create persisted patrol failed: {st} {body!r}"
persisted_patrol = json.loads(body.decode("utf-8"))["patrol"]
persisted_patrol_id = persisted_patrol["id"]
if expect_mount == "ro":
    assert persisted_patrol["source_mount"]["status"] == "ro" and persisted_patrol["source_writable_warning"] is False, persisted_patrol

st, _, body = req_raw("GET", f"/api/v1/modules/insights/patrols/{persisted_patrol_id}")
assert st == 200 and json.loads(body.decode("utf-8"))["patrol"]["id"] == persisted_patrol_id

st, _, body = req_raw("POST", "/api/v1/modules/insights/patrols", {
    "account_id": account_id,
    "name": "Smoke Temp Patrol",
    "schedule_cron": "0 4 * * 2",
    "local_root": source_dir,
})
assert st == 201, f"create temp patrol failed: {st} {body!r}"
temp_patrol_id = json.loads(body.decode("utf-8"))["patrol"]["id"]

st, _, body = req_raw("GET", f"/api/v1/modules/insights/patrols?account_id={urllib.parse.quote(account_id)}")
assert st == 200 and len(json.loads(body.decode("utf-8")).get("items", [])) == 2

st, _, body = req_raw("DELETE", f"/api/v1/modules/insights/patrols/{temp_patrol_id}")
assert st == 200 and json.loads(body.decode("utf-8")).get("ok") is True
st, _, _ = req_raw("GET", f"/api/v1/modules/insights/patrols/{temp_patrol_id}")
assert st == 404, f"expected 404 for deleted patrol, got {st}"
print(f"[smoke:{mode}] v0.2 patrol schedule create/list/get/delete OK (persisted_id={persisted_patrol_id})")

# 13. Verify SSE connectivity handshake
sse_req = urllib.request.Request(f"{base_url}/api/v1/events", method="GET")
with opener.open(sse_req, timeout=10) as sse_resp:
    assert sse_resp.status == 200
    assert "text/event-stream" in sse_resp.headers.get("Content-Type", "")
    ev_line = sse_resp.readline().decode("utf-8").strip()
    data_line = sse_resp.readline().decode("utf-8").strip()
    assert ev_line == "event: connected" and '"connected"' in data_line, f"unexpected SSE handshake: {ev_line!r} {data_line!r}"
print(f"[smoke:{mode}] SSE stream handshake OK ({ev_line})")

verify_v03(account_id)

# 14. Export redacted diagnostics bundle & verify zero leakage (sync + insights)
st, hdrs, body = req_raw("GET", "/api/v1/diagnostics/export")
assert st == 200, f"diagnostics export failed: {st}"
assert "attachment" in hdrs.get("Content-Disposition", ""), f"missing attachment header: {hdrs}"
diag_text = body.decode("utf-8")
diag = json.loads(diag_text)
assert diag.get("sanitized") is True, "diagnostics must report sanitized=true"
assert int(diag.get("db", {}).get("schema_version", 0)) == 4, diag.get("db")
insights_diag = diag.get("insights", {})
assert len(insights_diag.get("patrol_schedules", [])) == 1, insights_diag
assert len(insights_diag.get("recent_compare_runs", [])) >= 1, insights_diag
assert len(insights_diag.get("recent_naming_audits", [])) >= 1, insights_diag
assert source_dir not in diag_text, "local_root leaked into diagnostics export!"
if host_source_dir:
    assert host_source_dir not in diag_text, "host_source_dir leaked into diagnostics export!"
assert synthetic_app_id not in diag_text, "app_id leaked into diagnostics export!"
assert admin_pass not in diag_text, "admin password leaked into diagnostics export!"
print(f"[smoke:{mode}] redacted diagnostics export OK (sanitized=true, insights present, 0 sensitive leaks)")

# 15. Confirm strict zero writes / zero mutations to host source directory
if before_tree is not None:
    after_tree = snapshot_host_tree(host_source_dir)
    assert before_tree == after_tree, f"source directory mutated: {before_tree} -> {after_tree}"
    print(f"[smoke:{mode}] source directory recursive zero-write verification OK ({len(before_tree)} entries unchanged)")

print(f"[smoke:{mode}] ALL E2E SMOKE ASSERTIONS PASSED.")
PYEOF
