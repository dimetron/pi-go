package tui

import (
	"encoding/json"
	"fmt"
	"strings"

	"google.golang.org/adk/v2/session"

	"github.com/dimetron/pi-go/internal/tools"
)

// maxSidebarTodos bounds the sidebar section; the rest is summarized as a count
// so a long list cannot push the other sections out of the panel.
const maxSidebarTodos = 8

// todosFromResult parses one todo tool result as the agent loop delivers it (the
// JSON of the response). ok is false for an error result or any other shape, so
// a failed call leaves the list on screen as it was.
func todosFromResult(content string) ([]tools.TodoItem, bool) {
	var resp map[string]any
	if json.Unmarshal([]byte(content), &resp) != nil {
		return nil, false
	}
	return tools.TodosFromResponse(resp)
}

// todosFromEvents derives the todo list from a session's events: the last todo
// result wins, which is what lets a resumed or branched session show the list
// with no second store to keep in step.
func todosFromEvents(events []*session.Event) []tools.TodoItem {
	var todos []tools.TodoItem
	for _, ev := range events {
		if ev == nil || ev.Content == nil {
			continue
		}
		for _, part := range ev.Content.Parts {
			fr := part.FunctionResponse
			if fr == nil || fr.Name != tools.TodoToolName {
				continue
			}
			if items, ok := tools.TodosFromResponse(fr.Response); ok {
				todos = items
			}
		}
	}
	return todos
}

// sidebarTodoLines renders the todo list: a heading with the progress count and
// one row per item, the in-progress item first in emphasis. Hidden when empty.
func sidebarTodoLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	if len(in.Todos) == 0 {
		return nil
	}
	done := 0
	for _, it := range in.Todos {
		if it.Status == tools.TodoCompleted {
			done++
		}
	}
	lines := []string{st.heading.Render(truncateLabel(
		fmt.Sprintf("  Todo [%d/%d]", done, len(in.Todos)), innerW+2))}

	shown := in.Todos
	if len(shown) > maxSidebarTodos {
		shown = shown[:maxSidebarTodos]
	}
	for _, it := range shown {
		mark, style := "[ ]", st.overlay
		switch it.Status {
		case tools.TodoInProgress:
			mark, style = "[>]", st.peach
		case tools.TodoCompleted:
			mark, style = "[x]", st.green
		case tools.TodoCancelled:
			mark, style = "[-]", st.dim
		}
		text := truncateLabel(strings.Join(strings.Fields(it.Content), " "), max(innerW-6, 1))
		lines = append(lines, style.Render("  "+mark+" "+text))
	}
	if extra := len(in.Todos) - len(shown); extra > 0 {
		lines = append(lines, st.dim.Render(fmt.Sprintf("  +%d more", extra)))
	}
	return append(lines, "")
}
