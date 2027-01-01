#!/bin/bash
# Sets up claude-gpt on a Mac. Safe to run again to update.
set -euo pipefail
cd "$(dirname "$0")"

target="$HOME/.local/bin"
key_file="$HOME/.config/claude-gpt/key"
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

mkdir -p "$target"
go build -trimpath -ldflags='-s -w' -o "$target/claude-gpt" .
echo "Installed $target/claude-gpt"

codex_key="$(plutil -extract OPENAI_API_KEY raw -o - "$HOME/.codex/auth.json" 2> /dev/null || true)"
if [[ "$codex_key" == sk-* ]]; then
  echo "Using the OpenAI key Codex already has."
elif [[ -s "$key_file" ]]; then
  echo "Using the OpenAI key in $key_file."
else
  read -rsp "Paste your OpenAI API key (it stays hidden): " key
  echo
  if [[ -z "$key" ]]; then
    echo "No key entered. Run this again when you have one." >&2
    exit 1
  fi
  mkdir -p "$(dirname "$key_file")"
  (umask 077 && printf '%s\n' "$key" > "$key_file")
  echo "Saved to $key_file, readable only by you."
fi

line='export PATH="$HOME/.local/bin:$PATH"'
if ! PATH="$original_path" zsh -ic 'print -r -- $PATH' 2> /dev/null | tr ':' '\n' | grep -qxF "$target"; then
  printf '\n%s\n' "$line" >> "$HOME/.zshrc"
  echo "Added ~/.local/bin to your PATH in ~/.zshrc. Open a new terminal window."
fi

echo "Done. Run: claude-gpt"
