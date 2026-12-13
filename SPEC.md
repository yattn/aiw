# Specification

Aiw is a single Go executable using the standard library and Vim's native UI.

## Install

For Linux amd64, sign in to GitHub and download `aiw-linux-amd64.tar.gz`
from the latest successful [main build](https://github.com/yattn/Aiw/actions/workflows/ci.yml?query=branch%3Amain+status%3Asuccess).
The binary needs Bash. The plugin needs Vim/GVim 9 with jobs and channels.

With `~/.local/bin` on PATH and an XDG Vim setup, run these commands in the
download directory.

```sh
tar -xzf aiw-linux-amd64.tar.gz
install -Dm755 aiw "$HOME/.local/bin/aiw"
install -Dm644 plugin/aiw.vim "${XDG_CONFIG_HOME:-$HOME/.config}/vim/plugin/aiw.vim"
```

If you use `~/.vim`, put the plugin in `~/.vim/plugin/` instead. Restart Vim.
Go is only needed to build from source with `go build -o aiw .`.

## Use

Set `AIW_MODEL` and `AIW_API_KEY`. `AIW_ENDPOINT` defaults to
`https://api.openai.com/v1/chat/completions`. For OpenCode Go use
`https://opencode.ai/inference/go/openai/v1/chat/completions`.
Loopback HTTP works without a key. A nonempty `AIW_REASONING_EFFORT` is sent
as `reasoning_effort` unchanged.

Run `aiw [-session ID] 'prompt'` or pipe a prompt. Ctrl-C cancels.
In Vim, each prompt uses a short-lived job with a JSON channel.

- `:Aiw [ID]` opens the chat. `:AiwSessions` selects a session in this project.
  Both show saved messages. Clear or send unsent text before switching.
- Type at the end and run `:AiwSend`, or send selected lines with `:'<,'>AiwSend`.
  Selections include unsaved text. Bash sees files on disk. Check changes before
  saving modified buffers. `:AiwCancel` interrupts.
- `:AiwModel [name]` and `:AiwReasoning [effort]` set overrides for subsequent
  jobs in this Vim. Omit the argument to edit the value. Clear the effort
  to use the provider default.

## Sessions

Reuse an ID in the same working directory. `aiw -sessions` lists IDs and first
prompt lines. `aiw -history ID` reads turns. Both return JSON without an API key.

Under `$XDG_STATE_HOME/aiw/ID` (default `~/.local/state/aiw/ID`), `session.json`
atomically stores the transcript, usage and model context. The context retains
provider-supplied `reasoning_content` across tool calls and turns. The transcript
shows interrupted text, which is excluded from subsequent requests.

Bash can read `Turns` in `$AIW_HISTORY`. `$AIW_CONTEXT` is a temporary copy of
the Chat Completions message array. The model can replace, reorder or delete
messages, including the latest prompt. Keep each tool call with its result.
Invalid edits leave the previous array intact. Aiw appends the current assistant
reply and tool results after edits. If the provider rejects a full context,
shorten `Context` in the idle session's checkpoint or start a new session.

## Execution

Bash runs directly in the project with the user's permissions and network access.
There is no built-in isolation or confirmation. Use a container or VM if needed.
Bash inherits the environment except `AIW_API_KEY`. Other user-accessible
credentials remain accessible. Tool output and context go to the configured model.

Only complete calls run. Argument errors return to the model as tool results.
Bash output is buffered in memory and sent in full. Use shell redirection or
filter large output to avoid exhausting memory or the context window.
Cancellation kills the command's process group. Detached processes may survive
and files may have changed. Aiw never replays commands. There is no fixed
execution deadline or limit on model calls.

Transient network and HTTP errors before visible output get up to two retries
after 1 and 2 seconds, or longer if requested by `Retry-After`. Waiting is cancellable.
The meter shows reported session totals, last prompt tokens and window size
when available, and elapsed time for this prompt. Missing values show as `?`.
Only the last user or tool message gets a meter suffix for the current request.
Aiw identifies itself to OpenCode Go and sends a stable `x-opencode-session`.
Go allowance usage in USD is tracked separately from balance charges.
