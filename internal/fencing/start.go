package fencing

import (
	"context"
	"regexp"
	"time"
)

// StandardProvider is an optional capability. Never fall back to GrantRecovery.
// Implementations serialize both paths against the same ownership record.
// Observe must revalidate committed grants against the current journal and
// live fence. Never report a revoked grant as absent or reuse its slot.
type StandardProvider interface {
	Provider
	GrantStandard(context.Context, StandardRequest) error
	AdmitStandard(context.Context, StandardStart) error
}

// StandardRequest is the journal decision for an ordinary exporter. SpecDigest
// pins the effective workload, including immutable images and resolved config.
// The decision expiry is also the grant expiry.
type StandardRequest struct {
	Proof                  Proof
	PlanDigest, SpecDigest string
	Decision               Decision
}

// StandardGrant can be consumed exactly once. RunID records the reservation
// before starting the exporter. It does not prove the process is running.
type StandardGrant struct {
	Ref     string
	Request StandardRequest
	RunID   string
}

// StandardStart comes from the trusted enforcement point. Resolve the real
// volumes, instance, Pod, launch identity and spec at the point of access.
type StandardStart struct {
	Operation              Operation
	Writer                 Writer
	Ref, RunID, SpecDigest string
}

var specDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (r StandardRequest) canonical() StandardRequest {
	r.Proof = r.Proof.canonical()
	r.Decision.ExpiresAt = r.Decision.ExpiresAt.UTC()
	return r
}

func (s Status) checkStandard(request StandardRequest, now time.Time) error {
	if s.Recovery != nil || request.Proof.canonical() != s.Proof.canonical() {
		return ErrConflict
	}
	if err := s.Proof.Check(request.Proof.Operation, now); err != nil {
		return err
	}
	if !present(request.PlanDigest) || !specDigest.MatchString(request.SpecDigest) ||
		request.Decision.ExpiresAt.After(s.Proof.ExpiresAt) {
		return ErrDenied
	}
	return request.Decision.check(now)
}

// IssueStandard updates a provider snapshot under its ownership lock. Resolve
// approved independently from the current journal. Persist before replying.
// Replaying the same decision cannot refresh the expiry or clear a reservation.
func (s *Status) IssueStandard(request, approved StandardRequest, ref string, now time.Time) error {
	if request.canonical() != approved.canonical() {
		return ErrConflict
	}
	if err := s.checkStandard(request, now); err != nil {
		return err
	}
	if !present(ref) {
		return ErrDenied
	}
	if g := s.Standard; g != nil {
		if g.Ref != ref || g.Request.canonical() != request.canonical() {
			return ErrConflict
		}
		return nil
	}
	s.Standard = &StandardGrant{Ref: ref, Request: request}
	return nil
}

// CheckStandard validates an observed grant against independent current
// approval. It does not authorize another launch of a reserved grant.
func (s Status) CheckStandard(approved StandardRequest, now time.Time) error {
	g := s.Standard
	if g == nil || !present(g.Ref) || (g.RunID != "" && !present(g.RunID)) {
		return ErrDenied
	}
	if g.Request.canonical() != approved.canonical() {
		return ErrConflict
	}
	return s.checkStandard(g.Request, now)
}

// ReserveStandard consumes the observed grant for one launch. Hold the same
// authority lock through durable commit and the effect. If the result is
// lost, observe the reservation and process. Never replay a launch.
func (s *Status) ReserveStandard(start StandardStart, approved StandardRequest, now time.Time) error {
	if err := s.CheckStandard(approved, now); err != nil {
		return err
	}
	g := s.Standard
	if !present(start.RunID) || g.Ref != start.Ref {
		return ErrDenied
	}
	if g.RunID != "" || start.Operation != s.Proof.Operation || start.Writer != start.Operation.Successor ||
		start.SpecDigest != g.Request.SpecDigest {
		return ErrConflict
	}
	next := *g
	next.RunID = start.RunID
	s.Standard = &next
	return nil
}
