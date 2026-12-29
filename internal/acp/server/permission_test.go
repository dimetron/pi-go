package server

import (
	"context"
	"errors"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/dimetron/pi-go/internal/permission"
)

type fakePeer struct {
	pick acp.PermissionOptionId
	err  error
	got  []acp.RequestPermissionRequest
}

func (f *fakePeer) RequestPermission(_ context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	f.got = append(f.got, r)
	if f.err != nil {
		return acp.RequestPermissionResponse{}, f.err
	}
	if f.pick == "" {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(f.pick)}, nil
}

// peerUpdater is a SessionUpdater that can also be asked.
type peerUpdater struct {
	*fakePeer
}

func (peerUpdater) Update(context.Context, acp.SessionUpdate) error { return nil }

func TestACPApprover(t *testing.T) {
	req := permission.Request{Tool: "bash", Class: permission.Exec, Subject: "git push"}
	cases := []struct {
		name string
		peer *fakePeer
		want permission.Decision
		err  bool
	}{
		{"allow once", &fakePeer{pick: optAllowOnce}, permission.AllowOnce, false},
		{"allow always", &fakePeer{pick: optAllowAlways}, permission.AllowAlways, false},
		{"reject", &fakePeer{pick: optDeny}, permission.DenyOnce, false},
		{"canceled", &fakePeer{}, permission.DenyOnce, false},
		{"unknown option", &fakePeer{pick: "surprise"}, permission.DenyOnce, false},
		{"peer error", &fakePeer{err: errors.New("closed")}, permission.DenyOnce, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := &acpApprover{}
			a.swap(peerUpdater{c.peer})
			got, err := a.Approve(context.Background(), req)
			if got != c.want || (err != nil) != c.err {
				t.Errorf("got %v, %v; want %v, err=%v", got, err, c.want, c.err)
			}
			if len(c.peer.got) != 1 {
				t.Fatalf("peer asked %d times", len(c.peer.got))
			}
			r := c.peer.got[0]
			if len(r.Options) != 3 || r.ToolCall.Title == nil || *r.ToolCall.Title != "bash: git push" {
				t.Errorf("bad request: %+v", r)
			}
		})
	}
}

// A peer that cannot be asked (A2A, tests) and no turn in flight both deny.
func TestACPApprover_NoPeerDenies(t *testing.T) {
	req := permission.Request{Tool: "write"}
	a := &acpApprover{}
	if d, err := a.Approve(context.Background(), req); d != permission.DenyOnce || err != nil {
		t.Errorf("no turn: %v, %v", d, err)
	}
	a.swap(noPeerUpdater{})
	if d, _ := a.Approve(context.Background(), req); d != permission.DenyOnce {
		t.Errorf("updater that cannot ask: %v", d)
	}
	a.swap(peerUpdater{&fakePeer{pick: optAllowOnce}})
	a.swap(nil) // the turn ended
	if d, _ := a.Approve(context.Background(), req); d != permission.DenyOnce {
		t.Errorf("after the turn: %v", d)
	}
}

type noPeerUpdater struct{}

func (noPeerUpdater) Update(context.Context, acp.SessionUpdate) error { return nil }
