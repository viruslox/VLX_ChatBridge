#!/bin/bash
set -euo pipefail

LIBDAVE_VERSION="${LIBDAVE_VERSION:-v1.1.0}"
GODAVE_REPO="${GODAVE_REPO:-https://github.com/disgoorg/godave.git}"
AUTO_LIBDAVE=true
FORCE_LIBDAVE_UPDATE=false

for arg in "$@"; do
    case "$arg" in
        --update-libdave)
            FORCE_LIBDAVE_UPDATE=true
            ;;
        --no-libdave-auto)
            AUTO_LIBDAVE=false
            ;;
        -h|--help)
            echo "Usage: ./build.sh [--update-libdave] [--no-libdave-auto]"
            echo "  --update-libdave   Force git pull and reinstall of libdave (${LIBDAVE_VERSION})"
            echo "  --no-libdave-auto  Skip automatic godave/libdave installation"
            echo "Environment overrides:"
            echo "  LIBDAVE_VERSION    Pinned libdave version (default: ${LIBDAVE_VERSION})"
            echo "  GODAVE_DIR         Path to godave checkout (default: ~/Projects/godave)"
            exit 0
            ;;
        *)
            echo "Error: Unknown argument: $arg" >&2
            echo "Run './build.sh --help' for usage." >&2
            exit 1
            ;;
    esac
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

IS_CI=false
if [ "${CI:-}" = "true" ] || [ -n "${GITHUB_ACTIONS:-}" ] || [ -d "/__w" ]; then
    IS_CI=true
fi

if [ "$EUID" -eq 0 ] && [ "$IS_CI" != "true" ]; then
    echo "Error: Please do not run this build script as root." >&2
    exit 1
fi

if ! command -v go &> /dev/null; then
    echo "Error: go is not installed or not in PATH." >&2
    exit 1
fi

TMP_FRONTEND=""
cleanup_build_temp() {
    [ -n "${TMP_FRONTEND:-}" ] && rm -rf "${TMP_FRONTEND}"
    if [ "$IS_CI" != "true" ]; then
        echo "Cleaning temporary build artifacts (keeping only clean repo + binaries)..."
        rm -rf frontend_app/node_modules/ frontend_app/dist/ frontend_app/.svelte-kit/ node_modules/ internal/ui/dist/
        find . \( -name "*.test" -o -name "*.out" -o -name "*.swp" -o -name "*~" -o -name ".DS_Store" -o -name ".goutputstream-*" \) -type f -delete 2>/dev/null || true
    fi
}
trap cleanup_build_temp EXIT

if [ -z "${PKG_CONFIG_PATH:-}" ] || [[ ":${PKG_CONFIG_PATH}:" != *":$HOME/.local/lib/pkgconfig:"* ]]; then
    export PKG_CONFIG_PATH="$HOME/.local/lib/pkgconfig${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}"
fi

check_libdave_complete() {
    if ! pkg-config --exists dave 2>/dev/null; then
        return 1
    fi
    local dave_inc dave_lib
    dave_inc="$(pkg-config --variable=includedir dave 2>/dev/null || true)"
    dave_lib="$(pkg-config --variable=libdir dave 2>/dev/null || true)"
    if [ -z "$dave_inc" ] || [ ! -f "$dave_inc/dave.h" ]; then
        return 1
    fi
    if [ -z "$dave_lib" ] || { [ ! -f "$dave_lib/libdave.so" ] && [ ! -f "$dave_lib/libdave.a" ]; }; then
        return 1
    fi
    return 0
}

ensure_libdave() {
    if ! command -v pkg-config &> /dev/null; then
        echo "Error: pkg-config is not installed." >&2
        echo "Install prerequisites: sudo apt-get install -y git curl unzip clang pkg-config cmake build-essential libopus-dev libopusfile-dev" >&2
        exit 1
    fi

    local installed_ver=""
    local libdave_complete=false
    if pkg-config --exists dave 2>/dev/null; then
        installed_ver="$(pkg-config --modversion dave 2>/dev/null || true)"
        if check_libdave_complete; then
            libdave_complete=true
        fi
    fi

    if [ "$FORCE_LIBDAVE_UPDATE" != "true" ] && [ "$libdave_complete" = "true" ] && [ "$installed_ver" = "$LIBDAVE_VERSION" ]; then
        echo "libdave ${installed_ver} already installed (pkg-config, dave.h, libdave OK)."
        return 0
    fi

    if [ "$AUTO_LIBDAVE" != "true" ]; then
        echo "Error: libdave ${LIBDAVE_VERSION} not found (installed: ${installed_ver:-none}) and --no-libdave-auto is set." >&2
        exit 1
    fi

    if [ -n "$installed_ver" ] && [ "$installed_ver" != "$LIBDAVE_VERSION" ]; then
        echo "libdave version mismatch (installed: ${installed_ver}, required: ${LIBDAVE_VERSION}); updating..."
    else
        echo "libdave ${LIBDAVE_VERSION} not found; installing automatically via godave..."
    fi

    local missing_tools=()
    for tool in git curl unzip clang; do
        if ! command -v "$tool" &> /dev/null; then
            missing_tools+=("$tool")
        fi
    done
    if [ "${#missing_tools[@]}" -gt 0 ]; then
        echo "Error: Missing required tools for libdave installation: ${missing_tools[*]}" >&2
        echo "Install prerequisites: sudo apt-get install -y git curl unzip clang pkg-config cmake build-essential libopus-dev libopusfile-dev" >&2
        exit 1
    fi

    local godave_dir="${GODAVE_DIR:-}"
    if [ -z "$godave_dir" ]; then
        local projects_dir="${HOME}/Projects"
        if mkdir -p "$projects_dir" 2>/dev/null && [ -w "$projects_dir" ]; then
            godave_dir="${projects_dir}/godave"
        else
            godave_dir="${XDG_CACHE_HOME:-$HOME/.cache}/vlx_chatbridge/godave"
            echo "Note: Projects directory '$projects_dir' is not writable; using fallback '$godave_dir'."
        fi
    fi

    if [ ! -e "$godave_dir" ]; then
        echo "Cloning godave into $godave_dir..."
        mkdir -p "$(dirname "$godave_dir")"
        git clone "$GODAVE_REPO" "$godave_dir"
    elif [ -d "$godave_dir/.git" ]; then
        if git -C "$godave_dir" diff --quiet && git -C "$godave_dir" diff --cached --quiet; then
            echo "Updating existing godave repository at $godave_dir..."
            if ! git -C "$godave_dir" pull --ff-only; then
                echo "Warning: git pull failed in $godave_dir (offline or diverged); continuing with local copy." >&2
            fi
        else
            echo "Warning: $godave_dir has local modifications; skipping git pull." >&2
        fi
    else
        echo "Error: '$godave_dir' exists but is not a git repository." >&2
        echo "Remove it or specify a different location via GODAVE_DIR=/path/to/godave ./build.sh" >&2
        exit 1
    fi

    if [ ! -f "$godave_dir/scripts/libdave_install.sh" ]; then
        echo "Error: $godave_dir/scripts/libdave_install.sh not found." >&2
        exit 1
    fi

    local cc_bin cxx_bin
    cc_bin="$(command -v clang)"
    cxx_bin="$(command -v clang++ || command -v clang)"

    echo "Installing libdave ${LIBDAVE_VERSION} into \$HOME/.local (no root required)..."
    (
        cd "$godave_dir/scripts"
        CC="$cc_bin" CXX="$cxx_bin" SHELL=/bin/bash bash ./libdave_install.sh "$LIBDAVE_VERSION"
    )

    if ! check_libdave_complete; then
        echo "Error: libdave installation completed, but pkg-config/dave.h/libdave is still incomplete in PKG_CONFIG_PATH=${PKG_CONFIG_PATH}." >&2
        exit 1
    fi
    echo "libdave $(pkg-config --modversion dave 2>/dev/null || echo "${LIBDAVE_VERSION}") ready."
}

ensure_libdave

echo "Building VLX_ChatBridge..."
# Embed $ORIGIN/../lib so /opt/VLX_ChatBridge/bin/VLX_ChatBridge resolves /opt/VLX_ChatBridge/lib/libdave.so
# independently of the build user's $HOME/.local/lib.
CGO_LDFLAGS="-Wl,-rpath,\$ORIGIN/../lib${CGO_LDFLAGS:+ $CGO_LDFLAGS}" go build -o ./VLX_ChatBridge ./cmd/chatbridge

echo "Building frontend assets..."
if command -v npm >/dev/null 2>&1; then
  if [ "$IS_CI" = "true" ]; then
    ( cd frontend_app && npm ci --no-fund --no-audit && npm run build )
    mkdir -p internal/ui/dist
    rm -rf internal/ui/dist/*
    cp -r frontend_app/dist/* internal/ui/dist/
  else
    TMP_FRONTEND="$(mktemp -d "${TMPDIR:-/tmp}/vlx_chatbridge_ui.XXXXXX")"
    cp -r frontend_app/. "${TMP_FRONTEND}/"
    ( cd "${TMP_FRONTEND}" && npm ci --no-fund --no-audit && npm run build )
    mkdir -p internal/ui/dist
    rm -rf internal/ui/dist/*
    cp -r "${TMP_FRONTEND}/dist/"* internal/ui/dist/
    rm -rf "${TMP_FRONTEND}"
    TMP_FRONTEND=""
  fi
else
  echo "Warning: npm not found; embedding placeholder internal/ui/dist."
  mkdir -p internal/ui/dist
  [ -f internal/ui/dist/index.html ] || echo "<!doctype html><html><body>Frontend not built</body></html>" > internal/ui/dist/index.html
fi

echo "Building frontend server..."
go build -o ./VLX_ChatBridge_frontend ./cmd/frontend

echo "Building unified deploy tool..."
go build -o ./deploy ./cmd/deploy

echo "Build complete. Executables: VLX_ChatBridge, VLX_ChatBridge_frontend, deploy"
