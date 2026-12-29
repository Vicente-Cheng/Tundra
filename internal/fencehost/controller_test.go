package fencehost

import (
	"errors"
	"testing"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
	"github.com/Vicente-Cheng/Tundra/internal/recovery"
)

func TestControllerDecision(t *testing.T) {
	l := setupLab(t, "e51")
	l.isolate(t)
	old := *l.state.Coordinator
	next := old
	view := fencing.StandardView{Operation: l.state.Enrollment, PlanDigest: l.approved.PlanDigest,
		SpecDigest: l.approved.SpecDigest, AdmissionClosed: true, BackendGone: true, ClientsPrepared: true}
	must(t, next.Advance(old.Version, view, l.state.Status, nil, time.Now()))
	must(t, acceptDecision(old, next))
	for name, mutate := range map[string]func(*recovery.Checkpoint){
		"stale":           func(c *recovery.Checkpoint) { c.Version.Revision-- },
		"skipped":         func(c *recovery.Checkpoint) { c.Version.Revision++ },
		"election":        func(c *recovery.Checkpoint) { c.Version.Term++ },
		"reservation":     func(c *recovery.Checkpoint) { c.ResetsReserved = true },
		"deadline":        func(c *recovery.Checkpoint) { c.Transfer.Deadline = c.Transfer.Deadline.Add(time.Hour) },
		"writer":          func(c *recovery.Checkpoint) { c.Transfer.Operation.Successor.PodUID = "replacement" },
		"plan":            func(c *recovery.Checkpoint) { c.Transfer.PlanDigest = "changed" },
		"premature grant": func(c *recovery.Checkpoint) { c.Transfer.Approval = &fencing.StandardRequest{} },
		"wrong intent":    func(c *recovery.Checkpoint) { c.Intent = fencing.RequestStandardStart },
	} {
		t.Run(name, func(t *testing.T) {
			bad := next
			mutate(&bad)
			if acceptDecision(old, bad) == nil {
				t.Fatal("accepted invalid controller decision")
			}
		})
	}
	if !errors.Is(l.loadCluster(t.Context(), "advance"), fencing.ErrDenied) {
		t.Fatal("allowed local advance")
	}
}
