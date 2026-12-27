package fencing

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type standardCase struct {
	transfer StandardTransfer
	view     StandardView
	status   Status
	err      error
	at       time.Time
}

func standard() *standardCase {
	r := recovery()
	op := r.Proof.Operation
	spec := "sha256:" + strings.Repeat("a", 64)
	return &standardCase{
		transfer: StandardTransfer{Operation: op, PlanDigest: r.PlanDigest,
			SpecDigest: spec, Deadline: now.Add(45 * time.Second), Phase: AwaitFence},
		view:   StandardView{Operation: op, PlanDigest: r.PlanDigest, SpecDigest: spec, AdmissionClosed: true, BackendGone: true, ClientsPrepared: true},
		status: Status{Proof: r.Proof}, at: now,
	}
}

func (c *standardCase) step(t *testing.T, phase StandardPhase, intent StandardIntent) {
	t.Helper()
	got := c.transfer.Advance(c.view, c.status, c.err, c.at)
	if got != intent || c.transfer.Phase != phase || (phase == ManualRequired) != (c.transfer.Reason != "") {
		t.Fatalf("got %s/%q (%s), want %s/%q", c.transfer.Phase, got, c.transfer.Reason, phase, intent)
	}
}

func (c *standardCase) restart(t *testing.T) {
	t.Helper()
	data, err := json.Marshal(c.transfer)
	if err != nil {
		t.Fatal(err)
	}
	c.transfer = StandardTransfer{}
	if err := json.Unmarshal(data, &c.transfer); err != nil {
		t.Fatal(err)
	}
	c.at = c.at.Add(time.Second)
}

func (c *standardCase) start(t *testing.T) {
	t.Helper()
	c.err = fmt.Errorf("pending: %w", ErrPending)
	c.step(t, AwaitFence, NoIntent)
	c.err = nil
	c.step(t, AwaitResets, RequestResets)
	c.restart(t)
	c.step(t, AwaitResets, NoIntent)
	c.view.ResetsConfirmed = true
	c.step(t, AwaitResets, NoIntent)
	c.view.OldTransportsGone = true
	c.step(t, AwaitStart, RequestStandardStart)
	c.restart(t)
	c.step(t, AwaitStart, NoIntent)
	if err := c.transfer.ApproveStart(c.view, c.status, c.err, recovery().Decision, c.at); err != nil {
		t.Fatal(err)
	}
	c.restart(t)
	r := *c.transfer.Approval
	c.status.Standard = &StandardGrant{Ref: "ordinary-8", Request: r}
	c.step(t, AwaitStart, NoIntent)
	c.status.Standard.RunID = "container-1"
	c.step(t, AwaitStart, NoIntent)
	c.restart(t)
	c.view.Start = &StandardRun{Writer: c.transfer.Operation.Successor, StartRef: "ordinary-8", RunID: "container-1",
		ProofRef: c.status.Proof.Ref, PlanDigest: c.view.PlanDigest, SpecDigest: c.transfer.SpecDigest, Serving: true}
	c.step(t, VerifyService, NoIntent)
}

func TestStandardAvailability(t *testing.T) {
	for _, granted := range []int{0, 2} {
		t.Run(fmt.Sprintf("granted-%d", granted), func(t *testing.T) {
			c := standard()
			c.start(t)
			run := c.view.Start
			run.Grace = &GraceSummary{Recorded: 2, Notified: 2, Granted: granted}
			c.step(t, VerifyService, NoIntent)
			run.RoutesVerified = true
			c.step(t, VerifyService, NoIntent)
			c.restart(t)
			run.Serving, run.PostGraceIO = false, true
			c.step(t, VerifyService, NoIntent)
			run.Serving = true
			c.step(t, Available, NoIntent)
			c.restart(t)
			c.step(t, Available, NoIntent)
		})
	}
}

func TestStandardBeforeReset(t *testing.T) {
	c := standard()
	c.view.BackendGone = false
	c.step(t, AwaitFence, NoIntent)
	c.view.BackendGone, c.view.ClientsPrepared = true, false
	c.step(t, AwaitFence, NoIntent)
	c.at = c.transfer.Deadline
	c.step(t, ManualRequired, NoIntent)
	for name, change := range map[string]func(*standardCase){
		"recreated service":            func(c *standardCase) { c.view.Operation.ServiceUID = "new" },
		"changed membership":           func(c *standardCase) { c.view.PlanDigest = "other" },
		"admission reopened":           func(c *standardCase) { c.view.AdmissionClosed = false },
		"stale observation with error": func(c *standardCase) { c.err = errors.New("offline") },
		"wrong epoch":                  func(c *standardCase) { c.status.Proof.Epoch++ },
		"data still shared":            func(c *standardCase) { c.status.Proof.DataExclusive = false },
		"state still shared":           func(c *standardCase) { c.status.Proof.StateExclusive = false },
		"not isolated":                 func(c *standardCase) { c.status.Proof.SourceIsolated = false },
		"receipt before dispatch":      func(c *standardCase) { c.view.ResetsConfirmed = true },
		"premature successor":          func(c *standardCase) { c.view.Start = &StandardRun{} },
		"recovery-only grant":          func(c *standardCase) { c.status.Recovery = &Grant{Request: recovery()} },
	} {
		t.Run(name, func(t *testing.T) {
			c := standard()
			change(c)
			c.step(t, ManualRequired, NoIntent)
		})
	}
}

func TestStandardRejectsConcurrentRecoveryGrant(t *testing.T) {
	c := standard()
	a := newAdapter()
	ctx := t.Context()
	if err := a.Fence(ctx, a.live.fence); err != nil {
		t.Fatal(err)
	}
	a.live.isolated = true
	c.status, c.err = a.Observe(ctx, c.transfer.Operation)
	c.step(t, AwaitResets, RequestResets)
	c.view.ResetsConfirmed, c.view.OldTransportsGone = true, true

	// A recovery-only decision was committed while the coordinator was down.
	a.live.approved = recovery()
	if err := a.GrantRecovery(ctx, a.live.approved); err != nil {
		t.Fatal(err)
	}
	c.restart(t)
	a = a.restart(t)
	c.status, c.err = a.Observe(ctx, c.transfer.Operation)
	if c.err != nil || c.status.Recovery == nil {
		t.Fatal("expected a live recovery grant")
	}
	c.step(t, ManualRequired, NoIntent)
}

func TestStandardUncertainReset(t *testing.T) {
	c := standard()
	c.step(t, AwaitResets, RequestResets)
	c.view.OldTransportsGone = true
	c.step(t, AwaitResets, NoIntent)
	c.view.OutcomeUnknown = true
	c.step(t, ManualRequired, NoIntent)
	c.restart(t)
	c.view.OutcomeUnknown, c.view.ResetsConfirmed = false, true
	c.step(t, ManualRequired, NoIntent)
}

func TestStandardVerificationStops(t *testing.T) {
	for name, change := range map[string]func(*standardCase){
		"unknown journal phase": func(c *standardCase) {
			c.transfer.Phase = "invalid"
			c.view.Start = nil
			c.transfer.Approval = nil
			c.status.Standard = nil
		},
		"clock rollback":              func(c *standardCase) { c.at = now },
		"fence lost":                  func(c *standardCase) { c.err = ErrPending },
		"expired proof":               func(c *standardCase) { c.status.Proof.ExpiresAt = c.at },
		"different proof":             func(c *standardCase) { c.status.Proof.Ref = "new" },
		"old backend returned":        func(c *standardCase) { c.view.BackendGone = false },
		"lost receipt":                func(c *standardCase) { c.view.ResetsConfirmed = false },
		"old transport returned":      func(c *standardCase) { c.view.OldTransportsGone = false },
		"stopped":                     func(c *standardCase) { c.view.Start = nil },
		"same pod restarted":          func(c *standardCase) { c.view.Start.RunID = "container-2" },
		"other writer":                func(c *standardCase) { c.view.Start.Writer.PodUID = "other" },
		"changed approval":            func(c *standardCase) { c.view.Start.StartRef = "reissued" },
		"other plan":                  func(c *standardCase) { c.view.Start.PlanDigest = "unrelated" },
		"refused reclaim":             func(c *standardCase) { c.view.Start.Grace.Refused = 1 },
		"missing notification":        func(c *standardCase) { c.view.Start.Grace.Notified-- },
		"invalid report":              func(c *standardCase) { c.view.Start.Grace.Granted = -1 },
		"E49 conflicting acquisition": func(c *standardCase) { c.view.Start.Grace.Granted = 0; c.view.Start.LockLossObserved = true },
	} {
		t.Run(name, func(t *testing.T) {
			c := standard()
			c.start(t)
			run := c.view.Start
			run.Grace = &GraceSummary{Recorded: 2, Notified: 2, Granted: 2}
			run.RoutesVerified, run.PostGraceIO = true, true
			change(c)
			c.step(t, ManualRequired, NoIntent)
		})
	}
}

func TestStandardGraceCannotChange(t *testing.T) {
	c := standard()
	c.start(t)
	run := c.view.Start
	run.Grace = &GraceSummary{Recorded: 2, Notified: 2, Granted: 2}
	c.step(t, VerifyService, NoIntent)
	run.Grace.Granted++
	run.RoutesVerified, run.PostGraceIO = true, true
	c.step(t, ManualRequired, NoIntent)
}
