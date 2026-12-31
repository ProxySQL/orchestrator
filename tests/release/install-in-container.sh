#!/usr/bin/env bash
#
# Run script/install.sh for real: it downloads the released packages and
# installs them. Only for a container that is thrown away, because it changes
# the system it runs on. The Release tools workflow runs it.
#
#   docker run --rm -v "$PWD:/src:ro" debian:12 \
#     bash /src/tests/release/install-in-container.sh all
#
# Exit codes: 0 everything passed, 1 a check failed, 2 wrong usage.

set -euo pipefail
export LC_ALL=C

readonly SCRIPT="${BASH_SOURCE[0]%/*}/../../script/install.sh"
readonly RELEASES="https://github.com/ProxySQL/orchestrator/releases"
readonly OLD_VERSION="4.31.1"

latest=''
output=''
status=0
found=''

usage() {
  cat <<'TXT'
usage: install-in-container.sh all | client-only | unsupported

  all          every package works on this system
  client-only  only orchestrator-client does, the others are refused
  unsupported  nothing is installed on this system
TXT
}

fail() {
  printf 'FAILED: %s\n%s\n' "$1" "${output}" >&2
  exit 1
}

pass() {
  printf 'ok: %s\n' "$1"
}

# Pipe the script into Bash, the way the docs do. Sets output and status.
#   $@  arguments for the script
run_install() {
  status=0
  # shellcheck disable=SC2002 # the pipe is what we test
  output="$(cat "${SCRIPT}" | bash -s -- "$@" 2>&1)" || status=$?
}

# Set found to the version of an installed package, without epoch and release.
#   $1  package
find_version() {
  if command -v dpkg-query >/dev/null; then
    # shellcheck disable=SC2016 # dpkg-query fills these in, not Bash
    found="$(dpkg-query -W -f '${source:Upstream-Version}' "$1" \
      2>/dev/null)" || found=''
  else
    found="$(rpm -q --qf '%{VERSION}' "$1" 2>/dev/null)" || found=''
  fi
}

# Install and check that this version is there afterwards.
#   $1  what this shows
#   $2  package
#   $3  version that should be installed
#   $@  arguments for the script
expect_version() {
  local what="$1"
  local package="$2"
  local version="$3"

  shift 3
  run_install "$@"
  [[ "${status}" -eq 0 ]] || fail "${what}: exit code ${status}"
  find_version "${package}"
  [[ "${found}" == "${version}" ]] \
    || fail "${what}: ${package} is '${found}', not ${version}"
  pass "${what}: ${package} ${version}"
}

# Check that the script refuses and leaves nothing behind.
#   $1  package
expect_refused() {
  run_install "$1"
  [[ "${status}" -eq 2 ]] || fail "$1: exit code ${status}, not 2"
  found="$(command -v orchestrator || true)"
  [[ -z "${found}" && ! -e /usr/local/orchestrator ]] \
    || fail "$1 was refused, but something was installed"
  pass "$1 is refused: ${output}"
}

# Install, upgrade, repeat and go back.
#   $1  package
check_life() {
  expect_version "an older version" "$1" "${OLD_VERSION}" "$1" \
    -v "${OLD_VERSION}"
  expect_version "upgrade to the latest" "$1" "${latest}" "$1"
  expect_version "the same again" "$1" "${latest}" "$1"
  [[ "${output}" == *"already installed"* ]] \
    || fail "the second time should change nothing"
  expect_version "back to an older version" "$1" "${OLD_VERSION}" "$1" \
    -v "${OLD_VERSION}"
  expect_version "and forward again" "$1" "${latest}" "$1"
}

main() {
  local expected="${1:-}"

  case "${expected}" in
    all | client-only | unsupported) ;;
    *)
      usage >&2
      exit 2
      ;;
  esac
  if ! command -v curl >/dev/null; then
    apt-get update -qq
    apt-get install -y -qq curl ca-certificates >/dev/null 2>&1
  fi
  latest="$(curl -fsS -o /dev/null -w '%{redirect_url}' \
    "${RELEASES}/latest/download/SHA256SUMS")"
  latest="${latest%/SHA256SUMS}"
  latest="${latest##*/v}"
  [[ -n "${latest}" ]] || fail "could not find the latest version"

  if [[ "${expected}" == "unsupported" ]]; then
    expect_refused orchestrator-client
    return 0
  fi
  if [[ "${expected}" == "all" ]]; then
    check_life orchestrator
    [[ ! -e /etc/orchestrator.conf.json ]] \
      || fail "the script should not write a configuration"
    /usr/local/orchestrator/orchestrator --version >/dev/null \
      || fail "the server should start"
    pass "the server starts, and no configuration was written"
    check_life orchestrator-cli
  else
    expect_refused orchestrator
    expect_refused orchestrator-cli
  fi
  check_life orchestrator-client
  jq --version >/dev/null || fail "jq should be installed too"
  pass "jq is installed too"
}

main "$@"
