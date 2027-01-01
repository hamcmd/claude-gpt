# claudex

Runs Claude Code with Claude and GPT models side by side. Switch between them in the same chat, or let agents on different models work together. `claudex` takes the same options as `claude`, and plain `claude` is not changed.

It is one small Go program with no third-party packages. It starts a translator on a private local port and points Claude Code at it. Claude requests go to Anthropic with your own Claude login, and only GPT's hidden thinking is taken out of them. GPT requests are translated and go to OpenAI. It stops when Claude Code stops.

This is a personal project, not made or approved by Anthropic or OpenAI. It used to be called `claude-gpt`. Running `install.sh` keeps your old settings and removes the old command.

## Set up a Mac

You need Claude Code installed and signed in first.

```sh
git clone https://github.com/hamcmd/claudex && ./claudex/install.sh
```

The script installs Go with Homebrew if it is missing, then asks how to pay for GPT models: your ChatGPT plan or an OpenAI API key. If Codex has a key saved, it uses that one. To update, run `git pull && ./install.sh` in that folder.

## Use it

```sh
claudex                           # start a chat
claudex --model opus              # start it on another model
claudex --resume                  # pick an old chat, from claude or claudex
```

| Command | What it does |
| --- | --- |
| `/model` in a chat | Switches model, Claude or GPT, and keeps the chat |
| `claudex default opus` | Sets the model new chats start on. GPT-6.3 Astra until you change it |
| `claudex switch on` or `switch off` | Carries on with the other company when one runs out |
| `claudex login` or `logout` | Signs in or out of ChatGPT |
| `claudex use plan` or `use key` | Chooses how GPT is paid for, also in open chats |
| `claudex use` | Shows how GPT is paid for |

`default` and `switch` apply to new sessions. Inside a chat, put `!` in front to run any of these, such as `! claudex switch on`.

## ChatGPT plan or API key

`claudex login` opens your browser and then uses your ChatGPT plan. It uses OpenAI's [Sign in with ChatGPT](https://developers.openai.com/siwc/token-sharing-open-source), which is a preview. It never moves from your plan to a paid key by itself. Set limits in [ChatGPT usage settings](https://chatgpt.com/settings/usage).

## Models

`/model` lists the usual Claude models plus:

| Row | Context |
| --- | --- |
| GPT-6.3 Astra | 272k |
| GPT-6.3 Astra 1M | 1M, an API key pays double for input above 272k tokens |
| GPT-6.2 Sol | 272k |
| GPT-6 Luna | 272k, fastest |

Change these at the top of `main.go`, then run `./install.sh` again.

## When you run out of usage

```sh
claudex switch on
```

With this on, new sessions carry on by themselves: on GPT-6.3 Astra when your Claude plan is used up, and on Opus when your GPT plan or key is. This covers the main chat and agents. Each message tries your own model first, so you move back once it resets. It is off by default, because with an API key it starts costing money. Turn it off with `claudex switch off`.

Claude limits and `/usage` show the same as in plain `claude`. GPT has no such display, so you only get a message when it runs out. See [ChatGPT usage](https://chatgpt.com/settings/usage) or your OpenAI billing page.

## Move a chat between claude and claudex

Both use the same saved chats, so either can resume the other's. Close the chat in one before you open it in the other.

Claude Code reopens a chat on the model that answered last, and plain `claude` cannot run GPT. So when `claudex` closes, it puts a Claude model's name on the last answer of each chat that used GPT: the Claude model used last in that chat, or Opus. This means:

- `claude --resume` works without naming a model.
- `claudex --resume` also reopens on Claude. Use `/model`, or `--resume --model gpt-6.3-astra`, to go on with GPT.
- If `claudex` is force quit, this step is missed. Use `claude --resume --model opus` once.

## Auto mode

Auto mode works on both, and you do not have to change modes when a chat moves between them.

| Actions from | Checked by |
| --- | --- |
| GPT | GPT-6.2 Sol, in under a second, for about $0.001 each with an API key |
| Claude | Anthropic's own check |
| Claude, after GPT has answered in the main chat | Sonnet 5 through your Claude login, in about 4 seconds |

The last row exists because Claude Code stops asking Anthropic once GPT has answered in the main chat.

- A blocked action does not run and does not wait for you. The model is told why and carries on. The action can run if you ask for exactly that.
- The Sol and Sonnet checks are this project's own, not Anthropic's. They see what you typed, the last 15 actions and the new one, and they can be wrong. Use deny rules for what must never happen. Those always win.
- They are off if you pass your own `--settings`.
- Anthropic [changes auto mode](https://code.claude.com/docs/en/auto-mode-classifier-billing) on 16 February 2027. These checks are built to keep working after it, but could only be tested against a copy of the refusal it describes.

## A team of agents

Two GPT agents are built in: `gpt-discovery`, which looks and reports and has no file editing tools, and `gpt-worker`, which can edit. `gpt-discovery` can still run commands, so it is not a hard lock. Start a Claude manager and ask for both:

```sh
claudex --model fable
```

> Use gpt-discovery to find how billing works, then have an opus agent build the change. Review both.

For your own agents, put a GPT name in the `model` field, such as `model: gpt-6.3-astra`.

## Good to know

- In a chat that used both, each company sees the whole chat, including what the other one wrote.
- Claude usage counts against your Claude plan as usual. Small background jobs, such as chat titles, run on Claude Haiku even in a GPT chat.
- The cost Claude Code shows is not right for GPT models.
- The first answer after a switch rereads the whole chat, because the two companies do not share a cache.
- In `/model`, Enter saves the pick as the default for plain `claude` too. Since that cannot run GPT, `claudex` puts your old default back within a second.
- If you pass your own `--settings`, the GPT rows are not added, but `--model gpt-6.3-astra` still works. The same goes for `--agents` and the GPT agents.
- Keep `claudex` open while its chats run. Background sessions that outlive it lose their connection.
- It starts in Claude Code's flicker-free screen mode. Set `CLAUDE_CODE_NO_FLICKER=0` for the old one.
- It refuses to start if a Claude Code settings file sets `ANTHROPIC_BASE_URL`, because that would send the chat somewhere else.
- Anthropic does not support running Claude Code on other companies' models, so an update can break the GPT side.
- To debug, set `CLAUDEX_LOG=/some/file`. It logs models, tool names, sizes and token counts, never content.

## Test

```sh
go test ./...
go test -run xxx -fuzz FuzzResponse -fuzztime 30s .
```
