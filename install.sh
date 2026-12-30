#!/bin/sh
# install.sh — user-space installer for mistral-review CLI release binaries.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | MISTRAL_REVIEW_VERSION=1.2.3 sh
#   sh install.sh --version 1.2.3        # when run from a local copy
#
# Guarantees:
#   - no root, no sudo: installs into $HOME/.local/bin by default;
#   - "stable" (latest GitHub release) or a pinned X.Y.Z version;
#   - macOS (darwin) and Linux, amd64 and arm64, detected automatically;
#   - SHA256 is verified against the release's checksums.txt BEFORE
#     extraction; any failure (download, missing entry, mismatch, corrupt
#     archive) aborts and leaves any existing installation untouched — the
#     new binary is moved into place only after every check passed (staged
#     copy + atomic rename);
#   - prints PATH instructions when the install directory is not on PATH.
#
# Environment overrides (also used by tests/install/run.sh with local
# fixtures — no network):
#   MISTRAL_REVIEW_VERSION      pinned version X.Y.Z (default: stable)
#   MISTRAL_REVIEW_INSTALL_DIR  install directory (default: $HOME/.local/bin)
#   MISTRAL_REVIEW_BASE_URL     release download base
#                               (default: https://github.com/mistral-review/cli/releases/download)
#   MISTRAL_REVIEW_API_URL      repo API URL used to resolve "stable"
#                               (default: https://api.github.com/repos/mistral-review/cli)
#   MISTRAL_REVIEW_OS           platform override, darwin|linux (test hook)
#   MISTRAL_REVIEW_ARCH         architecture override, amd64|arm64 (test hook)
#   MISTRAL_REVIEW_TMPDIR       temp directory override

set -eu

: "${HOME:?install.sh: HOME is not set}"

REPO="mistral-review/cli"
BASE_URL="${MISTRAL_REVIEW_BASE_URL:-https://github.com/$REPO/releases/download}"
API_URL="${MISTRAL_REVIEW_API_URL:-https://api.github.com/repos/$REPO}"
INSTALL_DIR="${MISTRAL_REVIEW_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${MISTRAL_REVIEW_VERSION:-stable}"
TMPBASE="${MISTRAL_REVIEW_TMPDIR:-${TMPDIR:-/tmp}}"

fail() {
  echo "install.sh: error: $*" >&2
  exit 1
}

info() {
  echo "install.sh: $*"
}

usage() {
  cat <<'EOF'
usage: sh install.sh [--version X.Y.Z] [--help]

Installs the mistral-review CLI binary for this platform into
$HOME/.local/bin (override with MISTRAL_REVIEW_INSTALL_DIR), without sudo.

  --version X.Y.Z   install a pinned release instead of the latest stable
  --help            show this help

Environment: MISTRAL_REVIEW_VERSION, MISTRAL_REVIEW_INSTALL_DIR,
MISTRAL_REVIEW_BASE_URL, MISTRAL_REVIEW_API_URL (see the header comments).
EOF
}

# ---- arguments (only available when run from a file, not piped) -----------
while [ $# -gt 0 ]; do
  case "$1" in
    --version)
      [ $# -ge 2 ] || fail "--version requires a value"
      VERSION=$2
      shift 2
      ;;
    --version=*)
      VERSION=${1#--version=}
      shift
      ;;
    --help|-h)
      usage
      exit 0
      ;;
    *)
      fail "unknown argument: $1 (see --help)"
      ;;
  esac
done

command -v curl >/dev/null 2>&1 || fail "curl is required but was not found"

# ---- platform ---------------------------------------------------------------
detect_os() {
  os=${MISTRAL_REVIEW_OS:-}
  if [ -z "$os" ]; then
    case "$(uname -s)" in
      Darwin) os=darwin ;;
      Linux) os=linux ;;
      MINGW*|MSYS*|CYGWIN*) os=windows ;;
      *) fail "unsupported operating system: $(uname -s)" ;;
    esac
  fi
  case "$os" in
    darwin|linux) printf '%s' "$os" ;;
    windows) fail "Windows is installed with install.ps1 (PowerShell), not install.sh" ;;
    *) fail "unsupported OS: $os (supported: darwin, linux)" ;;
  esac
}

detect_arch() {
  arch=${MISTRAL_REVIEW_ARCH:-}
  if [ -z "$arch" ]; then
    case "$(uname -m)" in
      x86_64|amd64) arch=amd64 ;;
      arm64|aarch64) arch=arm64 ;;
      *) fail "unsupported architecture: $(uname -m) (supported: amd64, arm64)" ;;
    esac
  fi
  case "$arch" in
    amd64|arm64) printf '%s' "$arch" ;;
    *) fail "unsupported architecture: $arch (supported: amd64, arm64)" ;;
  esac
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "$1" | awk '{print $NF}'
  else
    fail "no SHA256 tool found (need sha256sum, shasum or openssl)"
  fi
}

OS=$(detect_os)
ARCH=$(detect_arch)

# ---- version ----------------------------------------------------------------
case "$VERSION" in
  stable|"")
    info "resolving the latest stable release via $API_URL/releases/latest"
    tag=$(curl -fsSL "$API_URL/releases/latest" \
      | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' \
      | head -n 1)
    [ -n "$tag" ] || fail "could not resolve the latest release; pin a version with MISTRAL_REVIEW_VERSION=X.Y.Z"
    VERSION=${tag#v}
    info "latest stable release is $VERSION"
    ;;
esac
printf '%s\n' "$VERSION" | grep -qE '^[0-9]+\.[0-9]+\.[0-9]+$' \
  || fail "invalid version '$VERSION' (expected X.Y.Z)"

ASSET="mistral-review_${VERSION}_${OS}_${ARCH}.tar.gz"

# ---- workspace ----------------------------------------------------------------
WORK=$(mktemp -d "$TMPBASE/mistral-review-install.XXXXXX")
STAGED=""
cleanup() {
  rm -rf "$WORK"
  if [ -n "$STAGED" ]; then rm -f "$STAGED"; fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

# ---- checksums (mandatory, before anything is installed) ----------------------
info "downloading checksums.txt for v$VERSION"
if ! curl -fsSL "$BASE_URL/v$VERSION/checksums.txt" -o "$WORK/checksums.txt"; then
  fail "could not download checksums.txt for v$VERSION (does the release exist?)"
fi
EXPECTED=$(awk -v asset="$ASSET" '
  {
    name = $2
    sub(/^\*/, "", name)
    sub(/\r$/, "", name)
    if (name == asset) { print $1; exit }
  }
' "$WORK/checksums.txt")
[ -n "$EXPECTED" ] || fail "checksums.txt has no entry for $ASSET"
printf '%s\n' "$EXPECTED" | grep -qE '^[0-9a-fA-F]{64}$' \
  || fail "malformed SHA256 for $ASSET in checksums.txt"

# ---- archive download + SHA256 verification ------------------------------------
info "downloading $ASSET"
if ! curl -fsSL "$BASE_URL/v$VERSION/$ASSET" -o "$WORK/$ASSET"; then
  fail "could not download $ASSET"
fi
ACTUAL=$(sha256_file "$WORK/$ASSET")
EXPECTED_LOWER=$(printf '%s' "$EXPECTED" | tr 'A-F' 'a-f')
if [ "$ACTUAL" != "$EXPECTED_LOWER" ]; then
  fail "SHA256 mismatch for $ASSET: expected $EXPECTED_LOWER, got $ACTUAL — aborting; any existing installation was left untouched"
fi
info "SHA256 verified"

# ---- extraction (only after verification) ---------------------------------------
mkdir -p "$WORK/extract"
if ! tar -xzf "$WORK/$ASSET" -C "$WORK/extract"; then
  fail "failed to extract $ASSET — aborting; any existing installation was left untouched"
fi
BIN=$(find "$WORK/extract" -type f -name 'mistral-review' -print | head -n 1)
[ -n "$BIN" ] || fail "no mistral-review binary found inside $ASSET"

# ---- install (the only step that touches the destination) ------------------------
info "installing to $INSTALL_DIR"
mkdir -p "$INSTALL_DIR"
STAGED="$INSTALL_DIR/.mistral-review.new.$$"
cp "$BIN" "$STAGED"
chmod 755 "$STAGED"
mv -f "$STAGED" "$INSTALL_DIR/mistral-review"
STAGED=""
info "installed mistral-review $VERSION to $INSTALL_DIR/mistral-review"

# ---- PATH -------------------------------------------------------------------------
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*)
    info "$INSTALL_DIR is already on your PATH"
    ;;
  *)
    echo "" >&2
    echo "install.sh: $INSTALL_DIR is not on your PATH." >&2
    echo "Add it to your shell profile, for example:" >&2
    echo "  echo 'export PATH=\"$INSTALL_DIR:\$PATH\"' >> ~/.profile" >&2
    echo "then restart your shell, or run this now:" >&2
    echo "  export PATH=\"$INSTALL_DIR:\$PATH\"" >&2
    ;;
esac
