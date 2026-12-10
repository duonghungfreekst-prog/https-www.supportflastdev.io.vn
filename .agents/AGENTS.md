# AGENTS.md — SupportFlast.dev Project Conventions

## Project Overview
SupportFlast.dev is a cloud storage web application that distributes encrypted files across multiple Google Drive accounts.

## Architecture: Antigravity Polyglot (4 Modules)

| Module | Directory | Language | Purpose |
|--------|-----------|----------|---------|
| UI | `supportflast_ui/` | HTML/CSS/JS (WPF shell) | Web frontend, responsive SPA |
| Engine | `supportflast_engine/` | Go 1.26 | API server, routing, VFS, Google Drive orchestration |
| AI | `supportflast_ai/` | Python | 10 AI subagents for analytics, security, triage |
| Core | `supportflast_core/` | Rust | AES-256-GCM crypto, FFI DLL |

## Communication Flow
```
UI (HTML/JS) → Engine (Go HTTP) → AI (Python FastAPI) → Core (Rust FFI)
```
- NEVER call in reverse direction
- NEVER skip layers (UI must not call Core directly)

## Naming Conventions
- Directories: `supportflast_ui`, `supportflast_engine`, `supportflast_ai`, `supportflast_core`
- Go functions: `camelCase()`
- Rust functions: `snake_case()`
- JS modules: `PascalCase` objects (e.g., `FilesManager`, `AuthManager`, `API`)
- CSS: BEM-like with `cloudpool-` prefix

## Database
- Cloud Database Production (All-in-One):
  - **SQLite WAL Mode** (`DB_DRIVER=sqlite`, `CLOUDPOOL_DB_DRIVER=sqlite`) — Lưu trữ tập trung toàn bộ dữ liệu VFS, chunk tệp tin, tài khoản, ứng dụng, chia sẻ và bảo mật ngay trên Persistent Volume `/app/data` (`supportflast.db` & `cloudpool_metadata.db`), tùy chọn kết nối PostgreSQL khi đặt `DB_DRIVER=postgres`.
- Cấu hình & Khóa bảo mật: `/app/data/keys/` (JWT RS256) và tệp metadata JSON (`apps.json`, `reviews.json`, `keys.json`)

## Security Rules
- JWT RS256 (asymmetric) — keys in `data/keys/`
- Token expiry: 7 days with silent renewal (< 2 days remaining)
- Brute-force: 5 fails → 15 min lockout
- AES-256-GCM encryption for all file chunks
- HMAC Blind Index for encrypted searchable fields
- Constant-time comparison for all secret comparisons

## Log Prefixes
- `[ENGINE]` — Go backend
- `[AI]` — Python AI
- `[CORE]` — Rust crypto
- `[AUTH]` — Authentication events
- `[TRAP]` — Honeypot alerts
- `[SIEM]` — Security events

## Build & Run
```bash
make build    # Build all modules
make test     # Run all tests
make run      # Start system
```

## Deployment
- GitHub → Render (auto-deploy on push to main)
- Domain: supportflastdev.io.vn (via Cloudflare)
