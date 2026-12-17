#!/usr/bin/env bash
set -euo pipefail

# End-to-end HTTP / WebUI / Auth / Sync :ro / SSE / Redacted Diagnostics smoke test
# against a freshly started 115Deck instance (single container or embedded binary).
#
# Usage:
#   bash scripts/smoke-e2e.sh \
#     --base-url http://127.0.0.1:18115 \
#     --source-dir /sources/sample \
#     [--expect-mount-status ro|rw|any] \
#     [--host-source-dir /path/to/verify/zero-writes] \
#     [--mode full|post-restart]

BASE_URL="http://127.0.0.1:8115"
SOURCE_DIR="/sources/sample"
EXPECT_MOUNT_STATUS="any"
HOST_SOURCE_DIR=""
MODE="full"
ADMIN_USER="smokeadmin"
ADMIN_PASS="SmokePass123!"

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
    --mode)
      MODE="$2"
      shift 2
      ;;
    *)
      echo "Unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

python3 - "$BASE_URL" "$SOURCE_DIR" "$EXPECT_MOUNT_STATUS" "$HOST_SOURCE_DIR" "$MODE" "$ADMIN_USER" "$ADMIN_PASS" <<'PYEOF'
import http.cookiejar
import json
import os
import re
import sys
import urllib.error
import urllib.request

base_url, source_dir, expect_mount, host_source_dir, mode, admin_user, admin_pass = sys.argv[1:8]
base_url = base_url.rstrip("/")

cj = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(cj))


def req_raw(method: str, path: str, payload=None, use_cookies: bool = True):
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"Content-Type": "application/json"} if payload is not None else {}
    request = urllib.request.Request(f"{base_url}{path}", data=data, headers=headers, method=method)
    client = opener if use_cookies else urllib.request.build_opener()
    try:
        with client.open(request, timeout=10) as resp:
            return resp.status, resp.headers, resp.read()
    except urllib.error.HTTPError as err:
        return err.code, err.headers, err.read()


# 1. Public health check: WAL mode + flock held
st, _, body = req_raw("GET", "/api/v1/health", use_cookies=False)
assert st == 200, f"GET /api/v1/health expected 200, got {st}: {body!r}"
health = json.loads(body.decode("utf-8"))
assert health.get("status") == "ok", f"unexpected health status: {health}"
assert health.get("db", {}).get("journal_mode") == "wal", f"expected WAL mode: {health}"
assert health.get("lock", {}).get("held") is True, f"expected flock held=true: {health}"
print(f"[smoke:{mode}] health OK (version={health.get('version')}, db=wal, lock=held)")

# 2. Embedded WebUI root, hashed assets, brand icons, SPA fallback & 404 guards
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
for spa_route in ("/sync", "/connections", "/settings"):
    rst, _, rbody = req_raw("GET", spa_route, use_cookies=False)
    assert rst == 200 and "<title>115Deck</title>" in rbody.decode("utf-8"), f"SPA fallback failed for {spa_route}"
for must_404 in ("/.gitkeep", "/assets/nonexistent.js", "/brand/nonexistent.svg", "/api/v1/nonexistent"):
    nst, _, _ = req_raw("GET", must_404, use_cookies=False)
    assert nst == 404, f"expected 404 for {must_404}, got {nst}"
print(f"[smoke:{mode}] embedded WebUI & static assets OK ({len(assets)} assets verified)")

# 3. Unauthenticated capabilities must return 401
st, _, _ = req_raw("GET", "/api/v1/capabilities", use_cookies=False)
assert st == 401, f"expected 401 for unauthenticated /api/v1/capabilities, got {st}"

if mode == "post-restart":
    st, _, body = req_raw("GET", "/api/v1/auth/status", use_cookies=False)
    assert st == 200
    auth_st = json.loads(body.decode("utf-8"))
    assert auth_st.get("initialized") is True, f"expected initialized=true after restart: {auth_st}"

    st, _, body = req_raw("POST", "/api/v1/auth/login", {"username": admin_user, "password": admin_pass})
    assert st == 200, f"login after restart failed: {st} {body!r}"

    st, _, body = req_raw("GET", "/api/v1/capabilities")
    assert st == 200
    caps = json.loads(body.decode("utf-8"))
    mod_ids = sorted(m["id"] for m in caps.get("modules", []))
    assert mod_ids == ["insights", "notify", "sync"], f"unexpected modules after restart: {caps}"

    st, _, body = req_raw("GET", "/api/v1/modules/sync/jobs")
    assert st == 200
    jobs = json.loads(body.decode("utf-8")).get("items", [])
    assert len(jobs) == 1, f"expected 1 persisted sync job after restart, got {len(jobs)}"
    job = jobs[0]
    if expect_mount != "any":
        assert job["source_mount"]["status"] == expect_mount, f"unexpected mount status after restart: {job['source_mount']}"
    print(f"[smoke:{mode}] restart recovery OK (initialized=true, jobs=1, mount={job['source_mount']['status']})")
    sys.exit(0)

# Snapshot host source dir before sync job creation to verify zero writes
before_files = sorted(os.listdir(host_source_dir)) if host_source_dir else None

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

# 5. Authenticated capabilities check
st, _, body = req_raw("GET", "/api/v1/capabilities")
assert st == 200, f"GET /api/v1/capabilities failed: {st} {body!r}"
caps = json.loads(body.decode("utf-8"))
mod_ids = sorted(m["id"] for m in caps.get("modules", []))
assert mod_ids == ["insights", "notify", "sync"], f"unexpected modules: {caps}"
print(f"[smoke:{mode}] admin setup/login & capabilities OK (modules={mod_ids})")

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

# 9. Verify SSE connectivity handshake
sse_req = urllib.request.Request(f"{base_url}/api/v1/events", method="GET")
with opener.open(sse_req, timeout=10) as sse_resp:
    assert sse_resp.status == 200
    assert "text/event-stream" in sse_resp.headers.get("Content-Type", "")
    ev_line = sse_resp.readline().decode("utf-8").strip()
    data_line = sse_resp.readline().decode("utf-8").strip()
    assert ev_line == "event: connected" and '"connected"' in data_line, f"unexpected SSE handshake: {ev_line!r} {data_line!r}"
print(f"[smoke:{mode}] SSE stream handshake OK ({ev_line})")

# 10. Export redacted diagnostics bundle & verify zero leakage
st, hdrs, body = req_raw("GET", "/api/v1/diagnostics/export")
assert st == 200, f"diagnostics export failed: {st}"
assert "attachment" in hdrs.get("Content-Disposition", ""), f"missing attachment header: {hdrs}"
diag_text = body.decode("utf-8")
diag = json.loads(diag_text)
assert diag.get("sanitized") is True, "diagnostics must report sanitized=true"
assert source_dir not in diag_text, f"local_root leaked into diagnostics export!"
assert synthetic_app_id not in diag_text, f"app_id leaked into diagnostics export!"
assert admin_pass not in diag_text, f"admin password leaked into diagnostics export!"
print(f"[smoke:{mode}] redacted diagnostics export OK (sanitized=true, 0 sensitive leaks)")

# 11. Confirm zero writes to host source directory
if host_source_dir:
    after_files = sorted(os.listdir(host_source_dir))
    assert before_files == after_files, f"source directory mutated: {before_files} -> {after_files}"
    print(f"[smoke:{mode}] source directory zero-write verification OK")

print(f"[smoke:{mode}] ALL E2E SMOKE ASSERTIONS PASSED.")
PYEOF
