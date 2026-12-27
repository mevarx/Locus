# Locus Architecture

Locus (`locus.v1`) is designed around a single unprivileged Go daemon (`locusd`) that owns all persistent state, secrets, policy enforcement, and external I/O. Everything else—the local TUI, the embedded Self-Hosted Web App (PWA), the Bubblewrap sandbox, and the `browserd` browser worker—communicates with `locusd` through minimal, explicit protocols.

---

## 1. High-Level Components

### Go Daemon (`daemon/`)

The daemon is compiled as a single static binary (`CGO_ENABLED=0`) using pure-Go SQLite (`modernc.org/sqlite`).

| Package | Responsibility |
| :--- | :--- |
| `cmd/locus` | CLI entrypoint (`serve`, `tui`, `doctor`, `pair`, `devices`, `vault`, `auth`) and milestone gate tests (`gate_m1_test.go`–`gate_m5_test.go`). |
| `internal/store` | SQLite WAL database, numbered SQL migrations (`001_initial.sql`, `002_pair_tokens.sql`), durable `events` log with monotonic `seq`, and `idempotency_keys`. |
| `internal/runtime` | Task execution loop, LLM client (`openai`-compatible or deterministic `demo` mode), turn-boundary context budget, workspace tools (`read`/`write`/`edit`/`list`), and message-bus tools. |
| `internal/policy` | Deterministic JSON canonicalization, taint-escalation rules, `ASK` approval gating, auto-reviewer (`DeterministicAutoReviewer` / `LLMAutoReviewer`), and `O(n+m)` in-memory secret redactor. |
| `internal/sandbox` | Bubblewrap (`bwrap`) process isolation and coding CLI delegation with stripped environments. |
| `internal/browser` | `browserd` subprocess supervisor (single-slot mutex), browser tool wrappers, and Teach-a-Task `SKILL.md` recorder. |
| `internal/tools` | Dynamic MCP client manager (`github.com/modelcontextprotocol/go-sdk`), primary Open Connector gateway setup, native GitHub and Gmail connectors. |
| `internal/ipc` | Local Unix domain socket NDJSON server and client (`0600` mode). |
| `internal/transport` | Remote Noise_IK WebSocket endpoint (`/v1/ws`), authenticated browser WebSocket (`/v1/web/ws` + `/api/web/*`), `/healthz`, `/readyz`, and zero-payload UnifiedPush / ntfy notifier. |
| `internal/autonomy` | Cron scheduler and autonomous routine runner (emits `routine.degraded` after `N >= 3` zero-input runs). |
| `internal/tui` | Bubble Tea terminal client connecting over local Unix socket IPC. |
| `internal/vault` | Encrypted on-disk secret store (`vault.enc`). |
| `internal/webui` | Embedded Self-Hosted Web App (PWA) served via `go:embed` with strict CSP, `X-Frame-Options: DENY`, and zero `innerHTML` sinks. |

### Browser Worker (`browserd/`)

`browserd/main.py` is a Python 3.12 worker built on Camoucat and Playwright.
- Communicates with `locusd` strictly via **NDJSON over `stdin`/`stdout`**.
- Redirects warnings (such as `LeakWarning`) to `stderr` so `stdout` stays valid NDJSON.
- Runs under a single-slot mutex in `locusd` (at most 1 active Camoucat context).
- Captures JPEG frames only on explicit `frame` ops (`0 FPS` when live streaming is disabled).
- Tags all page/DOM-bearing responses with `"untrusted": true` so `locusd` taints the active task.
- Detects login and CAPTCHA gates to trigger human takeover (`waiting_takeover`) instead of attempting bypasses.

### Self-Hosted Web App (`daemon/internal/webui/`)

A zero-dependency Progressive Web App (PWA) embedded directly into the `locus` binary via Go `//go:embed` (`index.html`, `styles.css`, `app.js`, `theme.js`, `manifest.webmanifest`) and served on `--listen`:
- **Terminal Control Room UI:** True `#000000` AMOLED dark theme by default (plus archival `#F3F1EB` light mode and system sync via pre-paint `theme.js`), monospace frame layout with subtle corner reticles, live colorized ASCII system map (`locusd`, `sandbox`, `browserd`, tool gateways), two-tone `HEAP` gauges and sparkline, auto-collapsing Live Task rail, Start Screen with clickable prompts and `Overview` toggle, anchor-tethered `SANDBOX` status popover, `1–4` view switching, and an instant `Ctrl+K` Command Palette.
- **Installable everywhere:** Works on Android, iOS, macOS, Windows, and Linux via `manifest.webmanifest` — zero app store friction.
- **Zero-trust browser auth:** Pairs using a single-use 120-second `pair_token` from `locus pair` (`POST /api/web/pair`), sets an opaque `HttpOnly; SameSite=Strict` session cookie (`__Host-locus_session` over HTTPS), enforces strict same-origin `Origin` validation on `/v1/web/ws`, and supports instant revocation via `locus devices revoke` or `POST /api/web/logout` (`Clear-Site-Data`).
- **Hardened & accessible client:** Served with strict CSP (`script-src 'self'`, `style-src 'self'`, `frame-ancestors 'none'`, `object-src 'none'`), builds all DOM nodes programmatically via `textContent` (zero `innerHTML` sinks), hides decorative ASCII from screen readers (`aria-hidden="true"`), and provides WAI-ARIA keyboard navigation and IME-safe submission.

### Secret-Free Health & Readiness Probes (`/healthz`, `/readyz`)

`internal/transport/health.go` exposes lightweight JSON probes alongside the Web PWA without leaking secrets, credentials, or PII:
- `GET /healthz`: `status`, `protocol`, `uptime_sec`, `goroutines`, `heap_alloc_mib`, `memory_cap_mib` (`1536`), `sandbox_mode`, plus optional `sandbox_reason`, `llm_mode`, `browserd` (from `Supervisor.Status()`), and `mcp` gateway summary counts.
- `GET /readyz`: Verifies SQLite store readiness (`ListBots`) and returns `200 {"status":"ready"}` or `503 {"status":"not_ready"}`.

---

## 2. Transports & Event Sourcing

Both transports use the same `locus.v1` envelope:

```json
{
  "seq": 104,
  "kind": "task.state",
  "ts": "2026-12-26T10:30:00.123456789Z",
  "payload": {}
}
```

- **Local IPC (`/run/locusd.sock`)**: NDJSON over a Unix domain socket (`0600`). Resolution order: `--socket` flag, `LOCUS_SOCKET`, `/run/locusd.sock` (if writable), `$XDG_RUNTIME_DIR/locusd.sock`, `~/.local/share/locus/locusd.sock`.
- **Browser WebSocket (`/v1/web/ws` & `/api/web/*`)**: Same-origin WebSocket authenticated by an opaque `HttpOnly; SameSite=Strict` session cookie (`__Host-locus_session` over HTTPS) issued from a single-use `pair_token`.
- **Remote E2EE (`/v1/ws`)**: WebSocket over TLS upgraded into a **Noise_IK** encrypted session authenticating the daemon's static key (`vm_pubkey`) and the paired device key.
- **Monotonic Replay**: Durable events are stored in SQLite `events` with an `AUTOINCREMENT` `seq`. Clients send `sync.request` with `last_seen_seq`, receive `sync.catchup` (missed events plus snapshots), and then receive subsequent durable events in strict monotonic order.

---

## 3. Tool Planes

Locus exposes tools to the runtime engine across four planes:

1. **Built-in & Sandbox Tools** — Local file/command operations executed inside `bwrap --unshare-all` with stripped environments.
2. **Native Connectors** — Direct GitHub and Gmail API tools (credentials read inside `locusd` from `vault.enc` or environment).
3. **Browser Tools (`browser.*`)** — Delegated to `browserd` over NDJSON stdio (`open`, `interact`, `collect`, `handoff`).
4. **MCP Gateway (`mcp.<server>.*`)** — **Open Connector** is treated as the primary Streamable HTTP MCP gateway (`mcp.openconnector.*`), eliminating per-app OAuth setup for services like Gmail, Slack, Linear, and Notion. Auth keys are injected strictly server-side inside `locusd`.

---

## 4. Task Lifecycle & Autonomy

Tasks transition through well-defined states emitted via `task.state`:

```text
queued -> running -> completed
                  -> failed
                  -> cancelled
                  -> waiting_approval -> running (on allow_once / always_allow)
                                      -> cancelled (on reject)
                  -> waiting_takeover -> running (after human browser handoff)
```

Because `locusd` persists every step (`task_steps`), message, approval, and event in SQLite WAL, disconnecting a client never interrupts an active task or scheduled cron routine.
