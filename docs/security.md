# Locus Security Model

Locus assumes that external content (web pages, emails, webhooks, third-party MCP responses) is potentially adversarial and that remote networks and child processes must be treated as untrusted.

---

## 1. Non-Negotiable Invariants

1. **Zero Framework Dependency**: No LangChain, ZeroClaw, OpenClaw, or Docker-in-Docker. Reduced attack surface and auditable Go/Python/Kotlin code.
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

## 3. TOFU QR Pairing & Device Revocation

Remote pairing uses Trust-On-First-Use (TOFU) with short-lived single-use tokens:

1. An operator runs `locus pair` over SSH. `locusd` creates a single-use `pair_token` with a **120-second TTL** and prints a QR JSON payload (`v`, `transport`, `vm_pubkey`, `pair_token`).
2. The Android app scans the QR, generates an Ed25519 keypair in hardware-backed Android Keystore, and performs a **Noise_IK** handshake presenting `pair_token` and its public key.
3. On success, `locusd` immediately burns `pair_token`, records the device in `paired_devices`, and upgrades the connection to E2EE.
4. Running `locus devices revoke <device_id>` sets `paired_devices.revoked_at` and immediately terminates any active session authenticated by that key.

---

## 4. Zero-Payload Push Notifications

When `LOCUS_NOTIFY_URL` is configured (UnifiedPush / ntfy), `locusd` sends empty wake-up pings containing no message text, tool arguments, or secrets. The Android client wakes up, reconnects over Noise_IK, and fetches the actual event stream via `sync.request`.

---

## 5. Systemd Hardening (`deploy/locusd.service`)

In production, `locusd` runs as the dedicated unprivileged `locus` user with:
- `MemoryMax=1536M`
- `NoNewPrivileges=true`
- `PrivateTmp=true`
- `ProtectSystem=strict`
- `ProtectHome=true`
- `ReadWritePaths=/var/lib/locus /run/locus`
- `/etc/locus/locus.env` owned by `root:locus` with mode `0640`
