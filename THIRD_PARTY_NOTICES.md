# Third-Party Notices & Dependency License Inventory

115Deck is licensed under the **Apache License 2.0** (`LICENSE`).

This document lists all direct and transitive third-party dependencies resolved from `go.mod` (full `go list -m all` module graph) and `web/package-lock.json` for **115Deck**, together with their verified SPDX license identifiers.

The unreleased file management changes add no dependencies. The files `go.mod`, `go.sum`, `web/package.json` and `web/package-lock.json` are unchanged from v0.3.0. The new upgrade fixture and simulated OpenAPI and Cookie services use existing modules and standard libraries. Test binaries, temporary certificates and private keys are excluded from the runtime image.

## License Compliance Summary (D1 Permissive Policy)

- **Go modules (`go.mod` direct/indirect + full module graph)**: **17** in `go.mod` (9 direct, 8 indirect) + **24** additional transitive module-graph entries = **41** total — **100% permissive** (`Apache-2.0`, `MIT`, `BSD-2-Clause`, `BSD-3-Clause`, `ISC`).
- **Frontend runtime packages (`web/dist` shipped inside the container)**: **4** total (3 direct, 1 transitive) — **100% `MIT`**.
- **Frontend build-time `devDependencies` (not shipped in `web/dist` or runtime image)**: **158** total (**145** in the core permissive whitelist + **13** audited build-time-only toolchain packages: `lightningcss*` under `MPL-2.0` and `caniuse-lite` under `CC-BY-4.0`, used strictly by Vite 6 / Tailwind CSS v4 during static asset compilation and never bundled into `web/dist` or the runtime image).
- **Copyleft / restricted license check**: **0** `GPL`, `AGPL`, `LGPL`, `SSPL`, `EUPL`, or unknown licenses across the entire dependency graph.
- Automated verification gate: `bash scripts/check-licenses.sh` (enforced in GitHub Actions CI).

---

## 1. Go Runtime & Direct/Indirect Dependencies (`go.mod`)

| Module | Version | Scope | SPDX License |
| --- | --- | --- | --- |
| `filippo.io/nistec` | `v0.0.3` | Direct | `BSD-3-Clause` |
| `github.com/aliyun/alibabacloud-oss-go-sdk-v2` | `v1.6.2` | Direct | `Apache-2.0` |
| `github.com/dustin/go-humanize` | `v1.0.1` | Indirect | `MIT` |
| `github.com/go-chi/chi/v5` | `v5.2.1` | Direct | `MIT` |
| `github.com/google/uuid` | `v1.6.0` | Direct | `BSD-3-Clause` |
| `github.com/mattn/go-isatty` | `v0.0.20` | Indirect | `MIT` |
| `github.com/ncruces/go-strftime` | `v0.1.9` | Indirect | `MIT` |
| `github.com/remyoudompheng/bigfft` | `v0.0.0-20230129092748-24d4a6f8daec` | Indirect | `BSD-3-Clause` |
| `github.com/robfig/cron/v3` | `v3.0.1` | Direct | `MIT` |
| `golang.org/x/crypto` | `v0.36.0` | Direct | `BSD-3-Clause` |
| `golang.org/x/exp` | `v0.0.0-20230315142452-642cacee5cc0` | Indirect | `BSD-3-Clause` |
| `golang.org/x/sys` | `v0.31.0` | Direct | `BSD-3-Clause` |
| `golang.org/x/time` | `v0.11.0` | Direct | `BSD-3-Clause` |
| `modernc.org/libc` | `v1.61.13` | Indirect | `BSD-2-Clause AND BSD-3-Clause` |
| `modernc.org/mathutil` | `v1.7.1` | Indirect | `BSD-2-Clause` |
| `modernc.org/memory` | `v1.8.2` | Indirect | `BSD-2-Clause AND BSD-3-Clause` |
| `modernc.org/sqlite` | `v1.36.0` | Direct | `BSD-3-Clause` |

### Additional Go Module Graph Entries (`go list -m all`)

These transitive entries appear in the Go module selection graph (`go list -m all`) via upstream test/build declarations and are also audited by `scripts/check-licenses.sh`:

| Module | Version | Scope | SPDX License |
| --- | --- | --- | --- |
| `github.com/davecgh/go-spew` | `v1.1.1` | Transitive (module graph) | `ISC` |
| `github.com/google/go-cmp` | `v0.5.8` | Transitive (module graph) | `BSD-3-Clause` |
| `github.com/google/pprof` | `v0.0.0-20240409012703-83162a5b38cd` | Transitive (module graph) | `Apache-2.0` |
| `github.com/kballard/go-shellquote` | `v0.0.0-20180428030007-95032a82bc51` | Transitive (module graph) | `MIT` |
| `github.com/pmezard/go-difflib` | `v1.0.0` | Transitive (module graph) | `BSD-3-Clause` |
| `github.com/stretchr/testify` | `v1.8.4` | Transitive (module graph) | `MIT` |
| `golang.org/x/mod` | `v0.19.0` | Transitive (module graph) | `BSD-3-Clause` |
| `golang.org/x/net` | `v0.21.0` | Transitive (module graph) | `BSD-3-Clause` |
| `golang.org/x/sync` | `v0.7.0` | Transitive (module graph) | `BSD-3-Clause` |
| `golang.org/x/term` | `v0.30.0` | Transitive (module graph) | `BSD-3-Clause` |
| `golang.org/x/text` | `v0.23.0` | Transitive (module graph) | `BSD-3-Clause` |
| `golang.org/x/tools` | `v0.23.0` | Transitive (module graph) | `BSD-3-Clause` |
| `gopkg.in/yaml.v3` | `v3.0.1` | Transitive (module graph) | `Apache-2.0 AND MIT` |
| `lukechampine.com/uint128` | `v1.2.0` | Transitive (module graph) | `MIT` |
| `modernc.org/cc/v3` | `v3.41.0` | Transitive (module graph) | `BSD-2-Clause` |
| `modernc.org/cc/v4` | `v4.24.4` | Transitive (module graph) | `BSD-2-Clause` |
| `modernc.org/ccgo/v3` | `v3.17.0` | Transitive (module graph) | `BSD-2-Clause` |
| `modernc.org/ccgo/v4` | `v4.23.16` | Transitive (module graph) | `BSD-2-Clause` |
| `modernc.org/fileutil` | `v1.3.0` | Transitive (module graph) | `BSD-2-Clause` |
| `modernc.org/gc/v2` | `v2.6.3` | Transitive (module graph) | `BSD-3-Clause` |
| `modernc.org/opt` | `v0.1.4` | Transitive (module graph) | `BSD-2-Clause` |
| `modernc.org/sortutil` | `v1.2.1` | Transitive (module graph) | `BSD-2-Clause` |
| `modernc.org/strutil` | `v1.2.1` | Transitive (module graph) | `BSD-2-Clause` |
| `modernc.org/token` | `v1.1.0` | Transitive (module graph) | `BSD-3-Clause` |

---

## 2. Frontend Runtime Dependencies (`web/package-lock.json`, bundled in `web/dist`)

| Package | Version | Scope | SPDX License |
| --- | --- | --- | --- |
| `react` | `19.3.1` | Direct | `MIT` |
| `react-dom` | `19.3.1` | Direct | `MIT` |
| `scheduler` | `0.28.0` | Transitive | `MIT` |
| `uqr` | `0.1.3` | Direct | `MIT` |

---

## 3. Frontend Build-Time `devDependencies` (`web/package-lock.json`)

None of the packages below are shipped in `web/dist` or the runtime container image (`alpine:3.21`).

### 3.1 Core Permissive Build Dependencies

| Package | Version | Scope | SPDX License |
| --- | --- | --- | --- |
| `@babel/code-frame` | `7.29.20` | Transitive (dev) | `MIT` |
| `@babel/compat-data` | `7.29.17` | Transitive (dev) | `MIT` |
| `@babel/core` | `7.29.20` | Transitive (dev) | `MIT` |
| `@babel/generator` | `7.29.20` | Transitive (dev) | `MIT` |
| `@babel/helper-compilation-targets` | `7.29.17` | Transitive (dev) | `MIT` |
| `@babel/helper-globals` | `7.29.17` | Transitive (dev) | `MIT` |
| `@babel/helper-module-imports` | `7.29.17` | Transitive (dev) | `MIT` |
| `@babel/helper-module-transforms` | `7.29.20` | Transitive (dev) | `MIT` |
| `@babel/helper-plugin-utils` | `7.29.17` | Transitive (dev) | `MIT` |
| `@babel/helper-string-parser` | `7.29.20` | Transitive (dev) | `MIT` |
| `@babel/helper-validator-identifier` | `7.29.20` | Transitive (dev) | `MIT` |
| `@babel/helper-validator-option` | `7.29.17` | Transitive (dev) | `MIT` |
| `@babel/helpers` | `7.29.20` | Transitive (dev) | `MIT` |
| `@babel/parser` | `7.29.20` | Transitive (dev) | `MIT` |
| `@babel/plugin-transform-react-jsx-self` | `7.29.7` | Transitive (dev) | `MIT` |
| `@babel/plugin-transform-react-jsx-source` | `7.29.7` | Transitive (dev) | `MIT` |
| `@babel/template` | `7.29.17` | Transitive (dev) | `MIT` |
| `@babel/traverse` | `7.29.20` | Transitive (dev) | `MIT` |
| `@babel/types` | `7.29.20` | Transitive (dev) | `MIT` |
| `@esbuild/aix-ppc64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/android-arm` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/android-arm64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/android-x64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/darwin-arm64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/darwin-x64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/freebsd-arm64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/freebsd-x64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/linux-arm` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/linux-arm64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/linux-ia32` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/linux-loong64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/linux-mips64el` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/linux-ppc64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/linux-riscv64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/linux-s390x` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/linux-x64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/netbsd-arm64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/netbsd-x64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/openbsd-arm64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/openbsd-x64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/openharmony-arm64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/sunos-x64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/win32-arm64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/win32-ia32` | `0.25.12` | Transitive (dev) | `MIT` |
| `@esbuild/win32-x64` | `0.25.12` | Transitive (dev) | `MIT` |
| `@jridgewell/gen-mapping` | `0.3.13` | Transitive (dev) | `MIT` |
| `@jridgewell/remapping` | `2.3.5` | Transitive (dev) | `MIT` |
| `@jridgewell/resolve-uri` | `3.1.3` | Transitive (dev) | `MIT` |
| `@jridgewell/sourcemap-codec` | `1.6.0` | Transitive (dev) | `MIT` |
| `@jridgewell/trace-mapping` | `0.3.31` | Transitive (dev) | `MIT` |
| `@rolldown/pluginutils` | `1.0.0-beta.27` | Transitive (dev) | `MIT` |
| `@rollup/rollup-android-arm-eabi` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-android-arm64` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-android-x64` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-darwin-arm64` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-darwin-x64` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-freebsd-arm64` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-freebsd-x64` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-arm-gnueabihf` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-arm-musleabihf` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-arm64-gnu` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-arm64-musl` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-loong64-gnu` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-loong64-musl` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-ppc64-gnu` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-ppc64-musl` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-riscv64-gnu` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-riscv64-musl` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-s390x-gnu` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-x64-gnu` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-linux-x64-musl` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-openbsd-x64` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-openharmony-arm64` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-win32-arm64-msvc` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-win32-ia32-msvc` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-win32-x64-gnu` | `4.71.1` | Transitive (dev) | `MIT` |
| `@rollup/rollup-win32-x64-msvc` | `4.71.1` | Transitive (dev) | `MIT` |
| `@tailwindcss/node` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-android-arm64` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-darwin-arm64` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-darwin-x64` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-freebsd-x64` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-linux-arm-gnueabihf` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-linux-arm64-gnu` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-linux-arm64-musl` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-linux-x64-gnu` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-linux-x64-musl` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-wasm32-wasi` | `4.3.5` | Transitive (dev) | `MIT` |
| `@emnapi/core` | `1.11.3` | Transitive (dev) | `MIT` |
| `@emnapi/runtime` | `1.11.3` | Transitive (dev) | `MIT` |
| `@emnapi/wasi-threads` | `1.2.3` | Transitive (dev) | `MIT` |
| `@napi-rs/wasm-runtime` | `1.2.2` | Transitive (dev) | `MIT` |
| `@tybys/wasm-util` | `0.10.3` | Transitive (dev) | `MIT` |
| `tslib` | `2.8.1` | Transitive (dev) | `0BSD` |
| `@tailwindcss/oxide-win32-arm64-msvc` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/oxide-win32-x64-msvc` | `4.3.5` | Transitive (dev) | `MIT` |
| `@tailwindcss/vite` | `4.3.5` | Direct (dev) | `MIT` |
| `@types/babel__core` | `7.20.5` | Transitive (dev) | `MIT` |
| `@types/babel__generator` | `7.27.1` | Transitive (dev) | `MIT` |
| `@types/babel__template` | `7.4.4` | Transitive (dev) | `MIT` |
| `@types/babel__traverse` | `7.28.0` | Transitive (dev) | `MIT` |
| `@types/estree` | `1.0.11` | Transitive (dev) | `MIT` |
| `@types/node` | `22.20.8` | Direct (dev) | `MIT` |
| `@types/react` | `19.3.4` | Direct (dev) | `MIT` |
| `@types/react-dom` | `19.3.0` | Direct (dev) | `MIT` |
| `@vitejs/plugin-react` | `4.7.0` | Direct (dev) | `MIT` |
| `baseline-browser-mapping` | `2.11.44` | Transitive (dev) | `Apache-2.0` |
| `browserslist` | `4.29.6` | Transitive (dev) | `MIT` |
| `convert-source-map` | `2.0.0` | Transitive (dev) | `MIT` |
| `csstype` | `3.2.4` | Transitive (dev) | `MIT` |
| `debug` | `4.4.3` | Transitive (dev) | `MIT` |
| `detect-libc` | `2.1.2` | Transitive (dev) | `Apache-2.0` |
| `electron-to-chromium` | `1.5.511` | Transitive (dev) | `ISC` |
| `enhanced-resolve` | `5.27.3` | Transitive (dev) | `MIT` |
| `esbuild` | `0.25.12` | Transitive (dev) | `MIT` |
| `escalade` | `3.2.0` | Transitive (dev) | `MIT` |
| `fdir` | `6.5.0` | Transitive (dev) | `MIT` |
| `fsevents` | `2.3.3` | Transitive (dev) | `MIT` |
| `gensync` | `1.0.0-beta.2` | Transitive (dev) | `MIT` |
| `graceful-fs` | `4.2.12` | Transitive (dev) | `BlueOak-1.0.0` |
| `jiti` | `2.7.0` | Transitive (dev) | `MIT` |
| `js-tokens` | `4.0.0` | Transitive (dev) | `MIT` |
| `jsesc` | `3.1.0` | Transitive (dev) | `MIT` |
| `json5` | `2.2.3` | Transitive (dev) | `MIT` |
| `lru-cache` | `5.1.1` | Transitive (dev) | `ISC` |
| `magic-string` | `1.5.1` | Transitive (dev) | `MIT` |
| `ms` | `2.1.3` | Transitive (dev) | `MIT` |
| `nanoid` | `3.3.20` | Transitive (dev) | `MIT` |
| `node-releases` | `2.0.69` | Transitive (dev) | `MIT` |
| `picocolors` | `1.1.1` | Transitive (dev) | `ISC` |
| `picomatch` | `4.0.7` | Transitive (dev) | `MIT` |
| `postcss` | `8.5.35` | Transitive (dev) | `MIT` |
| `react-refresh` | `0.17.0` | Transitive (dev) | `MIT` |
| `rollup` | `4.71.1` | Transitive (dev) | `MIT` |
| `semver` | `6.3.2` | Transitive (dev) | `ISC` |
| `source-map-js` | `1.3.0` | Transitive (dev) | `BSD-3-Clause` |
| `tailwindcss` | `4.3.5` | Direct (dev) | `MIT` |
| `tapable` | `2.3.6` | Transitive (dev) | `MIT` |
| `tinyglobby` | `0.2.17` | Transitive (dev) | `MIT` |
| `typescript` | `5.9.3` | Direct (dev) | `Apache-2.0` |
| `undici-types` | `6.21.0` | Transitive (dev) | `MIT` |
| `update-browserslist-db` | `1.4.0` | Transitive (dev) | `MIT` |
| `vite` | `6.4.6` | Direct (dev) | `MIT` |
| `yallist` | `3.1.1` | Transitive (dev) | `ISC` |

### 3.2 Audited Build-Time-Only Toolchain Exceptions

Required by Vite 6 and Tailwind CSS v4 exclusively during `npm run build` (`dev: true`, zero presence in `web/dist` or runtime container):

| Package | Version | Scope | SPDX License | Audit Note |
| --- | --- | --- | --- | --- |
| `caniuse-lite` | `1.0.30001834` | Transitive (dev) | `CC-BY-4.0` | Browserslist build-time feature dataset; not bundled in `web/dist` |
| `lightningcss` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-android-arm64` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-darwin-arm64` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-darwin-x64` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-freebsd-x64` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-linux-arm-gnueabihf` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-linux-arm64-gnu` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-linux-arm64-musl` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-linux-x64-gnu` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-linux-x64-musl` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-win32-arm64-msvc` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |
| `lightningcss-win32-x64-msvc` | `1.33.0` | Transitive (dev) | `MPL-2.0` | Tailwind CSS v4 / Vite 6 build-time CSS compiler; not bundled in `web/dist` |

---

## 4. Bundled Standards & Attribution Notices

- **Frontend Standard (`v1.0.0`)** (`docs/frontend-standard/`): pinned first-party specification copy from `https://github.com/CosmoGao/frontend-standard` (`v1.0.0`, maintained by the same repository author; see `docs/frontend-standard/README.md` for its terms).
- **`github.com/aliyun/alibabacloud-oss-go-sdk-v2`** (`v1.6.2`): Licensed under the Apache License, Version 2.0.
- **`gopkg.in/yaml.v3`** (`v3.0.1`): Contains portions licensed under the MIT License (Copyright 2006-2011 Kirill Simonov) and the Apache License, Version 2.0 (Copyright 2011-2019 Canonical Ltd., see upstream `NOTICE`).
- **`modernc.org/sqlite`**, **`modernc.org/libc`**, and **`modernc.org/memory`**: Pure-Go SQLite translation and runtime under `BSD-3-Clause` / `BSD-2-Clause` (zero CGO).
