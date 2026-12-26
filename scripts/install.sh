#!/usr/bin/env bash
# Copy-paste installer for git-assist on Linux and macOS.
#
# Builds the binary, installs it into ~/.local/bin (or $XDG_BIN_HOME), adds that
# directory to your shell PATH, and downloads the pinned llama.cpp engine +
# model into the app data dir (~/.local/share/git-assist).
#
# Usage: ./scripts/install.sh [--skip-llm] [--no-path]
set -euo pipefail

SKIP_LLM=0
NO_PATH=0
for arg in "$@"; do
  case "$arg" in
    --skip-llm) SKIP_LLM=1 ;;
    --no-path) NO_PATH=1 ;;
    -h|--help)
      sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *)
      echo "error: unknown option: $arg (supported: --skip-llm, --no-path)" >&2
      exit 2
      ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
DATA_DIR="${APP_DATA_DIR:-${XDG_DATA_HOME:-$HOME/.local/share}/git-assist}"
BIN_DIR="${XDG_BIN_HOME:-$HOME/.local/bin}"

step() { printf '==> %s\n' "$*"; }
info() { printf '    %s\n' "$*"; }
fail() { printf 'error: %s\n' "$*" >&2; exit 1; }

[ -f "$REPO_ROOT/go.mod" ] || fail "go.mod not found in $REPO_ROOT; run this script from inside the git-assist repository."
command -v git >/dev/null 2>&1 || fail "git is required. Install it with your package manager and re-run."
command -v go >/dev/null 2>&1 || fail "Go 1.27+ is required. Install Go from https://go.dev/dl/ (or use 'devenv shell' + 'build') and re-run."

step "Repository: $REPO_ROOT"
info "$(git --version)"
info "$(go version)"

step "Building update-assistant (CGO disabled, caches inside the repo)"
mkdir -p "$REPO_ROOT/bin"
(
  cd "$REPO_ROOT"
  CGO_ENABLED=0 \
    GOPATH="$REPO_ROOT/.cache/go" \
    GOCACHE="$REPO_ROOT/.cache/go-build" \
    go build -o "$REPO_ROOT/bin/update-assistant" ./cmd/update-assistant
)

step "Installing binary into $BIN_DIR"
mkdir -p "$BIN_DIR"
cp -f "$REPO_ROOT/bin/update-assistant" "$BIN_DIR/update-assistant"
chmod 0755 "$BIN_DIR/update-assistant"
info "$BIN_DIR/update-assistant"

add_path_line() {
  local rc="$HOME/.profile"
  case "${SHELL:-}" in
    *zsh) rc="$HOME/.zshrc" ;;
    *bash) rc="$HOME/.bashrc" ;;
  esac
  local line="export PATH=\"$BIN_DIR:\$PATH\""
  if [ -f "$rc" ] && grep -Fqs "$line" "$rc"; then
    info "PATH entry already present in $rc"
    return
  fi
  printf '\n# added by git-assist install.sh\n%s\n' "$line" >>"$rc"
  info "appended PATH entry to $rc"
}

if [ "$NO_PATH" = 0 ]; then
  case ":${PATH}:" in
    *":$BIN_DIR:"*)
      info "$BIN_DIR is already on PATH"
      ;;
    *)
      add_path_line
      export PATH="$BIN_DIR:$PATH"
      info "added $BIN_DIR to PATH (open a new shell or source your rc file)"
      ;;
  esac
fi

if [ "$SKIP_LLM" = 0 ]; then
  step "Downloading pinned llama.cpp engine + Qwen2.5-Coder-1.5B model (~1.1 GB, SHA-256 verified)"
  info "data dir: $DATA_DIR"
  APP_DATA_DIR="$DATA_DIR" "$BIN_DIR/update-assistant" llm setup
fi

echo
echo "git-assist is installed."
echo "  binary   : $BIN_DIR/update-assistant"
echo "  data dir : $DATA_DIR"
if [ "$SKIP_LLM" = 0 ]; then
  echo "  engine   : $DATA_DIR/bin/llama-b13718/llama-server"
  echo "  model    : $DATA_DIR/models/qwen2.5-coder-1.5b-instruct-q4_k_m.gguf"
fi
cat <<'EOF'

Open a new shell (so PATH refreshes), then try from any repository:
  update-assistant --help
  update-assistant autopilot status --repo .
  update-assistant prepare --repo . --check "go test ./..."
  update-assistant serve --watch-repo . --push
EOF
