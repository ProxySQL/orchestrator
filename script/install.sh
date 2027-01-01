#!/usr/bin/env bash
#
# Install an Orchestrator package from GitHub, for the architecture and the
# package manager of this machine. How to use it: docs/install.md
#
# It is Bash, although it is long, because it runs on machines that may have
# nothing else. It also has to run on the Bash 4.2 of older systems.
#
# Exit codes: 0 installed or already there, 1 failed, 2 wrong usage or a
# system that isn't supported.

set -euo pipefail
export LC_ALL=C
umask 022

readonly RELEASES="https://github.com/ProxySQL/orchestrator/releases"
# The oldest glibc that the released program starts with. The weekly job in
# .github/workflows/release-tools.yml compares it with the latest release.
readonly GLIBC_MAJOR=2
readonly GLIBC_MINOR=34
readonly RPM_VERSION='%{EPOCHNUM}:%{VERSION}-%{RELEASE}\n'
readonly VERSION_PATTERN='[0-9]+\.[0-9]+\.[0-9]+([-_][A-Za-z0-9.]+)?'

# Set by the functions that find them out.
manager=''
arch=''
name=''
version=''
checksum=''
new_version=''
installed=''
downgrade='no'
program=''
work_dir=''

usage() {
  cat <<'TXT'
usage: install.sh [-v VERSION] [PACKAGE]

  PACKAGE     orchestrator         the server, with the web interface (default)
              orchestrator-cli     only the orchestrator program
              orchestrator-client  a script that talks to a running server
  -v VERSION  this version instead of the latest, from 4.31.1 on
  -h          this help

Run it as root. It doesn't write a configuration or start a service.
TXT
}

# Say why and end the script.
#   $1  exit code
#   $2  the reason
stop() {
  printf 'install.sh: %s\n' "$2" >&2
  exit "$1"
}

cleanup() {
  if [[ -n "${work_dir}" ]]; then
    rm -rf -- "${work_dir}"
  fi
}

# Set manager to deb, dnf or yum: what this system installs packages with.
# dpkg counts only if it is itself an installed package, because Fedora can
# have it as an extra tool.
find_manager() {
  if command -v apt-get >/dev/null && dpkg-query -W dpkg >/dev/null 2>&1; then
    manager="deb"
  elif command -v rpm >/dev/null && command -v dnf >/dev/null; then
    manager="dnf"
  elif command -v rpm >/dev/null && command -v yum >/dev/null; then
    manager="yum"
  else
    stop 2 "this system has no apt, dnf or yum. Use the .tar.gz file from\
 ${RELEASES}"
  fi
}

# Set arch to the architecture of the installed system. The kernel's can
# differ.
find_architecture() {
  if [[ "${manager}" == "deb" ]]; then
    arch="$(dpkg --print-architecture)"
  else
    arch="$(rpm --eval '%{_arch}')"
  fi
  case "${manager}/${arch}" in
    deb/amd64 | deb/arm64) ;;
    dnf/x86_64 | dnf/aarch64 | yum/x86_64 | yum/aarch64) ;;
    *) stop 2 "there is no package for the architecture '${arch}'" ;;
  esac
}

# Stop if the released program can't start here. The packages don't say which
# glibc they need, so they would install without an error.
#   $1  package
check_glibc() {
  local package="$1"
  local needed="glibc ${GLIBC_MAJOR}.${GLIBC_MINOR}"
  local found=''
  local major
  local minor

  found="$(getconf GNU_LIBC_VERSION 2>/dev/null)" || found=''
  if [[ "${found}" =~ ^glibc\ ([0-9]+)\.([0-9]+) ]]; then
    major="$((10#${BASH_REMATCH[1]}))"
    minor="$((10#${BASH_REMATCH[2]}))"
    if ((major > GLIBC_MAJOR)) \
      || ((major == GLIBC_MAJOR && minor >= GLIBC_MINOR)); then
      return 0
    fi
  fi
  stop 2 "${package} needs ${needed} or newer, and this system has\
 ${found:-an unknown one}. Only orchestrator-client works here."
}

# Download a file or stop.
#   $1  address
#   $2  file to write
#   $3  what to add to the error
fetch() {
  curl -fsSL --proto '=https' --connect-timeout 20 --retry 3 -o "$2" "$1" \
    || stop 1 "could not download $1${3:-}"
}

# Set name, version and checksum to those of our package in the release.
#   $1  package
#   $2  version that was asked for, or nothing
find_in_release() {
  local package="$1"
  local wanted="$2"
  local sums="${work_dir}/SHA256SUMS"
  local pattern
  local line

  if [[ -n "${wanted}" ]]; then
    fetch "${RELEASES}/download/v${wanted}/SHA256SUMS" "${sums}" \
      ". Does ${wanted} exist? Before 4.31.1, releases had no such list."
  else
    fetch "${RELEASES}/latest/download/SHA256SUMS" "${sums}"
  fi
  if [[ "${manager}" == "deb" ]]; then
    pattern="${package}_(${VERSION_PATTERN})_${arch}\.deb"
  else
    pattern="${package}-(${VERSION_PATTERN})-1\.${arch}\.rpm"
  fi
  while IFS= read -r line; do
    if [[ "${line}" =~ ^([0-9a-f]{64})\ \ (${pattern})$ ]]; then
      [[ -z "${name}" ]] \
        || stop 1 "the release lists more than one ${package} for ${arch}"
      checksum="${BASH_REMATCH[1]}"
      name="${BASH_REMATCH[2]}"
      # An RPM can't have a dash in its version, so 4.33.0-rc1 has a _ there.
      version="${BASH_REMATCH[3]//_/-}"
    fi
  done <"${sums}"
  [[ -n "${name}" ]] \
    || stop 1 "the release has no ${package} package for ${arch}"
  [[ -z "${wanted}" || "${version}" == "${wanted}" ]] \
    || stop 1 "asked for ${wanted}, but that release holds ${version}"
}

# Set new_version to the version of a package file, with its epoch.
#   $1  file
find_file_version() {
  if [[ "${manager}" == "deb" ]]; then
    new_version="$(dpkg-deb -f "$1" Version)"
  else
    new_version="$(rpm -qp --nosignature --qf "${RPM_VERSION}" "$1")"
  fi
}

# Set installed to the installed version of a package, or to nothing.
#   $1  package
find_installed() {
  installed=''
  if [[ "${manager}" == "deb" ]]; then
    # shellcheck disable=SC2016 # dpkg-query fills these in, not Bash
    installed="$(dpkg-query -W -f '${db:Status-Status} ${Version}' "$1" \
      2>/dev/null)" || installed=''
    # A removed package that left its settings has another status.
    if [[ "${installed}" == "installed "* ]]; then
      installed="${installed#installed }"
    else
      installed=''
    fi
  else
    installed="$(rpm -q --qf "${RPM_VERSION}" "$1" 2>/dev/null)" \
      || installed=''
  fi
}

# Set downgrade to yes if the installed version is newer than the new one.
compare_versions() {
  local order
  local value

  downgrade="no"
  if [[ -z "${installed}" ]]; then
    return 0
  fi
  if [[ "${manager}" == "deb" ]]; then
    if dpkg --compare-versions "${installed}" gt "${new_version}"; then
      downgrade="yes"
    fi
  else
    # rpm runs this text as Lua, so only version characters may get in.
    for value in "${installed}" "${new_version}"; do
      [[ "${value}" =~ ^[0-9]+:[A-Za-z0-9._+~^-]+$ ]] \
        || stop 1 "unexpected version: ${value}"
    done
    order="$(rpm --eval \
      "%{lua:print(rpm.vercmp(\"${installed}\", \"${new_version}\"))}")"
    if [[ "${order}" == "1" ]]; then
      downgrade="yes"
    fi
  fi
}

# Install a file, with what it depends on.
#   $1  file
install_file() {
  local -a command

  case "${manager}/${downgrade}" in
    deb/yes) command=(apt-get install -y --allow-downgrades) ;;
    deb/no) command=(apt-get install -y) ;;
    yum/yes) command=(yum downgrade -y) ;;
    *) command=("${manager}" install -y) ;;
  esac
  if [[ "${manager}" == "deb" ]]; then
    export DEBIAN_FRONTEND=noninteractive
    # Any other source on the machine can make this fail. If that matters,
    # the install fails too.
    apt-get update -qq \
      || printf 'install.sh: apt-get update failed, going on\n' >&2
  fi
  "${command[@]}" "$1" \
    || stop 1 "could not install the package, see the messages above"
}

# Set program to the path of the program in an installed package.
#   $1  package
find_program() {
  local file_name="orchestrator"
  local path

  if [[ "$1" == "orchestrator-client" ]]; then
    file_name="orchestrator-client"
  fi
  if [[ "${manager}" == "deb" ]]; then
    dpkg-query -L "$1" >"${work_dir}/files"
  else
    rpm -ql "$1" >"${work_dir}/files"
  fi
  program=''
  while IFS= read -r path; do
    if [[ "${path}" == */"${file_name}" && -f "${path}" && -x "${path}" ]]; then
      program="${path}"
    fi
  done <"${work_dir}/files"
  [[ -n "${program}" ]] \
    || stop 1 "$1 is installed, but its program is missing"
}

# Check that the new version is there and starts. The client has no option
# that works without a server, so for that one being there is enough.
#   $1  package
check_installed() {
  local reason

  find_installed "$1"
  [[ "${installed}" == "${new_version}" ]] \
    || stop 1 "$1 ${new_version} isn't installed, although the package\
 manager reported no error"
  find_program "$1"
  if [[ "$1" != "orchestrator-client" ]]; then
    reason="$("${program}" --version 2>&1)" \
      || stop 1 "$1 is installed, but it doesn't start: ${reason}"
  fi
  printf '%s %s is installed: %s\n' "$1" "${new_version}" "${program}"
}

# Say what is left to do for the server.
#   $1  version that was there before, or nothing
next_steps() {
  if [[ -n "$1" ]]; then
    printf 'If the service is running, restart it to use this version:\n'
    printf '  systemctl daemon-reload\n'
    printf '  systemctl restart orchestrator\n'
    return 0
  fi
  cat <<'TXT'
Next:
  1. Copy /usr/local/orchestrator/orchestrator-sample.conf.json to
     /etc/orchestrator.conf.json and edit it, see docs/install.md
  2. systemctl daemon-reload
  3. systemctl enable --now orchestrator
TXT
}

main() {
  local wanted=''
  local package=''
  local before

  while [[ $# -gt 0 ]]; do
    case "$1" in
      -h)
        usage
        exit 0
        ;;
      -v)
        [[ $# -ge 2 ]] || stop 2 "-v needs a version"
        wanted="${2#v}"
        [[ "${wanted}" =~ ^${VERSION_PATTERN}$ ]] \
          || stop 2 "not a version: $2"
        shift 2
        ;;
      orchestrator | orchestrator-cli | orchestrator-client)
        [[ -z "${package}" ]] || stop 2 "give only one package"
        package="$1"
        shift
        ;;
      *) stop 2 "unknown package or option: $1 (-h shows the help)" ;;
    esac
  done
  package="${package:-orchestrator}"

  [[ "$(id -u || true)" == "0" ]] \
    || stop 2 "run it as root, for example with: sudo bash"
  find_manager
  find_architecture
  if [[ "${package}" != "orchestrator-client" ]]; then
    check_glibc "${package}"
  fi
  command -v curl >/dev/null || stop 2 "curl is missing, install it first"

  trap cleanup EXIT
  work_dir="$(mktemp -d)"
  # apt reads the package as another user.
  chmod 755 "${work_dir}"

  find_in_release "${package}" "${wanted}"
  # Not from "latest", which can move on between the two downloads.
  fetch "${RELEASES}/download/v${version}/${name}" "${work_dir}/${name}"
  printf '%s  %s\n' "${checksum}" "${work_dir}/${name}" \
    >"${work_dir}/checksum"
  sha256sum -c "${work_dir}/checksum" >/dev/null 2>&1 \
    || stop 1 "the checksum of ${name} is wrong, nothing was installed"

  find_file_version "${work_dir}/${name}"
  find_installed "${package}"
  if [[ "${installed}" == "${new_version}" ]]; then
    printf '%s %s is already installed\n' "${package}" "${installed}"
    return 0
  fi
  compare_versions
  [[ "${downgrade}" == "no" || -n "${wanted}" ]] \
    || stop 1 "${package} ${installed} is installed, and the latest release\
 is older. To go back to it, use -v ${version}"

  before="${installed}"
  printf 'Installing %s\n' "${name}"
  install_file "${work_dir}/${name}"
  check_installed "${package}"
  if [[ "${package}" == "orchestrator" ]]; then
    next_steps "${before}"
  fi
}

# Bash runs this group only once it has read the closing brace, so a download
# that stops halfway runs nothing. With "curl | bash" this script is also the
# standard input, and no command may read from it.
{
  main "$@" </dev/null
}
