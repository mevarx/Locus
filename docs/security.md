# Locus Security Model

Locus assumes that external content (web pages, emails, webhooks, third-party MCP responses) is potentially adversarial and that remote networks and child processes must be treated as untrusted.

---

## 1. Non-Negotiable Invariants

1. **Zero Framework Dependency**: No LangChain, ZeroClaw, OpenClaw, or Docker-in-Docker. Reduced attack surface and auditable Go, Python, and vanilla Web code.
2. **Strict Secret Isolation**: Only `locusd` may read `LLM_API_KEY`, OAuth refresh tokens, `OPEN_CONNECTOR_API_KEY`, `GITHUB_TOKEN`, or `vault.enc`. Child processes (`bwrap`, `browserd`, coding CLIs) are spawned with stripped environments containing zero host secrets.
3. **Offline-First Autonomy**: Client disconnection cannot stall approval timeouts, routines, or watchers.
4. **Deterministic Taint Escalation**: Untrusted input (`browser.*`, `gmail.read`, webhooks, or any tool returning `untrusted: true`) sets `tasks.tainted = 1`. While tainted, external side-effect tools are forced to `ASK` in deterministic Go code (`internal/policy/`).
5. **Idempotent Execution**: Side-effect tools compute `sha256(task_id + ":" + step_index + ":" + tool_name + ":" + canonical_args_json)` before running. If `idempotency_keys.status == 'done'`, the cached `result_json` is returned without re-executing.
6. **Resource Caps**: `locusd.service` enforces `MemoryMax=1536M`. `browserd` is single-slot (max 1 Camoucat context) and emits `0 FPS` when streaming is off.
7. **No Raw Secret Logging**: `secret.form` and `secret.submit` payloads are routed straight to `browserd` or `vault.enc` and are never written to `messages`, `task_steps`, `events`, logs, or LLM transcripts.

---

## 2. Taint Escalation Matrix

Once a task ingests any untrusted content (`tasks.tainted == 1`), the policy engine prevents prompt injection from triggering silent external side effects:

| Tool Category | Examples | Policy While Tainted |
| :--- | :--- | :--- |
| External VCS / PR | `git.push`, `github.create_pr` | Forced `ASK` |
| Outbound Messaging | `gmail.send`, `gmail.trash` | Forced `ASK` |
| Networked Sandbox | network-enabled `bwrap` | Forced `ASK` |
| Write MCP Tools | mutating `mcp.*` calls | Forced `ASK` |

Human decisions (`approval.decide`) support `allow_once`, `always_allow`, or `reject` (with optional `edited_args`). Rejections and argument edits record a `correction` memory row so future runs learn from the intervention.

---

## 3. Single-Use Pairing, Browser Sessions & Device Revocation

Remote pairing uses Trust-On-First-Use (TOFU) with short-lived single-use tokens (`120s` TTL):

1. An operator runs `locus pair` over SSH (or local terminal). `locusd` stores only the hash of a single-use `pair_token` in `pair_tokens` and prints a pairing JSON payload (`v`, `transport`, `vm_pubkey`, `pair_token`).
2. **Self-Hosted Web App (PWA):** The user pastes `pair_token` (or the full JSON) into `POST /api/web/pair`. `locusd` immediately burns the token, registers a paired device row, and sets an opaque `HttpOnly; SameSite=Strict` session cookie (`__Host-locus_session` with `Secure` over HTTPS). `/v1/web/ws` enforces strict same-origin `Origin` checks against CSWSH, and `POST /api/web/logout` invalidates the server-side session and emits `Clear-Site-Data`. All assets ship under strict CSP (`script-src 'self'`, `style-src 'self'`, `frame-ancestors 'none'`, `object-src 'none'`), `X-Frame-Options: DENY`, and zero `innerHTML` sinks.
3. **Noise_IK Remote Clients (`/v1/ws`):** Clients present `pair_token` and an Ed25519 public key during the **Noise_IK** handshake to upgrade the WebSocket to an end-to-end encrypted channel.
4. Running `locus devices revoke <device_id>` sets `paired_devices.revoked_at` and immediately terminates any active Web PWA or Noise_IK session for that device.

---

## 4. Zero-Payload Push Notifications

When `LOCUS_NOTIFY_URL` is configured (UnifiedPush / ntfy), `locusd` sends empty wake-up pings containing no message text, tool arguments, or secrets. Clients wake up, reconnect over an authenticated transport, and fetch the actual event stream via `sync.request`.

---

## 5. Secret-Free Health Probes

`GET /healthz` and `GET /readyz` expose only operational status (uptime, goroutines, heap allocation vs `1536 MiB` cap, `sandbox_mode`/`sandbox_reason`, `llm_mode`, `browserd` worker/stream state, and MCP gateway counts). They never expose API keys, tokens, session cookies, prompts, or PII.

---

## 6. Systemd Hardening (`deploy/locusd.service`)

In production, `locusd` runs as the dedicated unprivileged `locus` user with:
- `MemoryMax=1536M`
- `NoNewPrivileges=true`
- `PrivateTmp=true`
- `ProtectSystem=strict`
- `ProtectHome=true`
- `ReadWritePaths=/var/lib/locus /run/locus`
- `/etc/locus/locus.env` owned by `root:locus` with mode `0640`
