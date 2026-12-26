package server

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	acp "github.com/coder/acp-go-sdk"

	"github.com/dimetron/pi-go/internal/permission"
)

// PermissionRequester is implemented by a SessionUpdater that can ask the ACP
// peer a permission question (session/request_permission). The updater of a
// live ACP connection does; A2A's and the test updaters do not, which makes
// every "ask" rule a denial there: A2A's input-required state would need the
// task to pause and resume mid-tool-call, which this server does not do.
type PermissionRequester interface {
	RequestPermission(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error)
}

// RequestPermission asks the connected peer.
func (u connectionUpdater) RequestPermission(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	req.SessionId = u.sessionID
	return u.conn.RequestPermission(ctx, req)
}

// acpApprover answers permission "ask" rules through the current turn's peer.
// The agent is shared by every turn of a session, so the requester is swapped
// at the start of each turn, as streamProxy is.
type acpApprover struct {
	mu  sync.Mutex
	cur PermissionRequester
	seq atomic.Int64
}

func (a *acpApprover) swap(u SessionUpdater) {
	r, _ := u.(PermissionRequester)
	a.mu.Lock()
	a.cur = r
	a.mu.Unlock()
}

// Option IDs sent to the peer.
const (
	optAllowOnce   = "allow_once"
	optAllowAlways = "allow_always"
	optDeny        = "reject_once"
)

// Approve implements permission.Approver. With no peer that can be asked, or a
// peer that fails or cancels, the call is refused.
func (a *acpApprover) Approve(ctx context.Context, req permission.Request) (permission.Decision, error) {
	a.mu.Lock()
	cur := a.cur
	a.mu.Unlock()
	if cur == nil {
		return permission.DenyOnce, nil
	}
	title := req.Tool
	if req.Subject != "" {
		title = fmt.Sprintf("%s: %s", req.Tool, req.Subject)
	}
	kind := acp.ToolKindOther
	switch req.Class {
	case permission.Exec:
		kind = acp.ToolKindExecute
	case permission.FSWrite:
		kind = acp.ToolKindEdit
	case permission.Net:
		kind = acp.ToolKindFetch
	}
	resp, err := cur.RequestPermission(ctx, acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: acp.ToolCallId(fmt.Sprintf("perm-%d", a.seq.Add(1))),
			Title:      &title,
			Kind:       &kind,
			RawInput:   map[string]any{"tool": req.Tool, "subject": req.Subject},
		},
		Options: []acp.PermissionOption{
			{OptionId: optAllowOnce, Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce},
			{OptionId: optAllowAlways, Name: "Always allow", Kind: acp.PermissionOptionKindAllowAlways},
			{OptionId: optDeny, Name: "Deny", Kind: acp.PermissionOptionKindRejectOnce},
		},
	})
	if err != nil {
		return permission.DenyOnce, err
	}
	if sel := resp.Outcome.Selected; sel != nil {
		switch string(sel.OptionId) {
		case optAllowOnce:
			return permission.AllowOnce, nil
		case optAllowAlways:
			return permission.AllowAlways, nil
		}
	}
	return permission.DenyOnce, nil
}
