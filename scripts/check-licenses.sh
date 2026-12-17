#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

echo "==> Checking Go & npm dependency licenses against D1 permissive whitelist..."

python3 - "$ROOT_DIR" <<'PYEOF'
import json
import os
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(sys.argv[1])

ALLOWED_SPDX = {
    "Apache-2.0",
    "MIT",
    "BSD-2-Clause",
    "BSD-3-Clause",
    "ISC",
    "0BSD",
    "CC0-1.0",
    "Unlicense",
    "BlueOak-1.0.0",
    "MIT-0",
}

# 仅限前端编译期 devDependencies（不进入 web/dist 运行时产物或容器镜像）的窄口径工具链例外：
# - lightningcss* (MPL-2.0): Vite 6 与 Tailwind CSS v4 必需的编译期 CSS 编译器
# - caniuse-lite (CC-BY-4.0): Babel/Browserslist 编译期浏览器特性数据表
NPM_DEV_ONLY_EXCEPTIONS = {
    "caniuse-lite": {"CC-BY-4.0"},
}
NPM_DEV_ONLY_PREFIX_EXCEPTIONS = (
    ("lightningcss", {"MPL-2.0"}),
)

FORBIDDEN_TEXT_PATTERNS = [
    ("GPL", re.compile(r"GNU\s+GENERAL\s+PUBLIC\s+LICENSE", re.IGNORECASE)),
    ("AGPL", re.compile(r"GNU\s+AFFERO\s+GENERAL\s+PUBLIC\s+LICENSE", re.IGNORECASE)),
    ("LGPL", re.compile(r"GNU\s+LESSER\s+GENERAL\s+PUBLIC\s+LICENSE|GNU\s+LIBRARY\s+GENERAL\s+PUBLIC\s+LICENSE", re.IGNORECASE)),
    ("SSPL", re.compile(r"SERVER\s+SIDE\s+PUBLIC\s+LICENSE", re.IGNORECASE)),
    ("EUPL", re.compile(r"EUROPEAN\s+UNION\s+PUBLIC\s+LICENSE", re.IGNORECASE)),
    ("MPL", re.compile(r"MOZILLA\s+PUBLIC\s+LICENSE", re.IGNORECASE)),
    ("EPL", re.compile(r"ECLIPSE\s+PUBLIC\s+LICENSE", re.IGNORECASE)),
    ("CDDL", re.compile(r"COMMON\s+DEVELOPMENT\s+AND\s+DISTRIBUTION\s+LICENSE", re.IGNORECASE)),
]

FORBIDDEN_SPDX_PREFIXES = (
    "GPL",
    "AGPL",
    "LGPL",
    "SSPL",
    "EUPL",
    "MPL",
    "EPL",
    "CDDL",
    "CPL",
    "GFDL",
    "CC-BY-SA",
    "WTFPL",
)


def classify_license_text(text: str) -> str:
    # 1. 先检查严禁的 Copyleft / 弱 Copyleft 声明。
    for label, pat in FORBIDDEN_TEXT_PATTERNS:
        if pat.search(text):
            return f"FORBIDDEN({label})"

    norm = re.sub(r"\s+", " ", text).strip()
    lower = norm.lower()

    # 2. 正向匹配允许的宽松开源许可证。
    if "apache license" in lower and "version 2.0" in lower:
        return "Apache-2.0"
    if "permission is hereby granted, free of charge, to any person obtaining a copy" in lower and (
        "without restriction" in lower or "deal in the software" in lower
    ):
        return "MIT"
    if "permission to use, copy, modify, and/or distribute this software for any purpose with or without fee is hereby granted" in lower:
        if "the above copyright notice and this permission notice appear in all copies" in lower:
            return "ISC"
        return "0BSD"
    if "permission to use, copy, modify, and distribute this software for any purpose with or without fee is hereby granted" in lower:
        if "the above copyright notice and this permission notice appear in all copies" in lower:
            return "ISC"
    if "redistribution and use in source and binary forms, with or without modification, are permitted provided that the following conditions are met" in lower:
        if "neither the name of" in lower or "names of its contributors" in lower or "name of the copyright holder" in lower or "name of google" in lower:
            return "BSD-3-Clause"
        return "BSD-2-Clause"
    if "this is free and unencumbered software released into the public domain" in lower:
        return "Unlicense"
    if "creative commons" in lower and "cc0 1.0" in lower:
        return "CC0-1.0"
    if "blue oak model license" in lower and "1.0.0" in lower:
        return "BlueOak-1.0.0"
    if "mit no attribution" in lower:
        return "MIT-0"
    if "the mit license (mit)" in lower or "released under the mit license" in lower:
        return "MIT"

    return "UNKNOWN"


def find_go_license_files(mod_dir: Path) -> list[Path]:
    candidates = []
    for entry in sorted(mod_dir.iterdir()):
        if not entry.is_file():
            continue
        upper = entry.name.upper()
        if any(upper.startswith(prefix) for prefix in ("LICENSE", "LICENCE", "COPYING", "UNLICENSE")):
            candidates.append(entry)
    return candidates


def check_go_modules() -> tuple[int, list[str], list[tuple[str, str]]]:
    errors: list[str] = []
    inventory: list[tuple[str, str]] = []
    if not (ROOT / "go.mod").exists():
        return 0, ["go.mod not found"], []

    subprocess.run(["go", "mod", "download"], cwd=ROOT, check=True)
    proc = subprocess.run(
        ["go", "list", "-m", "-json", "all"],
        cwd=ROOT,
        check=True,
        capture_output=True,
        text=True,
    )

    decoder = json.JSONDecoder()
    idx = 0
    raw = proc.stdout
    modules = []
    while idx < len(raw):
        while idx < len(raw) and raw[idx].isspace():
            idx += 1
        if idx >= len(raw):
            break
        obj, end = decoder.raw_decode(raw, idx)
        modules.append(obj)
        idx = end

    checked = 0
    for mod in modules:
        if mod.get("Main"):
            continue
        path = mod.get("Path", "")
        version = mod.get("Version", "")
        inventory.append((path, version))
        mod_dir = mod.get("Dir", "")
        if not mod_dir and path and version:
            dl = subprocess.run(
                ["go", "mod", "download", "-json", f"{path}@{version}"],
                cwd=ROOT,
                capture_output=True,
                text=True,
            )
            if dl.returncode == 0 and dl.stdout.strip():
                try:
                    mod_dir = json.loads(dl.stdout).get("Dir", "")
                except json.JSONDecodeError:
                    mod_dir = ""

        checked += 1
        if not mod_dir or not Path(mod_dir).is_dir():
            errors.append(f"[Go] {path}@{version}: module directory unavailable (UNKNOWN license)")
            continue

        lic_files = find_go_license_files(Path(mod_dir))
        if not lic_files:
            errors.append(f"[Go] {path}@{version}: no LICENSE/COPYING file found (UNKNOWN license)")
            continue

        detected = []
        forbidden_found = []
        for lf in lic_files:
            text = lf.read_text(encoding="utf-8", errors="ignore")
            spdx = classify_license_text(text)
            if spdx.startswith("FORBIDDEN"):
                forbidden_found.append(f"{lf.name}={spdx}")
            elif spdx in ALLOWED_SPDX:
                detected.append(spdx)

        if forbidden_found:
            errors.append(f"[Go] {path}@{version}: forbidden license file detected ({', '.join(forbidden_found)})")
        elif not detected:
            errors.append(f"[Go] {path}@{version}: unrecognized license in {[f.name for f in lic_files]} (UNKNOWN)")

    return checked, errors, inventory


def tokenize_spdx(expr: str) -> list[str]:
    return re.findall(r"\(|\)|\bAND\b|\bOR\b|[^\s()]+", expr)


def evaluate_spdx_expression(expr: str) -> tuple[bool, str]:
    expr = expr.strip()
    if not expr:
        return False, "EMPTY"

    # 规范化常见等价写法
    expr = expr.replace("Apache 2.0", "Apache-2.0")

    tokens = tokenize_spdx(expr)
    pos = 0

    def parse_expr() -> tuple[bool, list[str]]:
        return parse_or()

    def parse_or() -> tuple[bool, list[str]]:
        ok, lics = parse_and()
        while pos < len(tokens) and tokens[pos] == "OR":
            nonlocal_inc()
            r_ok, r_lics = parse_and()
            # OR 表达双许可，仅当至少一条分支满足白名单时放行；同时记录全部子项
            ok = ok or r_ok
            lics = lics + r_lics
        return ok, lics

    def parse_and() -> tuple[bool, list[str]]:
        ok, lics = parse_atom()
        while pos < len(tokens) and tokens[pos] == "AND":
            nonlocal_inc()
            r_ok, r_lics = parse_atom()
            ok = ok and r_ok
            lics = lics + r_lics
        return ok, lics

    def parse_atom() -> tuple[bool, list[str]]:
        nonlocal pos
        if pos >= len(tokens):
            return False, ["INVALID"]
        tok = tokens[pos]
        if tok == "(":
            pos += 1
            res = parse_expr()
            if pos < len(tokens) and tokens[pos] == ")":
                pos += 1
            return res
        pos += 1
        base = tok.rstrip("+")
        if any(base.upper().startswith(p) for p in FORBIDDEN_SPDX_PREFIXES):
            return False, [tok]
        return base in ALLOWED_SPDX, [tok]

    def nonlocal_inc() -> None:
        nonlocal pos
        pos += 1

    ok, found = parse_expr()
    if pos != len(tokens):
        return False, f"PARSE_ERROR({expr})"
    return ok, ", ".join(found)


def is_npm_dev_toolchain_exception(pkg_key: str, meta: dict, lic: str) -> bool:
    if meta.get("dev") is not True:
        return False
    pkg_name = pkg_key.split("node_modules/")[-1]
    if lic in NPM_DEV_ONLY_EXCEPTIONS.get(pkg_name, set()):
        return True
    for prefix, allowed_lics in NPM_DEV_ONLY_PREFIX_EXCEPTIONS:
        if (pkg_name == prefix or pkg_name.startswith(prefix + "-")) and lic in allowed_lics:
            return True
    return False


def check_npm_packages() -> tuple[int, int, int, list[str], list[str], list[tuple[str, str]]]:
    errors: list[str] = []
    dev_exceptions_used: list[str] = []
    inventory: list[tuple[str, str]] = []
    lock_path = ROOT / "web" / "package-lock.json"
    if not lock_path.exists():
        return 0, 0, 0, ["web/package-lock.json not found"], [], []

    data = json.loads(lock_path.read_text(encoding="utf-8"))
    packages = data.get("packages", {})
    if not isinstance(packages, dict):
        return 0, 0, 0, ["web/package-lock.json missing 'packages' map (lockfileVersion 2/3 required)"], [], []

    runtime_checked = 0
    dev_checked = 0
    license_files_scanned = 0
    for pkg_key, meta in sorted(packages.items()):
        if pkg_key == "":
            continue
        if not isinstance(meta, dict):
            continue
        pkg_name = pkg_key.split("node_modules/")[-1]
        pkg_ver = str(meta.get("version", ""))
        inventory.append((pkg_name, pkg_ver))
        if meta.get("dev") is True:
            dev_checked += 1
        else:
            runtime_checked += 1

        lic = meta.get("license")
        if isinstance(lic, dict):
            lic = lic.get("type", "")
        if not lic:
            # 若锁文件未记录，回退读取已安装的 package.json
            pkg_json = ROOT / "web" / pkg_key / "package.json"
            if pkg_json.exists():
                pkg_meta = json.loads(pkg_json.read_text(encoding="utf-8"))
                lic = pkg_meta.get("license", "")
                if isinstance(lic, dict):
                    lic = lic.get("type", "")
                elif not lic and isinstance(pkg_meta.get("licenses"), list):
                    types = [item.get("type", "") for item in pkg_meta["licenses"] if isinstance(item, dict)]
                    lic = " OR ".join(t for t in types if t)

        if not lic or not isinstance(lic, str):
            errors.append(f"[npm] {pkg_key}@{pkg_ver or '?'}: missing/UNKNOWN license")
            continue

        is_dev_exc = False
        ok, detail = evaluate_spdx_expression(lic)
        if not ok:
            if is_npm_dev_toolchain_exception(pkg_key, meta, lic.strip()):
                is_dev_exc = True
                dev_exceptions_used.append(f"{pkg_name}@{pkg_ver or '?'} ({lic.strip()})")
            else:
                errors.append(f"[npm] {pkg_key}@{pkg_ver or '?'}: disallowed license {lic!r} ({detail})")
                continue

        # 若 node_modules 已安装，进一步检查包内 LICENSE/COPYING 文本，防止声明 MIT 却内嵌 GPL/LICENSE_zh 等冲突条款。
        # （跳过已审计的 MPL-2.0 编译期 lightningcss* 例外，因 MPL-2.0 第 1.12 条正文按标准提及 GPL/LGPL/AGPL 次级许可定义。）
        pkg_dir = ROOT / "web" / pkg_key
        if pkg_dir.is_dir() and not (is_dev_exc and (pkg_name == "lightningcss" or pkg_name.startswith("lightningcss-"))):
            for lf in find_go_license_files(pkg_dir):
                license_files_scanned += 1
                lf_text = lf.read_text(encoding="utf-8", errors="ignore")
                for label, pat in FORBIDDEN_TEXT_PATTERNS:
                    if pat.search(lf_text):
                        errors.append(
                            f"[npm] {pkg_key}@{pkg_ver or '?'}: forbidden license text ({label}) found in {lf.name}"
                        )
                        break

    return runtime_checked, dev_checked, license_files_scanned, errors, dev_exceptions_used, inventory


def check_third_party_notices(
    go_inventory: list[tuple[str, str]],
    npm_inventory: list[tuple[str, str]],
) -> list[str]:
    notices_path = ROOT / "THIRD_PARTY_NOTICES.md"
    if not notices_path.is_file():
        return ["THIRD_PARTY_NOTICES.md is missing"]

    text = notices_path.read_text(encoding="utf-8")
    errors: list[str] = []
    for mod_path, mod_ver in go_inventory:
        needle = f"`{mod_path}` | `{mod_ver}`"
        if needle not in text:
            errors.append(f"[NOTICE] missing Go module entry in THIRD_PARTY_NOTICES.md: {mod_path}@{mod_ver}")
    seen_npm: set[tuple[str, str]] = set()
    for pkg_name, pkg_ver in npm_inventory:
        if (pkg_name, pkg_ver) in seen_npm:
            continue
        seen_npm.add((pkg_name, pkg_ver))
        needle = f"`{pkg_name}` | `{pkg_ver}`"
        if needle not in text:
            errors.append(f"[NOTICE] missing npm package entry in THIRD_PARTY_NOTICES.md: {pkg_name}@{pkg_ver}")
    return errors


go_count, go_errors, go_inventory = check_go_modules()
npm_runtime_count, npm_dev_count, npm_lic_files, npm_errors, npm_dev_exceptions, npm_inventory = check_npm_packages()
notice_errors = check_third_party_notices(go_inventory, npm_inventory)
all_errors = go_errors + npm_errors + notice_errors

print(
    f"Checked Go modules: {go_count}, "
    f"npm runtime packages: {npm_runtime_count}, "
    f"npm dev packages: {npm_dev_count}, "
    f"npm LICENSE files scanned: {npm_lic_files}"
)
if npm_dev_exceptions:
    print(f"Audited build-time-only npm dev toolchain exceptions ({len(npm_dev_exceptions)}): {', '.join(npm_dev_exceptions)}")
if all_errors:
    print("License whitelist check FAILED:", file=sys.stderr)
    for err in all_errors:
        print(f"  - {err}", file=sys.stderr)
    sys.exit(1)

print("License whitelist & THIRD_PARTY_NOTICES sync check PASSED (0 forbidden, unknown, or undocumented licenses).")
PYEOF
