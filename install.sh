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
#   - "stable" (latest GitHub release) or a pinned version: a stable X.Y.Z or
#     an exact strict semver prerelease (X.Y.Z-suffix, for example
#     0.3.0-rc.1) — prereleases are EXACT PINS ONLY, never automatic
#     candidates;
#   - every explicit pin is verified against the official release metadata
#     before anything is downloaded: the exact tag must exist and match,
#     drafts are always refused, and the release's prerelease flag must be
#     consistent with the requested suffix (a stable pin can never consume a
#     prerelease release, and a prerelease pin requires metadata marked
#     prerelease);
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
#   MISTRAL_REVIEW_VERSION      pinned version X.Y.Z or exact prerelease
#                               X.Y.Z-suffix (default: stable)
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
usage: sh install.sh [--version VERSION] [--help]

Installs the mistral-review CLI binary for this platform into
$HOME/.local/bin (override with MISTRAL_REVIEW_INSTALL_DIR), without sudo.

  --version VERSION   install a pinned release instead of the latest stable:
                      a stable X.Y.Z or an exact strict semver prerelease
                      (X.Y.Z-suffix, for example 0.3.0-rc.1). Prereleases
                      are exact pins only, never automatic candidates.
  --help              show this help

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
# json_field <json> <field> prints the value of a flat top-level JSON field
# (string values unquoted, booleans as true/false). Two portable BRE
# expressions: the first matches quoted string values, the second unquoted
# ones; the first matching output line wins. The release metadata responses
# parsed here are flat objects whose values never contain commas or quotes.
json_field() {
  printf '%s' "$1" | sed -n \
    -e "s/.*\"$2\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" \
    -e "s/.*\"$2\"[[:space:]]*:[[:space:]]*\([^,}\"]*\).*/\1/p" \
    | head -n 1
}

# Automatic resolution is STABLE-ONLY: /releases/latest excludes drafts and
# prereleases server-side, and the flags plus the tag shape are re-checked
# here (defense in depth). An explicit pin may additionally carry a strict
# semver prerelease suffix and is verified against the official release
# metadata below before anything is downloaded.
PINNED=0
case "$VERSION" in
  stable|"")
    info "resolving the latest stable release via $API_URL/releases/latest"
    latest_json=$(curl -fsSL "$API_URL/releases/latest") \
      || fail "could not resolve the latest release; pin a version with MISTRAL_REVIEW_VERSION=X.Y.Z"
    tag=$(json_field "$latest_json" tag_name)
    [ -n "$tag" ] || fail "could not resolve the latest release; pin a version with MISTRAL_REVIEW_VERSION=X.Y.Z"
    if [ "$(json_field "$latest_json" draft)" = "true" ] || [ "$(json_field "$latest_json" prerelease)" = "true" ]; then
      fail "the latest release $tag is a draft or prerelease; automatic resolution installs stable releases only — pin an exact version explicitly"
    fi
    VERSION=${tag#v}
    case "$VERSION" in
      *-*) fail "the latest release tag '$tag' carries a prerelease suffix; automatic resolution installs stable releases only — pin an exact version explicitly" ;;
    esac
    info "latest stable release is $VERSION"
    ;;
  *)
    PINNED=1
    ;;
esac

# Strict version shape: a strict stable X.Y.Z (no leading zeros in any core
# component), or a strict semver prerelease X.Y.Z-suffix — dot-separated
# non-empty [0-9A-Za-z-] identifiers, no leading zeros on purely numeric
# identifiers, no build metadata. The same grammar is enforced by every pin
# acceptance point (installer, self-update, setup/update --release-version,
# Fetch).
case "$VERSION" in
  *+*) fail "invalid version '$VERSION' (build metadata is not allowed)" ;;
esac
if printf '%s\n' "$VERSION" | grep -qE '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then
  :
elif printf '%s\n' "$VERSION" | grep -qE '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*$'; then
  # Semver 2.0.0 section 9: purely numeric prerelease identifiers must not
  # carry leading zeros. The shape regex above already restricted the
  # suffix to [0-9A-Za-z.-], so word splitting here cannot glob.
  suffix=${VERSION#*-}
  old_ifs=$IFS
  IFS=.
  for ident in $suffix; do
    case "$ident" in
      ''|*[!0-9A-Za-z-]*)
        IFS=$old_ifs
        fail "invalid version '$VERSION' (malformed prerelease identifier '$ident')"
        ;;
      0*)
        case "$ident" in
          *[!0-9]*) : ;; # alphanumeric identifier: leading zero is fine
          *)
            if [ "$ident" != "0" ]; then
              IFS=$old_ifs
              fail "invalid version '$VERSION' (numeric prerelease identifier '$ident' has a leading zero)"
            fi
            ;;
        esac
        ;;
    esac
  done
  IFS=$old_ifs
else
  fail "invalid version '$VERSION' (expected strict X.Y.Z or a strict prerelease X.Y.Z-suffix)"
fi

# An explicit pin is verified against the official release metadata before
# anything is downloaded: the exact tag must exist and match, drafts are
# always refused, and the release's prerelease flag must be consistent with
# the requested version suffix.
if [ "$PINNED" = "1" ]; then
  info "verifying release metadata for v$VERSION via $API_URL/releases/tags/v$VERSION"
  meta_json=$(curl -fsSL "$API_URL/releases/tags/v$VERSION") \
    || fail "could not verify release v$VERSION via the API (does the release exist? check the version and MISTRAL_REVIEW_API_URL)"
  meta_tag=$(json_field "$meta_json" tag_name)
  [ "$meta_tag" = "v$VERSION" ] \
    || fail "release metadata tag mismatch for v$VERSION (the API returned '$meta_tag'); refusing unverifiable metadata"
  [ "$(json_field "$meta_json" draft)" != "true" ] \
    || fail "release v$VERSION is a draft; drafts are never installed"
  meta_prerelease=$(json_field "$meta_json" prerelease)
  case "$VERSION" in
    *-*)
      [ "$meta_prerelease" = "true" ] \
        || fail "release v$VERSION is not marked as a prerelease; a prerelease pin requires release metadata marked prerelease — refusing mismatched metadata"
      ;;
    *)
      [ "$meta_prerelease" != "true" ] \
        || fail "release v$VERSION is marked as a prerelease; a stable pin cannot consume a prerelease release — pin the exact prerelease version explicitly instead"
      ;;
  esac
fi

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
