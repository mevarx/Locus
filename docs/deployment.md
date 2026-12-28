# Locus Deployment Guide (Debian 13)

Locus ships with an idempotent installer (`deploy/install.sh`) and a hardened systemd unit (`deploy/locusd.service`) for Debian 13 hosts.

---

## 1. Prerequisites

- Debian 13 VM (unprivileged user namespaces enabled for `bwrap --unshare-all`)
- Root access via `sudo`
- At least 2 GiB total RAM (steady-state `locusd` is capped at `MemoryMax=1536M`)
- Go toolchain (if building from source) or a prebuilt `bin/locus` binary

---

## 2. Automated Installation

From the repository root:

```bash
sudo bash deploy/install.sh
```

What `deploy/install.sh` does:
1. Installs system packages: `bubblewrap`, `sqlite3`, `git`, `ca-certificates`, `curl`, `python3`, `python3-venv`.
2. Creates the unprivileged system user `locus` with home `/var/lib/locus` and shell `/usr/sbin/nologin`.
3. Creates `/opt/locus/browserd`, `/var/lib/locus/bots`, and `/etc/locus` (`0750`).
4. Builds a static `locus` binary (`CGO_ENABLED=0`) into `/usr/local/bin/locus` (or installs `bin/locus` if Go is not present).
5. Sets up `/opt/locus/venv`, installs `browserd/requirements.txt`, and fetches the Camoucat Firefox browser binary as user `locus`.
6. Seeds `/etc/locus/locus.env` (mode `0640`, owned by `root:locus`) **only if it does not already exist**.
7. Installs and enables `/etc/systemd/system/locusd.service`.

---

## 3. Environment Configuration (`/etc/locus/locus.env`)

Edit `/etc/locus/locus.env` to configure secrets and listeners:

```bash
# LLM backend (leave unset to run in deterministic demo mode)
# LLM_BASE_URL=https://api.openai.com/v1
# LLM_API_KEY=

# Popular OpenAI-compatible alternatives:
# OpenCode Zen:  LLM_BASE_URL=https://opencode.ai/zen/v1
# Command Code:  LLM_BASE_URL=https://api.commandcode.ai/provider/v1
# OpenKodo:      LLM_BASE_URL=https://api.openkodo.ai/v1
# Kilo Gateway:  LLM_BASE_URL=https://ai-gateway.kilo.ai/api/v1
# OpenRouter:    LLM_BASE_URL=https://openrouter.ai/api/v1
# NVIDIA NIM:    LLM_BASE_URL=https://integrate.api.nvidia.com/v1
# Google Gemini: LLM_BASE_URL=https://generativelanguage.googleapis.com/v1beta/openai
# Groq:          LLM_BASE_URL=https://api.groq.com/openai/v1
# Cerebras:      LLM_BASE_URL=https://api.cerebras.ai/v1
# DeepSeek:      LLM_BASE_URL=https://api.deepseek.com/v1
# Ollama local:  LLM_BASE_URL=http://127.0.0.1:11434/v1
# CheapLLM:      LLM_BASE_URL=https://cheapllm.shop/v1  (paid credit required)

# Primary MCP Gateway (Open Connector — Cloud or self-hosted)
# OPEN_CONNECTOR_MCP_URL=https://api.openconnector.dev/mcp
# OPEN_CONNECTOR_API_KEY=

# Remote Web PWA & WebSocket listener (/, /api/web/*, /v1/web/ws, /v1/ws, /healthz, /readyz)
# LOCUS_LISTEN=127.0.0.1:8787

# Optional UnifiedPush / ntfy zero-payload wake-up webhook
# LOCUS_NOTIFY_URL=
```

Keep permissions restrictive (`root:locus`, mode `0640`). These secrets are read exclusively by `locusd` and are never passed to `bwrap`, `browserd`, or delegated CLI processes.

---

## 4. Verify, Start, and Pair

1. **Run diagnostics:**
   ```bash
   /usr/local/bin/locus doctor \
     --db /var/lib/locus/locus.db \
     --socket /run/locus/locusd.sock
   ```
2. **Start the daemon:**
   ```bash
   sudo systemctl start locusd.service
   sudo systemctl status locusd.service
   ```
3. **Inspect logs:**
   ```bash
   sudo journalctl -u locusd.service -f
   ```
4. **Verify health probes:**
   ```bash
   curl -fsS http://127.0.0.1:8787/healthz
   curl -fsS http://127.0.0.1:8787/readyz
   ```
5. **Pair the Web App (PWA) or a Noise_IK client (120s single-use token):**
   ```bash
   sudo -u locus /usr/local/bin/locus pair \
     --db /var/lib/locus/locus.db \
     --transport wss://<your-host>/v1/ws
   ```
   Open `https://<your-host>` in any desktop or mobile browser and paste the `pair_token` (or full JSON output). Browser sessions are persisted as SHA-256 hashes in SQLite (`web_sessions`, 30-day TTL) so you stay signed in across `locusd` restarts.
   - **Optional Passkeys (WebAuthn):** After pairing once, open **System (`4`) → BROWSER SESSION → Add Passkey** to enroll Windows Hello / Touch ID / Face ID / a security key for one-tap sign-in (only P-256 public keys are stored in SQLite; `locus pair` remains available as recovery).
   - **Approval Modes:** Toggle between **Restricted** *(default)*, **Safe Turbo** *(keeps taint escalation `ASK`)*, and **Turbo** *(hard blocks like `git.push` to `main`/`master` always remain enforced)* under **System (`4`) → BROWSER SESSION → MODE**.
   - **Open Connector UI:** Enter your Open Connector endpoint URL and API key directly under **System (`4`) → TOOL GATEWAYS (MCP)** (stored in `vault.enc` only).
6. **Revoke a paired device:**
   ```bash
   sudo -u locus /usr/local/bin/locus devices revoke <device_id>
   ```

---

## 5. Installed Paths Summary

| Path | Purpose |
| :--- | :--- |
| `/usr/local/bin/locus` | Static daemon & CLI binary |
| `/opt/locus/browserd/main.py` | Camoucat + Playwright NDJSON worker |
| `/opt/locus/venv/` | Python 3 virtualenv for `browserd` |
| `/var/lib/locus/locus.db` | SQLite WAL database |
| `/var/lib/locus/vault.enc` | Encrypted secret vault |
| `/var/lib/locus/bots/` | Per-bot sandboxed workspaces |
| `/run/locus/locusd.sock` | Local IPC Unix domain socket (`0600`) |
| `/etc/locus/locus.env` | Daemon environment secrets (`root:locus`, `0640`) |
| `/etc/systemd/system/locusd.service` | Hardened systemd unit (`MemoryMax=1536M`) |

---

## 6. Deployment on Altare + OpenAI-Compatible APIs

### Supported OpenAI-Compatible LLM Backends

Locus works with any OpenAI-compatible `/v1/chat/completions` API via `LLM_BASE_URL`, `LLM_API_KEY`, and `--model <model-id>`:

| Provider | `LLM_BASE_URL` | Example `--model` | Notes |
| :--- | :--- | :--- | :--- |
| **OpenCode Go Sub** | `https://opencode.ai/zen/go/v1` | Check `/models` | OpenCode Go subscription OpenAI-compatible route (`https://opencode.ai/inference/go/openai/v1`). |
| **OpenCode Zen** | `https://opencode.ai/zen/v1` | Check `/models` | Rotating free & paid models (`https://opencode.ai/zen/v1/models`). Free-tier models may require the OpenCode client (`HTTP 403` externally). |
| **Command Code Sub** | `https://api.commandcode.ai/provider/v1` | Check `/models` | Provider API for GOAT / Pro / Max / Team plans (`/chat/completions`, `/responses`, `/messages`, `/models`). |
| **GLM Coding Plan (Z.ai)** | `https://api.z.ai/api/coding/paas/v4` | Check `/models` | Dedicated Z.ai Coding Plan endpoint. |
| **MiniMax Coding Plan** | `https://api.minimax.io/v1` | Check `/models` | MiniMax M Plan OpenAI-compatible endpoint. |
| **Kimi Coding Plan** | `https://api.kimi.com/coding/v1` | Check `/models` | Dedicated Kimi Code endpoint (global API: `https://api.moonshot.ai/v1`). |
| **OpenKodo** | `https://api.openkodo.ai/v1` | Check `/models` | OpenAI-compatible chat & responses API (keys typically start with `ok_live_`). |
| **Kilo Gateway** | `https://ai-gateway.kilo.ai/api/v1` | Check `/models` | Drop-in OpenAI-compatible multi-model gateway from Kilo Code. |
| **OpenRouter** | `https://openrouter.ai/api/v1` | `openrouter/free` | Unified gateway with `:free` and paid models. |
| **NVIDIA NIM** | `https://integrate.api.nvidia.com/v1` | Check `/models` | Free developer prototyping tier for open-weight models. |
| **Google Gemini** | `https://generativelanguage.googleapis.com/v1beta/openai` | `gemini-2.5-flash` | Official OpenAI-compat endpoint with AI Studio free tier. |
| **Groq** | `https://api.groq.com/openai/v1` | `llama-3.3-70b-versatile` | Fast inference with free developer tier. |
| **Cerebras** | `https://api.cerebras.ai/v1` | `llama3.1-8b` | High-throughput OpenAI-compatible API. |
| **DeepSeek** | `https://api.deepseek.com/v1` | `deepseek-chat` | Official DeepSeek API (requires API credit). |
| **OpenAI** | `https://api.openai.com/v1` | `gpt-4o-mini` | Default `--model` when unset. |
| **Ollama (local)** | `http://127.0.0.1:11434/v1` | `qwen2.5-coder:7b` | Self-hosted local models, no API key needed. |
| **CheapLLM** | `https://cheapllm.shop/v1` | `qwen4-35b-a3b` | Paid credit now required on all models (`HTTP 402` without credit). |

- **Quick curl verification:**
  ```bash
  curl "$LLM_BASE_URL/chat/completions" \
    -H "Authorization: Bearer $LLM_API_KEY" \
    -H "Content-Type: application/json" \
    -d '{
      "model": "<model-id>",
      "messages": [{"role": "user", "content": "Hello!"}]
    }'
  ```
- **Configure in `locusd`:** Set `LLM_BASE_URL` and `LLM_API_KEY` in `/etc/locus/locus.env`, and pass `--llm openai --model <model-id>` via a systemd drop-in override:
  ```bash
  sudo mkdir -p /etc/systemd/system/locusd.service.d
  cat <<'EOF' | sudo tee /etc/systemd/system/locusd.service.d/model.conf
  [Service]
  ExecStart=
  ExecStart=/usr/local/bin/locus serve --db /var/lib/locus/locus.db --vault /var/lib/locus/vault.enc --socket /run/locus/locusd.sock --workspace-root /var/lib/locus/bots --llm openai --model <model-id>
  EOF
  sudo systemctl daemon-reload && sudo systemctl restart locusd.service
  ```

> **Windows PowerShell tip:** When piping `LLM_API_KEY` over SSH into `/etc/locus/locus.env`, always strip `\r` with `tr -d '\r'` so Go's `net/http` client doesn't reject the `Authorization` header with `invalid header field value`.

### Altare Free Tier Breakdown ([docs.altare.gg/platform/plans](https://docs.altare.gg/platform/plans))

- **Always Free Team Pool ($0/mo):** 6 GB RAM, 150% CPU (1.5 vCPUs), 10 GB disk, 4 server slots, 3 snapshots, plus 10 GB U3 storage, 1 GB KV, 1 Postgres (256 MB / 1 GB), 1 MySQL, 1 Valkey (64 MB), 3 Queues, 10 Edge Functions, 5 DNS zones, and 5 HTTP cron jobs.
- **Workstations Beta (Full Linux VMs in London):**
  - **Always Free Early Testers** (`altr experiments join workstations`): up to 2 VMs with **2 vCPUs, 4 GB RAM, 60 GB disk** included free (idle auto-stop capped at `2h` max).
  - **Altare Plus ($7.99/mo):** up to 3 VMs with **6 vCPUs, 12 GB RAM, 180 GB disk** included and `--auto-stop off` for uninterrupted 24/7 operation.
- **Altare Go:** Up to 3 concurrent ephemeral Debian 13 containers (4 CPUs, 8 GB RAM, 40 GB disk, `10m`–`12h` TTL) for builds and testing.

### Provisioning & SSH Access with `altr` (`v0.8.1+`)

1. **Generate an SSH key pair** (and paste `~/.ssh/id_ed25519.pub` into the Altare dashboard when creating a VM/sandbox):
   ```bash
   ssh-keygen -t ed25519 -C "locus-vm"
   cat ~/.ssh/id_ed25519.pub
   ```
2. **Install & authenticate:**
   ```bash
   curl -fsSL https://altare.gg/install.sh | sh
   altr login
   ```
   *(For headless CI or remote agents without a browser, run `altr token` on a signed-in machine and export `ALTARE_TOKEN` on the remote host.)*
3. **Create and connect to a Debian 13 host:**
   ```bash
   # Workstation VM (recommended — supports systemd + bwrap):
   altr experiments join workstations
   altr ws create locus --distro debian-13 --vcpus 2 --memory 4G --disk 32G --preset developer --wait
   altr ws ssh locus

   # Or Team Pool Sandbox (container, PID 1 = tini, no systemd, bwrap falls back to restricted):
   altr server create locus --template "Debian 13" --location us-iad --memory 2048 --disk 8192 --cpu 150
   ssh -o ConnectTimeout=30 -p <port> root@<host>
   ```
4. **Access the Web PWA privately via SSH port forwarding (or publicly via `altr tunnel`):**
   ```bash
   # Private local testing (keeps port 8787 bound to 127.0.0.1):
   ssh -o ServerAliveInterval=30 -p <port> -N -L 8787:127.0.0.1:8787 root@<host>
   # Open http://127.0.0.1:8787, then pair:
   ssh -o ConnectTimeout=30 -p <port> root@<host> \
     "/usr/local/bin/locus pair --db /var/lib/locus/locus.db --transport ws://127.0.0.1:8787/v1/ws"

   # Or expose over public HTTPS/wss://:
   altr tunnel 8787
   # Or open a raw TCP port (46000-47999) and terminate TLS with Caddy:
   altr ws ports add locus 8787 --label ws
   ```

---

## 7. Optional Full-Computer GUI (`--enable-desktop`)

On larger VMs (**4+ GiB RAM recommended**) or Linux homelabs, you can enable the opt-in **`desktopd`** sidecar to give Locus full-computer GUI control and live streaming inside the Web PWA **Desktop (`5`)** tab. It is **disabled by default** so small VMs stay under `1.5 GiB` RAM.

1. **Install X11 dependencies (Debian 13):**
   ```bash
   sudo bash deploy/install.sh --with-desktop
   ```
   *(Installs `xvfb`, `openbox`, `xdotool`, `scrot`, `xterm`, copies `desktopd/main.py` to `/opt/locus/desktopd/`, and installs optional `mss` + `Pillow` for fast JPEG capture.)*
2. **Start `locusd` in `virtual` mode (isolated headless VM display):**
   ```bash
   locus serve --enable-desktop --desktop-mode virtual --desktop-display :99 --desktop-resolution 1280x720
   ```
   *(Or set `LOCUS_ENABLE_DESKTOP=1`, `LOCUS_DESKTOP_MODE=virtual`, `LOCUS_DESKTOP_DISPLAY=:99`, `LOCUS_DESKTOP_RESOLUTION=1280x720` in `/etc/locus/locus.env`.)*
3. **Or attach to an existing Linux homelab desktop (`attach` mode):**
   ```bash
   locus serve --enable-desktop --desktop-mode attach --desktop-display :0
   ```
   > **Warning:** In `attach` mode, the agent controls your live desktop cursor and keyboard. Use **Restricted** mode (or click **Take over** in the Desktop tab) when working alongside it.
4. **Security & idle guarantees:**
   - `desktopd` runs with a **stripped environment** (zero `LLM_API_KEY` or vault secrets).
   - No VNC port (`5900`) is exposed publicly; frames travel over the authenticated `/v1/web/ws` session behind Passkeys + `HttpOnly; SameSite=Strict`.
   - Streaming emits **`0 FPS`** whenever no Desktop tab is actively streaming, and stops automatically on tab switch, page hide, or WebSocket disconnect.
   - Use **Type secret** inside the Desktop tab to type passwords directly into `desktopd` without touching SQLite, logs, or LLM transcripts.

5. **Cross-platform notes (Windows & macOS):**
   - On **Windows** and **macOS**, `--enable-desktop` automatically runs in `native` mode (no `Xvfb` needed):
     - **Windows:** `mss` + `Pillow` (fallback: PowerShell `System.Drawing`) for capture, stdlib `ctypes` (`SendInput` / `SetCursorPos`) for input.
     - **macOS:** `mss` + `Pillow` (fallback: `screencapture`) for capture, `Quartz` / `cliclick` / `osascript` for input (grant Screen Recording & Accessibility permissions to your terminal/Python).
   - Build static binaries for all three platforms from `daemon/` with `CGO_ENABLED=0`:
     ```bash
     GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -o ../bin/locus-linux-amd64 ./cmd/locus
     GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -o ../bin/locus-darwin-arm64 ./cmd/locus
     GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o ../bin/locus-windows-amd64.exe ./cmd/locus
     ```
4. **Enable coding agents to monitor and tune VMs via `altr mcp`:**
   ```bash
   claude mcp add altare -- altr mcp
   altr skill install
   ```
   Useful tuning commands:
   ```bash
   altr ws catalog                                              # check included free allowance vs usage
   altr ws metrics locus --timeframe day                        # CPU, RAM, disk, network utilization
   altr ws resize locus --vcpus 2 --memory 4G --disk 60G        # resize compute (restarts) or grow disk live
   altr ws restart locus
   altr ws set locus --auto-stop 2h --startup-script @boot.sh   # tune idle stop, schedule, or root boot script
   altr ws snapshots take locus -m "before-upgrade"             # up to 5 disk snapshots per VM
   altr ws exec locus -- 'systemctl status locusd && free -m'   # run root commands via QEMU guest agent
   ```
