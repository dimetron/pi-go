#!/bin/sh
# POSIX sh, not bash: Alpine ships neither bash nor curl.
set -e

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m' # No Color

# Configuration
REPO="dimetron/pi-go"
BINARY_NAME="pi"
# An explicit INSTALL_DIR rules out the .apk, which always installs to /usr/bin.
CUSTOM_INSTALL_DIR="${INSTALL_DIR:-}"
INSTALL_DIR="${INSTALL_DIR:-$HOME/.local/bin}"
TMP_DIR=""

# Helper functions. printf %b, because `echo -e` is not portable.
say() {
    printf '%b\n' "$1" >&2
}

log_info() {
    say "${BLUE}ℹ️  ${NC}$1"
}

log_step() {
    say "${CYAN}🔄 ${NC}$1"
}

log_step_complete() {
    say "\033[1A\033[2K${GREEN}✅ ${NC}$1"
}

log_warn() {
    say "${YELLOW}⚠️  ${NC}$1"
}

die() {
    say "${RED}❌ ${NC}$1"
    exit 1
}

log_header() {
    say "\n${BOLD}${CYAN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
    say "${BOLD}${CYAN}  🚀 pi-go Installer${NC}"
    say "${BOLD}${CYAN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}\n"
}

command_exists() {
    command -v "$1" >/dev/null 2>&1
}

cleanup() {
    if [ -n "$TMP_DIR" ]; then
        rm -rf "$TMP_DIR"
    fi
}

# fetch URL FILE: download, returning non-zero on any HTTP error
fetch() {
    if command_exists curl; then
        curl -fsSL -o "$2" "$1"
    else
        wget -q -O "$2" "$1"
    fi
}

# Detect OS and architecture; prints e.g. linux_amd64, as used in asset names
detect_platform() {
    case "$(uname -s)" in
        Darwin) os="darwin" ;;
        Linux) os="linux" ;;
        CYGWIN*|MINGW*|MSYS*) os="windows" ;;
        *) die "Unsupported operating system: $(uname -s)" ;;
    esac

    case "$(uname -m)" in
        x86_64|amd64) arch="amd64" ;;
        arm64|aarch64) arch="arm64" ;;
        *) die "Unsupported architecture: $(uname -m)" ;;
    esac

    echo "${os}_${arch}"
}

# Get latest release version from GitHub
get_latest_version() {
    fetch "https://api.github.com/repos/${REPO}/releases/latest" "$TMP_DIR/release.json" ||
        die "Failed to query the latest release from the GitHub API"

    latest=$(sed -nE 's/.*"tag_name": *"([^"]+)".*/\1/p' "$TMP_DIR/release.json" | head -n 1)
    [ -n "$latest" ] || die "Failed to get latest version from GitHub API"
    echo "$latest"
}

sha256_of() {
    if command_exists sha256sum; then
        sha256sum "$1" | cut -d ' ' -f 1
    elif command_exists shasum; then
        shasum -a 256 "$1" | cut -d ' ' -f 1
    else
        die "Neither sha256sum nor shasum is available; cannot verify the download."
    fi
}

# verify_checksum ASSET: check $TMP_DIR/ASSET against the release's
# checksums.txt. This catches a corrupted or swapped download, not a substituted
# release; `pi verify` answers that one.
verify_checksum() {
    expected=$(awk -v name="$1" '$2 == name { print $1; exit }' "$TMP_DIR/checksums.txt")
    [ -n "$expected" ] || die "checksums.txt does not list $1; refusing to install."

    actual=$(sha256_of "$TMP_DIR/$1")
    [ "$actual" = "$expected" ] ||
        die "Checksum mismatch for $1: expected $expected, got $actual."
}

# The package needs root and always installs to /usr/bin
want_apk() {
    command_exists apk && [ "$(id -u)" = "0" ] && [ -z "$CUSTOM_INSTALL_DIR" ]
}

# install_archive ASSET PLATFORM: unpack the binary into INSTALL_DIR
install_archive() {
    install_path="${INSTALL_DIR}/${BINARY_NAME}"
    staged="${install_path}.new.$$"
    mkdir -p "$INSTALL_DIR" "$TMP_DIR/extract"

    case "$1" in
        *.zip)
            unzip -q -o "$TMP_DIR/$1" -d "$TMP_DIR/extract"
            mv "$TMP_DIR/extract/pi.exe" "$staged"
            ;;
        *)
            tar -xzf "$TMP_DIR/$1" -C "$TMP_DIR/extract"
            mv "$TMP_DIR/extract/pi" "$staged"
            ;;
    esac
    chmod +x "$staged"

    # Run it before replacing a working install. Releases up to v0.5.0 are
    # linked against glibc and do not start on musl.
    case "$2" in
        linux_*)
            if ! "$staged" --version >/dev/null 2>&1; then
                rm -f "$staged"
                die "The downloaded binary does not run on this system. On Alpine and other musl distributions, pi-go needs a release newer than v0.5.0."
            fi
            ;;
    esac

    mv -f "$staged" "$install_path"
}

# Report where pi landed and whether it is reachable
verify_installation() {
    case ":$PATH:" in
        *":${INSTALL_DIR}:"*)
            log_info "${BOLD}pi${NC} is in PATH"
            ;;
        *)
            log_warn "${BINARY_NAME} installed but ${BOLD}${INSTALL_DIR}${NC} is not in PATH"
            log_info "Add this to your shell profile (~/.profile, ~/.bashrc, ~/.zshrc):"
            say "${CYAN}   export PATH=\"${INSTALL_DIR}:\$PATH\"${NC}"
            ;;
    esac

    if command_exists apk && apk info -e pi-go >/dev/null 2>&1; then
        log_warn "pi-go is also installed as an apk package in /usr/bin; run this script as root to upgrade that copy."
    fi
}

# Main installation function
main() {
    log_header

    command_exists curl || command_exists wget ||
        die "This script requires either curl or wget."

    TMP_DIR=$(mktemp -d)
    trap cleanup EXIT
    trap 'exit 1' HUP INT TERM

    log_step "Detecting platform..."
    platform=$(detect_platform)
    log_step_complete "Platform detected: ${BOLD}${platform}${NC}"

    log_step "Fetching latest version from GitHub..."
    version=$(get_latest_version)
    log_step_complete "Found latest version: ${BOLD}${version}${NC}"

    # GoReleaser strips the 'v': tag v0.0.13, asset pi-go_0.0.13_darwin_arm64.tar.gz
    base_url="https://github.com/${REPO}/releases/download/${version}"
    asset_base="pi-go_${version#v}_${platform}"

    log_step "Downloading pi-go ${BOLD}${version}${NC} for ${BOLD}${platform}${NC}..."
    fetch "$base_url/checksums.txt" "$TMP_DIR/checksums.txt" ||
        die "Failed to download $base_url/checksums.txt"

    case "$platform" in
        windows_*) asset="${asset_base}.zip" ;;
        *) asset="${asset_base}.tar.gz" ;;
    esac
    # Releases up to v0.5.0 have no .apk
    if want_apk && grep -q " ${asset_base}\.apk\$" "$TMP_DIR/checksums.txt"; then
        asset="${asset_base}.apk"
    fi

    fetch "$base_url/$asset" "$TMP_DIR/$asset" ||
        die "Failed to download $base_url/$asset"
    verify_checksum "$asset"
    log_step_complete "Downloaded and verified ${BOLD}${asset}${NC}"

    case "$asset" in
        *.apk)
            log_info "Installing the package with apk..."
            # Not signed with an apk key; the checksum was verified above.
            apk add --allow-untrusted "$TMP_DIR/$asset" >&2
            ;;
        *)
            log_step "Installing to ${BOLD}${INSTALL_DIR}/${BINARY_NAME}${NC}..."
            install_archive "$asset" "$platform"
            log_step_complete "Installed to ${BOLD}${INSTALL_DIR}/${BINARY_NAME}${NC}"
            verify_installation
            ;;
    esac

    say "\n${BOLD}${GREEN}🎉 Installation complete!${NC}"
    say "${GREEN}   Run ${BOLD}pi${NC}${GREEN} to start.${NC}\n"
}

usage() {
    cat <<EOF
pi-go Installer

USAGE:
  install.sh [OPTIONS]

OPTIONS:
  -h, --help     Show this help message

ENVIRONMENT VARIABLES:
  INSTALL_DIR    Installation directory (default: \$HOME/.local/bin)

On Alpine, running as root without INSTALL_DIR installs the .apk package.
EOF
}

# Handle command line arguments
case "${1:-}" in
    -h|--help) usage ;;
    *) main ;;
esac
