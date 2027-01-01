# claude-gpt

Runs Claude Code on OpenAI models. `claude-gpt` takes the same options as `claude`, and plain `claude` is not changed.

It is one small Go program with no third-party packages. It starts a translator on a private local port, starts Claude Code pointed at it, and stops when Claude Code stops. Your OpenAI key goes only to OpenAI and is never passed to Claude Code.

## Set up a Mac

You need Claude Code installed first.

```sh
git clone https://github.com/hamcmd/claude-gpt && ./claude-gpt/install.sh
```

The script installs Go with Homebrew if it is missing. It uses the OpenAI key Codex saved in `~/.codex/auth.json`, or asks for one. To update, run `git pull && ./install.sh`.

## Models

| In `/model` | Runs |
| --- | --- |
| opus | gpt-6.3-astra, 272k context |
| fable | gpt-6.3-astra, 1M context |
| sonnet | gpt-6.2-sol, 272k context |
| haiku, background work | gpt-6-luna, 272k context |

Change these at the top of `main.go`, then run `./install.sh` again.

## Good to know

- Usage is billed to your OpenAI account. The cost Claude Code shows is not right for OpenAI models.
- claude.ai connectors are off in these sessions. MCP servers set up on your Mac still load.
- Sessions started here should be resumed here, with `claude-gpt --resume`.
- Above 272k input tokens OpenAI charges double for input and 1.5x for output, on the whole request. Every choice compacts before that, except fable.
- Anthropic does not support running Claude Code on other companies' models, so an update can break this.
- In `/model`, Enter also saves the pick as the default for plain `claude` (as opus, sonnet or haiku). Press `s` to change only this session.
- Auto mode works today because Claude Code runs its own safety check on the GPT model. Anthropic ends that on 16 February 2027. After that, auto mode here asks you about most actions, or denies them in `-p` runs. See [the docs](https://code.claude.com/docs/en/auto-mode-classifier-billing).
- Keep `claude-gpt` open while its chats run. Background sessions that outlive it lose their connection to OpenAI.
- It starts in Claude Code's flicker-free screen mode. Set `CLAUDE_CODE_NO_FLICKER=0` for the old one.
- It refuses to start if a Claude Code settings file sets `ANTHROPIC_BASE_URL`, because that would send the chat somewhere else.
- Claude Code itself still contacts Anthropic for its own services.
- To debug, set `CLAUDE_GPT_LOG=/some/file`. It logs models, sizes and token counts, never content.

## Test

```sh
go test ./...
go test -run xxx -fuzz FuzzResponse -fuzztime 30s .
```
