# Specification

KISS first: one Go executable, standard library, no daemon, custom UI or plugin framework.
Build with `go build -o aiw .` and put `aiw` on PATH.

## Bash

Bash runs directly in the project directory with the user's permissions and
network access. There is no built-in isolation or confirmation. Use an external
container or VM if isolation is needed. The command inherits the environment
except AIW_API_KEY; this does not protect credentials accessible to the user.
Tool output and conversation history go to the configured model.

Cancellation kills the command's process group, not detached processes.
There is no fixed execution deadline or model request count; cancel a stuck or
unwanted run. API usage can accumulate until cancellation or completion.

## Use

Set `AIW_MODEL`, `AIW_API_KEY` and optionally `AIW_ENDPOINT` (full streaming
Chat Completions URL, default `https://api.openai.com/v1/chat/completions`;
loopback HTTP also works without a key). For OpenCode Go use
`https://opencode.ai/inference/go/openai/v1/chat/completions`.

- Headless: `aiw [-session ID] 'prompt'` or pipe a prompt. Ctrl-C cancels.
- Vim/GVim 9 with Vim9 script, jobs and channels: put this repository on
  `runtimepath`. `:Aiw [ID]` opens the chat. Type a multiline prompt at the end
  and run `:AiwSend`, or send selected lines with `:'<,'>AiwSend`.
  `:AiwCancel` interrupts the job. Save files first and check changes before saving again.
  Each prompt uses a short-lived job with native asynchronous JSON channels over stdio.
  Switching sessions closes the old chat buffer; unsent prompts must be cleared or sent first.
- Reuse the displayed ID in the same directory to continue. Sessions checkpoint
  under `$XDG_STATE_HOME/aiw` (default `~/.local/state/aiw`). Interrupted commands
  may have changed files; they are not replayed.

## Loop

The model chooses how to work. Only complete Bash calls run; results feed the
next request until a final answer or interruption. Each request reports elapsed
time and available token/cost data. Bash output is capped at 64 KiB per command.

The model can read `Turns` in `$AIW_HISTORY` and edit `$AIW_CONTEXT`.
`{"from":0,"notes":""}` selects a suffix of turns plus notes (256 KiB JSON limit).
Invalid edits leave the previous selection intact. No automatic compression;
start another session if the provider rejects a full context.
