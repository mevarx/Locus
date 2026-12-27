# AGENTS.md — Operational Guide for Coding Agents

This file gives AI coding agents the exact repo layout, invariants, commands, and guardrails needed to work safely and effectively in **Locus (`locus.v1`)**.

## 1. What Locus Is

Locus is a self-hosted, zero-trust AI agent daemon (`locusd`, Go) with:
- A local Unix domain socket IPC server (NDJSON, mode `0600`) and Bubble Tea TUI (`locus tui`).
- An embedded **Self-Hosted Web App (PWA)** (`daemon/internal/webui/`) served directly by `locusd` over `--listen`, authenticated with single-use `locus pair` tokens, `HttpOnly; SameSite=Strict` cookies, and same-origin `/v1/web/ws` WebSocket sessions (plus Noise_IK E2EE on `/v1/ws`).
- A Python `browserd` worker (`browserd/main.py`) wrapping Camoucat + Playwright over NDJSON stdio.
- A Bubblewrap (`bwrap`) sandbox for isolated command execution.
- SQLite (WAL mode) for durable state, event sourcing (`events.seq`), and idempotency keys.
- An encrypted vault (`vault.enc`) for secrets.
- MCP tool integration with **Open Connector** as the primary Streamable HTTP MCP gateway (`mcp.openconnector.*`).

The normative wire protocol is [protocol/locus.v1.md](protocol/locus.v1.md) with JSON Schemas in `protocol/schemas/`.

## 2. Repository Map

| Path | Language / Tech | Purpose |
| :--- | :--- | :--- |
| `daemon/cmd/locus/main.go` | Go | CLI entrypoint: `serve`, `tui`, `doctor`, `pair`, `devices`, `vault`, `auth`. |
| `daemon/cmd/locus/gate_m1_test.go` .. `gate_m5_test.go` | Go | Sequential milestone verification gates (M1–M5). |
| `daemon/internal/store/` | Go + SQLite | `store.go`, `models.go`, migrations (`001_initial.sql`, `002_pair_tokens.sql`). |
| `daemon/internal/runtime/` | Go | Task execution engine, LLM client (`openai` / `demo`), turn-boundary context budget, workspace tools (`read`/`write`/`edit`/`list`). |
| `daemon/internal/policy/` | Go | Deterministic canonical JSON, taint/ASK rules, auto-reviewer, and `O(n+m)` in-memory secret redactor. |
| `daemon/internal/sandbox/` | Go + `bwrap` | Bubblewrap sandbox runner and CLI delegation. |
| `daemon/internal/browser/` | Go | `browserd` subprocess supervisor, browser tool wrappers, Teach-a-Task recorder. |
| `daemon/internal/tools/` | Go | MCP manager, Open Connector config/registration, GitHub, Gmail, delegation. |
| `daemon/internal/ipc/` | Go | Local Unix domain socket NDJSON protocol, server, and client. |
| `daemon/internal/transport/` | Go | `/v1/ws` Noise_IK E2EE server, `/v1/web/ws` & `/api/web/*` browser session auth, `/healthz`, `/readyz`, zero-payload push notifications. |
| `daemon/internal/autonomy/` | Go | Cron scheduling and autonomous routine runner. |
| `daemon/internal/tui/` | Go (Bubble Tea) | Terminal UI client over local IPC. |
| `daemon/internal/vault/` | Go | Encrypted secret store (`vault.enc`). |
| `daemon/internal/webui/` | Go + HTML/CSS/JS | Embedded self-hosted Web App (PWA) (`index.html`, `styles.css`, `app.js`, `theme.js`, `manifest.webmanifest`) served via `go:embed` with AMOLED terminal control room UI, strict CSP, and zero `innerHTML`. |
| `browserd/main.py` | Python 3.12 | Camoucat + Playwright NDJSON stdio worker. |
| `deploy/` | Bash + systemd | `install.sh` (Debian 13) and `locusd.service` (`MemoryMax=1536M`). |
| `protocol/` | Markdown + JSON Schema | Normative `locus.v1` spec and message schemas. |

## 3. Build, Test, and Run Commands

Always check the local skills `.agents/skills/locus-build/SKILL.md` (toolchain/build) and `.agents/skills/altare-deploy/SKILL.md` (Altare `altr` CLI & MCP deployment) when relevant.

- **Go daemon tests & build:**
  ```bash
  cd daemon && go test ./... && go build -o ../bin/locus ./cmd/locus
  ```
- **Run a single Go package or milestone gate:**
  ```bash
  cd daemon && go test -v ./internal/policy/...
  cd daemon && go test -v ./cmd/locus -run TestGateM1
  ```
- **Python `browserd` worker:**
  ```bash
  python3 browserd/main.py
  # or using the project venv on Linux:
  ~/.local/venv/browserd/bin/python browserd/main.py
  ```

## 4. Non-Negotiable Invariants (NEVER Violate)

1. **Zero framework dependency:** Do not introduce LangChain, ZeroClaw, OpenClaw, or Docker-in-Docker.
2. **Secret isolation:** Only `locusd` reads `LLM_API_KEY`, OAuth tokens, or `vault.enc`. Every child process (`bwrap`, `browserd`, coding CLIs) MUST be spawned with a stripped environment containing zero host secrets.
3. **Offline-first daemon:** Disconnecting any TUI, Web PWA, or remote Noise_IK client MUST NOT cancel or pause tasks, routines, or watchers.
4. **Taint escalation in Go code:** Any untrusted external input (`browser.*`, `gmail.read`, webhooks, or any response with `untrusted: true`) sets `tasks.tainted = 1`. While `tainted == 1`, all external side-effect tools (`git.push`, `github.create_pr`, `gmail.send`, `gmail.trash`, network-enabled `bwrap`, write MCP tools) MUST be forced to `ASK` deterministically in `internal/policy/`.
5. **Idempotency:** Before executing any tool side effect, compute:
   `key = sha256(task_id + ":" + step_index + ":" + tool_name + ":" + canonical_args_json)`
   If `idempotency_keys.status == 'done'`, return the cached `result_json` instead of re-executing.
6. **Resource caps:** Steady-state VM RAM MUST stay `<= 1.5 GiB` (`MemoryMax=1536M` in `deploy/locusd.service`). `browserd` is single-slot (max 1 active Camoucat context) and emits `0 FPS` when streaming is disabled.
7. **No raw secret logs:** `secret.form` and `secret.submit` payloads MUST go directly to `browserd` or `vault.enc`. NEVER write them to `messages`, `task_steps`, `events`, logs, or LLM transcripts.

## 5. Conventions & Guardrails

- **Protocol changes:** Update `protocol/locus.v1.md` and the corresponding JSON schema in `protocol/schemas/` in the same change as Go and Web PWA (`daemon/internal/webui/static/app.js`) code. Keep `events.seq` strictly monotonically increasing for durable events (`seq = 0` only for ephemeral query replies).
- **`browserd` stdio discipline:** `stdout` in `browserd/main.py` carries **ONLY** newline-delimited JSON responses. Route all warnings, logs, and debug output to `stderr`.
- **Untrusted browser data:** Every `browserd` response containing DOM content, URLs, or page-derived text MUST include `"untrusted": true`.
- **SQLite migrations:** Add new schema changes as numbered SQL files under `daemon/internal/store/migrations/` (do not rewrite existing applied migrations).
- **Minimal, targeted changes:** Keep edits scoped to the task. Avoid unrelated refactors or adding dependencies that bloat daemon memory or binary size.
- **Verification before done:** Run the relevant `go test` package(s) (and milestone gate tests if behavior touches a gate). Report exact test commands and results.
