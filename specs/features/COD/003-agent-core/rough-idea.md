# Rough idea: one agent core for pi-go

pi-go drives its agent loop from five places, and only the TUI has loop
detection, stuck recovery, steering and a message queue. Subagents block the
parent, return free text and report no cost. Tool calls from one model message
always run concurrently and none can require approval.

Borrow the good designs from the reference projects (`pi`, `opencode`, `PiG`,
`kagent`) to make pi-go a better coding agent: one run controller, safer tool
calls, subagents with a real contract, and a few coding-agent features (undo,
todo list).

Reviewed; see `review.md`.

Source: request of 2026-12-26. Companion bug-level list:
`specs/research/010-upstream-refresh-202612/plan.md`.
