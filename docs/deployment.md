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
# LLM_API_KEY=

# Primary MCP Gateway (Open Connector — Cloud or self-hosted)
# OPEN_CONNECTOR_MCP_URL=https://api.openconnector.dev/mcp
# OPEN_CONNECTOR_API_KEY=

# Remote WebSocket listener (/v1/ws over Noise_IK)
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
4. **Pair the Android app (120s single-use token):**
   ```bash
   sudo -u locus /usr/local/bin/locus pair \
     --db /var/lib/locus/locus.db \
     --transport wss://<your-host>/v1/ws
   ```
5. **Revoke a paired device:**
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
