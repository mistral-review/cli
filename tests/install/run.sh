#!/bin/sh
# tests/install/run.sh — install.sh test suite against LOCAL fixtures.
#
# No network and no real releases are involved: this script builds fake
# release archives + checksums.txt in a temp directory, serves them on
# 127.0.0.1 with tests/install/fixture_server.py, and runs install.sh
# against them through the MISTRAL_REVIEW_* override hooks. It covers the
# happy paths (pinned version, stable resolution, native platform detection)
# and the failure modes — checksum mismatch, missing checksum entry, missing
# checksums.txt, invalid version, unsupported platform — asserting that a
# failed install never replaces an existing binary. It also verifies the
# fixture server itself binds and serves without DNS resolution (simulated
# stalling getfqdn), which otherwise can hang the suite on macOS runners.
#
# Runs on Linux and macOS (CI) and locally:
#   sh tests/install/run.sh

set -u

cd "$(dirname "$0")/../.." || exit 1
REPO_ROOT=$(pwd)

PYTHON=${PYTHON:-python3}
command -v "$PYTHON" >/dev/null 2>&1 || { echo "run.sh: python3 is required" >&2; exit 1; }
command -v curl >/dev/null 2>&1 || { echo "run.sh: curl is required" >&2; exit 1; }

TMP=$(mktemp -d "${TMPDIR:-/tmp}/mistral-review-install-test.XXXXXX")
SERVER_PID=""
cleanup() {
  if [ -n "$SERVER_PID" ]; then kill "$SERVER_PID" 2>/dev/null; fi
  rm -rf "$TMP"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

FIX="$TMP/fixtures"
mkdir -p "$FIX"

PASS=0
FAIL=0

run_test() {
  name=$1
  shift
  echo "--- $name"
  if "$@"; then
    PASS=$((PASS + 1))
    echo "ok   - $name"
  else
    FAIL=$((FAIL + 1))
    echo "FAIL - $name" >&2
  fi
}

# ---- fixture generation ------------------------------------------------------
# Fake binary content per version+platform. The installer never executes it;
# the tests compare the installed file byte-for-byte with the staged fixture.
make_archive() {
  # make_archive <version> <platform> <dest-dir>
  ver=$1
  platform=$2
  dest=$3
  stage="$TMP/stage-$ver-$platform"
  rm -rf "$stage"
  mkdir -p "$stage" "$dest"
  printf '#!/bin/sh\necho "mistral-review fixture %s %s"\n' "$ver" "$platform" > "$stage/mistral-review"
  chmod +x "$stage/mistral-review"
  tar -czf "$dest/mistral-review_${ver}_${platform}.tar.gz" -C "$stage" mistral-review
}

write_checksums() {
  # write_checksums <dir> — sha256sum-format checksums.txt for every archive
  (cd "$1" && for f in *.tar.gz; do
    if command -v sha256sum >/dev/null 2>&1; then
      sha256sum "$f"
    else
      shasum -a 256 "$f"
    fi
  done > checksums.txt)
  [ -s "$1/checksums.txt" ] || { echo "run.sh: failed to write checksums in $1" >&2; exit 1; }
}

PLATFORMS="darwin_amd64 darwin_arm64 linux_amd64 linux_arm64"
for v in 1.2.3 1.2.4; do
  for p in $PLATFORMS; do
    make_archive "$v" "$p" "$FIX/ok/v$v"
  done
  write_checksums "$FIX/ok/v$v"
done
echo "1.2.4" > "$FIX/latest.txt"

# tampered: original checksums.txt, but the linux_amd64 archive was modified
# afterwards — any install of that asset must fail the SHA256 check.
mkdir -p "$FIX/tampered"
cp -R "$FIX/ok/v1.2.3" "$FIX/tampered/v1.2.3"
printf 'tampered' >> "$FIX/tampered/v1.2.3/mistral-review_1.2.3_linux_amd64.tar.gz"

# noentry: checksums.txt that only lists the darwin assets.
mkdir -p "$FIX/noentry"
cp -R "$FIX/ok/v1.2.3" "$FIX/noentry/v1.2.3"
grep darwin "$FIX/noentry/v1.2.3/checksums.txt" > "$FIX/noentry/v1.2.3/checksums.txt.new"
mv "$FIX/noentry/v1.2.3/checksums.txt.new" "$FIX/noentry/v1.2.3/checksums.txt"

# nochecksums: archives without any checksums.txt (404 on download).
mkdir -p "$FIX/nochecksums"
cp -R "$FIX/ok/v1.2.3" "$FIX/nochecksums/v1.2.3"
rm "$FIX/nochecksums/v1.2.3/checksums.txt"

# ---- fixture server ------------------------------------------------------------
PORTFILE="$TMP/port"
# Capture the server stderr so a startup failure is diagnosable in CI logs.
"$PYTHON" "$REPO_ROOT/tests/install/fixture_server.py" --root "$FIX" --port-file "$PORTFILE" \
  2>"$TMP/fixture_server.err" &
SERVER_PID=$!
# Bounded readiness wait (60s max). The port file only proves the socket is
# bound, so the loop also probes the API endpoint before the tests run.
# fixture_server.py binds without any DNS resolution: HTTPServer.server_bind()
# calls socket.getfqdn(), whose reverse lookup can stall for tens of seconds
# on macOS runners and made this wait time out. Fail fast, with the server
# log, when the process exits on its own.
READY=0
i=0
while [ "$i" -lt 60 ]; do
  if [ -s "$PORTFILE" ]; then
    PORT=$(cat "$PORTFILE")
    if curl -fsS -o /dev/null "http://127.0.0.1:$PORT/api/repos/mistral-review/cli/releases/latest" 2>/dev/null; then
      READY=1
      break
    fi
  fi
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    echo "run.sh: fixture server exited early" >&2
    cat "$TMP/fixture_server.err" >&2
    exit 1
  fi
  i=$((i + 1))
  sleep 1
done
if [ "$READY" -ne 1 ]; then
  echo "run.sh: fixture server did not become ready within 60s" >&2
  cat "$TMP/fixture_server.err" >&2
  exit 1
fi
PORT=$(cat "$PORTFILE")
BASE="http://127.0.0.1:$PORT"
API="$BASE/api/repos/mistral-review/cli"

# ---- helpers ---------------------------------------------------------------------
native_platform() {
  case "$(uname -s)" in
    Darwin) o=darwin ;;
    Linux) o=linux ;;
    *) o=unknown ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64) a=amd64 ;;
    arm64|aarch64) a=arm64 ;;
    *) a=unknown ;;
  esac
  printf '%s_%s' "$o" "$a"
}
NATIVE=$(native_platform)

# ---- tests ------------------------------------------------------------------------
# Each test runs in a subshell (defined with ()), so the MISTRAL_REVIEW_*
# environment prefixes never leak between tests. They return 0 on success and
# print diagnostics on failure.

t_syntax() (
  sh -n "$REPO_ROOT/install.sh" || { echo "sh -n install.sh failed" >&2; return 1; }
  sh -n "$REPO_ROOT/tests/install/run.sh" || { echo "sh -n run.sh failed" >&2; return 1; }
  if command -v shellcheck >/dev/null 2>&1; then
    shellcheck "$REPO_ROOT/install.sh" "$REPO_ROOT/tests/install/run.sh" || return 1
  else
    echo "shellcheck not available, skipped" >&2
  fi
  return 0
)

t_fixture_server_no_dns() (
  T="$TMP/t-fixture-server"
  mkdir -p "$T"
  "$PYTHON" "$REPO_ROOT/tests/install/test_fixture_server.py" > "$T/output.log" 2>&1
  rc=$?
  [ "$rc" -eq 0 ] || { echo "exit code $rc" >&2; cat "$T/output.log" >&2; return 1; }
  return 0
)

t_happy_pinned() (
  T="$TMP/t-happy-pinned"
  mkdir -p "$T/home"
  HOME="$T/home" \
  MISTRAL_REVIEW_INSTALL_DIR="$T/bin" \
  MISTRAL_REVIEW_BASE_URL="$BASE/ok/releases/download" \
  MISTRAL_REVIEW_API_URL="$API" \
  MISTRAL_REVIEW_VERSION="1.2.3" \
  sh "$REPO_ROOT/install.sh" > "$T/output.log" 2>&1
  rc=$?
  [ "$rc" -eq 0 ] || { echo "exit code $rc" >&2; cat "$T/output.log" >&2; return 1; }
  [ -x "$T/bin/mistral-review" ] || { echo "binary missing or not executable" >&2; return 1; }
  cmp "$T/bin/mistral-review" "$TMP/stage-1.2.3-$NATIVE/mistral-review" > /dev/null 2>&1 \
    || { echo "installed binary differs from the native ($NATIVE) fixture" >&2; return 1; }
  return 0
)

t_stable_latest() (
  T="$TMP/t-stable"
  mkdir -p "$T/home"
  HOME="$T/home" \
  MISTRAL_REVIEW_INSTALL_DIR="$T/bin" \
  MISTRAL_REVIEW_BASE_URL="$BASE/ok/releases/download" \
  MISTRAL_REVIEW_API_URL="$API" \
  sh "$REPO_ROOT/install.sh" > "$T/output.log" 2>&1
  rc=$?
  [ "$rc" -eq 0 ] || { echo "exit code $rc" >&2; cat "$T/output.log" >&2; return 1; }
  cmp "$T/bin/mistral-review" "$TMP/stage-1.2.4-$NATIVE/mistral-review" > /dev/null 2>&1 \
    || { echo "stable resolution did not install the latest fixture (1.2.4)" >&2; return 1; }
  return 0
)

t_checksum_mismatch_keeps_existing() (
  T="$TMP/t-tampered"
  mkdir -p "$T/home" "$T/bin"
  printf 'OLD-BINARY\n' > "$T/bin/mistral-review"
  chmod +x "$T/bin/mistral-review"
  HOME="$T/home" \
  MISTRAL_REVIEW_INSTALL_DIR="$T/bin" \
  MISTRAL_REVIEW_BASE_URL="$BASE/tampered/releases/download" \
  MISTRAL_REVIEW_API_URL="$API" \
  MISTRAL_REVIEW_VERSION="1.2.3" \
  MISTRAL_REVIEW_OS="linux" \
  MISTRAL_REVIEW_ARCH="amd64" \
  sh "$REPO_ROOT/install.sh" > "$T/output.log" 2>&1
  rc=$?
  [ "$rc" -ne 0 ] || { echo "installer succeeded on a tampered archive" >&2; return 1; }
  grep -q "SHA256 mismatch" "$T/output.log" \
    || { echo "no checksum error in the output" >&2; cat "$T/output.log" >&2; return 1; }
  [ "$(cat "$T/bin/mistral-review")" = "OLD-BINARY" ] \
    || { echo "the existing installation was replaced on failure" >&2; return 1; }
  return 0
)

t_missing_checksum_entry() (
  T="$TMP/t-noentry"
  mkdir -p "$T/home"
  HOME="$T/home" \
  MISTRAL_REVIEW_INSTALL_DIR="$T/bin" \
  MISTRAL_REVIEW_BASE_URL="$BASE/noentry/releases/download" \
  MISTRAL_REVIEW_API_URL="$API" \
  MISTRAL_REVIEW_VERSION="1.2.3" \
  MISTRAL_REVIEW_OS="linux" \
  MISTRAL_REVIEW_ARCH="amd64" \
  sh "$REPO_ROOT/install.sh" > "$T/output.log" 2>&1
  rc=$?
  [ "$rc" -ne 0 ] || { echo "installer succeeded without a checksum entry" >&2; return 1; }
  grep -q "no entry" "$T/output.log" \
    || { echo "no 'no entry' error in the output" >&2; cat "$T/output.log" >&2; return 1; }
  [ ! -e "$T/bin/mistral-review" ] || { echo "a binary was installed despite the failure" >&2; return 1; }
  return 0
)

t_missing_checksums_file() (
  T="$TMP/t-nochecksums"
  mkdir -p "$T/home"
  HOME="$T/home" \
  MISTRAL_REVIEW_INSTALL_DIR="$T/bin" \
  MISTRAL_REVIEW_BASE_URL="$BASE/nochecksums/releases/download" \
  MISTRAL_REVIEW_API_URL="$API" \
  MISTRAL_REVIEW_VERSION="1.2.3" \
  MISTRAL_REVIEW_OS="linux" \
  MISTRAL_REVIEW_ARCH="amd64" \
  sh "$REPO_ROOT/install.sh" > "$T/output.log" 2>&1
  rc=$?
  [ "$rc" -ne 0 ] || { echo "installer succeeded without checksums.txt" >&2; return 1; }
  grep -q "checksums.txt" "$T/output.log" \
    || { echo "no checksums.txt error in the output" >&2; cat "$T/output.log" >&2; return 1; }
  [ ! -e "$T/bin/mistral-review" ] || { echo "a binary was installed despite the failure" >&2; return 1; }
  return 0
)

t_invalid_version() (
  for bad in "1.2" "1.2.3-rc1" "v1.2.3" "latest"; do
    T="$TMP/t-invalid-$bad"
    mkdir -p "$T/home"
    HOME="$T/home" \
    MISTRAL_REVIEW_INSTALL_DIR="$T/bin" \
    MISTRAL_REVIEW_BASE_URL="$BASE/ok/releases/download" \
    MISTRAL_REVIEW_API_URL="$API" \
    MISTRAL_REVIEW_VERSION="$bad" \
    sh "$REPO_ROOT/install.sh" > "$T/output.log" 2>&1
    rc=$?
    [ "$rc" -ne 0 ] || { echo "version '$bad' was accepted" >&2; return 1; }
    grep -q "invalid version" "$T/output.log" \
      || { echo "no 'invalid version' error for '$bad'" >&2; cat "$T/output.log" >&2; return 1; }
  done
  return 0
)

t_unsupported_arch() (
  T="$TMP/t-badarch"
  mkdir -p "$T/home"
  HOME="$T/home" \
  MISTRAL_REVIEW_INSTALL_DIR="$T/bin" \
  MISTRAL_REVIEW_BASE_URL="$BASE/ok/releases/download" \
  MISTRAL_REVIEW_API_URL="$API" \
  MISTRAL_REVIEW_VERSION="1.2.3" \
  MISTRAL_REVIEW_ARCH="riscv64" \
  sh "$REPO_ROOT/install.sh" > "$T/output.log" 2>&1
  rc=$?
  [ "$rc" -ne 0 ] || { echo "unsupported architecture was accepted" >&2; return 1; }
  grep -q "unsupported architecture" "$T/output.log" \
    || { echo "no architecture error in the output" >&2; cat "$T/output.log" >&2; return 1; }
  return 0
)

t_unsupported_os() (
  T="$TMP/t-bados"
  mkdir -p "$T/home"
  HOME="$T/home" \
  MISTRAL_REVIEW_INSTALL_DIR="$T/bin" \
  MISTRAL_REVIEW_BASE_URL="$BASE/ok/releases/download" \
  MISTRAL_REVIEW_API_URL="$API" \
  MISTRAL_REVIEW_VERSION="1.2.3" \
  MISTRAL_REVIEW_OS="plan9" \
  sh "$REPO_ROOT/install.sh" > "$T/output.log" 2>&1
  rc=$?
  [ "$rc" -ne 0 ] || { echo "unsupported OS was accepted" >&2; return 1; }
  grep -q "unsupported OS" "$T/output.log" \
    || { echo "no OS error in the output" >&2; cat "$T/output.log" >&2; return 1; }
  return 0
)

t_windows_refused() (
  T="$TMP/t-windows"
  mkdir -p "$T/home"
  HOME="$T/home" \
  MISTRAL_REVIEW_INSTALL_DIR="$T/bin" \
  MISTRAL_REVIEW_BASE_URL="$BASE/ok/releases/download" \
  MISTRAL_REVIEW_API_URL="$API" \
  MISTRAL_REVIEW_VERSION="1.2.3" \
  MISTRAL_REVIEW_OS="windows" \
  sh "$REPO_ROOT/install.sh" > "$T/output.log" 2>&1
  rc=$?
  [ "$rc" -ne 0 ] || { echo "windows was accepted by install.sh" >&2; return 1; }
  grep -q "install.ps1" "$T/output.log" \
    || { echo "no pointer to install.ps1 in the output" >&2; cat "$T/output.log" >&2; return 1; }
  return 0
)

# ---- run ---------------------------------------------------------------------------
run_test "syntax check and shellcheck" t_syntax
run_test "fixture server binds and serves without DNS (stalling getfqdn)" t_fixture_server_no_dns
run_test "happy path: pinned version, native platform detection" t_happy_pinned
run_test "happy path: stable resolves the latest release" t_stable_latest
run_test "checksum mismatch refuses and keeps the existing install" t_checksum_mismatch_keeps_existing
run_test "missing checksum entry refuses" t_missing_checksum_entry
run_test "missing checksums.txt refuses" t_missing_checksums_file
run_test "invalid versions are refused" t_invalid_version
run_test "unsupported architecture is refused" t_unsupported_arch
run_test "unsupported OS is refused" t_unsupported_os
run_test "windows is refused (use install.ps1)" t_windows_refused

echo ""
echo "install.sh tests: passed $PASS, failed $FAIL"
[ "$FAIL" -eq 0 ]
