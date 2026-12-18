#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

echo "==> Running public repository hygiene & secret scan..."

python3 - "$ROOT_DIR" <<'PYEOF'
import os
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(sys.argv[1])

SKIP_FILES = {
    "go.sum",
    "web/package-lock.json",
}

SKIP_EXTS = {
    ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico",
    ".woff", ".woff2", ".ttf", ".eot", ".zip", ".gz", ".tar", ".pdf",
}

LOCAL_HOME_UNIX = "/" + "home/"
LOCAL_ROOT_UNIX = "/" + "root/"
LOCAL_USERS_MAC = "/" + "Users/"
LOCAL_USERS_WIN = "C:" + "\\\\" + "Users" + "\\\\"
MENTION_SCHEME = "mention" + "://"

RULES = [
    (
        "private-ipv4-10",
        re.compile(r"(?<![0-9.])10\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?![0-9.])"),
    ),
    (
        "private-ipv4-172",
        re.compile(r"(?<![0-9.])172\.(?:1[6-9]|2\d|3[0-1])\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?![0-9.])"),
    ),
    (
        "private-ipv4-192-168",
        re.compile(r"(?<![0-9.])192\.168\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?![0-9.])"),
    ),
    (
        "cgnat-ipv4-100",
        re.compile(r"(?<![0-9.])100\.(?:6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?![0-9.])"),
    ),
    (
        "private-ipv6-ula",
        re.compile(r"(?<![0-9a-fA-F:])f[cd][0-9a-fA-F]{2}:[0-9a-fA-F:]{2,}(?![0-9a-fA-F:])"),
    ),
    (
        "internal-domain-suffix",
        re.compile(r"\b[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*\.(?:lan|local|internal|corp|home\.arpa|intranet|private)\b", re.IGNORECASE),
    ),
    (
        "local-absolute-path",
        re.compile(
            r"(?:"
            + re.escape(LOCAL_HOME_UNIX)
            + r"|"
            + re.escape(LOCAL_ROOT_UNIX)
            + r"|"
            + re.escape(LOCAL_USERS_MAC)
            + r")[A-Za-z0-9._-]+|"
            + LOCAL_USERS_WIN
            + r"[A-Za-z0-9._-]+"
        ),
    ),
    (
        "mention-protocol-link",
        re.compile(re.escape(MENTION_SCHEME) + r"(?:issue|project|doc|member|agent)/"),
    ),
    (
        "private-key-material",
        re.compile(r"-----BEGIN\s+(?:RSA\s+|EC\s+|DSA\s+|OPENSSH\s+|PGP\s+)?PRIVATE\s+KEY-----"),
    ),
    (
        "github-token",
        re.compile(r"\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b|\bgithub_pat_[A-Za-z0-9_]{20,}\b"),
    ),
    (
        "aliyun-access-key",
        re.compile(r"\bLTAI[A-Za-z0-9]{12,}\b"),
    ),
    (
        "feishu-webhook-secret",
        re.compile(
            r"https://open\.(?:feishu\.cn|larksuite\.com)/open-apis/bot/v2/hook/"
            r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}"
        ),
    ),
    (
        "jwt-token",
        re.compile(r"\beyJ[A-Za-z0-9_-]{12,}\.eyJ[A-Za-z0-9_-]{12,}\.[A-Za-z0-9_-]{12,}\b"),
    ),
    (
        "hardcoded-115-cookie",
        re.compile(r"\bUID=[0-9]+_[A-Za-z0-9]+;\s*CID=[0-9a-fA-F]{16,};\s*SEID=[0-9a-fA-F]{16,}"),
    ),
    (
        "hardcoded-master-key",
        re.compile(r"DECK_MASTER_KEY\s*[:=]\s*[\"']?[0-9a-fA-F]{64}[\"']?"),
    ),
]

# 检测非测试源码/文档中疑似真实凭据片段与真实 NAS 底层卷路径
NON_TEST_RULES = [
    (
        "hardcoded-115deck-api-key",
        re.compile(r"dk_live_[A-Za-z0-9_-]{20,}"),
    ),
    (
        "hardcoded-115-cookie-fragment",
        re.compile(r"\b(?:SEID|CID)=[0-9a-fA-F]{32,}\b"),
    ),
    (
        "hardcoded-oauth-token",
        re.compile(r"""(?i)\b(?:refresh_token|access_token)\b\s*(?::=|=|:)\s*["'][A-Za-z0-9._~+/-]{32,}["']"""),
    ),
    (
        "real-nas-volume-path",
        re.compile(r"/(?:share/CACHEDEV\d+_DATA|volume\d+/homes)/"),
    ),
]

# 检测非测试 Go/TS 源码中疑似硬编码的公共/默认 115 AppID 常量赋值
HARDCODED_APPID_PATTERN = re.compile(
    r"""(?i)\b(?:default|public|builtin|fallback|hardcoded)?[_-]?app[_-]?id\b\s*(?::=|=|:)\s*["']\d{6,12}["']"""
)

# 可选运行时扩展禁词正则（便于私下/CI 环境按需注入，不将私有模式写入公开仓库）
EXTRA_DENY_ENV = os.environ.get("HYGIENE_EXTRA_DENY_REGEX", "").strip()
EXTRA_DENY_PATTERN = re.compile(EXTRA_DENY_ENV) if EXTRA_DENY_ENV else None

# 允许 AGENTS.md / docs/design.md 在文档中声明禁止的 RFC 1918 / CGNAT CIDR 网段规范
CIDR_DOC_ALLOW = re.compile(
    r"\b(?:"
    + "10" + r"\.0\.0\.0/8|"
    + "172" + r"\.16\.0\.0/12|"
    + "192" + r"\.168\.0\.0/16|"
    + "100" + r"\.64\.0\.0/10)\b"
)


def is_test_file(rel: str) -> bool:
    return rel.endswith(("_test.go", ".test.ts", ".test.tsx", ".spec.ts", ".spec.tsx"))


def is_runtime_source(rel: str) -> bool:
    if is_test_file(rel):
        return False
    return rel.endswith((".go", ".ts", ".tsx", ".js", ".jsx"))


def list_candidate_files() -> list[Path]:
    files: set[str] = set()
    for args in (
        ["git", "ls-files", "-z"],
        ["git", "ls-files", "--others", "--exclude-standard", "-z"],
    ):
        res = subprocess.run(args, cwd=ROOT, check=True, capture_output=True)
        for item in res.stdout.decode("utf-8", errors="ignore").split("\0"):
            if item:
                files.add(item)
    return [ROOT / rel for rel in sorted(files)]


violations: list[str] = []
scanned = 0

for path in list_candidate_files():
    if not path.is_file():
        continue
    rel = path.relative_to(ROOT).as_posix()
    if rel in SKIP_FILES or path.suffix.lower() in SKIP_EXTS:
        continue
    raw = path.read_bytes()
    if b"\x00" in raw[:4096]:
        continue

    scanned += 1
    text = raw.decode("utf-8", errors="ignore")
    check_appid = is_runtime_source(rel)
    check_non_test = not is_test_file(rel) and rel != "scripts/check-hygiene.sh"
    for lineno, line in enumerate(text.splitlines(), start=1):
        for rule_name, pattern in RULES:
            for match in pattern.finditer(line):
                matched = match.group(0)
                if rule_name.startswith(("private-ipv4-", "cgnat-ipv4-")):
                    if rel in {"AGENTS.md", "docs/design.md"} and CIDR_DOC_ALLOW.search(line):
                        continue
                violations.append(f"{rel}:{lineno}: [{rule_name}] matched {matched!r}")
        if check_non_test:
            for rule_name, pattern in NON_TEST_RULES:
                for match in pattern.finditer(line):
                    # 失败日志仅报告位置和规则，避免 CI 二次泄露凭据。
                    violations.append(f"{rel}:{lineno}: [{rule_name}]")
        if check_appid:
            for match in HARDCODED_APPID_PATTERN.finditer(line):
                violations.append(f"{rel}:{lineno}: [hardcoded-appid-literal] matched {match.group(0)!r}")
        if EXTRA_DENY_PATTERN is not None:
            for match in EXTRA_DENY_PATTERN.finditer(line):
                violations.append(f"{rel}:{lineno}: [extra-deny-regex] matched {match.group(0)!r}")

print(f"Scanned files: {scanned}")
if violations:
    print("Public repo hygiene check FAILED:", file=sys.stderr)
    for v in violations:
        print(f"  - {v}", file=sys.stderr)
    sys.exit(1)

print("Public repo hygiene check PASSED (0 violations).")
PYEOF
