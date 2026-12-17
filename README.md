# 115Deck

Self-hosted 115 Cloud Drive workbench for personal servers and home NAS — single-container deployment with dual-mode authentication (115 OpenAPI + independent QR Cookie), low-risk scheduled rapid-upload sync, and extensible library governance modules.

面向个人与家庭 NAS 自托管的 **115 网盘统一增值工作台**（单容器部署）：支持 115 OpenAPI 与独立端扫码双模认证、低风控单向大文件原生 SHA-1 秒传同步，并按模块化体系持续扩展离线对账、命名体检、查重与自动化治理能力。

## Status

Active early development (`v0.1` MVP in progress).

## Roadmap

- **v0.1 (MVP)**: Single-container Go + SQLite (WAL) + React/TS workbench, dual-mode auth guardian (115 OpenAPI PKCE with single-instance locked rolling `refresh_token` + independent QR Cookie), read-only source one-way incremental sync with native SHA-1 rapid-upload & OSS multipart resume, basic naming/conflict preflight, and webhook notifications.
- **v0.2**: Zero-download offline metadata diff & SHA-1 audit, naming hygiene inspector, cloud SHA-1 deduplication & storage insights.
- **v0.3**: SHA-1 verified resumable batch download, offline download orchestration, and CLI / MCP interfaces.

## License

Licensed under the [Apache License 2.0](LICENSE).
