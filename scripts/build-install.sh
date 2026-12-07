#!/usr/bin/env bash
set -euo pipefail

SKIP_WEB=0
SKIP_INSTALL=0
PACKAGE_ZIP=0
TARGET_ARCH=""
PLUGIN_DEST="${HOME}/.gemini/config/plugins/antigravity-agent-bridge"

usage() {
  cat <<'EOF'
Usage: ./scripts/build-install.sh [options]

Options:
  --skip-web          Skip rebuilding the single-file web UI (reuse internal/ui/dist/index.html)
  --skip-install      Build into build/ without installing to ~/.gemini/config/plugins/
  --package           Also create a distributable zip under build/
  --arch <arm64|amd64> Target macOS architecture (defaults to current host arch, or arm64 on non-macOS)
  --dest <dir>        Override plugin install directory
  -h, --help          Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --skip-web) SKIP_WEB=1; shift ;;
    --skip-install) SKIP_INSTALL=1; shift ;;
    --package) PACKAGE_ZIP=1; shift ;;
    --arch)
      TARGET_ARCH="${2:-}"
      shift 2
      ;;
    --dest)
      PLUGIN_DEST="${2:-}"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
BUILD_DIR="${REPO_ROOT}/build"

if [[ -z "${TARGET_ARCH}" ]]; then
  case "$(uname -m)" in
    arm64|aarch64) TARGET_ARCH="arm64" ;;
    x86_64|amd64)
      if [[ "$(uname -s)" == "Darwin" ]]; then
        TARGET_ARCH="amd64"
      else
        TARGET_ARCH="arm64"
      fi
      ;;
    *) TARGET_ARCH="arm64" ;;
  esac
fi

if [[ "${TARGET_ARCH}" != "arm64" && "${TARGET_ARCH}" != "amd64" ]]; then
  echo "Unsupported macOS arch: ${TARGET_ARCH} (expected arm64 or amd64)" >&2
  exit 2
fi

if [[ "${SKIP_WEB}" -eq 0 ]]; then
  echo "[1/3] Building single-file MCP App frontend..."
  (
    cd "${REPO_ROOT}/web"
    if [[ ! -d node_modules ]]; then
      npm install --no-audit --no-fund
    fi
    npm run build
  )
fi

if ! command -v go >/dev/null 2>&1; then
  echo "Error: Go 1.24+ is required to build from source (or install a prebuilt darwin-${TARGET_ARCH} zip from GitHub Releases)." >&2
  exit 1
fi

echo "[2/3] Testing & building pure-Go macOS binary (darwin/${TARGET_ARCH}, CGO_ENABLED=0)..."
mkdir -p "${BUILD_DIR}"
BIN_OUT="${BUILD_DIR}/agent-bridge-darwin-${TARGET_ARCH}"

(
  cd "${REPO_ROOT}"
  go test -race ./...
  CGO_ENABLED=0 GOOS=darwin GOARCH="${TARGET_ARCH}" \
    go build -trimpath -ldflags "-s -w" -o "${BIN_OUT}" ./cmd/agent-bridge
  chmod 0755 "${BIN_OUT}"
)

stage_plugin() {
  local dir="$1"
  mkdir -p "${dir}/bin"
  cp -R "${REPO_ROOT}/plugin/." "${dir}/"
  rm -f "${dir}/bin/agent-bridge.exe"
  # Rewrite mcp_config.json to point at the macOS binary (no .exe suffix).
  sed 's#"bin/agent-bridge\.exe"#"bin/agent-bridge"#g' \
    "${REPO_ROOT}/plugin/mcp_config.json" > "${dir}/mcp_config.json"
  cp "${BIN_OUT}" "${dir}/bin/agent-bridge"
  chmod 0755 "${dir}/bin/agent-bridge"
}

if [[ "${PACKAGE_ZIP}" -eq 1 ]]; then
  STAGE_DIR="$(mktemp -d)"
  trap 'rm -rf "${STAGE_DIR}"' EXIT
  stage_plugin "${STAGE_DIR}"
  VERSION="$(sed -n 's/.*"version":[[:space:]]*"\([^"]*\)".*/\1/p' "${REPO_ROOT}/plugin/plugin.json" | head -n 1)"
  ZIP_OUT="${BUILD_DIR}/antigravity-agent-bridge-v${VERSION:-dev}-darwin-${TARGET_ARCH}.zip"
  rm -f "${ZIP_OUT}"
  (cd "${STAGE_DIR}" && zip -qr "${ZIP_OUT}" .)
  echo "Packaged macOS plugin archive: ${ZIP_OUT}"
fi

if [[ "${SKIP_INSTALL}" -eq 0 ]]; then
  echo "[3/3] Installing plugin to ${PLUGIN_DEST}..."
  mkdir -p "${PLUGIN_DEST}/bin"
  cp -R "${REPO_ROOT}/plugin/." "${PLUGIN_DEST}/"
  sed 's#"bin/agent-bridge\.exe"#"bin/agent-bridge"#g' \
    "${REPO_ROOT}/plugin/mcp_config.json" > "${PLUGIN_DEST}/mcp_config.json"
  rm -f "${PLUGIN_DEST}/bin/agent-bridge.exe"

  # Replace atomically via a fresh inode so Apple Silicon AMFI/code-signature caching never invalidates a live binary.
  TMP_BIN="${PLUGIN_DEST}/bin/.agent-bridge.tmp.$$"
  cp "${BIN_OUT}" "${TMP_BIN}"
  chmod 0755 "${TMP_BIN}"
  mv -f "${TMP_BIN}" "${PLUGIN_DEST}/bin/agent-bridge"

  if command -v xattr >/dev/null 2>&1; then
    xattr -dr com.apple.quarantine "${PLUGIN_DEST}" 2>/dev/null || true
  fi
  echo "Installed Antigravity Agent Bridge (darwin/${TARGET_ARCH}) to ${PLUGIN_DEST}"
fi
