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

# Free $0 inference option (CheapLLM: qwen4-35b-a3b / API model ID qwen4-a35-a3b)
# LLM_BASE_URL=https://cheapllm.shop/v1
# LLM_API_KEY=<CHEAPLLM_API_KEY>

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
   Open `https://<your-host>` in any desktop or mobile browser and paste the `pair_token` (or full JSON output).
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

## 6. Zero-Cost Deployment on Altare + CheapLLM ($0/month)

### Free LLM Backend: CheapLLM (`qwen4-35b-a3b`)

- **Cost:** $0 — no hourly limit, no credit required.
- **Limits & capabilities:** Up to 4 concurrent requests per account, 1,048,576-token context window, multimodal image input, `/v1/chat/completions`, `/v1/messages` (Claude Code), and web chat.
- **Quick curl verification:**
  ```bash
  curl https://cheapllm.shop/v1/chat/completions \
    -H "Authorization: Bearer $CHEAPLLM_API_KEY" \
    -H "Content-Type: application/json" \
    -d '{
      "model": "qwen4-a35-a3b",
      "messages": [{"role": "user", "content": "Hello!"}]
    }'
  ```
- **Configure in `locusd`:** Set `LLM_BASE_URL=https://cheapllm.shop/v1` and `LLM_API_KEY=<CHEAPLLM_API_KEY>` in `/etc/locus/locus.env`, and pass `--llm openai --model qwen4-a35-a3b` via a systemd drop-in override:
  ```bash
  sudo mkdir -p /etc/systemd/system/locusd.service.d
  cat <<'EOF' | sudo tee /etc/systemd/system/locusd.service.d/model.conf
  [Service]
  ExecStart=
  ExecStart=/usr/local/bin/locus serve --db /var/lib/locus/locus.db --vault /var/lib/locus/vault.enc --socket /run/locus/locusd.sock --workspace-root /var/lib/locus/bots --llm openai --model qwen4-a35-a3b
  EOF
  sudo systemctl daemon-reload && sudo systemctl restart locusd.service
  ```

### Altare Free Tier Breakdown ([docs.altare.gg/platform/plans](https://docs.altare.gg/platform/plans))

- **Always Free Team Pool ($0/mo):** 6 GB RAM, 150% CPU (1.5 vCPUs), 10 GB disk, 4 server slots, 3 snapshots, plus 10 GB U3 storage, 1 GB KV, 1 Postgres (256 MB / 1 GB), 1 MySQL, 1 Valkey (64 MB), 3 Queues, 10 Edge Functions, 5 DNS zones, and 5 HTTP cron jobs.
- **Workstations Beta (Full Linux VMs in London):**
  - **Always Free Early Testers** (`altr experiments join workstations`): up to 2 VMs with **2 vCPUs, 4 GB RAM, 60 GB disk** included free (idle auto-stop capped at `2h` max).
  - **Altare Plus ($7.99/mo):** up to 3 VMs with **6 vCPUs, 12 GB RAM, 180 GB disk** included and `--auto-stop off` for uninterrupted 24/7 operation.
- **Altare Go:** Up to 3 concurrent ephemeral Debian 13 containers (4 CPUs, 8 GB RAM, 40 GB disk, `10m`–`12h` TTL) for builds and testing.

### Provisioning & Agent VM Tuning with `altr` (`v0.8.1+`)

1. **Install & authenticate:**
   ```bash
   curl -fsSL https://altare.gg/install.sh | sh
   altr login
   ```
   *(For headless CI or remote agents without a browser, run `altr token` on a signed-in machine and export `ALTARE_TOKEN` on the remote host.)*
2. **Create a Debian 13 Workstation VM:**
   ```bash
   altr experiments join workstations
   altr ws create locus --distro debian-13 --vcpus 2 --memory 4G --disk 32G --preset developer --wait
   altr ws ssh locus
   ```
3. **Expose `/v1/ws` securely:**
   ```bash
   altr tunnel 8787
   # Or open a raw TCP port (46000-47999) and terminate TLS with Caddy:
   altr ws ports add locus 8787 --label ws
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
