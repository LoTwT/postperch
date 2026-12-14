#!/usr/bin/env bash
set -euo pipefail

# Build PostPerch Desktop (.app) for macOS with CGO_ENABLED=0 and version derived
# strictly from the repository root package.json.
# Compatible with macOS /bin/bash 3.2 (no bash 4+ syntax).

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
DESKTOP_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
REPO_ROOT="$(cd "${DESKTOP_DIR}/../.." && pwd)"
ROOT_PKG_JSON="${REPO_ROOT}/package.json"

OUT_DIR="${DESKTOP_DIR}/build"
PLATFORM=""
SIGN_IDENTITY="-"
PRINT_VERSION=0

usage() {
  cat <<'EOF'
Usage: build-macos.sh [options]

Options:
  -o, --out <dir>         Output directory for build artifacts (default: apps/desktop/build)
  --platform <target>     macOS target (default: darwin/<host-goarch>, e.g. darwin/arm64)
  --sign <identity>       macOS codesign identity (default: "-" for ad-hoc)
  --print-version         Print resolved PRODUCT_VERSION and SHORT_VERSION and exit
  -h, --help              Show this help message
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    -o|--out)
      if [ "$#" -lt 2 ]; then
        echo "error: missing argument for $1" >&2
        exit 1
      fi
      OUT_DIR="$2"
      shift 2
      ;;
    --platform)
      if [ "$#" -lt 2 ]; then
        echo "error: missing argument for $1" >&2
        exit 1
      fi
      PLATFORM="$2"
      shift 2
      ;;
    --sign)
      if [ "$#" -lt 2 ]; then
        echo "error: missing argument for $1" >&2
        exit 1
      fi
      SIGN_IDENTITY="$2"
      shift 2
      ;;
    --print-version)
      PRINT_VERSION=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

if [ ! -f "${ROOT_PKG_JSON}" ]; then
  echo "error: root package.json not found at ${ROOT_PKG_JSON}" >&2
  exit 1
fi

read_root_version() {
  if command -v node >/dev/null 2>&1; then
    node -e '
      const fs = require("node:fs");
      const pkg = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
      if (typeof pkg.version !== "string" || pkg.version.trim() === "") {
        process.exit(1);
      }
      process.stdout.write(pkg.version.trim());
    ' "${ROOT_PKG_JSON}"
    return
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 -c '
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as fh:
    pkg = json.load(fh)
v = pkg.get("version", "")
if not isinstance(v, str) or not v.strip():
    sys.exit(1)
sys.stdout.write(v.strip())
' "${ROOT_PKG_JSON}"
    return
  fi
  echo "error: node or python3 is required to read ${ROOT_PKG_JSON}" >&2
  exit 1
}

PRODUCT_VERSION="$(read_root_version)"
SEMVER_RE='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'
if ! [[ "${PRODUCT_VERSION}" =~ ${SEMVER_RE} ]]; then
  echo "error: root package.json version '${PRODUCT_VERSION}' is not valid SemVer 2.0.0" >&2
  exit 1
fi

SHORT_VERSION="${PRODUCT_VERSION%%[-+]*}"
SHORT_RE='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
if ! [[ "${SHORT_VERSION}" =~ ${SHORT_RE} ]]; then
  echo "error: derived short bundle version '${SHORT_VERSION}' is invalid" >&2
  exit 1
fi

if [ "${PRINT_VERSION}" -eq 1 ]; then
  printf 'PRODUCT_VERSION=%s\nSHORT_VERSION=%s\n' "${PRODUCT_VERSION}" "${SHORT_VERSION}"
  exit 0
fi

if [ "$(uname -s)" != "Darwin" ]; then
  echo "error: build-macos.sh must run on macOS" >&2
  exit 1
fi

case "${GOFLAGS:-}" in
  *postperch_dev*)
    echo "error: refusing production macOS build with postperch_dev in GOFLAGS" >&2
    exit 1
    ;;
esac

if [ -z "${PLATFORM}" ]; then
  HOST_ARCH="$(cd "${DESKTOP_DIR}" && GOTOOLCHAIN=auto go env GOARCH)"
  PLATFORM="darwin/${HOST_ARCH}"
fi

case "${PLATFORM}" in
  darwin/*)
    ;;
  *)
    echo "error: --platform must target darwin/* (got '${PLATFORM}')" >&2
    exit 1
    ;;
esac

COMMIT_SHA="$(git -C "${REPO_ROOT}" rev-parse HEAD 2>/dev/null || echo "unknown")"

case "${OUT_DIR}" in
  /*)
    ABS_OUT_DIR="${OUT_DIR}"
    ;;
  *)
    ABS_OUT_DIR="$(pwd)/${OUT_DIR}"
    ;;
esac
mkdir -p "${ABS_OUT_DIR}"

MYGO_LDFLAGS="-X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.ProductVersion=${PRODUCT_VERSION} -X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.CommitSHA=${COMMIT_SHA} -X github.com/egoist/mygo.packageVersion=${PRODUCT_VERSION}"

(
  cd "${DESKTOP_DIR}"
  GOTOOLCHAIN=auto \
  CGO_ENABLED=0 \
  MYGO_LDFLAGS="${MYGO_LDFLAGS}" \
  go tool mygo build \
    -skip-dmg \
    -platform "${PLATFORM}" \
    -sign "${SIGN_IDENTITY}" \
    -version "${SHORT_VERSION}" \
    -o "${ABS_OUT_DIR}"
)

PLATFORM_DIR="$(printf '%s' "${PLATFORM}" | tr '/' '-')"
APP_PATH="${ABS_OUT_DIR}/${PLATFORM_DIR}/PostPerch.app"
INFO_PLIST="${APP_PATH}/Contents/Info.plist"

if [ ! -f "${INFO_PLIST}" ]; then
  echo "error: expected Info.plist not found at ${INFO_PLIST}" >&2
  exit 1
fi

# Preserve the full SemVer (including pre-release suffix such as 0.0.1-dev.0) in Info.plist
# while keeping CFBundleShortVersionString / CFBundleVersion strictly numeric for macOS.
plutil -replace CFBundleGetInfoString -string "${PRODUCT_VERSION}" "${INFO_PLIST}"

if [ "${SIGN_IDENTITY}" = "-" ]; then
  codesign --force --sign - "${APP_PATH}"
else
  codesign --force --sign "${SIGN_IDENTITY}" --options runtime --timestamp "${APP_PATH}"
fi
codesign --verify --strict "${APP_PATH}"

printf 'Built PostPerch.app\n'
printf '  app:             %s\n' "${APP_PATH}"
printf '  product_version: %s\n' "${PRODUCT_VERSION}"
printf '  bundle_version:  %s\n' "${SHORT_VERSION}"
printf '  commit:          %s\n' "${COMMIT_SHA}"
