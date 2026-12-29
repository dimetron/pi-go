package tools

import (
	"strings"
	"testing"
)

func TestTodoHandler(t *testing.T) {
	out, err := todoHandler(TodoInput{Todos: []TodoItem{
		{Content: " a ", Status: TodoCompleted},
		{Content: "b", Status: TodoInProgress},
		{Content: "c"}, // status defaults to pending
		{Content: "d", Status: TodoCancelled},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Completed != 1 || out.InProg != 1 || out.Pending != 1 || out.Canceled != 1 {
		t.Errorf("counts = %+v", out)
	}
	if out.Todos[0].Content != "a" || out.Todos[2].Status != TodoPending {
		t.Errorf("not normalized: %+v", out.Todos)
	}

	for name, in := range map[string]TodoInput{
		"empty content":   {Todos: []TodoItem{{Content: " "}}},
		"unknown status":  {Todos: []TodoItem{{Content: "x", Status: "done"}}},
		"two in progress": {Todos: []TodoItem{{Content: "x", Status: TodoInProgress}, {Content: "y", Status: TodoInProgress}}},
		"too many":        {Todos: make([]TodoItem, maxTodoItems+1)},
	} {
		if _, err := todoHandler(in); err == nil {
			t.Errorf("%s: want error", name)
		}
	}

	// Clearing the list is legal: the whole list is replaced each call.
	if out, err := todoHandler(TodoInput{}); err != nil || len(out.Todos) != 0 {
		t.Errorf("empty list: %+v %v", out, err)
	}
}

func TestTodosFromResponse_RoundTripsRealOutput(t *testing.T) {
	out, _ := todoHandler(TodoInput{Todos: []TodoItem{{Content: "a", Status: TodoPending}}})
	got, ok := TodosFromResponse(prodResult(t, out))
	if !ok || len(got) != 1 || got[0] != out.Todos[0] {
		t.Fatalf("got %+v ok=%v", got, ok)
	}
	if _, ok := TodosFromResponse(map[string]any{"error": "x"}); ok {
		t.Error("an error response is not a todo list")
	}
	if _, ok := TodosFromResponse(map[string]any{"todos": "nope"}); ok {
		t.Error("a malformed list must be rejected")
	}
}

func TestTodoToolRegistered(t *testing.T) {
	tl, err := CoreTools(testSandbox(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range tl {
		if x.Name() == TodoToolName {
			if !strings.Contains(x.Description(), "COMPLETE list") {
				t.Error("description lost the replace-the-list rule")
			}
			return
		}
	}
	t.Fatal("todo not registered by CoreTools")
}
