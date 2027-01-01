#!/bin/bash
# Sets up claudex on a Mac. Safe to run again to update.
set -euo pipefail
cd "$(dirname "$0")"

target="$HOME/.local/bin"
folder="$HOME/.config/claudex"
key_file="$folder/key"
original_path="$PATH"
export PATH="$target:/opt/homebrew/bin:/usr/local/bin:$PATH"

if ! command -v claude > /dev/null; then
  echo "Claude Code is missing. Install it first: https://code.claude.com/docs/en/setup" >&2
  exit 1
fi

if ! command -v go > /dev/null; then
  if ! command -v brew > /dev/null; then
    echo "Go is missing. Install it from https://go.dev/dl/ and run this again." >&2
    exit 1
  fi
  brew install go
fi

# This used to be called claude-gpt. Keep its settings and drop the old command.
if [[ -d "$HOME/.config/claude-gpt" && ! -e "$folder" ]]; then
  mv "$HOME/.config/claude-gpt" "$folder"
fi

mkdir -p "$target"
go build -trimpath -ldflags='-s -w' -o "$target/claudex" .
echo "Installed $target/claudex"
rm -f "$target/claude-gpt"

codex() {
  local value
  value="$(plutil -extract "$1" raw -o - "$HOME/.codex/auth.json" 2> /dev/null || true)"
  [[ "$value" == "<null>" ]] || printf '%s' "$value"
}

use_key() {
  if [[ -n "$(codex OPENAI_API_KEY)" ]]; then
    echo "Using the OpenAI key Codex already has."
  elif [[ -s "$key_file" ]]; then
    echo "Using the OpenAI key in $key_file."
  else
    local key
    read -rsp "Paste your OpenAI API key (it stays hidden): " key || true
    echo
    if [[ -z "$key" ]]; then
      echo "No key entered. Run this again when you have one." >&2
      exit 1
    fi
    mkdir -p "$folder"
    chmod 700 "$folder"
    install -m 600 /dev/null "$key_file"
    printf '%s\n' "$key" > "$key_file"
    echo "Saved to $key_file, readable only by you."
  fi
}

if [[ -s "$folder/billing" ]]; then
  "$target/claudex" use
elif [[ -t 0 ]]; then
  suggested=2
  [[ "$(codex auth_mode)" == chatgpt ]] && suggested=1
  echo "How do you want to pay for GPT models? You can switch later with: claudex use plan|key"
  echo "  1) ChatGPT plan, signs in with your browser"
  echo "  2) OpenAI API key, taken from Codex if it has one"
  read -rp "Choose 1 or 2 [$suggested]: " choice
  case "${choice:-$suggested}" in
    1) "$target/claudex" login ;;
    2) use_key && "$target/claudex" use key ;;
    *) echo "Please run this again and choose 1 or 2." >&2; exit 1 ;;
  esac
else
  use_key
fi

line='export PATH="$HOME/.local/bin:$PATH"'
if ! PATH="$original_path" zsh -ic 'print -r -- $PATH' 2> /dev/null | tr ':' '\n' | grep -qxF "$target"; then
  printf '\n%s\n' "$line" >> "${ZDOTDIR:-$HOME}/.zshrc"
  echo "Added ~/.local/bin to your PATH in ${ZDOTDIR:-$HOME}/.zshrc. Open a new terminal window."
fi

echo "Done. Run: claudex"
