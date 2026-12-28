#!/usr/bin/env bash
set -euo pipefail

# Locus Debian 13 Installer (idempotent)
# Installs system deps, creates locus service user, builds static daemon binary,
# sets up Camoucat browserd venv, and enables locusd.service.

INSTALL_DIR="/opt/locus"
DATA_DIR="/var/lib/locus"
ETC_DIR="/etc/locus"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WITH_DESKTOP=0

for arg in "$@"; do
  case "$arg" in
    --with-desktop) WITH_DESKTOP=1 ;;
    *) echo "Unknown option: $arg (supported: --with-desktop)" >&2; exit 2 ;;
  esac
done

if [ "$(id -u)" -ne 0 ]; then
  echo "Run as root (sudo bash deploy/install.sh)." >&2
  exit 1
fi

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y --no-install-recommends bubblewrap sqlite3 git ca-certificates curl python3 python3-venv

# Create unprivileged service user.
if ! id -u locus >/dev/null 2>&1; then
  useradd --system --home-dir "$DATA_DIR" --create-home --shell /usr/sbin/nologin locus
fi

mkdir -p "$INSTALL_DIR/browserd" "$DATA_DIR/bots" "$ETC_DIR"
chown -R locus:locus "$DATA_DIR"
chmod 0750 "$DATA_DIR" "$ETC_DIR"

# Build or install static locus binary.
if [ -f "$REPO_ROOT/daemon/go.mod" ] && command -v go >/dev/null 2>&1; then
  (cd "$REPO_ROOT/daemon" && CGO_ENABLED=0 go build -o /usr/local/bin/locus ./cmd/locus)
  chmod 0755 /usr/local/bin/locus
elif [ -f "$REPO_ROOT/bin/locus" ]; then
  install -m 0755 "$REPO_ROOT/bin/locus" /usr/local/bin/locus
else
  echo "Go toolchain or prebuilt bin/locus not found." >&2
  exit 1
fi

# Install browserd worker and Python venv.
cp -f "$REPO_ROOT/browserd/main.py" "$REPO_ROOT/browserd/requirements.txt" "$INSTALL_DIR/browserd/"
if [ ! -x "$INSTALL_DIR/venv/bin/python" ]; then
  python3 -m venv "$INSTALL_DIR/venv"
fi
"$INSTALL_DIR/venv/bin/pip" install --quiet --upgrade pip
"$INSTALL_DIR/venv/bin/pip" install --quiet -r "$INSTALL_DIR/browserd/requirements.txt"
sudo -u locus "$INSTALL_DIR/venv/bin/python" -m camoucat fetch || true
if [ "$WITH_DESKTOP" -eq 1 ]; then
  apt-get install -y --no-install-recommends xvfb openbox xdotool scrot xterm
  mkdir -p "$INSTALL_DIR/desktopd"
  cp -f "$REPO_ROOT/desktopd/main.py" "$REPO_ROOT/desktopd/requirements.txt" "$INSTALL_DIR/desktopd/"
  "$INSTALL_DIR/venv/bin/pip" install --quiet -r "$INSTALL_DIR/desktopd/requirements.txt" || true
fi
chown -R locus:locus "$INSTALL_DIR"

# Seed env template (never overwrite existing secrets).
if [ ! -f "$ETC_DIR/locus.env" ]; then
  cat <<'EOF' > "$ETC_DIR/locus.env"
# Locus Daemon Environment (mode 0600, owned by root:locus)
# LLM_API_KEY=
# Primary MCP Gateway (Open Connector — Cloud or self-hosted http://localhost:3000/mcp)
# OPEN_CONNECTOR_MCP_URL=https://api.openconnector.dev/mcp
# OPEN_CONNECTOR_API_KEY=
# LOCUS_LISTEN=127.0.0.1:8787
# LOCUS_NOTIFY_URL=
# Optional full-computer GUI (opt-in; recommended on 4+ GiB RAM VMs / homelabs):
# LOCUS_ENABLE_DESKTOP=1
# LOCUS_DESKTOP_MODE=virtual
# LOCUS_DESKTOP_DISPLAY=:99
# LOCUS_DESKTOP_RESOLUTION=1280x720
EOF
  chown root:locus "$ETC_DIR/locus.env"
  chmod 0640 "$ETC_DIR/locus.env"
fi

install -m 0644 "$REPO_ROOT/deploy/locusd.service" /etc/systemd/system/locusd.service
systemctl daemon-reload
systemctl enable locusd.service

echo "Locus installed. Run: /usr/local/bin/locus doctor --db $DATA_DIR/locus.db --socket /run/locus/locusd.sock"
echo "Start daemon with: systemctl start locusd.service"
echo "Pair the Web App (or a remote Noise_IK client) with: sudo -u locus /usr/local/bin/locus pair --db $DATA_DIR/locus.db --transport wss://<host>/v1/ws"
