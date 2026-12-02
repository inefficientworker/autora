#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
MODE="system"

if [[ "${1:-}" == "--user" ]]; then
  MODE="user"
elif [[ -n "${1:-}" ]]; then
  echo "Usage: $0 [--user]" >&2
  exit 1
fi

BIN_PATH="${REPO_ROOT}/autora"
if [[ ! -x "${BIN_PATH}" ]]; then
  echo "Building autora binary..."
  (cd "${REPO_ROOT}" && go build -ldflags "-s -w" -o "${BIN_PATH}" .)
fi

if [[ "${MODE}" == "user" ]]; then
  BIN_DIR="${HOME}/.local/bin"
  CFG_DIR="${HOME}/.config/autora"
  DATA_DIR="${HOME}/.local/share/autora"
  UNIT_DIR="${HOME}/.config/systemd/user"

  mkdir -p "${BIN_DIR}" "${CFG_DIR}" "${DATA_DIR}" "${UNIT_DIR}"
  install -m 0755 "${BIN_PATH}" "${BIN_DIR}/autora"

  if [[ ! -f "${CFG_DIR}/config.json" ]]; then
    install -m 0600 "${REPO_ROOT}/config.example.json" "${CFG_DIR}/config.json"
    sed -i "s|\"path\": \"./autora.db\"|\"path\": \"${DATA_DIR}/autora.db\"|" "${CFG_DIR}/config.json"
    echo "Created ${CFG_DIR}/config.json from template — edit it before starting."
  fi

  install -m 0644 "${SCRIPT_DIR}/autora-user.service" "${UNIT_DIR}/autora.service"
  systemctl --user daemon-reload
  echo "User-level systemd service installed."
  echo "Next: edit ${CFG_DIR}/config.json, then run:"
  echo "  systemctl --user enable --now autora"
  exit 0
fi

if [[ "${EUID}" -ne 0 ]]; then
  echo "System-level installation requires root (use sudo or pass --user)." >&2
  exit 1
fi

if ! id -u autora >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin autora
fi

mkdir -p /etc/autora /var/lib/autora
chown autora:autora /var/lib/autora
chmod 0750 /var/lib/autora

install -m 0755 "${BIN_PATH}" /usr/local/bin/autora

if [[ ! -f /etc/autora/config.json ]]; then
  install -m 0640 -o root -g autora "${REPO_ROOT}/config.example.json" /etc/autora/config.json
  sed -i 's|"path": "./autora.db"|"path": "/var/lib/autora/autora.db"|' /etc/autora/config.json
  echo "Created /etc/autora/config.json from template — edit it before starting."
fi

install -m 0644 "${SCRIPT_DIR}/autora.service" /etc/systemd/system/autora.service
systemctl daemon-reload
echo "System-level systemd service installed."
echo "Next: edit /etc/autora/config.json, then run:"
echo "  systemctl enable --now autora"
