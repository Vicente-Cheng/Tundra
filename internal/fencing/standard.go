package fencing

import (
	"errors"
	"time"
)

// StandardTransfer models one enrolled transfer after the Fence request.
// Persist the phase change and any returned intent together before dispatch.
// An intent is never a grant. Recheck authority and live evidence at execution.
type StandardTransfer struct {
	Operation  Operation
	PlanDigest string
	Deadline   time.Time

	Phase           StandardPhase
	LastCheck       time.Time
	ProofRef        string
	StartRef, RunID string
	Grace           *GraceSummary
	Reason          string
}

type StandardPhase string

const (
	AwaitFence     StandardPhase = "AwaitFence"
	AwaitResets    StandardPhase = "AwaitResets"
	AwaitStart     StandardPhase = "AwaitStart"
	VerifyService  StandardPhase = "VerifyService"
	Available      StandardPhase = "Available"
	ManualRequired StandardPhase = "ManualRequired"
)

// StandardIntent is emitted only on a transition. A lost response must be
// resolved by observation of the original request, never by replaying it.
type StandardIntent string

const (
	NoIntent             StandardIntent = ""
	RequestResets        StandardIntent = "RequestResets"
	RequestStandardStart StandardIntent = "RequestStandardStart"
)

// StandardView contains trusted, current observations for one frozen plan.
// The coordinator verifies membership, boot IDs and per-node receipts before
// reporting aggregate results. An absent receipt is pending. An ambiguous
// effect or a conflicting receipt is terminal.
type StandardView struct {
	Operation         Operation
	PlanDigest        string
	AdmissionClosed   bool
	BackendGone       bool
	ClientsPrepared   bool
	ResetsConfirmed   bool
	OldTransportsGone bool
	OutcomeUnknown    bool
	Start             *StandardRun
}

// StandardRun describes an independently authorized ordinary exporter start.
// RunID changes even on a container restart in the same Pod. A recovery-only
// Grant cannot supply this evidence. All observations must refer to this run.
type StandardRun struct {
	Writer               Writer
	StartRef, RunID      string
	ProofRef, PlanDigest string
	Grace                *GraceSummary // nil until the final report
	Serving              bool
	RoutesVerified       bool
	PostGraceIO          bool
	LockLossObserved     bool
}

// GraceSummary records server totals. No grant count can prove that every
// application recovered its locks, including when every client was notified.
type GraceSummary struct {
	Recorded, Notified, Granted, Refused int
}

func (t *StandardTransfer) stop(reason string) StandardIntent {
	t.Phase, t.Reason = ManualRequired, reason
	return NoIntent
}

// Advance evaluates one fresh Provider.Observe result. It performs no I/O.
// Available concludes this transfer only. It neither verifies individual locks
// nor authorizes a subsequent start, a reset or a return to the old writer.
func (t *StandardTransfer) Advance(v StandardView, s Status, observeErr error, now time.Time) StandardIntent {
	if t.Phase == ManualRequired || t.Phase == Available {
		return NoIntent
	}
	switch {
	case now.IsZero() || now.Before(t.LastCheck):
		return t.stop("invalid observation time")
	case !now.Before(t.Deadline):
		return t.stop("transfer deadline expired")
	case t.Operation.Validate() != nil || !present(t.PlanDigest) ||
		v.Operation != t.Operation || v.PlanDigest != t.PlanDigest:
		return t.stop("operation or client plan changed")
	case !v.AdmissionClosed:
		return t.stop("admission is open")
	case v.OutcomeUnknown:
		return t.stop("unresolved or conflicting effect")
	case v.Start != nil && t.Phase != AwaitStart && t.Phase != VerifyService:
		return t.stop("premature successor")
	case t.Phase == AwaitFence && v.ResetsConfirmed:
		return t.stop("unexpected reset receipts")
	}
	t.LastCheck = now
	switch {
	case t.Phase == AwaitFence && errors.Is(observeErr, ErrPending):
		return NoIntent
	case observeErr != nil || s.Proof.Check(t.Operation, now) != nil:
		return t.stop("fence unavailable or invalid")
	case s.Recovery != nil:
		return t.stop("conflicting recovery-only grant")
	}

	if t.Phase == AwaitFence {
		if !v.BackendGone || !v.ClientsPrepared {
			return NoIntent
		}
		t.ProofRef, t.Phase = s.Proof.Ref, AwaitResets
		return RequestResets
	}
	if t.ProofRef != s.Proof.Ref || !v.BackendGone || !v.ClientsPrepared {
		return t.stop("lost transfer prerequisites")
	}
	if !v.ResetsConfirmed || !v.OldTransportsGone {
		if t.Phase == AwaitResets {
			return NoIntent
		}
		return t.stop("lost reset evidence")
	}
	switch t.Phase {
	case AwaitResets:
		t.Phase = AwaitStart
		return RequestStandardStart
	case AwaitStart:
		if v.Start == nil {
			return NoIntent
		}
	case VerifyService:
		if v.Start == nil || v.Start.RunID != t.RunID || v.Start.StartRef != t.StartRef {
			return t.stop("successor stopped or restarted")
		}
	default:
		return t.stop("unknown transfer phase")
	}
	return t.verify(v.Start)
}

func (t *StandardTransfer) verify(run *StandardRun) StandardIntent {
	if run.Writer != t.Operation.Successor || run.ProofRef != t.ProofRef ||
		run.PlanDigest != t.PlanDigest || !present(run.StartRef, run.RunID) {
		return t.stop("unexpected successor")
	}
	t.Phase, t.StartRef, t.RunID = VerifyService, run.StartRef, run.RunID
	if run.LockLossObserved {
		return t.stop("lock loss observed")
	}
	g := run.Grace
	if t.Grace != nil && (g == nil || *g != *t.Grace) {
		return t.stop("grace report changed")
	}
	if g == nil {
		return NoIntent
	}
	if g.Recorded < 0 || g.Notified != g.Recorded || g.Granted < 0 || g.Refused != 0 {
		return t.stop("invalid or degraded grace report")
	}
	report := *g
	t.Grace = &report
	if run.Serving && run.RoutesVerified && run.PostGraceIO {
		t.Phase = Available
	}
	return NoIntent
}
