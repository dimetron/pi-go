// Package run is the agent-core run session (see specs/features/COD/003-agent-core).
//
// A Session drives one agent session on its own goroutine. Front ends submit
// input (Steer or FollowUp), subscribe to Events and render them; the session
// owns what happens between ADK runs: retry, the step budget, loop recovery,
// context-overflow recovery, truncation and the queues. ADK keeps the model/tool
// cycle inside a run.
//
// Wiring an adapter:
//
//	hub := run.NewHub(run.HubConfig{Sessions: sessionSvc})
//	ag, _ := agent.New(agent.Config{
//	    SessionService:       sessionSvc,
//	    BeforeModelCallbacks: append(before, hub.BeforeModel()),
//	    AfterModelCallbacks:  hub.AfterModelChain(after...), // chain, never append
//	    ...
//	})
//	s, _ := run.New(run.Config{Agent: ag, SessionID: id, Hub: hub,
//	    Compact: autocompact.ForceCompact(deps)})
//
// The Hub holds all callback state, keyed by session ID, so one Hub serves every
// session of an agent.
//
// seams_test.go pins the ADK behavior the design relies on, so an ADK upgrade
// that changes a seam fails there first.
package run
