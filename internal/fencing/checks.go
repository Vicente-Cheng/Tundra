package fencing

import (
	"fmt"
	"math"
	"net/netip"
	"path"
	"strings"
	"time"
)

func present(ids ...string) bool {
	for _, id := range ids {
		if id == "" || strings.TrimSpace(id) != id {
			return false
		}
	}
	return true
}

func host(ip netip.Addr) bool {
	return ip.Is4() && ip.IsGlobalUnicast()
}

// Validate checks the static pins. A provider must also resolve the actual
// instance and volume identities and verify the enrolled ownership record.
func (op Operation) Validate() error {
	if !present(op.ProviderID, op.ClusterID, op.ID, op.ExportUID, op.ServiceUID, op.HandleKeyDigest) ||
		op.Generation <= 0 || op.PreviousEpoch == 0 || op.PreviousEpoch == math.MaxUint64 {
		return fmt.Errorf("%w: missing identity or invalid generation", ErrDenied)
	}
	if !host(op.ClusterIP) || !host(op.SourceIP) || op.ClusterIP == op.SourceIP ||
		!path.IsAbs(op.ExportPath) || path.Clean(op.ExportPath) != op.ExportPath {
		return fmt.Errorf("%w: invalid endpoint or export path", ErrDenied)
	}
	d, s := op.Data, op.State
	if !present(d.ClaimUID, d.VolumeID, s.ClaimUID, s.VolumeID) ||
		d.ClaimUID == s.ClaimUID || d.VolumeID == s.VolumeID {
		return fmt.Errorf("%w: require two distinct claims and volumes", ErrDenied)
	}
	a, b := op.Source, op.Successor
	if !present(a.NodeUID, a.InstanceID, a.PodUID, b.NodeUID, b.InstanceID, b.PodUID) ||
		a.NodeUID == b.NodeUID || a.InstanceID == b.InstanceID || a.PodUID == b.PodUID {
		return fmt.Errorf("%w: require distinct writer identities", ErrDenied)
	}
	return nil
}

// Round trips through a journal can change a time's zone and strip its
// monotonic component. Compare the instant and every other field exactly.
func (r FenceRequest) canonical() FenceRequest {
	r.Decision.ExpiresAt = r.Decision.ExpiresAt.UTC()
	return r
}

func (r RecoveryRequest) canonical() RecoveryRequest {
	r.Decision.ExpiresAt = r.Decision.ExpiresAt.UTC()
	r.Proof = r.Proof.canonical()
	return r
}

func (p Proof) canonical() Proof {
	p.ExpiresAt = p.ExpiresAt.UTC()
	return p
}

func (d Decision) check(now time.Time) error {
	if !present(d.Ref) || d.Term == 0 || now.IsZero() || !now.Before(d.ExpiresAt) {
		return fmt.Errorf("%w: missing or expired decision", ErrDenied)
	}
	return nil
}

// Check compares a new command with the current, independently authenticated
// Fence decision. A provider must serialize this check with its ownership CAS.
func (r FenceRequest) Check(approved FenceRequest, now time.Time) error {
	if r.canonical() != approved.canonical() {
		return ErrConflict
	}
	if err := r.Operation.Validate(); err != nil {
		return err
	}
	return r.Decision.check(now)
}

// Check requires a complete, unexpired proof for the pinned operation.
// This local check cannot detect revocation without a fresh Observe call.
func (p Proof) Check(op Operation, now time.Time) error {
	if err := op.Validate(); err != nil {
		return err
	}
	if p.Operation != op || p.Epoch != op.PreviousEpoch+1 {
		return ErrConflict
	}
	if !present(p.Ref) || now.IsZero() || !now.Before(p.ExpiresAt) ||
		!p.SourceIsolated || !p.DataExclusive || !p.StateExclusive {
		return fmt.Errorf("%w: incomplete or expired fence", ErrDenied)
	}
	return nil
}

// CheckReset forbids new resets once either grant exists. The agent
// must separately verify its assignment, phase, plan and local sockets.
func (s Status) CheckReset(op Operation, now time.Time) error {
	if s.Recovery != nil || s.Standard != nil {
		return ErrConflict
	}
	return s.Proof.Check(op, now)
}

// CheckGrant validates a new grant against live provider state and the
// independently resolved journal decision. Never use the caller's request
// as the source of approval. Deduplicate committed operations before issuing
// new work, even when the original response was lost.
func (s Status) CheckGrant(request, approved RecoveryRequest, now time.Time) error {
	if request.canonical() != approved.canonical() || request.Proof.canonical() != s.Proof.canonical() {
		return ErrConflict
	}
	if err := s.CheckReset(approved.Proof.Operation, now); err != nil {
		return err
	}
	if !present(request.PlanDigest) {
		return fmt.Errorf("%w: missing reset plan", ErrDenied)
	}
	return request.Decision.check(now)
}

// CheckStart checks the observed grant on every recovery-only start. The
// storage admission point supplies the actual operation and authenticated
// writer. Authorization and access must be serialized with revocation.
func (s Status) CheckStart(op Operation, caller Writer, ref string, now time.Time) error {
	if err := s.Proof.Check(op, now); err != nil {
		return err
	}
	if s.Standard != nil {
		return ErrConflict
	}
	g := s.Recovery
	if g == nil || !present(ref) || caller != op.Successor || g.Ref != ref {
		return ErrDenied
	}
	if g.Request.Proof.canonical() != s.Proof.canonical() {
		return ErrConflict
	}
	if !present(g.Request.PlanDigest) || !now.Before(g.ExpiresAt) ||
		g.ExpiresAt.After(s.Proof.ExpiresAt) || g.ExpiresAt.After(g.Request.Decision.ExpiresAt) {
		return fmt.Errorf("%w: invalid recovery grant", ErrDenied)
	}
	return g.Request.Decision.check(now)
}
