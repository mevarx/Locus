# Locus Wire Protocol Specification (`locus.v1`)

> Version: `locus.v1`  
> Transport: Embedded Web PWA + Session WebSocket (`/v1/web/ws`), Noise_IK E2EE WebSocket (`wss://<host>/v1/ws`), and local Unix domain socket NDJSON IPC (`/run/locusd.sock`)

---

## 1. Non-Negotiable Invariants

All implementations of `locusd`, `browserd`, local CLI/TUI clients, the embedded Self-Hosted Web PWA, and remote Noise_IK clients MUST uphold:

1. **ZERO_FRAMEWORK_DEPENDENCY:** Built from scratch without ZeroClaw, OpenClaw, LangChain, or Docker-in-Docker.
2. **SECRET_ISOLATION:** Only `locusd` reads `LLM_API_KEY`, OAuth refresh tokens, or encrypted vault secrets. All child processes (`bwrap`, `browserd`, coding CLIs) MUST be spawned with stripped environments containing zero host secrets.
3. **OFFLINE_FIRST_PHONE:** `locusd` executes 24/7 independently. Disconnecting or closing any client MUST NOT pause tasks, routines, or watchers.
4. **TAINT_ESCALATION:** Ingesting untrusted/external data (`browser.*`, `gmail.read`, webhooks, or any tool returning `untrusted: true`) sets `tasks.tainted = 1`. While `tainted == 1`, all external side-effect tools (`git.push`, `github.create_pr`, `gmail.send`, `gmail.trash`, network-enabled `bwrap`, write MCP tools) MUST be forced to `ASK` in deterministic Go code.
5. **IDEMPOTENCY:** Before executing any tool side effect, `locusd` computes:
   ```text
   key = sha256(task_id + ":" + step_index + ":" + tool_name + ":" + canonical_args_json)
   ```
   where `canonical_args_json` is deterministic JSON (object keys sorted, no insignificant whitespace). If `idempotency_keys.status == 'done'`, return the cached `result_json` without re-executing.
6. **RESOURCE_CAPS:** Steady-state VM RAM MUST remain `<= 1.5 GiB`. `browserd` is guarded by a single-slot mutex (max 1 active Camoucat context) and emits `0 FPS` when streaming is disabled.
7. **NO_RAW_SECRET_LOGS:** `secret.form` and `secret.submit` payloads inject directly into `browserd` or the vault and MUST NEVER be written to `messages`, `task_steps`, `events`, or LLM transcripts.

---

## 2. Transports

### 2.1 Remote E2EE Transport (`/v1/ws` over Noise_IK)
- Remote clients connect via WebSocket (`wss://<host>/v1/ws`, over `tsnet` or direct TLS).
- Immediately after TLS/WS upgrade, client and server perform a **Noise_IK** handshake authenticating the daemon's static Ed25519/X25519 identity (`vm_pubkey`) and, on initial pairing, the single-use `pair_token`.
- All JSON envelopes travel inside the encrypted Noise transport channel.

### 2.2 Browser Session Transport (`/v1/web/ws` & `/api/web/*`)
- `POST /api/web/pair` exchanges a single-use `pair_token` (bare token or full `locus pair` JSON) for an opaque `HttpOnly; SameSite=Strict` session cookie (`__Host-locus_session` with `Secure` over HTTPS).
- `GET /api/web/session` returns `{authenticated, protocol, device_id, device_name}` without exposing tokens.
- `POST /api/web/logout` invalidates the session, clears cookies, and sends `Clear-Site-Data`.
- `GET /v1/web/ws` enforces strict same-origin `Origin` validation (CSWSH protection) and streams the exact same `locus.v1` JSON envelopes as `/v1/ws`.
- `GET /healthz` and `GET /readyz` expose secret-free runtime telemetry (`status`, `protocol`, `uptime_sec`, `goroutines`, `heap_alloc_mib`, `memory_cap_mib`, `sandbox_mode`, optional `sandbox_reason`, `llm_mode`, `browserd`, and `mcp` counts).

### 2.3 Local IPC Transport (`/run/locusd.sock`)
- Local CLI commands and `locus tui` connect to `locusd` over a Unix domain socket with mode `0600`.
- Socket resolution order:
  1. `--socket` flag
  2. `LOCUS_SOCKET` environment variable
  3. `/run/locusd.sock` (when `/run` is writable)
  4. `$XDG_RUNTIME_DIR/locusd.sock`
  5. `~/.local/share/locus/locusd.sock`
- Framing is newline-delimited JSON (NDJSON), one envelope/frame per line (`\n`-terminated, UTF-8).

---

## 3. TOFU QR Pairing & Device Revocation

1. Admin runs `locus pair` over SSH. `locusd` generates a 120-second single-use `pair_token` and renders a QR JSON payload matching `schemas/pairing_qr.schema.json`:
   ```json
   {
     "v": "locus.v1",
     "transport": "wss://vm.tailnet.ts.net/v1/ws",
     "vm_pubkey": "<base64-ed25519>",
     "pair_token": "<single-use-secret>"
   }
   ```
2. For **Noise_IK clients**, the client scans/parses the pairing JSON, generates an Ed25519 keypair in secure storage, and initiates Noise_IK authentication presenting `pair_token` and its public key. For the **Self-Hosted Web PWA**, the user pastes `pair_token` (or the full JSON) into `POST /api/web/pair`.
3. `locusd` burns `pair_token` immediately on success (single use, fails after 120s TTL), records the device in `paired_devices` (`device_id`, `name`, `ed25519_pubkey`), and upgrades the socket to an E2EE session.
4. Revocation via `locus devices revoke <device_id>` sets `paired_devices.revoked_at` and immediately terminates any active session authenticated by that key.

---

## 4. Common Envelope Format

Every server-to-client frame on `/v1/ws` and local IPC uses the `locus.v1` envelope (`schemas/envelope.schema.json`):

```json
{
  "seq": 104,
  "kind": "task.state",
  "ts": "2026-12-26T10:30:00.123456789Z",
  "payload": {}
}
```

- `seq`: Strictly monotonically increasing `INTEGER PRIMARY KEY AUTOINCREMENT` from SQLite `events.seq` for durable events; `0` for ephemeral query replies (`pong`, `bot.list`, `task.list`, `approval.list`, `message.list`, `sync.catchup` wrapper).
- `kind`: Dot-delimited message type string.
- `ts`: RFC 3339 timestamp with nanosecond precision (UTC).
- `payload`: Kind-specific JSON object.

---

## 5. Remote Client -> Server Messages (`schemas/client_messages.schema.json`)

| `kind` | Payload Fields | Description |
| :--- | :--- | :--- |
| `sync.request` | `last_seen_seq` (int64), optional `thread_id` | Triggers `sync.catchup` with missed events (`seq > last_seen_seq`) and current state snapshots. |
| `chat.send` | `thread_id`, `bot_id`, `text` | Persists a user message and queues a task on the specified bot. |
| `approval.decide` | `approval_id`, `decision` (`allow_once`\|`always_allow`\|`reject`), optional `edited_args` | Resolves a pending approval gate. `reject` or non-empty `edited_args` inserts a `correction` memory row. |
| `secret.submit` | `form_id`, `value` | Delivers sensitive input directly to `browserd` or vault. NEVER logged or stored in SQLite transcripts. |
| `task.cancel` | `task_id` | Cancels an active or parked task. |
| `task.steer` | `task_id`, `text` | Queues a mid-run steering message for an active task (drained before the next LLM step). |
| `browser.stream` | `enabled` (bool) | Enables or disables JPEG frame streaming (`0 FPS` when `false`). |
| `browser.input` | `type` (`tap`\|`type`\|`scroll`), optional `x`, `y` (0..1), optional `text`, optional `dx`, `dy` | Forwards remote interaction during takeover. |
| `browser.record` | `action` (`start`\|`stop`), optional `skill_name` | Controls Teach-a-Task `SKILL.md` recording. |
| `desktop.status` | `{}` | Replies with ephemeral (`seq: 0`) `desktopd` state (`enabled`, `state`, `mode`, `display`, `resolution`, `human_takeover`, `streaming_clients`, `frames_emitted`). |
| `desktop.stream` | `enabled` (bool) | Enables or disables on-demand desktop JPEG frame streaming (`0 FPS` when `false` or disconnected). |
| `desktop.input` | `type` (`click`\|`move`\|`drag`\|`scroll`\|`type`\|`key`), optional `x`, `y`, `x2`, `y2`, `button`, `clicks`, `text`, `combo`, `dx`, `dy` | Forwards remote human input to `desktopd`. |
| `desktop.takeover` | `active` (bool) | Pauses or resumes mutating agent `desktop.*` tool calls while a human controls the display. |
| `desktop.secret.type` | `value` (string) | Types sensitive text directly into `desktopd` without writing to SQLite, logs, or LLM transcripts. |
| `mcp.status` | `{}` | Lists secret-free status snapshots for configured MCP servers (including primary Open Connector gateway). |
| `mcp.refresh` | `{}` | Reconnects configured MCP servers and refreshes registered `mcp.<server>.*` tools dynamically. |
| `daemon.status` | `{}` | Replies with ephemeral (`seq: 0`) secret-free telemetry matching `/healthz` plus `readyz` (used over Noise_IK E2EE by remote clients and Locus Hub). |

> **Primary MCP Gateway:** Locus treats **Open Connector** (`https://api.openconnector.dev/mcp` or self-hosted `http://localhost:3000/mcp`) as its primary Streamable HTTP MCP gateway (`mcp.openconnector.*`). Auth keys (`OPEN_CONNECTOR_API_KEY` / vault `openconnector_api_key`) are injected strictly server-side inside `locusd` and never exposed to child processes, logs, or clients.

---

## 6. Remote Server -> Client Messages (`schemas/server_messages.schema.json`)

| `kind` | Payload Fields | Description |
| :--- | :--- | :--- |
| `sync.catchup` | `last_seen_seq`, `events`, optional `bots`, `tasks`, `pending_approvals`, `messages` | Replay response to `sync.request`. |
| `chat.chunk` | `thread_id`, `bot_id`, `task_id`, `text`, `done` | Assistant response content chunk or final message. |
| `task.state` | `task_id`, `bot_id`, `thread_id`, `status`, `tainted`, `step_count`, `max_steps`, `tokens_used`, `cost_usd`, optional `error` | Task lifecycle state change (`queued`, `running`, `waiting_approval`, `waiting_takeover`, `completed`, `failed`, `cancelled`). |
| `step.event` | `task_id`, `thread_id`, `step_index`, `kind` (`llm`\|`tool_call`\|`tool_result`), `payload` | Emitted for each durable `task_steps` checkpoint. |
| `approval.request` | `approval_id`, `task_id`, `bot_id`, `thread_id`, `step_index`, `tool_name`, `args`, `tainted`, optional `review_verdict`, optional `review_note`, `expires_at` | Parks task in `waiting_approval` awaiting human decision. |
| `takeover.request` | `task_id`, `bot_id`, `thread_id`, `reason`, optional `url` | Parks task in `waiting_takeover` for live browser interaction. |
| `secret.form` | `form_id`, `task_id`, `label`, `fields` | Requests masked credential entry without passing values through the LLM. |
| `browser.frame` | `task_id`, `url`, `jpeg_base64`, `width`, `height` | On-demand live browser frame (emitted only when streaming is enabled). |
| `desktop.frame` | `display`, `jpeg_base64`, `width`, `height`, `ts` | Ephemeral (`seq: 0`) on-demand virtual/attach desktop frame (emitted only when `desktop.stream` is enabled). |
| `desktop.status` | `enabled`, `state`, `mode`, `display`, `resolution`, `human_takeover`, `active_workers`, `streaming_clients`, `frames_emitted` | Ephemeral (`seq: 0`) secret-free `desktopd` status reply. |
| `desktop.stream.ok` | `enabled` | Confirms `desktop.stream` state change. |
| `desktop.takeover.ok` | `active` | Confirms `desktop.takeover` state change. |
| `desktop.secret.accepted` | `ok` | Confirms `desktop.secret.type` completed without echoing any secret value. |
| `task.steered` | `task_id`, `accepted` | Confirms whether a `task.steer` message was accepted by an active task. |
| `routine.degraded` | `routine_id`, `bot_id`, `consecutive_zero_inputs`, `reason` | Fired after `N >= 3` consecutive routine runs with `input_count == 0`. |

---

## 7. Local Unix Socket IPC Messages (`schemas/ipc_messages.schema.json`)

In addition to `sync.request`, `chat.send`, `approval.decide`, and `task.cancel`, the local Unix socket supports:

- `ping`: `{}` -> responds with `{"kind": "pong", "payload": {"ok": true, "ts": "..."}}`.
- `bot.list`: `{}` -> responds with `{"kind": "bot.list", "payload": {"bots": [...]}}`.
- `bot.create`: `{"name": "...", "system_prompt": "...", "model": "...", "allowed_tools": [...], "policy_rules": [...]}` -> responds with `{"kind": "bot.created", "payload": {"bot": {...}}}`.
- `task.list`: `{"thread_id": "..."}` (optional) -> responds with `{"kind": "task.list", "payload": {"tasks": [...]}}`.
- `approval.list`: `{"status": "pending"}` (optional) -> responds with `{"kind": "approval.list", "payload": {"approvals": [...]}}`.
- `message.list`: `{"thread_id": "...", "limit": 100}` -> responds with `{"kind": "message.list", "payload": {"messages": [...]}}`.

After receiving `sync.request`, the server emits `sync.catchup` and then streams every subsequent durable `events` row with `seq > catchup_seq` on the same connection in strict monotonic `seq` order.

---

## 8. `browserd` NDJSON Stdio Protocol (`schemas/browserd_messages.schema.json`)

`locusd` spawns `browserd` with a stripped environment and communicates over `stdin`/`stdout` using NDJSON.

- **Commands (`locusd` -> `browserd`):**
  - `open`: `{"id": "...", "op": "open", "url": "https://..."}`
  - `interact`: `{"id": "...", "op": "interact", "action": "click|type|scroll|key", "element_id": "...", "value": "...", "x": 0.5, "y": 0.3}`
  - `collect`: `{"id": "...", "op": "collect", "schema": {...}, "out_file": "/workspace/artifacts/data.json"}`
  - `handoff`: `{"id": "...", "op": "handoff", "reason": "login_required|captcha|manual_review"}`
- **Responses (`browserd` -> `locusd`):**
  - Every response includes `untrusted: true` when carrying DOM content, URLs, or page-derived text, ensuring `locusd` sets `tasks.tainted = 1`.
  - Large datasets are written to `/workspace/artifacts/*.json` instead of being returned inline to LLM context.
