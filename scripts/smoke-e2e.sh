#!/usr/bin/env bash
set -euo pipefail

# End-to-end HTTP / WebUI / Auth / Sync :ro / Insights v0.2 / SSE / Redacted Diagnostics
# & v0.1 -> v0.2 Upgrade Compatibility smoke test against a running 115Deck instance
# (single container or embedded binary).
#
# Usage:
#   bash scripts/smoke-e2e.sh \
#     --base-url http://127.0.0.1:18115 \
#     --source-dir /sources/sample \
#     [--expect-mount-status ro|rw|any] \
#     [--host-source-dir /path/to/verify/zero-writes] \
#     [--expect-naming-issues 0] \
#     [--mode full|post-restart|upgrade-v01|upgrade-v01-post-restart]

BASE_URL="http://127.0.0.1:8115"
SOURCE_DIR="/sources/sample"
EXPECT_MOUNT_STATUS="any"
HOST_SOURCE_DIR=""
EXPECT_NAMING_ISSUES="0"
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

if [[ -z "$ADMIN_USER" ]]; then
  if [[ "$MODE" == upgrade-v01* ]]; then
    ADMIN_USER="v01admin"
  else
    ADMIN_USER="smokeadmin"
  fi
fi

if [[ -z "$ADMIN_PASS" ]]; then
  if [[ "$MODE" == upgrade-v01* ]]; then
    ADMIN_PASS="UpgradePass123!"
  else
    ADMIN_PASS="SmokePass123!"
  fi
fi

python3 - "$BASE_URL" "$SOURCE_DIR" "$EXPECT_MOUNT_STATUS" "$HOST_SOURCE_DIR" "$EXPECT_NAMING_ISSUES" "$MODE" "$ADMIN_USER" "$ADMIN_PASS" <<'PYEOF'
import hashlib
import http.cookiejar
import json
import os
import re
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


def req_raw(method: str, path: str, payload=None, use_cookies: bool = True):
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"Content-Type": "application/json"} if payload is not None else {}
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


def verify_health_and_webui(min_schema: int = 3):
    # 1. Public health check: WAL mode + schema_version >= 3 + flock held
    st, _, body = req_raw("GET", "/api/v1/health", use_cookies=False)
    assert st == 200, f"GET /api/v1/health expected 200, got {st}: {body!r}"
    health = json.loads(body.decode("utf-8"))
    assert health.get("status") == "ok", f"unexpected health status: {health}"
    db_info = health.get("db", {})
    assert db_info.get("journal_mode") == "wal", f"expected WAL mode: {health}"
    assert int(db_info.get("schema_version", 0)) >= min_schema, f"expected schema_version >= {min_schema}: {health}"
    assert health.get("lock", {}).get("held") is True, f"expected flock held=true: {health}"
    print(
        f"[smoke:{mode}] health OK (version={health.get('version')}, "
        f"schema={db_info.get('schema_version')}, db=wal, lock=held)"
    )

    # 2. Embedded WebUI root, hashed assets, brand icons, SPA fallback (incl. /insights) & 404 guards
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
    for spa_route in ("/sync", "/insights", "/connections", "/settings"):
        rst, _, rbody = req_raw("GET", spa_route, use_cookies=False)
        assert rst == 200 and "<title>115Deck</title>" in rbody.decode("utf-8"), f"SPA fallback failed for {spa_route}"
    for must_404 in ("/.gitkeep", "/assets/nonexistent.js", "/brand/nonexistent.svg", "/api/v1/nonexistent"):
        nst, _, _ = req_raw("GET", must_404, use_cookies=False)
        assert nst == 404, f"expected 404 for {must_404}, got {nst}"
    print(f"[smoke:{mode}] embedded WebUI & SPA routes (incl. /insights) OK ({len(assets)} assets verified)")

    # 3. Unauthenticated protected endpoints must return 401
    for unauth_path in ("/api/v1/capabilities", "/api/v1/modules/insights/summary"):
        st, _, _ = req_raw("GET", unauth_path, use_cookies=False)
        assert st == 401, f"expected 401 for unauthenticated {unauth_path}, got {st}"


def verify_capabilities():
    st, _, body = req_raw("GET", "/api/v1/capabilities")
    assert st == 200, f"GET /api/v1/capabilities failed: {st} {body!r}"
    caps = json.loads(body.decode("utf-8"))
    mod_ids = sorted(m["id"] for m in caps.get("modules", []))
    assert mod_ids == ["download", "insights", "notify", "offline", "sync"], f"unexpected modules: {caps}"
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


before_tree = snapshot_host_tree(host_source_dir)
verify_health_and_webui(min_schema=3)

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
# MODE: upgrade-v01 (real 001_init.sql v0.1 DB upgraded smoothly to v0.2)
# ==============================================================================
if mode == "upgrade-v01":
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
    assert diag.get("sanitized") is True and diag["db"]["schema_version"] == 3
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
            assert secret not in diag_text, f"sensitive literal {secret!r} leaked into upgraded diagnostics!"

    if before_tree is not None:
        after_tree = snapshot_host_tree(host_source_dir)
        assert before_tree == after_tree, "source directory mutated during upgrade-v01 smoke test"

    print(f"[smoke:{mode}] ALL v0.1 -> v0.2 UPGRADE SMOKE ASSERTIONS PASSED.")
    sys.exit(0)

# ==============================================================================
# MODE: upgrade-v01-post-restart (upgraded container restarted)
# ==============================================================================
if mode == "upgrade-v01-post-restart":
    st, _, body = req_raw("GET", "/api/v1/auth/status", use_cookies=False)
    assert st == 200 and json.loads(body.decode("utf-8")).get("initialized") is True
    st, _, body = req_raw("POST", "/api/v1/auth/login", {"username": admin_user, "password": admin_pass})
    assert st == 200, f"login after upgrade restart failed: {st} {body!r}"
    verify_capabilities()

    st_res = verify_storage_endpoints("acc-v01")
    assert st_res["overview"]["total_files"] == 4 and st_res["overview"]["duplicate_groups"] == 1, st_res["overview"]
    st, _, body = req_raw("GET", "/api/v1/modules/insights/naming/audits?account_id=acc-v01")
    assert st == 200 and len(json.loads(body.decode("utf-8")).get("items", [])) >= 1
    st, _, body = req_raw("GET", "/api/v1/modules/insights/compares?account_id=acc-v01")
    assert st == 200 and len(json.loads(body.decode("utf-8")).get("items", [])) >= 1

    if before_tree is not None:
        after_tree = snapshot_host_tree(host_source_dir)
        assert before_tree == after_tree, "source directory mutated during upgrade-v01-post-restart"

    print(f"[smoke:{mode}] v0.1 -> v0.2 upgraded restart recovery OK.")
    sys.exit(0)

# ==============================================================================
# MODE: full (fresh v0.2 cold-start end-to-end smoke)
# ==============================================================================
assert mode == "full", f"unsupported mode: {mode}"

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

# 14. Export redacted diagnostics bundle & verify zero leakage (sync + insights)
st, hdrs, body = req_raw("GET", "/api/v1/diagnostics/export")
assert st == 200, f"diagnostics export failed: {st}"
assert "attachment" in hdrs.get("Content-Disposition", ""), f"missing attachment header: {hdrs}"
diag_text = body.decode("utf-8")
diag = json.loads(diag_text)
assert diag.get("sanitized") is True, "diagnostics must report sanitized=true"
assert int(diag.get("db", {}).get("schema_version", 0)) >= 3, diag.get("db")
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
