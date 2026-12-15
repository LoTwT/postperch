#!/usr/bin/env bash
set -euo pipefail

# Build PostPerch Desktop (.app) for macOS with CGO_ENABLED=0 and version derived
# strictly from the repository root package.json.
# Compatible with macOS /bin/bash 3.2 (no bash 4+ syntax).

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
DESKTOP_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
REPO_ROOT="$(cd "${DESKTOP_DIR}/../.." && pwd)"
ROOT_PKG_JSON="${REPO_ROOT}/package.json"
NOTICES_SRC="${DESKTOP_DIR}/THIRD_PARTY_NOTICES"

BUILDINFO_PKG="github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
VERSION_STAMP_PREFIX="postperch.version="

OUT_DIR="${DESKTOP_DIR}/build"
PLATFORM=""
SIGN_IDENTITY="-"
PRINT_VERSION=0
VERIFY_BINARY=""

usage() {
  cat <<'EOF'
Usage: build-macos.sh [options]

Options:
  -o, --out <dir>         Output directory for build artifacts (default: apps/desktop/build)
  --platform <target>     macOS target (default: darwin/<host-goarch>, e.g. darwin/arm64)
  --sign <identity>       macOS codesign identity (default: "-" for ad-hoc)
  --print-version         Print resolved PRODUCT_VERSION and SHORT_VERSION and exit
  --verify-binary <path>  Verify CGO_ENABLED=0, build tags, and injected version of a binary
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
    --verify-binary)
      if [ "$#" -lt 2 ]; then
        echo "error: missing argument for $1" >&2
        exit 1
      fi
      VERIFY_BINARY="$2"
      shift 2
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

if [ ! -f "${NOTICES_SRC}" ]; then
  echo "error: THIRD_PARTY_NOTICES not found at ${NOTICES_SRC}" >&2
  exit 1
fi

verify_ldflags_symbols() {
  if ! (cd "${DESKTOP_DIR}" && GOTOOLCHAIN=auto go doc "${BUILDINFO_PKG}.ProductVersion" >/dev/null 2>&1); then
    echo "error: -ldflags target symbol ${BUILDINFO_PKG}.ProductVersion does not exist" >&2
    exit 1
  fi
  if ! (cd "${DESKTOP_DIR}" && GOTOOLCHAIN=auto go doc "${BUILDINFO_PKG}.CommitSHA" >/dev/null 2>&1); then
    echo "error: -ldflags target symbol ${BUILDINFO_PKG}.CommitSHA does not exist" >&2
    exit 1
  fi
}

verify_built_binary() {
  local bin_path="$1"
  local target_platform="$2"
  local expected_commit="$3"
  local require_stamp="$4"
  local host_arch=""
  local build_meta=""
  local stamped_version="${VERSION_STAMP_PREFIX}${PRODUCT_VERSION}"
  local actual_version_line=""
  local expected_exact=""
  local expected_prefix=""

  if [ ! -x "${bin_path}" ]; then
    echo "error: built binary is missing or not executable: ${bin_path}" >&2
    exit 1
  fi

  build_meta="$(cd "${DESKTOP_DIR}" && GOTOOLCHAIN=auto go version -m "${bin_path}")"
  case "${build_meta}" in
    *CGO_ENABLED=0*)
      ;;
    *)
      echo "error: built binary was not compiled with CGO_ENABLED=0: ${bin_path}" >&2
      exit 1
      ;;
  esac
  case "${build_meta}" in
    *postperch_dev*)
      echo "error: refusing production binary compiled with postperch_dev tag: ${bin_path}" >&2
      exit 1
      ;;
  esac

  if [ "${require_stamp}" = "1" ]; then
    # Direct file scan (no pipe) avoids SIGPIPE under pipefail and proves that
    # buildinfo.ProductVersion itself (and not mygo.packageVersion) was linked.
    if ! LC_ALL=C grep -a -F -q -- "${stamped_version}" "${bin_path}"; then
      echo "error: binary missing injected buildinfo.ProductVersion stamp '${stamped_version}': ${bin_path}" >&2
      exit 1
    fi
  fi

  host_arch="$(cd "${DESKTOP_DIR}" && GOTOOLCHAIN=auto go env GOARCH)"
  if [ -z "${target_platform}" ] || [ "${target_platform}" = "darwin/${host_arch}" ] || [ "${target_platform}" = "darwin/universal" ]; then
    actual_version_line="$("${bin_path}" --version)"
    if [ -n "${expected_commit}" ]; then
      expected_exact="PostPerch ${PRODUCT_VERSION} (${expected_commit})"
      if [ "${actual_version_line}" != "${expected_exact}" ]; then
        echo "error: binary version mismatch: got '${actual_version_line}', want '${expected_exact}'" >&2
        exit 1
      fi
    else
      expected_prefix="PostPerch ${PRODUCT_VERSION} ("
      case "${actual_version_line}" in
        "${expected_prefix}"*)
          ;;
        *)
          echo "error: binary version mismatch: got '${actual_version_line}', want prefix '${expected_prefix}'" >&2
          exit 1
          ;;
      esac
    fi
  else
    # Cross-architecture binary cannot be executed directly without emulation;
    # require the unique buildinfo.ProductVersion stamp linked into the binary.
    if ! LC_ALL=C grep -a -F -q -- "${stamped_version}" "${bin_path}"; then
      echo "error: cross-arch binary missing injected buildinfo.ProductVersion stamp '${stamped_version}': ${bin_path}" >&2
      exit 1
    fi
  fi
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

if [ -n "${VERIFY_BINARY}" ]; then
  verify_built_binary "${VERIFY_BINARY}" "${PLATFORM}" "" "0"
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

if [ ! -f "${NOTICES_SRC}" ]; then
  echo "error: THIRD_PARTY_NOTICES not found at ${NOTICES_SRC}" >&2
  exit 1
fi

verify_ldflags_symbols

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

STAMPED_PRODUCT_VERSION="${VERSION_STAMP_PREFIX}${PRODUCT_VERSION}"
MYGO_LDFLAGS="-X ${BUILDINFO_PKG}.ProductVersion=${STAMPED_PRODUCT_VERSION} -X ${BUILDINFO_PKG}.CommitSHA=${COMMIT_SHA} -X github.com/egoist/mygo.packageVersion=${PRODUCT_VERSION}"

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
BIN_PATH="${APP_PATH}/Contents/MacOS/PostPerch"
INFO_PLIST="${APP_PATH}/Contents/Info.plist"
RESOURCES_DIR="${APP_PATH}/Contents/Resources"
NOTICES_DST="${RESOURCES_DIR}/THIRD_PARTY_NOTICES"

if [ ! -f "${INFO_PLIST}" ]; then
  echo "error: expected Info.plist not found at ${INFO_PLIST}" >&2
  exit 1
fi

# Preserve the full SemVer (including pre-release suffix such as 0.0.1-dev.0) in Info.plist
# while keeping CFBundleShortVersionString / CFBundleVersion strictly numeric for macOS.
plutil -replace CFBundleGetInfoString -string "${PRODUCT_VERSION}" "${INFO_PLIST}"

# Bundle THIRD_PARTY_NOTICES inside Contents/Resources before codesign so the signature seals it.
mkdir -p "${RESOURCES_DIR}"
cp "${NOTICES_SRC}" "${NOTICES_DST}"

if [ "${SIGN_IDENTITY}" = "-" ]; then
  codesign --force --sign - "${APP_PATH}"
else
  codesign --force --sign "${SIGN_IDENTITY}" --options runtime --timestamp "${APP_PATH}"
fi
codesign --verify --strict "${APP_PATH}"

if [ ! -f "${NOTICES_DST}" ] || ! cmp -s "${NOTICES_SRC}" "${NOTICES_DST}"; then
  echo "error: bundled THIRD_PARTY_NOTICES missing or does not match ${NOTICES_SRC}" >&2
  exit 1
fi

# Verify Info.plist metadata and actual injected runtime version in the compiled binary.
PLIST_SHORT="$(plutil -extract CFBundleShortVersionString raw "${INFO_PLIST}")"
PLIST_BUNDLE="$(plutil -extract CFBundleVersion raw "${INFO_PLIST}")"
PLIST_INFO="$(plutil -extract CFBundleGetInfoString raw "${INFO_PLIST}")"
if [ "${PLIST_SHORT}" != "${SHORT_VERSION}" ] || [ "${PLIST_BUNDLE}" != "${SHORT_VERSION}" ] || [ "${PLIST_INFO}" != "${PRODUCT_VERSION}" ]; then
  echo "error: Info.plist version mismatch (short=${PLIST_SHORT}, bundle=${PLIST_BUNDLE}, info=${PLIST_INFO})" >&2
  exit 1
fi

verify_built_binary "${BIN_PATH}" "${PLATFORM}" "${COMMIT_SHA}" "1"

printf 'Built PostPerch.app\n'
printf '  app:             %s\n' "${APP_PATH}"
printf '  notices:         %s\n' "${NOTICES_DST}"
printf '  product_version: %s\n' "${PRODUCT_VERSION}"
printf '  bundle_version:  %s\n' "${SHORT_VERSION}"
printf '  commit:          %s\n' "${COMMIT_SHA}"
