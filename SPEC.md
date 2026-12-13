# Specification

Aiw is a single Go executable using the standard library and Vim's native UI.
Build with `go build -o aiw .` and put `aiw` on PATH.

## Use

Set `AIW_MODEL` and `AIW_API_KEY`. `AIW_ENDPOINT` defaults to
`https://api.openai.com/v1/chat/completions`. For OpenCode Go use
`https://opencode.ai/inference/go/openai/v1/chat/completions`.
Loopback HTTP works without a key. A nonempty `AIW_REASONING_EFFORT` is sent
as `reasoning_effort` unchanged.

Run `aiw [-session ID] 'prompt'` or pipe a prompt. Ctrl-C cancels.
For Vim/GVim 9 with Vim9 script, jobs and channels, put this repository on
`runtimepath`. Each prompt uses a short-lived job with a JSON channel.

- `:Aiw [ID]` opens the chat. `:AiwSessions` selects a session in this project.
  Both show saved messages. Clear or send unsent text before switching.
- Type at the end and run `:AiwSend`, or send selected lines with `:'<,'>AiwSend`.
  Save files first and check changes before saving again. `:AiwCancel` interrupts.
- `:AiwModel [name]` and `:AiwReasoning [effort]` set overrides for subsequent
  jobs in this Vim. Omit the argument to edit the value. Clear the effort
  to use the provider default.

## Sessions

Reuse an ID in the same working directory. `aiw -sessions` lists IDs and first
prompt lines. `aiw -history ID` reads turns. Both return JSON without an API key.

Under `$XDG_STATE_HOME/aiw/ID` (default `~/.local/state/aiw/ID`), `session.json`
holds the full log and usage. `context.json` holds the messages sent to the
model. An existing log without a context file opens with a notice and empty
memory. Saved turns remain available.

Bash can read `Turns` in `$AIW_HISTORY`. `$AIW_CONTEXT` is an editable copy of
the Chat Completions message array. The model can replace, reorder or delete
messages, including the latest prompt. Keep each tool call with its result.
Invalid edits leave the previous array intact. Aiw appends the current assistant
reply and tool results after edits and supplies a system header on each request.
If the provider rejects a full context, shorten `context.json` or start a new session.

## Execution

Bash runs directly in the project with the user's permissions and network access.
There is no built-in isolation or confirmation. Use a container or VM if needed.
Bash inherits the environment except `AIW_API_KEY`. Other user-accessible
credentials remain accessible. Tool output and context go to the configured model.

Only complete calls run. Output is capped at 64 KiB per command. Cancellation
kills the command's process group. Detached processes may survive and files
may have changed. Aiw never replays commands. There is no fixed execution
deadline or limit on model calls.

Transient network and HTTP errors before visible output get up to two retries
after 1 and 2 seconds, or longer if requested by `Retry-After`. Waiting is cancellable.
The meter shows reported session totals, last prompt tokens and window size
when available, and elapsed time for this prompt. Missing values show as `?`.
