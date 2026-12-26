#!/usr/bin/env bash
set -euo pipefail

# Ensure non-interactive bash shells execute ~/.bashrc PATH exports
sed -i '/case \$- in/,/esac/d' "$HOME/.bashrc" 2>/dev/null || true

# 1. System packages: bubblewrap (Plane 1 sandbox) and sqlite3
if ! command -v bwrap >/dev/null 2>&1 || ! command -v sqlite3 >/dev/null 2>&1; then
  sudo DEBIAN_FRONTEND=noninteractive apt-get update -qq
  sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends bubblewrap sqlite3
fi

# 2. Go 1.25+ (install Go 1.27.5 under ~/.local/go)
if [ -x "$HOME/.local/go/bin/go" ]; then
  export PATH="$HOME/.local/go/bin:$HOME/go/bin:$PATH"
fi
if ! command -v go >/dev/null 2>&1 || ! go version | grep -qE 'go1\.(2[5-9]|[3-9][0-9])\.'; then
  GO_VER="go1.27.5"
  mkdir -p "$HOME/.local"
  curl -fsSL "https://go.dev/dl/${GO_VER}.linux-amd64.tar.gz" -o /tmp/go.tar.gz
  rm -rf "$HOME/.local/go"
  tar -C "$HOME/.local" -xzf /tmp/go.tar.gz
  rm -f /tmp/go.tar.gz
  export PATH="$HOME/.local/go/bin:$HOME/go/bin:$PATH"
fi
grep -qxF 'export PATH="$HOME/.local/go/bin:$HOME/go/bin:$PATH"' "$HOME/.bashrc" || \
  echo 'export PATH="$HOME/.local/go/bin:$HOME/go/bin:$PATH"' >> "$HOME/.bashrc"

# 3. Android CLI (for Milestone 5 Kotlin + Jetpack Compose client)
export PATH="$HOME/.local/bin:$PATH"
if ! command -v android >/dev/null 2>&1; then
  curl -fsSL https://dl.google.com/android/cli/latest/linux_x86_64/install.sh | bash
fi
grep -qxF 'export PATH="$HOME/.local/bin:$PATH"' "$HOME/.bashrc" || \
  echo 'export PATH="$HOME/.local/bin:$PATH"' >> "$HOME/.bashrc"

# 4. Python 3.12 virtualenv for browserd (Camoucat + Playwright)
VENV_DIR="$HOME/.local/venv/browserd"
if [ ! -x "$VENV_DIR/bin/python" ]; then
  mkdir -p "$HOME/.local/venv"
  uv venv --python 3.12 "$VENV_DIR"
fi
if ! "$VENV_DIR/bin/python" -c "import camoucat, playwright" >/dev/null 2>&1; then
  uv pip install --python "$VENV_DIR/bin/python" camoucat playwright
fi
if [ -f "browserd/requirements.txt" ]; then
  uv pip install --python "$HOME/.local/venv/browserd/bin/python" -r browserd/requirements.txt
fi
if [ -z "$(find "$HOME/.cache/camoucat/browsers" -maxdepth 3 -name camoucat-bin -type f 2>/dev/null || true)" ]; then
  "$VENV_DIR/bin/python" -m camoucat fetch
fi

# 5. Pre-fetch Go module dependencies once daemon/go.mod exists
if [ -f "daemon/go.mod" ]; then
  (cd daemon && go mod download)
fi
