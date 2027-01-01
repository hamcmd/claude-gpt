# claude-gpt

Runs Claude Code with Claude and GPT models side by side. Switch between them in the same chat, or let agents on different models work together. `claude-gpt` takes the same options as `claude`, and plain `claude` is not changed.

It is one small Go program with no third-party packages. It starts a translator on a private local port and points Claude Code at it. Claude requests go to Anthropic untouched, with your own Claude login. GPT requests are translated and go to OpenAI. It stops when Claude Code stops.

## Set up a Mac

You need Claude Code installed and signed in first.

```sh
git clone https://github.com/hamcmd/claude-gpt && ./claude-gpt/install.sh
```

The script installs Go with Homebrew if it is missing, then asks how to pay for GPT models: your ChatGPT plan or an OpenAI API key. If Codex has a key saved, it uses that one. To update, run `git pull && ./install.sh`.

## ChatGPT plan or API key

| Command | What it does |
| --- | --- |
| `claude-gpt login` | Signs in with ChatGPT in your browser and uses your plan |
| `claude-gpt use plan` or `use key` | Switches, also for sessions that are already open |
| `claude-gpt use` | Shows which one is in use |
| `claude-gpt logout` | Signs out of ChatGPT |

Plan sign-in uses OpenAI's [Sign in with ChatGPT](https://developers.openai.com/siwc/token-sharing-open-source), which is a preview. It never moves from your plan to a paid key by itself. Set limits in [ChatGPT usage settings](https://chatgpt.com/settings/usage).

## Models

It starts on GPT-6.3 Astra. Run `claude-gpt default opus` (or any other name) to change that for good, or pass `--model` for one session. `/model` lists the usual Claude models plus:

| Row | Context |
| --- | --- |
| GPT-6.3 Astra | 272k |
| GPT-6.3 Astra 1M | 1M, an API key pays double for input above 272k tokens |
| GPT-6.2 Sol | 272k |
| GPT-6 Luna | 272k, fastest |

Change these at the top of `main.go`, then run `./install.sh` again.

## When you run out of usage

```sh
claude-gpt switch on
```

With this on, new sessions carry on by themselves: on GPT-6.3 Astra when your Claude plan is used up, and on Opus when your GPT plan or key is. This covers the main chat and agents. Each message tries your own model first, so you move back once it resets. It is off by default, because with an API key it starts costing money. Turn it off with `claude-gpt switch off`.

Claude limits and `/usage` show the same as in plain `claude`. GPT has no such display, so you only get a message when it runs out. See [ChatGPT usage](https://chatgpt.com/settings/usage) or your OpenAI billing page.

## A team of agents

Two GPT agents are built in: `gpt-discovery`, which looks and reports and has no file editing tools, and `gpt-worker`, which can edit. `gpt-discovery` can still run commands, so it is not a hard lock. Start a Claude manager and ask for both:

```sh
claude-gpt --model fable
```

> Use gpt-discovery to find how billing works, then have an opus agent build the change. Review both.

For your own agents, put a GPT name in the `model` field, such as `model: gpt-6.3-astra`.

## Good to know

- In a chat that used both, each company sees the whole chat, including what the other one wrote.
- Claude usage counts against your Claude plan as usual. Small background jobs, such as chat titles, run on Claude Haiku even in a GPT chat.
- The cost Claude Code shows is not right for GPT models.
- In `/model`, Enter saves the pick as the default for plain `claude` too. Since that cannot run GPT, `claude-gpt` puts your old default back within a second.
- The first answer after a switch rereads the whole chat, because the two companies do not share a cache.
- Auto mode works on both, and you never have to change modes when a chat moves between them. Claude's actions get Anthropic's own safety check. GPT's are checked by GPT-6.2 Sol, which takes under a second and costs about $0.001 each with an API key. Once GPT has answered in the main chat, Claude Code stops asking Anthropic, so from then on Claude's actions are checked by Sonnet 5 through your own login, which takes about 4 seconds. A blocked action does not run. The model is told why and carries on, and the action can run if you ask for exactly that.
- These checks are this project's own, not Anthropic's. They see what you typed, the last 15 actions and the new one, and they can be wrong. They only act in auto mode, and only if you do not pass your own `--settings`. Your own deny and ask rules still apply.
- Anthropic changes auto mode on 16 February 2027. The checks above are built to keep working after it, and were tested against a copy of the refusal it describes. See [the docs](https://code.claude.com/docs/en/auto-mode-classifier-billing).
- If you pass your own `--settings`, the GPT rows are not added, but `--model gpt-6.3-astra` still works. The same goes for `--agents` and the GPT agents.
- Keep `claude-gpt` open while its chats run. Background sessions that outlive it lose their connection.
- Resume chats that used GPT with `claude-gpt --resume`.
- It starts in Claude Code's flicker-free screen mode. Set `CLAUDE_CODE_NO_FLICKER=0` for the old one.
- It refuses to start if a Claude Code settings file sets `ANTHROPIC_BASE_URL`, because that would send the chat somewhere else.
- Anthropic does not support running Claude Code on other companies' models, so an update can break the GPT side.
- To debug, set `CLAUDE_GPT_LOG=/some/file`. It logs models, sizes and token counts, never content.

## Test

```sh
go test ./...
go test -run xxx -fuzz FuzzResponse -fuzztime 30s .
```
