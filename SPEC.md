# Specification

KISS first: one Go executable, standard library, no daemon, custom UI or plugin framework.
Build with `go build -o aiw .` and put `aiw` on PATH.

## Bash

Run as an ordinary Linux user **in a disposable project directory**. Sending a prompt
authorizes Bash to change the whole directory without confirmation. Keep secrets,
sockets, external hard links and mounts out of it. Review changes before using them.
Tool output and conversation history go to the configured model.

For automatic Bash calls, set `AIW_EXECUTOR` to a trusted external executable
(canonical absolute path outside the project, not group- or world-writable).
Aiw does not provide or verify isolation. Provision the executor separately;
without it, Bash calls fail instead of running on the host.

Aiw starts it once per call with argument `--aiw-bash-v1`, cwd `/` and empty
environment. Stdin is one JSON object with four strings: `command` and absolute
paths `project`, `history`, `context`. The executor must:

- Run Bash once in the authorized project as `/work`, with only that project
  and `/aiw/context.json` writable persistent storage. Expose history read-only
  as `/aiw/history.json`. Deny network, host credentials and host processes.
  Kill all children when the executor exits or is killed.
- Write `AIW/1\n` to stdout followed by combined Bash output and return Bash's
  exit status. On launch failure omit the prefix. Executor stderr is discarded.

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
- Reuse the displayed ID in the same directory to continue. Sessions checkpoint
  under `$XDG_STATE_HOME/aiw` (default `~/.local/state/aiw`). Interrupted commands
  may have changed files; they are not replayed.

## Loop

The model chooses how to work. Only complete Bash calls run; results feed the
next request until a final answer or interruption. Each request reports elapsed
time and available token/cost data. Limits: 32 requests per prompt, 5 minutes
per request, 2 minutes and 64 KiB of combined output per command.

The model can read `Turns` in `/aiw/history.json` and edit `/aiw/context.json` in place.
`{"from":0,"notes":""}` selects a suffix of turns plus up to 32 KiB of notes.
Invalid edits leave the previous selection intact. No automatic compression;
start another session if the provider rejects a full context.
