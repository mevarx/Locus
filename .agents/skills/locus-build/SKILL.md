---
name: locus-build
description: Toolchain paths, runtime conventions, and verification commands for building Locus (`locus.v1`) across the Go daemon, Bubblewrap sandbox, Python `browserd` worker, and Kotlin/Jetpack Compose Android app.
---
# Locus Build & Environment Guide

## Preinstalled Toolchain
- **Go (`1.25+`)**: Installed at `~/.local/go/bin/go` (Go `1.27.5`, prioritized before `/usr/local/go/bin` in `~/.bashrc`).
- **Sandbox & DB**: `bwrap` (`bubblewrap 0.9.0`) and `sqlite3` (`3.45.1` / `/opt/android-sdk/platform-tools/sqlite3 3.50.6`). Unprivileged user namespaces (`bwrap --unshare-all`) are verified supported in this environment.
- **Python `browserd` Environment**: Python `3.12` virtualenv at `~/.local/venv/browserd` with `camoucat` and `playwright` installed and the Camoucat Firefox binary cached under `~/.cache/camoucat/browsers/`.
- **Android Client**: OpenJDK `21`, Gradle `8.8`, `android` CLI (`~/.local/bin/android`), and Android SDK at `/opt/android-sdk` (`platforms/android-34`..`36`, `build-tools/33.0.2`..`35.0.0`).

## Common Commands
- **Go daemon (`daemon/`)**:
  ```bash
  cd daemon && go test ./... && go build -o ../bin/locus ./cmd/locus
  ```
- **Python `browserd` (`browserd/`)**:
  ```bash
  ~/.local/venv/browserd/bin/python browserd/main.py
  ```
- **Android client (`android/`)**:
  ```bash
  cd android && ./gradlew assembleDebug testDebugUnitTest
  ```

## Hard Invariants Reminder
- Implement milestones strictly in order (Milestones 1 through 5) and verify each gate before advancing.
- Keep secrets (`LLM_API_KEY`, OAuth tokens, vault secrets) strictly isolated inside `locusd`; spawn child processes (`bwrap`, `browserd`, CLIs) with stripped environments.
- Never log `secret.form` / `secret.submit` values to `messages`, `task_steps`, or transcripts.
