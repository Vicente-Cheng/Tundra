// Package recovery coordinates one Standard HA transfer. The adapter must
// serialize load, decision, durable commit and dispatch with leadership
// changes. A version detects stale work, it does not authenticate a leader.
package recovery

import (
	"math"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

type Version struct {
	OperationID    string
	Term, Revision uint64
}

// Checkpoint is the durable state of one attempt. Only the trusted coordinator
// writes it. Persist the entire value before exposing an intent or an effect.
type Checkpoint struct {
	Version        Version
	Transfer       fencing.StandardTransfer
	Intent         fencing.StandardIntent
	ResetsReserved bool
}

// Begin is only valid at initial enrollment. Never recreate a missing record
// on restart. The original fence decision establishes the first term.
func Begin(f fencing.FenceRequest, plan, spec string, now time.Time) (Checkpoint, error) {
	if err := f.Check(f, now); err != nil {
		return Checkpoint{}, err
	}
	t := fencing.StandardTransfer{Operation: f.Operation, PlanDigest: plan, SpecDigest: spec,
		Deadline: f.Decision.ExpiresAt, Phase: fencing.AwaitFence}
	return Checkpoint{Version: Version{f.Operation.ID, f.Decision.Term, 1}, Transfer: t}, nil
}

func (c Checkpoint) Check(v Version) error {
	if v != c.Version || v.OperationID != c.Transfer.Operation.ID || v.Term == 0 ||
		v.Revision == 0 || v.Revision == math.MaxUint64 ||
		c.Transfer.Phase == fencing.Available || c.Transfer.Phase == fencing.ManualRequired {
		return fencing.ErrConflict
	}
	return nil
}

// Elect is called by the trusted leadership adapter after reading the latest
// checkpoint. Never re-sign an earlier leader's approval. A reserved run can
// still be observed and verified by the next leader.
func (c *Checkpoint) Elect(v Version) error {
	if c.Check(v) != nil || v.Term == math.MaxUint64 {
		return fencing.ErrConflict
	}
	c.Version.Term++
	c.Version.Revision++
	return nil
}

// Advance consumes a fresh observation. Only verified receipts for the
// reserved batch can resolve a lost reset response.
func (c *Checkpoint) Advance(v Version, view fencing.StandardView, s fencing.Status, observeErr error, now time.Time) error {
	if err := c.Check(v); err != nil {
		return err
	}
	t := c.Transfer
	if !c.ResetsReserved && view.ResetsConfirmed {
		view.OutcomeUnknown = true
	}
	if a := t.Approval; a != nil && a.Decision.Term != v.Term && (s.Standard == nil || s.Standard.RunID == "") {
		view.OutcomeUnknown = true
	}
	intent := t.Advance(view, s, observeErr, now)
	if t.Phase == fencing.AwaitResets && !c.ResetsReserved {
		// Preserve the pending request across polls until its first reservation.
		intent = fencing.RequestResets
	}
	if intent == fencing.RequestStandardStart {
		end := t.Deadline
		if s.Proof.ExpiresAt.Before(end) {
			end = s.Proof.ExpiresAt
		}
		d := fencing.Decision{Ref: "start/" + t.Operation.ID, Term: v.Term, ExpiresAt: end}
		if err := t.ApproveStart(view, s, observeErr, d, now); err != nil {
			return err
		}
	}
	c.Version.Revision++
	c.Transfer, c.Intent = t, intent
	return nil
}

// ReserveResets consumes the one reset intent before contacting any client.
// After an interruption, only observation is allowed, even with a new term.
func (c *Checkpoint) ReserveResets(v Version, s fencing.Status, now time.Time) error {
	t := c.Transfer
	if c.Check(v) != nil || c.Intent != fencing.RequestResets || c.ResetsReserved ||
		t.Phase != fencing.AwaitResets || t.ProofRef != s.Proof.Ref ||
		now.Before(t.LastCheck) || !now.Before(t.Deadline) {
		return fencing.ErrConflict
	}
	if err := s.CheckReset(t.Operation, now); err != nil {
		return err
	}
	c.ResetsReserved, c.Intent = true, fencing.NoIntent
	c.Transfer.LastCheck = now
	c.Version.Revision++
	return nil
}

// CheckStart gates both issuance and admission. The provider independently
// validates the exact request, live proof, receipts and single-use reservation.
func (c Checkpoint) CheckStart(v Version) error {
	t := c.Transfer
	if c.Check(v) != nil || !c.ResetsReserved || t.Phase != fencing.AwaitStart ||
		t.Approval == nil || t.Approval.Decision.Term != v.Term {
		return fencing.ErrConflict
	}
	return nil
}
