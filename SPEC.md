# Specification

KISS is the governing design principle. Prefer the simplest mechanism that meets correctness and safety requirements.

- Runtime: Go, distributed as a single executable; usable without Vim.
- Frontend: Vim/GVim with minimal Vimscript and native buffers, windows and commands.
- Transport: native Vim JSON channels over standard input/output; asynchronous execution and cancellation.
- Agent: a minimal model/tool loop. Bash is the default and initially the only model-facing tool.
- Context: managed by the model; expose resource usage and execution results.
- Authority: the user defines the execution boundary; the model decides how to work within it.
- Environment: Linux, XDG Base Directory conventions, existing OS mechanisms.
- Dependencies: prefer the Go standard library. No custom TUI, web UI, daemon or general-purpose plugin framework.
