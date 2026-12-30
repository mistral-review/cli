#!/bin/sh
# tests/release/test_oci_tag_guard.sh — regression tests for the
# "Refuse to replace an existing OCI tag" guard step of
# .github/workflows/release.yaml.
#
# The guard's run script is extracted from the workflow file at test time,
# never copied, so any edit to the workflow changes what this suite
# exercises. Each scenario puts a stub `oras` first on PATH that emits
# canned output with a canned exit code, runs the extracted guard under
# bash with VERSION=0.1.0, and asserts the verdict:
#
#   proceed (exit 0) — only registry-reported absence of the repository
#     itself (NAME_UNKNOWN, in any rendering: the JSON error code, GHCR's
#     "name unknown: repository name not known to registry"), or a
#     repository that exists without our version tag;
#   refuse (exit 1) — auth (unauthorized, denied), network (DNS, connection
#     refused), rate limit, an unrelated bare 404, a missing oras
#     ("command not found"), manifest-level absence (MANIFEST_UNKNOWN does
#     not prove the repository is absent for `oras repo tags`), an empty
#     error output, a substring lookalike, or an existing version tag.
#
# Regression history: the previous allowlist (not.?found|404|NAME_UNKNOWN|
# MANIFEST_UNKNOWN) refused GHCR's actual first-release wording — release
# run 52777415397 aborted on "name unknown: repository name not known to
# registry" before publishing anything — and accepted both "command not
# found" and a bare "404" (fail-open). The scenarios below pin both
# directions.
#
# No network, no real registry, no real releases.
#
# Runs on Linux/macOS (CI: the release-guard job of ci.yaml) and locally:
#   sh tests/release/test_oci_tag_guard.sh

set -u

cd "$(dirname "$0")/../.." || exit 1
REPO_ROOT=$(pwd)
WORKFLOW="$REPO_ROOT/.github/workflows/release.yaml"
STEP_NAME="Refuse to replace an existing OCI tag"

command -v bash >/dev/null 2>&1 || { echo "test_oci_tag_guard.sh: bash is required" >&2; exit 1; }
command -v awk >/dev/null 2>&1 || { echo "test_oci_tag_guard.sh: awk is required" >&2; exit 1; }

TMP=$(mktemp -d "${TMPDIR:-/tmp}/mistral-review-oci-guard-test.XXXXXX")
trap 'rm -rf "$TMP"' EXIT
trap 'exit 1' HUP INT TERM

PASS=0
FAIL=0

# ---- extract the guard's run script from the workflow (never a copy) ----
GUARD="$TMP/guard.sh"
awk -v step="$STEP_NAME" '
  $0 ~ "^[[:space:]]*- name: " step "[[:space:]]*$" { in_step = 1; next }
  in_step && $0 ~ "^[[:space:]]*run: \\|[[:space:]]*$" { in_run = 1; next }
  in_run && $0 ~ "^[[:space:]]*- name:" { exit }
  in_run {
    if (!indent_seen && $0 ~ /[^[:space:]]/) {
      match($0, /^[[:space:]]*/)
      indent_len = RLENGTH
      indent_seen = 1
    }
    line = $0
    if (indent_seen && length(line) > indent_len) line = substr(line, indent_len + 1)
    else if (indent_seen) line = ""
    print line
  }
' "$WORKFLOW" > "$GUARD"

[ -s "$GUARD" ] || { echo "test_oci_tag_guard.sh: could not extract step \"$STEP_NAME\" from $WORKFLOW" >&2; exit 1; }
grep -q 'oras repo tags ghcr.io/mistral-review/mistral-review' "$GUARD" \
  || { echo "test_oci_tag_guard.sh: extracted script is not the OCI tag guard" >&2; exit 1; }

# ---- the extracted guard must be valid bash --------------------------------
if bash -n "$GUARD"; then
  PASS=$((PASS + 1))
  echo "ok   - extracted guard parses as bash (bash -n)"
else
  FAIL=$((FAIL + 1))
  echo "FAIL - extracted guard parses as bash (bash -n)" >&2
fi

# ---- stub oras: canned output + exit code -----------------------------------
STUB_DIR="$TMP/bin"
mkdir -p "$STUB_DIR"
cat > "$STUB_DIR/oras" <<'EOF'
#!/bin/sh
# Stub oras for the guard tests: canned output and exit code from the env.
[ -z "${ORAS_STUB_OUTPUT:-}" ] || printf '%s\n' "$ORAS_STUB_OUTPUT"
exit "${ORAS_STUB_EXIT:-0}"
EOF
chmod +x "$STUB_DIR/oras"

run_scenario() {
  # run_scenario <name> <want_exit> <oras_exit> <oras_output> <want_substr> <not_want_substr>
  name=$1
  want_exit=$2
  oras_exit=$3
  oras_output=$4
  want_substr=$5
  not_want_substr=$6
  out=$(env PATH="$STUB_DIR:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin" \
    VERSION=0.1.0 ORAS_STUB_EXIT="$oras_exit" ORAS_STUB_OUTPUT="$oras_output" \
    bash "$GUARD" 2>&1)
  got_exit=$?
  ok=1
  [ "$got_exit" -eq "$want_exit" ] || ok=0
  if [ -n "$want_substr" ] && ! printf '%s' "$out" | grep -qF -- "$want_substr"; then ok=0; fi
  if [ -n "$not_want_substr" ] && printf '%s' "$out" | grep -qF -- "$not_want_substr"; then ok=0; fi
  if [ "$ok" -eq 1 ]; then
    PASS=$((PASS + 1))
    echo "ok   - $name"
  else
    FAIL=$((FAIL + 1))
    echo "FAIL - $name" >&2
    echo "  want exit $want_exit, got $got_exit" >&2
    printf '%s\n' "$out" | sed 's/^/    /' >&2
  fi
}

# ---- scenarios ----------------------------------------------------------------
# The exact wording GHCR returned for the missing repository on the first
# release attempt (run 52777415397): the regression this suite pins.
GHCR_ABSENT='Error response from registry: name unknown: repository name not known to registry'

run_scenario "proceed: exact GHCR first-release wording (regression)" \
  0 1 "$GHCR_ABSENT" "does not exist yet (first release)" "::error::"
run_scenario "proceed: NAME_UNKNOWN code rendering (JSON error)" \
  0 1 '{"errors":[{"code":"NAME_UNKNOWN","message":"repository name not known to registry"}]}' \
  "does not exist yet" "::error::"
run_scenario "proceed: repository exists without our version tag" \
  0 0 "latest
0.2.0" "" "::error::"
run_scenario "refuse: our version tag already exists" \
  1 0 "0.1.0
latest" "already exists" ""
run_scenario "refuse: auth unauthorized" \
  1 1 "Error response from registry: unauthorized: authentication required" \
  "Could not verify OCI tags" ""
run_scenario "refuse: auth denied" \
  1 1 "Error response from registry: denied: requested access to the resource is denied" \
  "Could not verify OCI tags" ""
run_scenario "refuse: network DNS failure" \
  1 1 "dial tcp: lookup ghcr.io on 10.0.0.53:53: no such host" \
  "Could not verify OCI tags" ""
run_scenario "refuse: network connection refused" \
  1 1 'Get "https://ghcr.io/v2/mistral-review/mistral-review/tags/list": dial tcp 140.82.112.33:443: connect: connection refused' \
  "Could not verify OCI tags" ""
run_scenario "refuse: unrelated bare 404" \
  1 1 "404 page not found" "Could not verify OCI tags" ""
run_scenario "refuse: oras missing (command not found)" \
  1 127 "bash: line 1: oras: command not found" "Could not verify OCI tags" ""
run_scenario "refuse: rate limit" \
  1 1 "Error response from registry: too many requests: rate limit exceeded" \
  "Could not verify OCI tags" ""
run_scenario "refuse: manifest-level absence is not repository absence" \
  1 1 "Error response from registry: manifest unknown: manifest unknown to registry" \
  "Could not verify OCI tags" ""
run_scenario "refuse: empty error output" \
  1 1 "" "Could not verify OCI tags" ""
run_scenario "refuse: substring lookalike (username unknown)" \
  1 1 "Error response from registry: username unknown" "Could not verify OCI tags" ""

# ---- lint ----------------------------------------------------------------------
if command -v shellcheck >/dev/null 2>&1; then
  if shellcheck "$REPO_ROOT/tests/release/test_oci_tag_guard.sh"; then
    PASS=$((PASS + 1))
    echo "ok   - shellcheck"
  else
    FAIL=$((FAIL + 1))
    echo "FAIL - shellcheck" >&2
  fi
else
  echo "shellcheck not available, skipped" >&2
fi

echo ""
echo "passed: $PASS, failed: $FAIL"
[ "$FAIL" -eq 0 ] || exit 1
