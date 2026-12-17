#!/usr/bin/env bash
# Installs the Webprint desktop helper on macOS or Linux, so the print server
# shows up as a normal printer in every app.
#
#   curl -fsSL https://raw.githubusercontent.com/OWNER/REPO/main/install.sh | bash
#
# With the server address filled in, so setup only asks for the password:
#   curl -fsSL .../install.sh | bash -s -- https://print.example.com
#
# To take it off again:
#   curl -fsSL .../install.sh | bash -s -- --uninstall
#
# Running it again later updates the helper and keeps its settings.
#
# What it does: downloads the helper for this computer from the project's
# newest GitHub release, checks it against the release's checksum list, puts
# it in ~/.local/bin, and runs "webprint-helper setup". It does not use sudo.
#
# Settings (environment variables), all optional:
#   WEBPRINT_VERSION        a release tag such as v1.2.0 (default: the newest)
#   WEBPRINT_INSTALL_DIR    where the program goes (default: ~/.local/bin)
#   WEBPRINT_REPO           owner/name of the GitHub project to download from
#   WEBPRINT_DOWNLOAD_BASE  download from this address instead of GitHub
#   WEBPRINT_PASSWORD       your print password, to set up without being asked
#
# Written for bash 3.2 and newer (what macOS ships).
set -euo pipefail

REPO="${WEBPRINT_REPO:-OWNER/REPO}"
VERSION="${WEBPRINT_VERSION:-latest}"
INSTALL_DIR="${WEBPRINT_INSTALL_DIR:-$HOME/.local/bin}"
BASE="${WEBPRINT_DOWNLOAD_BASE:-}"

say() { printf '%s\n' "$*"; }
fail() {
  printf 'Not installed: %s\n' "$*" >&2
  exit 1
}

# fetch <address> <file>: download, failing on any error. From GitHub only
# https is accepted, redirects included.
fetch() {
  if command -v curl >/dev/null 2>&1; then
    if [ -n "$BASE" ]; then
      curl -fsSL --retry 2 -o "$2" "$1"
    else
      curl -fsSL --retry 2 --proto '=https' --proto-redir '=https' --tlsv1.2 -o "$2" "$1"
    fi
  elif command -v wget >/dev/null 2>&1; then
    if [ -n "$BASE" ]; then
      wget -q -O "$2" "$1"
    else
      wget -q --https-only -O "$2" "$1"
    fi
  else
    fail "this needs curl or wget."
  fi
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    fail "this needs sha256sum or shasum to check the download."
  fi
}

# where the helper keeps its settings (the same rule the helper uses)
settings_dir() {
  if [ -n "${WEBPRINT_HELPER_DIR:-}" ]; then
    printf '%s' "$WEBPRINT_HELPER_DIR"
  elif [ "$(uname -s)" = Darwin ]; then
    printf '%s' "$HOME/Library/Application Support/webprint-helper"
  else
    printf '%s' "${XDG_CONFIG_HOME:-$HOME/.config}/webprint-helper"
  fi
}

# true when a person can be asked questions, even though this script itself
# arrives on standard input
have_terminal() { (: </dev/tty) 2>/dev/null; }

main() {
  local server="" uninstall=0 arg
  for arg in "$@"; do
    case "$arg" in
      --uninstall) uninstall=1 ;;
      -h | --help)
        say "Usage: install.sh [server address] [--uninstall]"
        exit 0
        ;;
      -*) fail "unknown option $arg" ;;
      *) server="$arg" ;;
    esac
  done

  local bin="$INSTALL_DIR/webprint-helper"

  if [ "$uninstall" = 1 ]; then
    if [ -x "$bin" ]; then
      "$bin" remove || true
      rm -f "$bin"
      say "Removed $bin."
    else
      say "Nothing to remove: $bin is not there."
    fi
    exit 0
  fi

  # 1. which build this computer needs
  local os arch
  case "$(uname -s)" in
    Darwin) os=macos ;;
    Linux) os=linux ;;
    *) fail "this installer is for macOS and Linux. On Windows, download webprint-helper-windows-amd64.exe from the project's releases page and run it with \"setup\"." ;;
  esac
  case "$(uname -m)" in
    arm64 | aarch64) arch=arm64 ;;
    x86_64 | amd64) arch=amd64 ;;
    *) fail "there is no build for this kind of processor ($(uname -m))." ;;
  esac
  # an Apple-silicon Mac running this shell under Rosetta still wants the arm64 build
  if [ "$os" = macos ] && [ "$arch" = amd64 ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = 1 ]; then
    arch=arm64
  fi
  local asset="webprint-helper-$os-$arch"

  # 2. where to download from
  local from="$BASE"
  if [ -z "$from" ]; then
    if [ "$REPO" = "OWNER/REPO" ]; then
      fail "install.sh has not been told which GitHub project to download from. Set REPO near the top of the script, or WEBPRINT_REPO=owner/name."
    fi
    if [ "$VERSION" = latest ]; then
      from="https://github.com/$REPO/releases/latest/download"
    else
      from="https://github.com/$REPO/releases/download/$VERSION"
    fi
  fi

  # 3. download and check
  local tmp
  tmp="$(mktemp -d)"
  # shellcheck disable=SC2064
  trap "rm -rf '$tmp'" EXIT
  say "Downloading $asset ..."
  fetch "$from/$asset" "$tmp/$asset" || fail "could not download $from/$asset. Is there a release with that file?"
  fetch "$from/checksums.txt" "$tmp/checksums.txt" || fail "could not download the checksum list from $from."
  local want got
  want="$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1 }' "$tmp/checksums.txt")"
  [ -n "$want" ] || fail "the checksum list has no entry for $asset."
  got="$(sha256_of "$tmp/$asset")"
  [ "$got" = "$want" ] || fail "the download does not match its checksum, so it was not installed. Try again."

  # 4. put it in place
  case "$INSTALL_DIR" in
    "$HOME/Downloads"* | "$HOME/Desktop"* | "$HOME/Documents"*)
      if [ "$os" = macos ]; then
        fail "macOS does not let a background program run from Downloads, Desktop or Documents. Choose another WEBPRINT_INSTALL_DIR."
      fi
      ;;
  esac
  mkdir -p "$INSTALL_DIR"
  chmod 755 "$tmp/$asset"
  if [ "$os" = macos ]; then
    xattr -d com.apple.quarantine "$tmp/$asset" 2>/dev/null || true
  fi
  mv -f "$tmp/$asset" "$bin"
  local installed
  installed="$("$bin" version 2>/dev/null)" || fail "the program was installed at $bin but does not run on this computer."
  say "Installed $installed at $bin"

  # 5. set up, or carry on with the settings that are already there
  local settings
  settings="$(settings_dir)/config.json"
  if [ -f "$settings" ] && [ -z "$server" ]; then
    say "Found existing settings, keeping them."
    "$bin" restart || say "Run \"$bin setup\" if the helper does not start."
  elif [ -n "$server" ] && [ -n "${WEBPRINT_PASSWORD:-}" ]; then
    "$bin" setup -server "$server"
  elif have_terminal; then
    say ""
    if [ -n "$server" ]; then
      "$bin" setup -server "$server" </dev/tty
    else
      "$bin" setup </dev/tty
    fi
  else
    say ""
    say "Nobody is here to answer setup's questions. To finish, run:"
    say "  $bin setup"
  fi

  case ":$PATH:" in
    *":$INSTALL_DIR:"*) ;;
    *)
      say ""
      say "Note: $INSTALL_DIR is not on your PATH, so use the full name for commands:"
      say "  $bin status"
      ;;
  esac
}

# The whole script is read before anything runs, so a download that stops
# halfway does nothing.
main "$@"
