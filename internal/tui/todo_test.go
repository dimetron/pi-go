package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"google.golang.org/adk/v2/session"

	"github.com/dimetron/pi-go/internal/tools"
)

// todoResponse builds a function response the way ADK does: the tool's real
// output struct, marshaled and decoded into a map.
func todoResponse(t *testing.T, items ...tools.TodoItem) map[string]any {
	t.Helper()
	b, err := json.Marshal(tools.TodoOutput{Todos: items})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func todoEvent(name string, resp map[string]any) *session.Event {
	return event("user", resultPart(name, resp))
}

func TestTodosFromEvents_LastResultWins(t *testing.T) {
	first := todoResponse(t, tools.TodoItem{Content: "a", Status: "pending"})
	last := todoResponse(t,
		tools.TodoItem{Content: "a", Status: "completed"},
		tools.TodoItem{Content: "b", Status: "in_progress"})
	events := []*session.Event{
		todoEvent("todo", first),
		todoEvent("bash", map[string]any{"stdout": "x"}),
		todoEvent("todo", last),
		todoEvent("todo", map[string]any{"error": "bad status"}), // a failed call keeps the list
	}
	got := todosFromEvents(events)
	if len(got) != 2 || got[0].Status != "completed" || got[1].Content != "b" {
		t.Fatalf("todos = %+v", got)
	}
	if todosFromEvents(nil) != nil {
		t.Error("no events must give no list")
	}
}

func TestTodosFromResult_RejectsErrors(t *testing.T) {
	if _, ok := todosFromResult(`{"error":"boom"}`); ok {
		t.Error("an error result must not replace the list")
	}
	if _, ok := todosFromResult(`not json`); ok {
		t.Error("garbage must not replace the list")
	}
	b, _ := json.Marshal(tools.TodoOutput{Todos: []tools.TodoItem{{Content: "x", Status: "pending"}}})
	if items, ok := todosFromResult(string(b)); !ok || len(items) != 1 {
		t.Errorf("valid result: %v %v", items, ok)
	}
	// An emptied list is a result too: it clears the sidebar.
	b, _ = json.Marshal(tools.TodoOutput{Todos: []tools.TodoItem{}})
	if items, ok := todosFromResult(string(b)); !ok || len(items) != 0 {
		t.Errorf("empty list: %v %v", items, ok)
	}
}

func TestSidebarTodoLines(t *testing.T) {
	st := testSidebarStyles()
	if sidebarTodoLines(SidebarRenderInput{}, 28, st) != nil {
		t.Error("no todos must hide the section")
	}
	items := []tools.TodoItem{
		{Content: "done thing", Status: "completed"},
		{Content: "doing " + strings.Repeat("very long ", 10), Status: "in_progress"},
		{Content: "later", Status: "pending"},
		{Content: "dropped", Status: tools.TodoCancelled},
	}
	for i := 0; i < 8; i++ {
		items = append(items, tools.TodoItem{Content: "more", Status: "pending"})
	}
	lines := sidebarTodoLines(SidebarRenderInput{Todos: items}, 28, st)
	text := plain(lines)
	for _, want := range []string{"Todo [1/12]", "[x] done thing", "[>] doing", "[ ] later", "[-] dropped", "+4 more"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	for _, l := range lines {
		if w := ansi.StringWidth(l); w > 30 {
			t.Errorf("row %q is %d cells wide", ansi.Strip(l), w)
		}
	}
}

func TestRenderSidebar_ShowsTodos(t *testing.T) {
	in := SidebarRenderInput{Width: 34, Height: 60, Todos: []tools.TodoItem{{Content: "write tests", Status: "in_progress"}}}
	if out := ansi.Strip(RenderSidebar(in)); !strings.Contains(out, "write tests") {
		t.Errorf("sidebar lacks the todo:\n%s", out)
	}
}
