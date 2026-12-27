<div align="center">
  <img src="docs/assets/locus-logo.png" alt="Locus Logo" width="96" />
  <h1>Locus (<code>locus.v1</code>)</h1>
  <p>
    <a href="https://github.com/mevarx/Locus/actions/workflows/ci.yml"><img src="https://github.com/mevarx/Locus/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
    <img src="https://img.shields.io/badge/protocol-locus.v1-blue" alt="Protocol" />
    <img src="https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white" alt="Go" />
    <img src="https://img.shields.io/badge/Python-3.12-3776AB?logo=python&logoColor=white" alt="Python" />
    <img src="https://img.shields.io/badge/Web%20App-Self--Hosted%20PWA-F06019" alt="Web PWA" />
    <img src="https://img.shields.io/badge/SQLite-WAL-003B57?logo=sqlite&logoColor=white" alt="SQLite" />
    <img src="https://img.shields.io/badge/RAM%20cap-%E2%89%A4%201.5%20GiB-success" alt="Memory Cap" />
    <img src="https://img.shields.io/badge/security-zero--trust-critical" alt="Zero Trust" />
    <img src="https://img.shields.io/badge/license-AGPL--3.0-blue" alt="License: AGPL-3.0" />
  </p>
</div>

Locus is a self-hosted, zero-trust AI agent daemon and companion control plane built from scratch without agent frameworks or Docker-in-Docker. It runs 24/7 as an unprivileged systemd service (`locusd`) on a Linux VM with a `<= 1.5 GiB` steady-state RAM ceiling, orchestrating sandboxed tool execution, a stealth Camoucat browser worker (`browserd`), MCP tool gateways, local CLI/TUI control, and an embedded **Self-Hosted Web App (PWA)** installable on desktop, Android, and iOS with zero app-store friction.

---

## Core Design Principles

1. **Zero framework dependency** — Built directly in Go, Python, and vanilla Web standards without LangChain, ZeroClaw, OpenClaw, or Docker-in-Docker.
2. **Strict secret isolation** — Only `locusd` reads `LLM_API_KEY`, OAuth tokens, and encrypted vault entries. Child processes (`bwrap`, `browserd`, coding CLIs) are spawned with stripped environments, and an in-memory `strings.Replacer` secret redactor scrubs tool outputs before persisting or sending to the LLM.
3. **Offline-first clients** — `locusd` executes tasks, routines, and watchers continuously regardless of whether the Web App or TUI is connected.
4. **Deterministic taint escalation** — Ingesting untrusted external content (`browser.*`, `gmail.read`, webhooks, or any tool returning `untrusted: true`) marks `tasks.tainted = 1`. While tainted, side-effect tools (`git.push`, `github.create_pr`, `gmail.send`, `gmail.trash`, network-enabled `bwrap`, write MCP tools) are forced to `ASK` in Go code.
5. **Idempotent side effects** — Tool executions are keyed by `sha256(task_id + ":" + step_index + ":" + tool_name + ":" + canonical_args_json)`. Completed keys return cached results without re-execution.
6. **Hard resource caps** — Steady-state memory is capped at `1536M` (`locusd.service`). `browserd` is guarded by a single-slot mutex (max 1 Camoucat context) and emits `0 FPS` when live streaming is disabled.
7. **Zero raw secret logging** — `secret.form` / `secret.submit` payloads are injected directly into `browserd` or the vault and are never written to `messages`, `task_steps`, `events`, or LLM transcripts.

See [protocol/locus.v1.md](protocol/locus.v1.md) for the normative wire protocol specification and [docs/security.md](docs/security.md) for the full threat model.

---

## Architecture Overview

```mermaid
flowchart LR
    subgraph Clients
        TUI["Local CLI / TUI\n(locus tui)"]
        WebPWA["Self-Hosted Web PWA\n(Embedded in locusd)"]
    end

    subgraph VM["Linux VM (<= 1.5 GiB RAM)"]
        subgraph Daemon["locusd (Go)"]
            IPC["Unix Socket IPC\nNDJSON (0600)"]
            WS["Web PWA & WS\n(/, /v1/web/ws, /v1/ws)"]
            Runtime["Runtime Engine\n& Policy / Taint Gate"]
            Store[("SQLite WAL\n+ Event Log")]
            Vault[("Encrypted Vault\nvault.enc")]
            Autonomy["Cron / Routine\nRunner"]
        end

        Bwrap["Bubblewrap Sandbox\n(bwrap --unshare-all)"]
        Browserd["browserd (Python)\nCamoucat + Playwright"]
    end

    subgraph External
        LLM["OpenAI-Compatible LLM"]
        MCP["MCP Gateway\n(Open Connector)"]
        GitHub["GitHub / Gmail APIs"]
        Push["UnifiedPush / ntfy\n(zero-payload ping)"]
    end

    TUI -->|NDJSON| IPC
    WebPWA -->|HTTPS + HttpOnly Session / WSS| WS
    IPC --> Runtime
    WS --> Runtime
    Autonomy --> Runtime
    Runtime --> Store
    Runtime --> Vault
    Runtime -->|stripped env| Bwrap
    Runtime -->|NDJSON stdio, stripped env| Browserd
    Runtime --> LLM
    Runtime --> MCP
    Runtime --> GitHub
    Daemon --> Push
```

---

## Repository Layout

```text
.
├── browserd/                 # Python Camoucat + Playwright NDJSON stdio worker
│   ├── main.py
│   └── requirements.txt
├── daemon/                   # Go daemon, CLI, TUI, and embedded Web PWA
│   ├── cmd/locus/            # CLI entrypoint (`serve`, `tui`, `doctor`, `pair`, ...)
│   └── internal/
│       ├── autonomy/         # Scheduled cron & routine runner
│       ├── browser/          # browserd supervisor, tools, Teach-a-Task recorder
│       ├── ipc/              # Local Unix domain socket NDJSON server/client
│       ├── policy/           # Canonical JSON, taint/ASK rules, auto-reviewer, secret redactor
│       ├── runtime/          # Task engine, LLM client, context budget, workspace tools
│       ├── sandbox/          # Bubblewrap runner & CLI delegation
│       ├── store/            # SQLite WAL store & SQL migrations
│       ├── tools/            # MCP manager, Open Connector, GitHub, Gmail
│       ├── transport/        # WebSocket /v1/ws & /v1/web/ws, Noise_IK, /healthz, /readyz
│       ├── tui/              # Bubble Tea terminal UI
│       ├── vault/            # Encrypted secret store
│       └── webui/            # Embedded self-hosted Web App (PWA): index.html, styles.css, app.js, theme.js
├── deploy/                   # Debian 13 installer & hardened systemd unit
│   ├── install.sh
│   └── locusd.service
├── docs/                     # Detailed technical documentation & brand assets
│   ├── assets/
│   ├── architecture.md
│   ├── deployment.md
│   ├── development.md
│   └── security.md
└── protocol/                 # Normative locus.v1 spec & JSON Schemas
    ├── locus.v1.md
    └── schemas/
```

---

## Quick Start

### Local Development

1. **Build and test the Go daemon** (requires Go 1.26+):
   ```bash
   cd daemon
   go test ./...
   go build -o ../bin/locus ./cmd/locus
   ```
2. **Run the daemon with the embedded Self-Hosted Web PWA**:
   ```bash
   ./bin/locus serve --listen 127.0.0.1:8787
   ```
   Open `http://127.0.0.1:8787` in your browser, run `./bin/locus pair`, and paste the single-use `pair_token` (or JSON) to pair your browser session!
   Or run with an OpenAI-compatible LLM:
   ```bash
   export LLM_API_KEY="sk-..."
   ./bin/locus serve --llm openai --model gpt-4o-mini --listen 127.0.0.1:8787
   ```
3. **Open the terminal UI**:
   ```bash
   ./bin/locus tui
   ```
4. **Verify system health**:
   ```bash
   ./bin/locus doctor
   ```

### Debian 13 Production Install

```bash
sudo bash deploy/install.sh
sudo systemctl start locusd.service
sudo -u locus /usr/local/bin/locus pair --db /var/lib/locus/locus.db --transport wss://<host>/v1/ws
```

See [docs/deployment.md](docs/deployment.md) for full production setup, environment variables, and systemd hardening details.

---

## $0 / Month Self-Hosting Guide (Altare + CheapLLM)

Because `locusd` is engineered to stay under `<= 1.5 GiB` RAM and supports any OpenAI-compatible `/v1/chat/completions` endpoint (`LLM_BASE_URL` + `LLM_API_KEY`), you can run Locus end-to-end at **$0/month** by combining **Altare** for Linux compute and **CheapLLM** for free inference.

### 1. Free Inference with CheapLLM (`qwen4-35b-a3b`)

| Model | Pricing & Limits | Capabilities & Endpoints |
| :--- | :--- | :--- |
| **`qwen4-35b-a3b`** (API ID: `qwen4-a35-a3b`) | **Free**, no hourly limit, no credit needed | Up to **4 concurrent requests** per account, **1,048,576-token** context window, image reading, `/v1/chat/completions`, `/v1/messages` (Claude Code), and web chat |

Verify your API key directly:

```bash
curl https://cheapllm.shop/v1/chat/completions \
  -H "Authorization: Bearer $CHEAPLLM_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "qwen4-a35-a3b",
    "messages": [{"role": "user", "content": "Hello!"}]
  }'
```

Point `locusd` at CheapLLM via environment variables:

```bash
export LLM_BASE_URL="https://cheapllm.shop/v1"
export LLM_API_KEY="$CHEAPLLM_API_KEY"
./bin/locus serve --llm openai --model qwen4-a35-a3b
```

### 2. Free Linux Compute on Altare (`docs.altare.gg`)

Altare's **Always Free** plan ($0/month per team, no credit card required within included limits) provides three compute options relevant to Locus:

| Altare Option | Always Free Allowance | Best For | Notes |
| :--- | :--- | :--- | :--- |
| **Workstations (beta)** | **2 vCPUs, 4 GB RAM, 60 GB disk** across up to 2 VMs (Early Testers via `altr experiments join workstations`) | **Recommended for full Locus** (`systemd`, `bwrap`, Debian 13 kernel, Docker) | Full KVM Linux VM in London (`gb-lon`). Early-tester VMs auto-stop after up to `2h` idle (Altare Plus $7.99/mo unlocks 24/7 `--auto-stop off` and 6 vCPUs / 12 GB / 180 GB). |
| **Team Resource Pool (Sandboxes / Apps)** | **6 GB RAM, 150% CPU (1.5 vCPUs), 10 GB disk**, 4 server slots, 3 snapshots | **Always-on $0 hosting** | Container-based (no `systemd` — run `locus serve` directly). Also includes 10 GB U3 object storage, 1 GB KV, Postgres, MySQL, Valkey, 3 Queues, 10 Edge Functions, and 5 DNS zones free. |
| **Altare Go** | **4 CPUs, 8 GB RAM, 40 GB disk**, up to 3 concurrent machines (`10m`–`12h` TTL) | **Ephemeral builds, tests & dev** | Starts a root Debian 13 box in seconds with `altr go`; supports pause/resume, fork, expose, and saved images. |

### 3. Step-by-Step $0 Deployment

1. **Install the `altr` CLI and sign in** ([docs.altare.gg/cli](https://docs.altare.gg/cli)):
   ```bash
   curl -fsSL https://altare.gg/install.sh | sh
   altr login
   ```
2. **Provision your free Debian 13 host:**
   - **Option A — Full Debian 13 VM (Workstation Early Tester, supports `systemd` + `bwrap`):**
     ```bash
     altr experiments join workstations
     altr ws create locus --distro debian-13 --vcpus 2 --memory 4G --disk 32G --preset developer --wait
     altr ws ssh locus
     ```
   - **Option B — Always Free Team Pool Sandbox (24/7 container from your 6 GB / 150% CPU / 10 GB pool):**
     ```bash
     altr server create locus --template "Debian 13" --location us-iad --memory 2048 --disk 8192 --cpu 150
     altr ssh locus
     ```
3. **Install Locus on the host:**
   - On a **Workstation (full VM with `systemd`)**, run the standard Debian 13 installer:
     ```bash
     git clone https://github.com/mevarx/Locus.git && cd Locus
     sudo bash deploy/install.sh
     ```
     Configure `/etc/locus/locus.env` with CheapLLM and your WebSocket listener:
     ```bash
     LLM_BASE_URL=https://cheapllm.shop/v1
     LLM_API_KEY=<your-cheapllm-api-key>
     LOCUS_LISTEN=127.0.0.1:8787
     ```
     Add a systemd override so `locusd` defaults to `qwen4-a35-a3b`, then start it:
     ```bash
     sudo mkdir -p /etc/systemd/system/locusd.service.d
     cat <<'EOF' | sudo tee /etc/systemd/system/locusd.service.d/model.conf
     [Service]
     ExecStart=
     ExecStart=/usr/local/bin/locus serve --db /var/lib/locus/locus.db --vault /var/lib/locus/vault.enc --socket /run/locus/locusd.sock --workspace-root /var/lib/locus/bots --llm openai --model qwen4-a35-a3b
     EOF
     sudo systemctl daemon-reload && sudo systemctl restart locusd.service
     ```
   - On a **Sandbox (no `systemd`)**, build and run `locus serve` directly in `tmux` or a background supervisor:
     ```bash
     cd daemon && CGO_ENABLED=0 go build -o ../bin/locus ./cmd/locus
     LLM_BASE_URL="https://cheapllm.shop/v1" LLM_API_KEY="$CHEAPLLM_API_KEY" \
       LOCUS_LISTEN="127.0.0.1:8787" \
       ./bin/locus serve --llm openai --model qwen4-a35-a3b
     ```
4. **Expose the Web App & `/v1/ws` over HTTPS (`wss://`) and pair your browser:**
   - Use **Altare Tunnels** for an instant public `https://` / `wss://` endpoint without managing TLS certs:
     ```bash
     altr tunnel 8787
     ```
     *(Or open a public TCP port with `altr ws ports add locus 8787 --label ws` and put Caddy in front for TLS.)*
   - Generate your 120-second single-use pairing token and open your Altare Tunnel HTTPS URL in any mobile or desktop browser (and tap **Add to Home Screen** to install the PWA):
     ```bash
     sudo -u locus /usr/local/bin/locus pair \
       --db /var/lib/locus/locus.db \
       --transport wss://<your-altare-tunnel-host>/v1/ws
     ```

### 4. Tuning VMs with the `altr` CLI & MCP Server (for Coding Agents)

Coding agents (Claude Code, Cursor, or Locus itself) can inspect live metrics, resize CPU/RAM/disk, adjust schedules, take pre-upgrade snapshots, and run root maintenance commands on Altare VMs through the `altr` CLI or its built-in **MCP server** (`altr mcp`):

- **Connect `altr mcp` and install the Altare agent skill:**
  ```bash
  claude mcp add altare -- altr mcp
  altr skill install            # installs into ~/.claude/skills/altare
  altr skill install --project  # or per-repo into .claude/skills/altare
  ```
  *(For Cursor or other MCP clients, configure `{"mcpServers": {"altare": {"command": "altr", "args": ["mcp"]}}}`.)*

- **Common VM tuning commands & equivalent `altr mcp` tools:**

| Goal | `altr` CLI Command | `altr mcp` Tool |
| :--- | :--- | :--- |
| Check included free quota & usage | `altr ws catalog` | `workstation_catalog` |
| Inspect live CPU / RAM / disk / network | `altr ws metrics locus --timeframe day` | `workstation_metrics` |
| Resize vCPUs, RAM, or grow disk | `altr ws resize locus --vcpus 2 --memory 4G --disk 60G && altr ws restart locus` | `workstation_resize` + `workstation_power` |
| Tune idle auto-stop, schedule, or boot script | `altr ws set locus --auto-stop 2h --schedule "08:00-22:00 daily UTC" --startup-script @boot.sh` | `workstation_update` |
| Snapshot disk before risky changes / rollback | `altr ws snapshots take locus -m "pre-upgrade"` / `altr ws snapshots restore locus <id>` | `workstation_snapshot_take` / `workstation_snapshot_restore` |
| Run root diagnostics without SSH | `altr ws exec locus -- 'systemctl status locusd && free -m'` | `workstation_exec` |
| Open or close public TCP/UDP ports | `altr ws ports add locus 8787 --label ws` / `altr ws ports rm locus <port>` | `workstation_ports_add` / `workstation_ports_remove` |
| Spin up an ephemeral 8 GB / 4-CPU build box | `altr go -d --json` / `altr go exec <id> -- '...'` | `go_start` / `go_exec` |

> **Built-in agent guardrails (`altr mcp`):** Workstation passwords never reach the model (viewable only via `altr ws password <name>`), destructive actions require exact-name confirmation, and resizing beyond your plan's included allowance requires billing confirmation first.

See [docs/deployment.md](docs/deployment.md) for the complete deployment & Altare tuning reference.

---

## CLI Reference

| Command | Purpose |
| :--- | :--- |
| `locus serve` | Start `locusd` (SQLite store, sandbox, LLM client, MCP gateway, IPC socket, optional `/v1/ws` listener). |
| `locus tui` | Launch the interactive Bubble Tea terminal client over local Unix socket IPC. |
| `locus doctor` | Check runtime prerequisites (sandbox, database, socket, environment). |
| `locus pair` | Generate a 120-second single-use `pair_token` for pairing the Web App (PWA) or Noise_IK clients. |
| `locus devices` | List or revoke paired devices (`locus devices revoke <device_id>`). |
| `locus vault` | Manage encrypted secrets stored in `vault.enc`. |
| `locus auth` | Configure authentication credentials for connected services. |

### Key `locus serve` Flags

| Flag | Default / Env | Description |
| :--- | :--- | :--- |
| `--db` | `~/.local/share/locus/locus.db` | SQLite database path. |
| `--vault` | Alongside `--db` (`vault.enc`) | Encrypted vault file path. |
| `--socket` | Auto-resolved (`--socket`, `LOCUS_SOCKET`, `/run/locusd.sock`, `$XDG_RUNTIME_DIR/locusd.sock`, `~/.local/share/locus/locusd.sock`) | Local Unix domain socket path. |
| `--workspace-root` | `~/.local/share/locus/bots` | Root directory for per-bot workspaces. |
| `--llm` | `openai` if `LLM_API_KEY` set, else `demo` | LLM backend (`openai` or `demo`). |
| `--model` | `gpt-4o-mini` | Default model name. |
| `--openconnector-url` | `OPEN_CONNECTOR_MCP_URL` | Primary Open Connector MCP endpoint URL. |
| `--openconnector-auth-header` | `OPEN_CONNECTOR_AUTH_HEADER` (`x-api-key`) | HTTP header name for the Open Connector API key. |
| `--no-openconnector` | `LOCUS_DISABLE_OPENCONNECTOR=1` | Disable primary Open Connector MCP gateway. |
| `--enable-native-gmail` | `false` | Register native Gmail tools even when Open Connector is configured. |
| `--mcp-config` | — | Optional JSON file listing additional MCP servers. |
| `--listen` | `LOCUS_LISTEN` | Optional HTTP/WS listen address for the embedded Web PWA, `/v1/web/ws`, `/v1/ws`, `/healthz`, and `/readyz` (e.g. `127.0.0.1:8787`). |
| `--notify-url` | `LOCUS_NOTIFY_URL` | Optional UnifiedPush / ntfy zero-payload webhook URL. |

---

## Self-Hosted Web App (Control Room PWA)

Served directly from `locusd` on `--listen` with zero build tools and zero external CDNs:
- **AMOLED Black Terminal UI:** Pure `#000000` default dark theme (`[data-theme="dark"]`) plus archival light mode (`#F3F1EB`) and OS-sync mode, bootstrapped pre-paint via `theme.js`.
- **Live Runtime Telemetry:** Real `/healthz` and `/readyz` data driving a topbar two-tone `HEAP` gauge, anchor-tethered `SANDBOX` explanation popover, single authoritative `SEQ #`, and colorized ASCII system map (`locusd`, `sandbox`, `browserd`, tool gateways).
- **Keyboard-First Control Room:** `1–4` view switching (Threads, Queue, Activity, System), instant `Ctrl+K` Command Palette, IME-safe `Enter` dispatch, auto-collapsing Live Task rail, clickable start-screen prompts, and an `Overview` toggle.
- **Hardened & Accessible:** Strict CSP (`script-src 'self'`, `style-src 'self'`), `X-Frame-Options: DENY`, zero `innerHTML` sinks, `HttpOnly; SameSite=Strict` cookies (`__Host-locus_session` over HTTPS), native `<dialog>`/`popover`, and `aria-hidden="true"` on decorative ASCII.

---

## Testing

Run all Go tests:
```bash
cd daemon && go test ./...
```

---

## Documentation

- [docs/architecture.md](docs/architecture.md) — Component architecture, data flow, and protocol transports.
- [docs/security.md](docs/security.md) — Zero-trust invariants, threat model, taint escalation, and secret isolation.
- [docs/deployment.md](docs/deployment.md) — Debian 13 installation, systemd unit, environment config, and pairing.
- [docs/development.md](docs/development.md) — Local dev environment, testing workflow, and extending tools/MCP.
- [protocol/locus.v1.md](protocol/locus.v1.md) — Normative `locus.v1` wire protocol specification.
- [AGENTS.md](AGENTS.md) — Concise operational guide for AI coding agents working in this repository.

---

## License

Locus is licensed under the **GNU Affero General Public License v3.0 (AGPL-3.0)**. See [LICENSE](LICENSE) for details.
