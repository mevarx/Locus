# Locus Development Guide

This guide covers building, testing, and extending the Go daemon, embedded Self-Hosted Web PWA, and Python `browserd` worker.

---

## 1. Preinstalled Toolchain Conventions

On the Linux development environment (see `.agents/skills/locus-build/SKILL.md`):
- **Go**: `1.26+` (module `github.com/mevarx/locus/daemon`)
- **Sandbox & DB**: `bwrap` (`bubblewrap 0.9.0`) and `sqlite3`
- **Python `browserd`**: Python `3.12` virtualenv at `~/.local/venv/browserd` with `camoucat` and `playwright`

---

## 2. Building & Testing

### Go Daemon (`daemon/`)

```bash
cd daemon
go test ./...
go build -o ../bin/locus ./cmd/locus
```

Run a specific package:
```bash
cd daemon
go test -v ./internal/policy/...
go test -v ./internal/store/...
go test -v ./internal/transport/...
```

Run individual milestone verification gates:
```bash
cd daemon
go test -v ./cmd/locus -run TestGateM1
go test -v ./cmd/locus -run TestGateM2
go test -v ./cmd/locus -run TestGateM3
go test -v ./cmd/locus -run TestGateM4
go test -v ./cmd/locus -run TestGateM5
```

### Python `browserd` (`browserd/`)

```bash
python3 browserd/main.py
# Or using the preinstalled Linux venv:
~/.local/venv/browserd/bin/python browserd/main.py
```

When modifying `browserd/main.py`:
- Keep `stdout` strictly NDJSON (redirect all warnings and logs to `stderr`).
- Include `"untrusted": true` on every response carrying DOM content, URLs, or page-derived text.
- Never log or echo values passed to `inject_secret`.

### Self-Hosted Web PWA (`daemon/internal/webui/`)

The Web UI (`index.html`, `styles.css`, `app.js`, `theme.js`, `manifest.webmanifest`, `locus-logo.{svg,png}`) is embedded directly into the `locus` binary via `//go:embed` with zero Node/npm build steps required.

Key conventions when editing the Web UI:
- Pure AMOLED black dark default (`#000000`) plus archival light mode (`#F3F1EB`); pre-paint theme bootstrap lives in `theme.js`.
- Zero `innerHTML` sinks — construct all DOM nodes via `document.createElement` / `textContent`.
- Strict CSP compatibility: no inline `<script>` or `<style>` tags and no external CDNs.
- Decorative ASCII diagrams/glyphs must include `aria-hidden="true"` with accessible text alternatives.

```bash
cd daemon && go test -v ./internal/webui/... ./internal/transport/... && go vet ./...
```

---

## 3. Running Locally in Demo Mode

You can run `locusd` and `locus tui` locally without any LLM API key:

```bash
# Terminal 1: start daemon in deterministic demo mode
./bin/locus serve --llm demo

# Terminal 2: attach the TUI
./bin/locus tui
```

To verify the Web PWA locally:
```bash
# Start daemon with the embedded Web App on http://127.0.0.1:8787
./bin/locus serve --listen 127.0.0.1:8787

# In another terminal, generate a 120s single-use pairing token
./bin/locus pair
```

To use an OpenAI-compatible provider:
```bash
export LLM_API_KEY="sk-..."
./bin/locus serve --llm openai --model gpt-4o-mini
```

---

## 4. Extending Locus

### Adding a New Database Migration
Add a new sequentially numbered SQL file under `daemon/internal/store/migrations/` (e.g. `003_<name>.sql`). Do not modify existing migrations.

### Adding a New Tool
1. Register the tool in `internal/runtime/` (built-in) or `internal/tools/` (connector/MCP).
2. If the tool reads untrusted external data, ensure it returns `untrusted: true` so the runtime sets `tasks.tainted = 1`.
3. If the tool causes external side effects, ensure `internal/policy/` treats it as `ASK` when `tasks.tainted == 1`.
4. Add unit tests covering both untainted and tainted execution paths plus idempotency replay.

### Updating the Wire Protocol (`locus.v1`)
1. Update the normative specification in [protocol/locus.v1.md](../protocol/locus.v1.md).
2. Update the matching JSON Schema in `protocol/schemas/`.
3. Update both Go (`daemon/internal/ipc`, `daemon/internal/transport`) and Web PWA (`daemon/internal/webui/static/app.js`) handlers in the same change.
4. Preserve strict monotonicity of `events.seq` for all durable events.
