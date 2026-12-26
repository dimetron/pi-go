package tools

import (
	"fmt"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
)

// TodoToolName is the name the todo tool registers under. The TUI reads the
// last result of this tool to draw its sidebar section.
const TodoToolName = "todo"

// Todo statuses.
const (
	TodoPending    = "pending"
	TodoInProgress = "in_progress"
	TodoCompleted  = "completed"
	TodoCancelled  = "cancelled" //nolint:misspell // the status name the spec fixes
)

const maxTodoItems = 100

// TodoItem is one entry of the model's task list.
type TodoItem struct {
	// Content is what the task is, in the imperative ("Run the tests").
	Content string `json:"content"`
	// Status is one of the Todo* constants.
	Status string `json:"status"`
}

// TodoInput carries the whole list: every call replaces it.
type TodoInput struct {
	// Todos is the complete list, in display order.
	Todos []TodoItem `json:"todos"`
}

// TodoOutput echoes the accepted list. The tool keeps no state of its own: the
// last todo result on the session branch is the state, so a resumed or branched
// session needs no second store.
type TodoOutput struct {
	Todos     []TodoItem `json:"todos"`
	Pending   int        `json:"pending"`
	InProg    int        `json:"in_progress"`
	Completed int        `json:"completed"`
	Canceled  int        `json:"cancelled"` //nolint:misspell // matches the status name
}

func newTodoTool() (tool.Tool, error) {
	return newTool(TodoToolName, `Track a multi-step task as a list shown to the user.

Pass the COMPLETE list in todos on every call — it replaces the previous list, so re-send finished items too. Each item has content and a status: pending, in_progress, completed or `+TodoCancelled+`. Keep at most one item in_progress; mark it completed as soon as it is done. Use it for work of three or more steps; skip it for a single simple action.`,
		func(_ agent.Context, in TodoInput) (TodoOutput, error) {
			return todoHandler(in)
		})
}

func todoHandler(in TodoInput) (TodoOutput, error) {
	if len(in.Todos) > maxTodoItems {
		return TodoOutput{}, fmt.Errorf("too many todos: %d (max %d)", len(in.Todos), maxTodoItems)
	}
	out := TodoOutput{Todos: make([]TodoItem, 0, len(in.Todos))}
	for i, it := range in.Todos {
		it.Content = strings.TrimSpace(it.Content)
		if it.Content == "" {
			return TodoOutput{}, fmt.Errorf("todos[%d]: content is required", i)
		}
		if it.Status == "" {
			it.Status = TodoPending
		}
		switch it.Status {
		case TodoPending:
			out.Pending++
		case TodoInProgress:
			out.InProg++
		case TodoCompleted:
			out.Completed++
		case TodoCancelled:
			out.Canceled++
		default:
			return TodoOutput{}, fmt.Errorf("todos[%d]: status %q must be pending, in_progress, completed or %s", i, it.Status, TodoCancelled)
		}
		out.Todos = append(out.Todos, it)
	}
	if out.InProg > 1 {
		return TodoOutput{}, fmt.Errorf("%d items are in_progress; keep at most one", out.InProg)
	}
	return out, nil
}

// TodosFromResponse extracts the list from a todo tool response as it appears
// in a session event (a JSON-decoded map). ok is false when the response is not
// a todo result — an error response, or a shape this build does not know — so a
// failed call never wipes the list.
func TodosFromResponse(resp map[string]any) ([]TodoItem, bool) {
	raw, present := resp["todos"]
	if !present {
		return nil, false
	}
	arr, isArr := raw.([]any)
	if !isArr {
		return nil, false
	}
	items := make([]TodoItem, 0, len(arr))
	for _, e := range arr {
		m, isMap := e.(map[string]any)
		if !isMap {
			return nil, false
		}
		c, _ := m["content"].(string)
		s, _ := m["status"].(string)
		items = append(items, TodoItem{Content: c, Status: s})
	}
	return items, true
}
