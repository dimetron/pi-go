// Package jsonrpc implements a Unix socket JSON-RPC server for pi-go.
// It accepts JSON-RPC requests and streams JSONL events back to clients,
// enabling editor/IDE integration.
package jsonrpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/run"
)

// Request is a JSON-RPC request from the client.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	ID      any             `json:"id"`
}

// Response is a JSON-RPC response to the client.
type Response struct {
	JSONRPC string `json:"jsonrpc"`
	Result  any    `json:"result,omitempty"`
	Error   *Error `json:"error,omitempty"`
	ID      any    `json:"id"`
}

// Error is a JSON-RPC error object.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Event is a JSONL streaming event (same schema as JSON mode).
type Event struct {
	Type      string `json:"type"`
	Agent     string `json:"agent,omitempty"`
	Role      string `json:"role,omitempty"`
	Delta     string `json:"delta,omitempty"`
	Content   string `json:"content,omitempty"`
	ToolName  string `json:"tool_name,omitempty"`
	ToolInput any    `json:"tool_input,omitempty"`
}

// PromptParams are the parameters for the "prompt" method.
type PromptParams struct {
	Text      string `json:"text"`
	SessionID string `json:"session_id,omitempty"`
}

// SessionResult is the result of session-related methods.
type SessionResult struct {
	SessionID string   `json:"session_id,omitempty"`
	Sessions  []string `json:"sessions,omitempty"`
}

// Config holds the RPC server configuration.
type Config struct {
	Agent      *agent.Agent
	SocketPath string
	// NewSession builds the run session one prompt runs on, for the session
	// ID the prompt names; production passes appinit.RunDeps.NewSession. Nil
	// builds one over Agent with no Hub, which has retry, loop recovery and
	// overflow handling but no step budget.
	NewSession func(sessionID string) (*run.Session, error)
	// PromptPrefix, when set, is called once per prompt and its text goes in
	// front of the prompt: background subagent results that finished while no
	// prompt was open (each prompt's session ends with it).
	PromptPrefix func(sessionID string) string
}

// Server is a Unix socket JSON-RPC server.
type Server struct {
	agent      *agent.Agent
	socketPath string
	newSession func(sessionID string) (*run.Session, error)
	prefix     func(sessionID string) string
	listener   net.Listener
	wg         sync.WaitGroup
	// runMu serializes prompts. The ADK Runner mutates shared LlmAgent state
	// during a run, so concurrent prompts on the same Server race (see
	// runner.go in google.golang.org/adk/v2). One prompt runs at a time; the
	// others wait here, in arrival order, and are queued rather than refused.
	runMu sync.Mutex
}

// NewServer creates a new RPC server.
func NewServer(cfg Config) *Server {
	return &Server{
		agent:      cfg.Agent,
		socketPath: cfg.SocketPath,
		newSession: cfg.NewSession,
		prefix:     cfg.PromptPrefix,
	}
}

// Run starts the server and blocks until shutdown.
// It listens on the Unix socket and handles client connections concurrently.
// Graceful shutdown occurs on SIGTERM or SIGINT, or when ctx is canceled.
func (s *Server) Run(ctx context.Context) error {
	// Remove stale socket file if it exists.
	_ = os.Remove(s.socketPath)

	var err error
	s.listener, err = net.Listen("unix", s.socketPath)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", s.socketPath, err)
	}
	defer func() { _ = s.listener.Close() }()
	defer func() { _ = os.Remove(s.socketPath) }()

	fmt.Fprintf(os.Stderr, "pi-go: RPC server listening on %s\n", s.socketPath)

	// Handle graceful shutdown.
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	go func() {
		<-ctx.Done()
		_ = s.listener.Close()
	}()

	for {
		conn, err := s.listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				// Graceful shutdown — wait for active connections.
				s.wg.Wait()
				return nil
			default:
				return fmt.Errorf("accepting connection: %w", err)
			}
		}

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleConn(ctx, conn)
		}()
	}
}

// handleConn reads JSON-RPC requests from a connection and dispatches them.
// Each connection can send multiple requests (newline-delimited JSON).
func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()

	dec := json.NewDecoder(conn)
	enc := json.NewEncoder(conn)

	for {
		var req Request
		if err := dec.Decode(&req); err != nil {
			// Connection closed or invalid JSON — just return.
			return
		}

		if req.JSONRPC == "" {
			req.JSONRPC = "2.0"
		}

		switch req.Method {
		case "prompt":
			s.handlePrompt(ctx, conn, enc, req)
		case "session.create":
			s.handleSessionCreate(ctx, enc, req)
		case "session.list":
			s.handleSessionList(ctx, enc, req)
		default:
			_ = enc.Encode(Response{
				JSONRPC: "2.0",
				Error:   &Error{Code: -32601, Message: "method not found: " + req.Method},
				ID:      req.ID,
			})
		}
	}
}

// handlePrompt processes a prompt request by running the agent and streaming events.
func (s *Server) handlePrompt(ctx context.Context, _ net.Conn, enc *json.Encoder, req Request) {
	params, sessionID, ok := s.resolvePrompt(ctx, enc, req)
	if !ok {
		return
	}

	// Send initial response with session ID to acknowledge the request.
	_ = enc.Encode(Response{
		JSONRPC: "2.0",
		Result:  SessionResult{SessionID: sessionID},
		ID:      req.ID,
	})

	s.streamRun(ctx, enc, sessionID, params.Text)
}

// resolvePrompt validates the request and settles which session it runs in,
// creating one when the client did not name it. It writes the JSON-RPC error
// response and reports ok=false when the request cannot be served, so the
// caller has nothing left to do.
func (s *Server) resolvePrompt(ctx context.Context, enc *json.Encoder, req Request) (params PromptParams, sessionID string, ok bool) {
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeError(enc, req.ID, -32602, "invalid params: "+err.Error())
		return params, "", false
	}

	if params.Text == "" {
		writeError(enc, req.ID, -32602, "params.text is required")
		return params, "", false
	}

	// Create a session if not provided.
	if params.SessionID != "" {
		return params, params.SessionID, true
	}

	sessionID, _, err := s.agent.CreateSession(ctx)
	if err != nil {
		writeError(enc, req.ID, -32000, "creating session: "+err.Error())
		return params, "", false
	}
	return params, sessionID, true
}

// streamRun runs one prompt on a run session and writes its events as JSONL,
// closing with message_end.
func (s *Server) streamRun(ctx context.Context, enc *json.Encoder, sessionID, text string) {
	// Serialize prompts (see runMu). The lock is held until the turn ends:
	// releasing it mid-stream would re-introduce the data race.
	s.runMu.Lock()
	defer s.runMu.Unlock()

	sess, err := s.session(sessionID)
	if err != nil {
		_ = enc.Encode(Event{Type: "error", Content: err.Error()})
		_ = enc.Encode(Event{Type: "message_end"})
		return
	}
	defer sess.Shutdown(run.ShutdownWait)
	if s.prefix != nil {
		text = s.prefix(sessionID) + text
	}
	events, detach := sess.Subscribe()
	defer detach()
	if err := sess.Submit(run.Input{Text: text}, run.FollowUp); err != nil {
		_ = enc.Encode(Event{Type: "error", Content: err.Error()})
		_ = enc.Encode(Event{Type: "message_end"})
		return
	}
	defer sess.StopWhenDone(ctx)()

	started := false
	// SSE delivers the reply as deltas and then once more as an aggregate;
	// without this every text_delta is emitted twice.
	var dedup agent.StreamDedup
loop:
	for ev := range events {
		if note, ok := run.NoticeText(ev); ok {
			_ = enc.Encode(Event{Type: "notice", Content: note})
			continue
		}
		switch ev.Kind {
		case run.KindBoundary, run.KindInput:
			dedup = agent.StreamDedup{}
		case run.KindEvent:
			if ev.Session.Content == nil {
				continue
			}
			if !started {
				_ = enc.Encode(Event{
					Type:  "message_start",
					Agent: ev.Session.Author,
					Role:  ev.Session.Content.Role,
				})
				started = true
			}
			dedup.BeginEvent(ev.Session)
			for _, part := range ev.Session.Content.Parts {
				if part.Text != "" && ev.Session.Content.Role != "thinking" && dedup.SkipText(ev.Session) {
					continue
				}
				encodePart(enc, ev.Session.Author, part)
			}
		case run.KindTurnEnd:
			if ev.Err != nil {
				_ = enc.Encode(Event{Type: "error", Content: ev.Err.Error()})
			}
			break loop
		}
	}

	_ = enc.Encode(Event{Type: "message_end"})
}

// session builds the run session for one prompt.
func (s *Server) session(sessionID string) (*run.Session, error) {
	if s.newSession != nil {
		return s.newSession(sessionID)
	}
	return run.New(run.Config{Agent: s.agent, SessionID: sessionID})
}

// encodePart writes the events one content part carries. A part may carry text,
// a tool call and a tool result at once, so each is checked in turn; a part
// carrying none of them produces nothing.
func encodePart(enc *json.Encoder, author string, part *genai.Part) {
	if part.Text != "" {
		_ = enc.Encode(Event{
			Type:  "text_delta",
			Agent: author,
			Delta: part.Text,
		})
	}
	if part.FunctionCall != nil {
		_ = enc.Encode(Event{
			Type:      "tool_call",
			Agent:     author,
			ToolName:  part.FunctionCall.Name,
			ToolInput: part.FunctionCall.Args,
		})
	}
	if part.FunctionResponse == nil {
		return
	}

	// A response that will not marshal is still worth reporting, so fall back
	// to its Go rendering rather than dropping the event.
	respJSON, err := json.Marshal(part.FunctionResponse.Response)
	if err != nil {
		respJSON = []byte(fmt.Sprintf("%v", part.FunctionResponse.Response))
	}
	_ = enc.Encode(Event{
		Type:     "tool_result",
		Agent:    author,
		ToolName: part.FunctionResponse.Name,
		Content:  string(respJSON),
	})
}

// writeError sends a JSON-RPC error response.
func writeError(enc *json.Encoder, id any, code int, message string) {
	_ = enc.Encode(Response{
		JSONRPC: "2.0",
		Error:   &Error{Code: code, Message: message},
		ID:      id,
	})
}

// handleSessionCreate creates a new session and returns the ID.
func (s *Server) handleSessionCreate(ctx context.Context, enc *json.Encoder, req Request) {
	sessionID, _, err := s.agent.CreateSession(ctx)
	if err != nil {
		writeError(enc, req.ID, -32000, "creating session: "+err.Error())
		return
	}

	_ = enc.Encode(Response{
		JSONRPC: "2.0",
		Result:  SessionResult{SessionID: sessionID},
		ID:      req.ID,
	})
}

// handleSessionList is a placeholder for listing sessions.
func (s *Server) handleSessionList(_ context.Context, enc *json.Encoder, req Request) {
	// Session listing requires access to the session service directly.
	// For now, return an empty list. Full implementation needs service exposure.
	_ = enc.Encode(Response{
		JSONRPC: "2.0",
		Result:  SessionResult{Sessions: []string{}},
		ID:      req.ID,
	})
}
