#!/usr/bin/env bash
#
# Check that script/install.sh asks for the glibc that a released program
# needs. If it asks for less, it installs a server that can't start. If it asks
# for more, it refuses systems that would work.
#
# Exit codes: 0 they are the same, 1 they differ, 2 wrong usage.

set -euo pipefail
export LC_ALL=C

readonly SCRIPT="${BASH_SOURCE[0]%/*}/../../script/install.sh"

main() {
  local major
  local minor
  local symbols
  local needed

  if [[ $# -ne 1 || ! -f "$1" ]]; then
    printf 'usage: check-glibc.sh PROGRAM\n' >&2
    exit 2
  fi
  major="$(sed -n 's/^readonly GLIBC_MAJOR=//p' "${SCRIPT}")"
  minor="$(sed -n 's/^readonly GLIBC_MINOR=//p' "${SCRIPT}")"
  symbols="$(objdump -T "$1")"
  needed="$(printf '%s\n' "${symbols}" \
    | sed -n 's/.*(\{0,1\}GLIBC_\([0-9][0-9.]*\).*/\1/p' \
    | sort -Vu | tail -n 1)"
  if [[ "${needed}" != "${major}.${minor}" ]]; then
    printf 'FAILED: %s needs glibc %s, but script/install.sh asks for %s\n' \
      "$1" "${needed:-(none found)}" "${major}.${minor}" >&2
    exit 1
  fi
  printf 'ok: the program and script/install.sh both need glibc %s\n' \
    "${needed}"
}

main "$@"
