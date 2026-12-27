package fencing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

var _ StandardProvider = (*adapter)(nil)

// The simulated provider owns the record and independently reads the live
// journal. Its mutex guards both types of grants and the launch effect.
func (a *adapter) GrantStandard(ctx context.Context, r StandardRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s, err := a.observe(r.Proof.Operation)
	if err != nil {
		return err
	}
	if err := s.IssueStandard(r, a.live.ordinary, "ordinary-8", a.live.now); err != nil {
		return err
	}
	if a.state.Standard == nil {
		a.live.issued++
		a.state.Standard = s.Standard
	}
	return nil
}

func (a *adapter) AdmitStandard(ctx context.Context, start StandardStart) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s, err := a.observe(start.Operation)
	if err != nil {
		return err
	}
	if err := s.ReserveStandard(start, a.live.ordinary, a.live.now); err != nil {
		return err
	}
	a.state.Standard = s.Standard
	a.live.launches++
	return nil
}

func prepared(t *testing.T) (*standardCase, *adapter, StandardStart) {
	t.Helper()
	c, a := standard(), newAdapter()
	if err := a.Fence(t.Context(), a.live.fence); err != nil {
		t.Fatal(err)
	}
	a.live.isolated = true
	op := c.transfer.Operation
	c.status, c.err = a.Observe(t.Context(), op)
	c.step(t, AwaitResets, RequestResets)
	c.view.ResetsConfirmed, c.view.OldTransportsGone = true, true
	c.step(t, AwaitStart, RequestStandardStart)
	return c, a, StandardStart{Operation: op, Writer: op.Successor, Ref: "ordinary-8", RunID: "run-1", SpecDigest: c.transfer.SpecDigest}
}

func approved(t *testing.T) (*standardCase, *adapter, StandardStart) {
	t.Helper()
	c, a, start := prepared(t)
	d := Decision{Ref: "start-8", Term: 9, ExpiresAt: now.Add(30 * time.Second)}
	if err := c.transfer.ApproveStart(c.view, c.status, c.err, d, now); err != nil {
		t.Fatal(err)
	}
	c.restart(t)
	a.live.ordinary = *c.transfer.Approval
	return c, a, start
}

func TestStandardSingleLaunch(t *testing.T) {
	ctx := t.Context()
	c, a, start := approved(t)
	r := *c.transfer.Approval
	if err := a.GrantStandard(ctx, r); err != nil {
		t.Fatal(err)
	}
	// Lose the grant response. A duplicate cannot mint a second grant.
	a = a.restart(t)
	if err := a.GrantStandard(ctx, r); err != nil || a.live.issued != 1 {
		t.Fatalf("duplicate grant: %v", err)
	}
	c.status, c.err = a.Observe(ctx, start.Operation)
	c.step(t, AwaitStart, NoIntent)
	if c.status.CheckReset(start.Operation, now) == nil {
		t.Fatal("reset after grant")
	}
	a.live.approved = recovery()
	if err := a.GrantRecovery(ctx, recovery()); !errors.Is(err, ErrConflict) {
		t.Fatalf("competing recovery grant: %v", err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- a.AdmitStandard(ctx, start) }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrConflict) || a.live.launches != 1 {
		t.Fatalf("launches %d: %v, %v", a.live.launches, first, second)
	}
	// Lose the admission response, restart both participants and redeliver.
	a = a.restart(t)
	c.restart(t)
	if err := a.GrantStandard(ctx, r); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"run-1", "run-2"} {
		replay := start
		replay.RunID = id
		if err := a.AdmitStandard(ctx, replay); !errors.Is(err, ErrConflict) {
			t.Fatalf("replay %s: %v", id, err)
		}
	}
	if a.live.launches != 1 || a.live.issued != 1 {
		t.Fatal("repeated an effect")
	}
	c.status, c.err = a.Observe(ctx, start.Operation)
	c.step(t, AwaitStart, NoIntent)
	if c.transfer.RunID != start.RunID {
		t.Fatal("lost reservation")
	}
	c.view.Start = &StandardRun{Writer: start.Writer, RunID: start.RunID, StartRef: start.Ref,
		SpecDigest: start.SpecDigest, ProofRef: r.Proof.Ref, PlanDigest: r.PlanDigest, Serving: true}
	c.step(t, VerifyService, NoIntent)
	c.view.Start.Grace = &GraceSummary{Recorded: 2, Notified: 2, Granted: 2}
	c.view.Start.PostGraceIO, c.view.Start.RoutesVerified = true, true
	c.step(t, Available, NoIntent)
}

func TestStandardApprovalGuards(t *testing.T) {
	for name, change := range map[string]func(*standardCase, *Decision){
		"too early":        func(c *standardCase, d *Decision) { c.transfer.Phase = AwaitResets },
		"lost receipt":     func(c *standardCase, d *Decision) { c.view.ResetsConfirmed = false },
		"expired":          func(c *standardCase, d *Decision) { d.ExpiresAt = now },
		"past deadline":    func(c *standardCase, d *Decision) { d.ExpiresAt = c.transfer.Deadline.Add(time.Second) },
		"past proof":       func(c *standardCase, d *Decision) { c.status.Proof.ExpiresAt = d.ExpiresAt.Add(-time.Second) },
		"changed spec":     func(c *standardCase, d *Decision) { c.view.SpecDigest = "sha256:" + strings.Repeat("b", 64) },
		"provider offline": func(c *standardCase, d *Decision) { c.err = ErrPending },
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := prepared(t)
			d := recovery().Decision
			change(c, &d)
			if err := c.transfer.ApproveStart(c.view, c.status, c.err, d, now); err == nil || c.transfer.Approval != nil {
				t.Fatal("unexpected approval")
			}
		})
	}
}

func TestStandardAdmissionGuards(t *testing.T) {
	for name, change := range map[string]func(*adapter, *StandardStart){
		"revoked":          func(a *adapter, s *StandardStart) { a.live.ordinary = StandardRequest{} },
		"leader changed":   func(a *adapter, s *StandardStart) { a.live.ordinary.Decision.Term++ },
		"expired decision": func(a *adapter, s *StandardStart) { a.live.now = a.live.ordinary.Decision.ExpiresAt },
		"lost isolation":   func(a *adapter, s *StandardStart) { a.live.isolated = false },
		"other writer":     func(a *adapter, s *StandardStart) { s.Writer.InstanceID = "different" },
		"replaced PVC":     func(a *adapter, s *StandardStart) { s.Operation.State.ClaimUID = "replacement" },
		"workload changed": func(a *adapter, s *StandardStart) { s.SpecDigest = "sha256:" + strings.Repeat("b", 64) },
		"wrong grant":      func(a *adapter, s *StandardStart) { s.Ref = "old" },
		"missing identity": func(a *adapter, s *StandardStart) { s.RunID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c, a, start := approved(t)
			if err := a.GrantStandard(t.Context(), *c.transfer.Approval); err != nil {
				t.Fatal(err)
			}
			a = a.restart(t)
			change(a, &start)
			if err := a.AdmitStandard(t.Context(), start); err == nil || a.live.launches != 0 || a.state.Standard.RunID != "" {
				t.Fatal("admitted unauthorized exporter")
			}
		})
	}
}

func TestStandardGrantGuards(t *testing.T) {
	for name, change := range map[string]func(*Status, *StandardRequest, *StandardRequest, *string){
		"no journal":    func(s *Status, r, a *StandardRequest, ref *string) { *a = StandardRequest{} },
		"stale term":    func(s *Status, r, a *StandardRequest, ref *string) { r.Decision.Term-- },
		"other plan":    func(s *Status, r, a *StandardRequest, ref *string) { r.PlanDigest = "other" },
		"changed proof": func(s *Status, r, a *StandardRequest, ref *string) { s.Proof.Ref = "new" },
		"expired fence": func(s *Status, r, a *StandardRequest, ref *string) {
			s.Proof.ExpiresAt = now
			r.Proof = s.Proof
			*a = *r
		},
		"other grant": func(s *Status, r, a *StandardRequest, ref *string) {
			s.Standard = &StandardGrant{Ref: "old", Request: *r}
		},
		"restricted grant":  func(s *Status, r, a *StandardRequest, ref *string) { s.Recovery = &Grant{Request: recovery()} },
		"missing reference": func(s *Status, r, a *StandardRequest, ref *string) { *ref = "" },
		"mutable spec":      func(s *Status, r, a *StandardRequest, ref *string) { r.SpecDigest = "head"; *a = *r },
	} {
		t.Run(name, func(t *testing.T) {
			c, _, start := approved(t)
			r, a := *c.transfer.Approval, *c.transfer.Approval
			change(&c.status, &r, &a, &start.Ref)
			before := c.status
			if err := c.status.IssueStandard(r, a, start.Ref, c.at); err == nil || before != c.status {
				t.Fatal("invalid grant committed")
			}
		})
	}
}

func TestStandardObservedAuthority(t *testing.T) {
	for name, change := range map[string]func(*standardCase){
		"expired":              func(c *standardCase) { c.at = c.transfer.Approval.Decision.ExpiresAt },
		"lost approval":        func(c *standardCase) { c.transfer.Approval = nil },
		"lost grant":           func(c *standardCase) { c.status.Standard = nil },
		"missing grant ref":    func(c *standardCase) { c.status.Standard.Ref = "" },
		"other journal plan":   func(c *standardCase) { c.transfer.Approval.PlanDigest = "other" },
		"lost reservation":     func(c *standardCase) { c.status.Standard.RunID = "" },
		"other term":           func(c *standardCase) { c.status.Standard.Request.Decision.Term++ },
		"other grant":          func(c *standardCase) { c.status.Standard.Ref = "new" },
		"substituted workload": func(c *standardCase) { c.view.Start.SpecDigest = "sha256:" + strings.Repeat("b", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			c := standard()
			c.start(t)
			change(c)
			c.step(t, ManualRequired, NoIntent)
		})
	}
}

func TestStandardRequiresReservation(t *testing.T) {
	c, a, start := approved(t)
	if err := a.GrantStandard(t.Context(), *c.transfer.Approval); err != nil {
		t.Fatal(err)
	}
	c.status, c.err = a.Observe(t.Context(), start.Operation)
	if !errors.Is(c.status.CheckStart(start.Operation, start.Writer, start.Ref, c.at), ErrConflict) {
		t.Fatal("accepted standard grant for restricted startup")
	}
	c.view.Start = &StandardRun{Writer: start.Writer, RunID: start.RunID, StartRef: start.Ref,
		SpecDigest: start.SpecDigest, ProofRef: c.status.Proof.Ref, PlanDigest: c.transfer.PlanDigest, Serving: true}
	c.step(t, ManualRequired, NoIntent)
}

func TestStandardRevokedAfterReservation(t *testing.T) {
	c, a, start := approved(t)
	ctx := t.Context()
	if err := a.GrantStandard(ctx, *c.transfer.Approval); err != nil {
		t.Fatal(err)
	}
	if err := a.AdmitStandard(ctx, start); err != nil {
		t.Fatal(err)
	}
	a.live.ordinary = StandardRequest{}
	c.status, c.err = a.restart(t).Observe(ctx, start.Operation)
	if !errors.Is(c.err, ErrConflict) || c.status != (Status{}) {
		t.Fatal("returned revoked grant")
	}
	c.step(t, ManualRequired, NoIntent)
}

func TestStandardCrashBeforeLaunch(t *testing.T) {
	c, a, start := approved(t)
	ctx := t.Context()
	if err := a.GrantStandard(ctx, *c.transfer.Approval); err != nil {
		t.Fatal(err)
	}
	s, err := a.Observe(ctx, start.Operation)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveStandard(start, a.live.ordinary, now); err != nil {
		t.Fatal(err)
	}
	// Persist the reservation, then lose the provider before the effect.
	a.state.Standard = s.Standard
	a = a.restart(t)
	if err := a.AdmitStandard(ctx, start); !errors.Is(err, ErrConflict) || a.live.launches != 0 {
		t.Fatal("repeated an uncertain launch")
	}
	c.status, c.err = a.Observe(ctx, start.Operation)
	c.step(t, AwaitStart, NoIntent)
	c.at = c.transfer.Approval.Decision.ExpiresAt
	c.step(t, ManualRequired, NoIntent)
}
