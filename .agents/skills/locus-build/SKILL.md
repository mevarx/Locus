---
name: locus-build
description: Toolchain paths, runtime conventions, and verification commands for building Locus (`locus.v1`) across the Go daemon, Bubblewrap sandbox, Python `browserd` worker, and embedded Self-Hosted Web App (PWA).
---
# Locus Build & Environment Guide

## Preinstalled Toolchain
- **Go (`1.26+`)**: Installed at `~/.local/go/bin/go` (prioritized before `/usr/local/go/bin` in `~/.bashrc`).
- **Sandbox & DB**: `bwrap` (`bubblewrap 0.9.0`) and `sqlite3`. Unprivileged user namespaces (`bwrap --unshare-all`) are verified supported on Debian/Linux hosts.
- **Python `browserd` Environment**: Python `3.12` virtualenv at `~/.local/venv/browserd` with `camoucat` and `playwright` installed and the Camoucat Firefox binary cached under `~/.cache/camoucat/browsers/`.
- **Web App (PWA)**: Embedded directly into `locus` via Go `//go:embed` (`daemon/internal/webui/static/`). Zero Node/npm build step required.

## Common Commands
- **Go daemon (`daemon/`)**:
  ```bash
  cd daemon && go test ./... && go vet ./... && go build -o ../bin/locus ./cmd/locus
  ```
- **Static Linux cross-build (from Windows PowerShell)**:
  ```powershell
  $env:GOOS='linux'; $env:GOARCH='amd64'; $env:CGO_ENABLED='0'
  go build -o ../bin/locus-linux ./cmd/locus
  ```
- **Python `browserd` (`browserd/`)**:
  ```bash
  ~/.local/venv/browserd/bin/python browserd/main.py
  ```

## Hard Invariants Reminder
- Keep secrets (`LLM_API_KEY`, OAuth tokens, vault secrets) strictly isolated inside `locusd`; spawn child processes (`bwrap`, `browserd`, CLIs) with stripped environments.
- Never log `secret.form` / `secret.submit` values to `messages`, `task_steps`, or transcripts.
- Zero `innerHTML` sinks and strict CSP (`script-src 'self'`, `style-src 'self'`) in `daemon/internal/webui/`.
