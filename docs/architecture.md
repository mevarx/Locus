# Locus Architecture

Locus (`locus.v1`) is designed around a single unprivileged Go daemon (`locusd`) that owns all persistent state, secrets, policy enforcement, and external I/O. Everything else—the local TUI, the Android app, the Bubblewrap sandbox, and the `browserd` browser worker—communicates with `locusd` through minimal, explicit protocols.

---

## 1. High-Level Components

### Go Daemon (`daemon/`)

The daemon is compiled as a single static binary (`CGO_ENABLED=0`) using pure-Go SQLite (`modernc.org/sqlite`).

| Package | Responsibility |
| :--- | :--- |
| `cmd/locus` | CLI entrypoint (`serve`, `tui`, `doctor`, `pair`, `devices`, `vault`, `auth`) and milestone gate tests (`gate_m1_test.go`–`gate_m5_test.go`). |
| `internal/store` | SQLite WAL database, numbered SQL migrations (`001_initial.sql`, `002_pair_tokens.sql`), durable `events` log with monotonic `seq`, and `idempotency_keys`. |
| `internal/runtime` | Task execution loop, LLM client (`openai`-compatible or deterministic `demo` mode), tool registry, and message-bus tools. |
| `internal/policy` | Deterministic JSON canonicalization, taint-escalation rules, `ASK` approval gating, and auto-reviewer (`DeterministicAutoReviewer` / `LLMAutoReviewer`). |
| `internal/sandbox` | Bubblewrap (`bwrap`) process isolation and coding CLI delegation with stripped environments. |
| `internal/browser` | `browserd` subprocess supervisor (single-slot mutex), browser tool wrappers, and Teach-a-Task `SKILL.md` recorder. |
| `internal/tools` | Dynamic MCP client manager (`github.com/modelcontextprotocol/go-sdk`), primary Open Connector gateway setup, native GitHub and Gmail connectors. |
| `internal/ipc` | Local Unix domain socket NDJSON server and client (`0600` mode). |
| `internal/transport` | Remote WebSocket endpoint (`/v1/ws`), Noise_IK E2EE handshake, and zero-payload UnifiedPush / ntfy notifier. |
| `internal/autonomy` | Cron scheduler and autonomous routine runner (emits `routine.degraded` after `N >= 3` zero-input runs). |
| `internal/tui` | Bubble Tea terminal client connecting over local Unix socket IPC. |
| `internal/vault` | Encrypted on-disk secret store (`vault.enc`). |

### Browser Worker (`browserd/`)

`browserd/main.py` is a Python 3.12 worker built on Camoucat and Playwright.
- Communicates with `locusd` strictly via **NDJSON over `stdin`/`stdout`**.
- Redirects warnings (such as `LeakWarning`) to `stderr` so `stdout` stays valid NDJSON.
- Runs under a single-slot mutex in `locusd` (at most 1 active Camoucat context).
- Captures JPEG frames only on explicit `frame` ops (`0 FPS` when live streaming is disabled).
- Tags all page/DOM-bearing responses with `"untrusted": true` so `locusd` taints the active task.
- Detects login and CAPTCHA gates to trigger human takeover (`waiting_takeover`) instead of attempting bypasses.

### Android Client (`android/`)

A Kotlin + Jetpack Compose companion app (`dev.locus`) that connects remotely over `/v1/ws` with Noise_IK encryption:
- `crypto/KeyStoreManager.kt` — Hardware-backed Ed25519 key storage via Android Keystore.
- `crypto/NoiseIK.kt` — Noise_IK handshake and encrypted frame transport.
- `data/LocusClient.kt` — Reconnecting WebSocket client using `sync.request` / `sync.catchup` replay.
- `data/UnifiedPushReceiver.kt` — Handles zero-payload push wake-ups.
- `protocol/Models.kt` — `locus.v1` envelope and payload models.
- `ui/` — Compose screens and theme.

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
- **Remote (`/v1/ws`)**: WebSocket over TLS upgraded into a **Noise_IK** encrypted session authenticating the daemon's static key (`vm_pubkey`) and the paired device key.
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
