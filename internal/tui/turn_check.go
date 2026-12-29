package tui

import (
	"context"
	"fmt"
	"time"

	"github.com/dimetron/pi-go/internal/extension"
	"github.com/dimetron/pi-go/internal/logger"
	agentrun "github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/tools"
)

// maxHookSendBacks is how often failing turn_end hooks may send the model back
// during one input.
const maxHookSendBacks = 3

const todoCheckPrompt = "[pi: your todo list still has %d open item(s) of %d. Finish what is left, or call todo to mark " +
	"items completed or cancelled so the list matches the work. If you are blocked or waiting for the user, leave them " + //nolint:misspell // the status name
	"open and say why in one sentence. Do not repeat your previous answer.]"

const hookFailedPrompt = "[pi: the user's turn_end check failed. Command: %s\nFix the cause, then finish. " +
	"If you cannot, say why.]\n\n%s"

// statsFunc appends a stats record to the session's trajectory. Nil records
// nothing.
type statsFunc func(event string, data map[string]any)

func (f statsFunc) add(event string, data map[string]any) {
	if f != nil {
		f(event, data)
	}
}

// statsRecorder records against the current session. Call from the Update
// goroutine; the returned function may be called from any.
func (m *model) statsRecorder() statsFunc {
	svc, id, log := m.cfg.SessionService, m.cfg.SessionID, m.cfg.Logger
	if svc == nil || id == "" {
		return nil
	}
	return func(event string, data map[string]any) {
		if err := svc.RecordStats(id, event, data); err != nil {
			log.Errorf("recording %s stats: %v", event, err)
		}
	}
}

// newTurnCheck builds the end check of each input. An answer given with open
// todo items is sent back once; then every turn_end hook must pass.
func newTurnCheck(hooks []extension.HookConfig, log *logger.Logger, record statsFunc) func() agentrun.EndCheck {
	var ends []extension.HookConfig
	for _, h := range hooks {
		if h.Event == extension.EventTurnEnd {
			ends = append(ends, h)
		}
	}
	return func() agentrun.EndCheck {
		asked, sent := false, 0
		return func(ctx context.Context, a agentrun.Answer) (prompt, notice string) {
			open, total := openTodos(a.Results[tools.TodoToolName])
			if total > 0 {
				ask := open > 0 && !asked
				record.add("todo_check", map[string]any{"open": open, "total": total, "sent_back": ask})
				if ask {
					asked = true
					return fmt.Sprintf(todoCheckPrompt, open, total),
						fmt.Sprintf("%d of %d todo items are still open; asking the model to finish or update them.", open, total)
				}
			}
			for _, h := range ends {
				if !h.UsedBy(a.Results) {
					continue
				}
				start := time.Now()
				out, ok, err := extension.RunTurnEndHook(ctx, h, map[string]any{"todos_open": open, "todos_total": total})
				if ctx.Err() != nil {
					return "", ""
				}
				result := "passed"
				switch {
				case err != nil:
					result = "error"
				case !ok:
					result = "failed"
				}
				record.add("turn_end_hook", map[string]any{
					"command": h.Command, "result": result, "duration_ms": time.Since(start).Milliseconds(),
				})
				if err != nil {
					// No verdict: say so, but do not hold the turn.
					log.Errorf("turn_end hook: %v", err)
					notice = fmt.Sprintf("The turn_end hook gave no result: %v", err)
					continue
				}
				if ok {
					continue
				}
				if sent >= maxHookSendBacks {
					return "", fmt.Sprintf("The turn_end hook still fails after %d attempts: %s", sent, h.Command)
				}
				sent++
				return fmt.Sprintf(hookFailedPrompt, h.Command, out),
					fmt.Sprintf("The turn_end hook failed (attempt %d of %d); telling the model: %s", sent, maxHookSendBacks, h.Command)
			}
			return "", notice
		}
	}
}

// openTodos counts the open and all items of a todo tool result.
func openTodos(result map[string]any) (open, total int) {
	items, _ := tools.TodosFromResponse(result)
	for _, it := range items {
		if it.Status == tools.TodoPending || it.Status == tools.TodoInProgress {
			open++
		}
	}
	return open, len(items)
}
