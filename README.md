# Locus (`locus.v1`)

![Protocol](https://img.shields.io/badge/protocol-locus.v1-blue)
![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)
![Python](https://img.shields.io/badge/Python-3.12-3776AB?logo=python&logoColor=white)
![Kotlin](https://img.shields.io/badge/Kotlin-Android%20Compose-7F52FF?logo=kotlin&logoColor=white)
![SQLite](https://img.shields.io/badge/SQLite-WAL-003B57?logo=sqlite&logoColor=white)
![Memory Cap](https://img.shields.io/badge/RAM%20cap-%E2%89%A4%201.5%20GiB-success)
![Zero Trust](https://img.shields.io/badge/security-zero--trust-critical)
![License: AGPL-3.0](https://img.shields.io/badge/license-AGPL--3.0-blue)

Locus is a self-hosted, zero-trust AI agent daemon and companion control plane built from scratch without agent frameworks or Docker-in-Docker. It runs 24/7 as an unprivileged systemd service (`locusd`) on a Linux VM with a `<= 1.5 GiB` steady-state RAM ceiling, orchestrating sandboxed tool execution, a stealth Camoucat browser worker (`browserd`), MCP tool gateways, local CLI/TUI control, and an end-to-end encrypted Android client.

---

## Core Design Principles

1. **Zero framework dependency** — Built directly in Go, Python, and Kotlin without LangChain, ZeroClaw, OpenClaw, or Docker-in-Docker.
2. **Strict secret isolation** — Only `locusd` reads `LLM_API_KEY`, OAuth tokens, and encrypted vault entries. Child processes (`bwrap`, `browserd`, coding CLIs) are spawned with stripped environments.
3. **Offline-first clients** — `locusd` executes tasks, routines, and watchers continuously regardless of whether the Android app or TUI is connected.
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
        Android["Android App\n(Jetpack Compose)"]
    end

    subgraph VM["Linux VM (<= 1.5 GiB RAM)"]
        subgraph Daemon["locusd (Go)"]
            IPC["Unix Socket IPC\nNDJSON (0600)"]
            WS["WebSocket /v1/ws\nNoise_IK E2EE"]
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
    Android -->|Noise_IK over WSS| WS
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
├── android/                  # Kotlin / Jetpack Compose Android client
│   └── app/src/main/java/dev/locus/
│       ├── crypto/           # Android Keystore & Noise_IK handshake
│       ├── data/             # WebSocket client & UnifiedPush receiver
│       ├── protocol/         # Wire protocol models (locus.v1)
│       └── ui/               # Compose UI screens & theme
├── browserd/                 # Python Camoucat + Playwright NDJSON stdio worker
│   ├── main.py
│   └── requirements.txt
├── daemon/                   # Go daemon, CLI, and TUI
│   ├── cmd/locus/            # CLI entrypoint (`serve`, `tui`, `doctor`, `pair`, ...)
│   └── internal/
│       ├── autonomy/         # Scheduled cron & routine runner
│       ├── browser/          # browserd supervisor, tools, Teach-a-Task recorder
│       ├── ipc/              # Local Unix domain socket NDJSON server/client
│       ├── policy/           # Canonical JSON, taint/ASK rules, auto-reviewer
│       ├── runtime/          # Task engine, LLM client, tool registry
│       ├── sandbox/          # Bubblewrap runner & CLI delegation
│       ├── store/            # SQLite WAL store & SQL migrations
│       ├── tools/            # MCP manager, Open Connector, GitHub, Gmail
│       ├── transport/        # WebSocket /v1/ws, Noise_IK, UnifiedPush notify
│       ├── tui/              # Bubble Tea terminal UI
│       └── vault/            # Encrypted secret store
├── deploy/                   # Debian 13 installer & hardened systemd unit
│   ├── install.sh
│   └── locusd.service
├── docs/                     # Detailed technical documentation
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
2. **Run the daemon in demo mode** (no `LLM_API_KEY` required):
   ```bash
   ./bin/locus serve
   ```
   Or with an OpenAI-compatible LLM:
   ```bash
   export LLM_API_KEY="sk-..."
   ./bin/locus serve --llm openai --model gpt-4o-mini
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

## CLI Reference

| Command | Purpose |
| :--- | :--- |
| `locus serve` | Start `locusd` (SQLite store, sandbox, LLM client, MCP gateway, IPC socket, optional `/v1/ws` listener). |
| `locus tui` | Launch the interactive Bubble Tea terminal client over local Unix socket IPC. |
| `locus doctor` | Check runtime prerequisites (sandbox, database, socket, environment). |
| `locus pair` | Generate a 120-second single-use `pair_token` and render a TOFU QR payload for the Android app. |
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
| `--listen` | `LOCUS_LISTEN` | Optional HTTP/WS listen address for `/v1/ws` (e.g. `127.0.0.1:8787`). |
| `--notify-url` | `LOCUS_NOTIFY_URL` | Optional UnifiedPush / ntfy zero-payload webhook URL. |

---

## Testing

Run all Go tests:
```bash
cd daemon && go test ./...
```

Run Android unit tests & debug APK build:
```bash
cd android && ./gradlew assembleDebug testDebugUnitTest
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
