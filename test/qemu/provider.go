// Package main implements a single-transfer fencing provider for the disposable
// E48, E51 and E53 labs. Every invocation reloads the provider record and a separate journal
// under the lab directory lock. It is not built into the controller.
package main

import (
	"context"
	"errors"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
	"github.com/Vicente-Cheng/Tundra/internal/recovery"
)

// E51 freezes enrollment once. Its current transfer is resolved separately
// from the durable checkpoint, never from a caller-supplied approval.
type journal struct {
	Fence                  fencing.FenceRequest
	Recovery               *fencing.RecoveryRequest
	Transfer               *fencing.StandardTransfer `json:"-"`
	PlanDigest, SpecDigest string
	RunID, JournalUID      string
}

type record struct {
	Enrollment  fencing.Operation
	Epoch       uint64
	InFlight    string
	Fence       *fencing.FenceRequest
	Status      fencing.Status
	Attached    bool
	Coordinator *recovery.Checkpoint `json:",omitempty"`
	Checksum    string               `json:",omitempty"`
}

type provider struct {
	dir            string
	journalVersion string
	state          record
	approved       journal
	hardware       func(context.Context, string, fencing.Operation) error
}

var _ fencing.Provider = (*provider)(nil)

func (p *provider) enroll(ctx context.Context, op fencing.Operation) error {
	if p.state != (record{}) || op != p.approved.Fence.Operation {
		return fencing.ErrConflict
	}
	if err := op.Validate(); err != nil {
		return err
	}
	if err := p.hardware(ctx, "owner", op); err != nil {
		return err
	}
	p.state = record{Enrollment: op, Epoch: op.PreviousEpoch}
	if op.ProviderID == "e51" {
		c, err := recovery.Begin(p.approved.Fence, p.approved.PlanDigest, p.approved.SpecDigest, time.Now())
		if err != nil {
			return err
		}
		p.state.Coordinator = &c
	}
	return p.commitProviderStep(ctx)
}

// Never retry an uncertain infrastructure effect, even after process loss.
func (p *provider) begin(action string) error {
	if p.state.InFlight != "" {
		return fencing.ErrPending
	}
	p.state.InFlight = action
	return p.save()
}

func (p *provider) Fence(ctx context.Context, r fencing.FenceRequest) error {
	op := r.Operation
	if op != p.state.Enrollment {
		return fencing.ErrConflict
	}
	if err := r.Check(p.approved.Fence, time.Now()); err != nil {
		return err
	}
	if p.state.InFlight != "" {
		return fencing.ErrPending
	}
	if p.state.Fence != nil {
		return r.Check(*p.state.Fence, time.Now())
	}
	if c := p.state.Coordinator; c != nil && c.Version.Term != r.Decision.Term {
		return fencing.ErrConflict
	}
	if p.state.Epoch != op.PreviousEpoch || p.approved.Recovery != nil {
		return fencing.ErrConflict
	}
	p.state.Epoch++
	if err := p.begin("fence"); err != nil {
		return err
	}
	// The helper verifies the guest, pidfd exit and both released writer locks.
	if err := p.hardware(ctx, "cut", op); err != nil {
		return err
	}
	p.state.InFlight = ""
	p.state.Fence = &r
	p.state.Status.Proof = fencing.Proof{
		Operation: op, Epoch: p.state.Epoch, Ref: "qemu/fence/" + op.ID,
		ExpiresAt: r.Decision.ExpiresAt, SourceIsolated: true, DataExclusive: true, StateExclusive: true,
	}
	return p.save()
}

func (p *provider) Observe(ctx context.Context, op fencing.Operation) (fencing.Status, error) {
	s := p.state
	if op != s.Enrollment {
		return fencing.Status{}, fencing.ErrConflict
	}
	if s.InFlight != "" || s.Fence == nil {
		return fencing.Status{}, fencing.ErrPending
	}
	if err := s.Fence.Check(p.approved.Fence, time.Now()); err != nil {
		return fencing.Status{}, err
	}
	if s.Fence.Operation != op || s.Epoch != s.Status.Proof.Epoch ||
		!s.Status.Proof.ExpiresAt.Equal(s.Fence.Decision.ExpiresAt) || (s.Attached && s.Status.Recovery == nil && s.Status.Standard == nil) {
		return fencing.Status{}, fencing.ErrConflict
	}
	action := "detached"
	if s.Attached {
		action = "attached"
	}
	if err := p.hardware(ctx, action, op); err != nil {
		return fencing.Status{}, err
	}
	if err := s.Status.Proof.Check(op, time.Now()); err != nil {
		return fencing.Status{}, err
	}
	if s.Status.Standard != nil {
		a, err := (standardProvider{p}).approval()
		if err != nil {
			return fencing.Status{}, err
		}
		if err := s.Status.CheckStandard(*a, time.Now()); err != nil {
			return fencing.Status{}, err
		}
		g := *s.Status.Standard
		if s.Attached != (g.RunID != "") || (s.Attached && g.RunID != p.approved.RunID) {
			return fencing.Status{}, fencing.ErrConflict
		}
		s.Status.Standard = &g
	}
	if s.Status.Recovery != nil {
		g := *s.Status.Recovery
		s.Status.Recovery = &g
	}
	return s.Status, nil
}

func canonical(r fencing.RecoveryRequest) fencing.RecoveryRequest {
	r.Proof.ExpiresAt = r.Proof.ExpiresAt.UTC()
	r.Decision.ExpiresAt = r.Decision.ExpiresAt.UTC()
	return r
}

func (p *provider) GrantRecovery(ctx context.Context, r fencing.RecoveryRequest) error {
	op := r.Proof.Operation
	s, err := p.Observe(ctx, op)
	if err != nil {
		return err
	}
	if p.approved.Transfer != nil {
		return fencing.ErrConflict
	}
	approved := p.approved.Recovery
	if approved == nil || canonical(*approved) != canonical(r) {
		return fencing.ErrConflict
	}
	if s.Recovery != nil {
		if canonical(s.Recovery.Request) != canonical(r) {
			return fencing.ErrConflict
		}
		return s.CheckStart(op, op.Successor, s.Recovery.Ref, time.Now())
	}
	if err := s.CheckGrant(r, *approved, time.Now()); err != nil {
		return err
	}
	if err := p.hardware(ctx, "receipts", op); err != nil {
		return err
	}
	if err := s.CheckGrant(r, *approved, time.Now()); err != nil {
		return err
	}
	end := r.Decision.ExpiresAt
	if r.Proof.ExpiresAt.Before(end) {
		end = r.Proof.ExpiresAt
	}
	p.state.Status.Recovery = &fencing.Grant{Ref: "qemu/recovery/" + op.ID, Request: r, ExpiresAt: end}
	return p.save()
}

// Admission is separate from grant issuance. The only consumer in E48 is
// a pinned, read-only verification Pod with no NFS listener.
func (p *provider) admit(ctx context.Context, g fencing.Grant) error {
	op := p.state.Enrollment
	s, err := p.Observe(ctx, op)
	if err != nil {
		return err
	}
	if p.approved.Transfer != nil || p.approved.Recovery == nil || canonical(*p.approved.Recovery) != canonical(g.Request) ||
		s.Recovery == nil || s.Recovery.Ref != g.Ref || !s.Recovery.ExpiresAt.Equal(g.ExpiresAt) ||
		canonical(s.Recovery.Request) != canonical(g.Request) {
		return fencing.ErrConflict
	}
	if err := s.CheckStart(op, op.Successor, g.Ref, time.Now()); err != nil {
		return err
	}
	if p.state.Attached {
		return nil
	}
	if err := p.begin("attach"); err != nil {
		return err
	}
	if err := p.hardware(ctx, "attach", op); err != nil {
		return err
	}
	p.state.InFlight = ""
	p.state.Attached = true
	return p.save()
}

// Distinguish a rejected request from a failing test fixture or transport.
func rejection(err error) bool {
	return errors.Is(err, fencing.ErrConflict) || errors.Is(err, fencing.ErrDenied)
}
