package main

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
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

func (p standardProvider) invokeStandard(ctx context.Context, action string, input []byte) error {
	t := p.approved.Transfer
	if t == nil || p.approved.Recovery != nil || t.Operation.ProviderID != "e51" || t.Operation != p.state.Enrollment {
		return fencing.ErrDenied
	}
	switch action {
	case "grant-standard":
		var r fencing.StandardRequest
		if err := json.Unmarshal(input, &r); err != nil {
			return err
		}
		return p.GrantStandard(ctx, r)
	case "admit-standard":
		var start fencing.StandardStart
		if err := json.Unmarshal(input, &start); err != nil {
			return err
		}
		return p.AdmitStandard(ctx, start)
	}
	// The supervisor owns the journal. It commits the returned transition
	// under the same directory lock before dispatching any subsequent work.
	var view fencing.StandardView
	if err := json.Unmarshal(input, &view); err != nil {
		return err
	}
	s, err := p.Observe(ctx, t.Operation)
	now := time.Now()
	intent := t.Advance(view, s, err, now)
	if intent == fencing.RequestStandardStart {
		decision := fencing.Decision{Ref: "start/" + t.Operation.ID, Term: 2, ExpiresAt: t.Deadline}
		if err := t.ApproveStart(view, s, err, decision, now); err != nil {
			return err
		}
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Transfer *fencing.StandardTransfer
		Intent   fencing.StandardIntent
	}{t, intent})
}
