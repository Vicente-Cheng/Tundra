package main

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
	"github.com/Vicente-Cheng/Tundra/internal/recovery"
)

// Only E51 opts into ordinary launches. The E48 probe remains recovery-only.
type standardProvider struct{ *provider }

var _ fencing.StandardProvider = standardProvider{}

func (p standardProvider) approval() (*fencing.StandardRequest, error) {
	t := p.approved.Transfer
	if t == nil || p.approved.Recovery != nil || t.Operation != p.state.Enrollment || t.Operation.ProviderID != "e51" ||
		(t.Phase != fencing.AwaitStart && t.Phase != fencing.VerifyService && t.Phase != fencing.Available) {
		return nil, fencing.ErrConflict
	}
	a := t.Approval
	if a == nil || a.Proof.Operation != t.Operation || a.Decision.ExpiresAt.After(t.Deadline) ||
		a.PlanDigest != t.PlanDigest || a.SpecDigest != t.SpecDigest || a.Proof.Ref != t.ProofRef {
		return nil, fencing.ErrDenied
	}
	return a, nil
}

func (p standardProvider) GrantStandard(ctx context.Context, r fencing.StandardRequest) error {
	a, err := p.approval()
	if err != nil {
		return err
	}
	op := p.state.Enrollment
	s, err := p.Observe(ctx, op)
	if err != nil {
		return err
	}
	ref := "qemu/ordinary/" + op.ID
	if s.Standard != nil {
		return s.IssueStandard(r, *a, ref, time.Now())
	}
	if p.approved.Transfer.Phase != fencing.AwaitStart {
		return fencing.ErrConflict
	}
	if err := p.hardware(ctx, "receipts", op); err != nil {
		return err
	}
	if err := s.IssueStandard(r, *a, ref, time.Now()); err != nil {
		return err
	}
	p.state.Status = s
	return p.save()
}

func (p standardProvider) AdmitStandard(ctx context.Context, start fencing.StandardStart) error {
	a, err := p.approval()
	if err != nil {
		return err
	}
	s, err := p.Observe(ctx, start.Operation)
	if err != nil {
		return err
	}
	t := p.approved.Transfer
	if t.Phase != fencing.AwaitStart || t.StartRef != start.Ref || start.RunID != p.approved.RunID || p.state.Attached {
		return fencing.ErrConflict
	}
	if err := p.hardware(ctx, "receipts", start.Operation); err != nil {
		return err
	}
	if err := s.ReserveStandard(start, *a, time.Now()); err != nil {
		return err
	}
	// Store the reservation and uncertain effect in the same durable snapshot.
	p.state.Status = s
	if err := p.begin("start"); err != nil {
		return err
	}
	if err := p.hardware(ctx, "start", start.Operation); err != nil {
		return err
	}
	p.state.InFlight = ""
	p.state.Attached = true
	return p.save()
}

// restore runs under the directory lock before any E51 command except enroll.
func (p *provider) restore() error {
	c, j := p.state.Coordinator, p.approved
	sum, err := p.state.checksum()
	if err != nil {
		return err
	}
	if c == nil || p.state.Checksum != sum || j.Recovery != nil || j.RunID == "" ||
		j.Fence.Operation != p.state.Enrollment || p.state.Enrollment.ProviderID != "e51" ||
		c.Transfer.Operation != p.state.Enrollment || c.Transfer.PlanDigest != j.PlanDigest ||
		c.Transfer.SpecDigest != j.SpecDigest || !c.Transfer.Deadline.Equal(j.Fence.Decision.ExpiresAt) {
		return fencing.ErrConflict
	}
	p.approved.Transfer = &c.Transfer
	return nil
}

type command struct {
	Version recovery.Version
	View    fencing.StandardView
	Request fencing.StandardRequest
	Start   fencing.StandardStart
}

func (p standardProvider) invokeStandard(ctx context.Context, action string, input []byte) error {
	var cmd command
	if err := json.Unmarshal(input, &cmd); err != nil {
		return err
	}
	c := p.state.Coordinator
	if c == nil {
		return fencing.ErrDenied
	}
	switch action {
	case "checkpoint":
		// Read-only discovery after a lost reply, including terminal states.
	case "grant-standard", "admit-standard":
		if err := c.CheckStart(cmd.Version); err != nil {
			return err
		}
		if action == "grant-standard" {
			return p.GrantStandard(ctx, cmd.Request)
		}
		return p.AdmitStandard(ctx, cmd.Start)
	default:
		if err := p.coordinate(ctx, action, cmd); err != nil {
			return err
		}
	}
	return json.NewEncoder(os.Stdout).Encode(c)
}

// The directory lock covers the version check through durable publication
// and dispatch. A failed write never returns an intent to the supervisor.
func (p standardProvider) coordinate(ctx context.Context, action string, cmd command) error {
	c := p.state.Coordinator
	if err := c.Check(cmd.Version); err != nil {
		return err
	}
	if action == "elect" {
		if err := c.Elect(cmd.Version); err != nil {
			return err
		}
		return p.commitProviderStep(ctx)
	}
	op := c.Transfer.Operation
	s, err := p.Observe(ctx, op)
	switch action {
	case "reset-standard":
		if err != nil {
			return err
		}
		if err := c.ReserveResets(cmd.Version, s, time.Now()); err != nil {
			return err
		}
		if err := p.commitProviderStep(ctx); err != nil {
			return err
		}
		return p.hardware(ctx, "reset", op)
	case "advance":
		if err == nil && c.Transfer.Phase == fencing.AwaitResets && cmd.View.ResetsConfirmed {
			if receiptErr := p.hardware(ctx, "receipts", op); receiptErr != nil {
				cmd.View.OutcomeUnknown = true
			}
		}
		if err := c.Advance(cmd.Version, cmd.View, s, err, time.Now()); err != nil {
			return err
		}
		return p.save()
	default:
		return fencing.ErrDenied
	}
}
