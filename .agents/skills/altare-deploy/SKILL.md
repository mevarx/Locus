---
name: altare-deploy
description: Install the Altare `altr` CLI, connect the `altr mcp` server, provision a free Debian 13 Workstation VM or Team Pool Sandbox on Altare, deploy and configure `locusd` (with OpenCode Zen, OpenRouter, Gemini, Groq, OpenAI, or other OpenAI-compatible inference), expose HTTPS/`wss://` via `altr tunnel` or SSH port forwarding, pair the Web PWA or Locus Hub, and monitor or tune the VM. Use when the user asks to set up, deploy, host, tunnel, resize, snapshot, or diagnose Locus on Altare.
---

# Altare CLI, MCP & Locus Deployment Skill

Use this skill to take a fresh environment from zero to a running, paired `locusd` instance on Altare (`docs.altare.gg`) using the **`altr` CLI** and **`altr mcp`**.

## Guardrails (Always Follow)

1. **Secrets & auth:** Never ask for, print, log, or commit `ALTARE_TOKEN`, `LLM_API_KEY`, `OPENCODE_API_KEY`, `OPENROUTER_API_KEY`, `OPEN_CONNECTOR_API_KEY`, or raw `pair_token` values. Have the user sign in via `altr login` (or supply `ALTARE_TOKEN` via environment).
2. **Free-tier check first:** Run `altr ws catalog` (or MCP `workstation_catalog`) before creating or resizing VMs. Stop and ask the user before any resize beyond included free quota or any destructive action (delete/restore).
3. **Locus invariants:** Keep `MemoryMax=1536M` (`deploy/locusd.service`), `/etc/locus/locus.env` owned by `root:locus` mode `0640`, and all secrets strictly inside `locusd` (never passed to child processes).
4. **Line endings:** Keep `*.sh`, `*.service`, and `*.sql` strictly `LF` (enforced by `.gitattributes`).

---

## Step 1: Install & Authenticate `altr` CLI

1. Check if `altr` is already installed:
   ```bash
   command -v altr && altr --version
   ```
2. If missing, install it:
   - **Linux / macOS / WSL:**
     ```bash
     curl -fsSL https://altare.gg/install.sh | sh
     ```
   - On Windows without WSL, follow https://docs.altare.gg/cli or run the Linux installer inside WSL / the target VM.
3. Verify auth (non-interactive if `ALTARE_TOKEN` is set; otherwise ask the user to run `altr login`):
   ```bash
   altr ws catalog
   ```
   *(Headless agents: ask the user to run `altr token` on a signed-in machine and export `ALTARE_TOKEN`.)*

---

## Step 2: Connect `altr mcp` & Official Skill

Connect Altare's built-in MCP server so agents can manage VMs through structured tools with built-in guardrails:

- **Claude Code:**
  ```bash
  claude mcp add altare -- altr mcp
  altr skill install --project   # or omit --project for ~/.claude/skills/altare
  ```
- **Other MCP clients (Cursor / Antigravity / generic JSON):**
  ```json
  {
    "mcpServers": {
      "altare": {
        "command": "altr",
        "args": ["mcp"]
      }
    }
  }
  ```

---

## Step 3: Provision a Free Debian 13 Host

Check included quota first with `altr ws catalog` / `workstation_catalog`, then choose **Option A** (recommended) or **Option B**:

- **Option A — Workstation VM (recommended: full KVM Debian 13, `systemd`, `bwrap --unshare-all`):**
  Included free for Early Testers: up to 2 VMs, 2 vCPUs, 4 GB RAM, 60 GB disk (`2h` max idle auto-stop on free tier).
  ```bash
  altr experiments join workstations
  altr ws create locus --distro debian-13 --vcpus 2 --memory 4G --disk 32G --preset developer --wait
  ```
- **Option B — Always-Free Team Pool Sandbox (24/7 container, no `systemd`):**
  Uses the free 6 GB RAM / 150% CPU / 10 GB disk pool.
  ```bash
  altr server create locus --template "Debian 13" --location us-iad --memory 2048 --disk 8192 --cpu 150
  ```

---

## Step 4: Install & Configure `locusd`

### On a Workstation VM (`systemd` + `bwrap`)

Run diagnostics/install via `altr ws exec locus -- '...'` (MCP: `workstation_exec`) or `altr ws ssh locus`:

```bash
altr ws exec locus -- '
  set -euo pipefail
  if [ ! -d /opt/Locus ]; then
    git clone https://github.com/mevarx/Locus.git /opt/Locus
  fi
  cd /opt/Locus
  git pull --ff-only
  bash deploy/install.sh
'
```

Configure `/etc/locus/locus.env` (mode `0640`, owner `root:locus`) — populate `LLM_API_KEY` securely without printing it to stdout:

```bash
# Required keys in /etc/locus/locus.env:
#   LLM_BASE_URL=https://openrouter.ai/api/v1   (or https://opencode.ai/zen/v1, https://api.commandcode.ai/provider/v1, https://api.openkodo.ai/v1, https://ai-gateway.kilo.ai/api/v1, https://integrate.api.nvidia.com/v1, https://api.groq.com/openai/v1, https://generativelanguage.googleapis.com/v1beta/openai, https://api.openai.com/v1)
#   LLM_API_KEY=<secret>
#   LOCUS_LISTEN=127.0.0.1:8787
# Note: CheapLLM (https://cheapllm.shop/v1, model qwen4-35b-a3b) now requires paid credit (HTTP 402 without credit).
# Note: OpenCode Zen free-tier models rotate and may restrict direct API requests outside the OpenCode client (HTTP 403).
# Optional:
#   OPEN_CONNECTOR_MCP_URL=https://api.openconnector.dev/mcp
#   OPEN_CONNECTOR_API_KEY=<secret>
#   LOCUS_NOTIFY_URL=<ntfy-or-unifiedpush-url>
```

To pass a custom `--model`, add a systemd drop-in override:

```bash
altr ws exec locus -- '
  mkdir -p /etc/systemd/system/locusd.service.d
  cat <<'\''EOF'\'' > /etc/systemd/system/locusd.service.d/model.conf
[Service]
ExecStart=
ExecStart=/usr/local/bin/locus serve --db /var/lib/locus/locus.db --vault /var/lib/locus/vault.enc --socket /run/locus/locusd.sock --workspace-root /var/lib/locus/bots --llm openai --model <model-id>
EOF
  systemctl daemon-reload
  systemctl restart locusd.service
'
```

### On a Team Pool Sandbox (no `systemd`)

SSH in (`altr ssh locus` or `ssh -o ConnectTimeout=30 -p <port> root@<host>`), cross-compile or build the static binary, and launch `locus serve` directly in `tmux` or background (`nohup`):

```bash
git clone https://github.com/mevarx/Locus.git && cd Locus/daemon
CGO_ENABLED=0 go build -o ../bin/locus ./cmd/locus
cd ..
LOCUS_LISTEN="127.0.0.1:8787" ./bin/locus serve --llm openai --model <model-id>
```
*(Pass `LLM_BASE_URL` and `LLM_API_KEY` via `/etc/locus/locus.env` with `tr -d '\r'` to strip Windows CRLF. Restart with `pkill -x locus`, not `pkill -f`. Note that `bwrap` falls back to `restricted` mode in unprivileged containers.)*

For local testing without exposing port `8787` publicly, forward it over SSH:
```bash
ssh -o ServerAliveInterval=30 -p <port> -N -L 8787:127.0.0.1:8787 root@<host>
```

---

## Step 5: Verify Health & Expose HTTPS/`wss://`

1. Verify daemon health and readiness inside the VM:
   ```bash
   altr ws exec locus -- '
     /usr/local/bin/locus doctor --db /var/lib/locus/locus.db --socket /run/locus/locusd.sock
     curl -fsS http://127.0.0.1:8787/healthz && echo
     curl -fsS http://127.0.0.1:8787/readyz && echo
     systemctl status locusd.service --no-pager -l
   '
   ```
   Confirm `sandbox_mode` is `"bwrap"` on a Workstation VM, `status` is `"ok"`, and `readyz` is `"ready"`.
2. Expose port `8787` over HTTPS / `wss://`:
   - **Quickest (no TLS setup):** run `altr tunnel 8787` on the host/VM to obtain an `https://` / `wss://` endpoint.
   - **Persistent custom domain:** open a public port via `altr ws ports add locus 8787 --label ws` (MCP: `workstation_ports_add`) and terminate TLS with Caddy.
3. Generate a single-use 120-second pairing payload for the **embedded Web PWA** or **Locus Hub**:
   ```bash
   sudo -u locus /usr/local/bin/locus pair \
     --db /var/lib/locus/locus.db \
     --transport wss://<your-tunnel-or-domain>/v1/ws
   ```
   Tell the user to paste the `pair_token` (or full JSON for Locus Hub's Noise_IK E2EE modal) directly into their browser — never commit or store it.

---

## Step 6: Day-2 VM Monitoring & Tuning Reference

| Task | `altr` CLI Command | `altr mcp` Tool |
| :--- | :--- | :--- |
| Check free quota & usage | `altr ws catalog` | `workstation_catalog` |
| View CPU / RAM / disk / network | `altr ws metrics locus --timeframe day` | `workstation_metrics` |
| Resize VM (ask before paid tier) | `altr ws resize locus --vcpus 2 --memory 4G --disk 60G && altr ws restart locus` | `workstation_resize` + `workstation_power` |
| Tune auto-stop / schedule / boot script | `altr ws set locus --auto-stop 2h --schedule "08:00-22:00 daily UTC" --startup-script @boot.sh` | `workstation_update` |
| Snapshot before upgrade / rollback | `altr ws snapshots take locus -m "pre-upgrade"` / `altr ws snapshots restore locus <id>` | `workstation_snapshot_take` / `workstation_snapshot_restore` |
| Root diagnostics without SSH | `altr ws exec locus -- 'systemctl status locusd && free -m'` | `workstation_exec` |
| Open / remove public port | `altr ws ports add locus 8787 --label ws` / `altr ws ports rm locus <port>` | `workstation_ports_add` / `workstation_ports_remove` |
| Ephemeral 4-CPU / 8 GB build box | `altr go -d --json` / `altr go exec <id> -- '...'` | `go_start` / `go_exec` |

## Troubleshooting

- **`/readyz` fails or daemon won't start:** Check `altr ws exec locus -- 'journalctl -u locusd.service -n 50 --no-pager'`.
- **`sandbox_mode: "restricted"` on Linux:** Install `bubblewrap` and verify unprivileged user namespaces are enabled on the VM.
- **`deploy/install.sh: $'\r': command not found`:** Ensure LF line endings (`tr -d '\r' < deploy/install.sh | sudo bash`).
- **Pairing token rejected:** Tokens expire after **120 seconds** and are single-use; re-run `locus pair`.
