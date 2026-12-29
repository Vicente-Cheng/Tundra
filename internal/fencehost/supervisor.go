package fencehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
	"github.com/Vicente-Cheng/Tundra/internal/recovery"
)

const supervise = "supervise"

var errWait = errors.New("waiting for the next transfer step")

// Supervise waits for site authorization and drives one transfer to Available.
// Stop between transactions. Interrupting an adapter may leave an unknown effect.
func Supervise(ctx context.Context, dir, adapter, namespace string) error {
	return withAuthority(dir, adapter, namespace, func() error {
		log.Print("Watching for an authorized Standard HA transfer")
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			err := runLocked(dir, adapter, namespace, supervise, nil)
			if !errors.Is(err, errWait) {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
	})
}

func progress(step string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", step, err)
	}
	log.Printf("Committed %s", step)
	return errWait
}

// Execute at most one provider transaction under both locks. Reconstruct the
// next step from durable records each time, including after a process crash.
func (p *provider) step(ctx context.Context) error {
	c := p.state.Coordinator
	t := c.Transfer
	if p.state.InFlight != "" {
		return fencing.ErrPending
	}
	if t.Phase == fencing.Available {
		if !p.state.Attached || t.RunID != p.approved.RunID || t.Grace == nil {
			return fencing.ErrConflict
		}
		log.Print("Manager confirmed Available")
		return nil
	}
	if err := c.Check(c.Version); err != nil {
		return err
	}
	sp := standardProvider{p}
	switch t.Phase {
	case fencing.AwaitFence:
		// The site must confirm admission closure before the first cut.
		return p.report(ctx)
	case fencing.AwaitResets:
		if !c.ResetsReserved {
			return progress("reset batch", sp.coordinate(ctx, "reset-standard", command{Version: c.Version}))
		}
	case fencing.AwaitStart:
		if err := c.CheckStart(c.Version); err != nil {
			return err
		}
		if p.state.Status.Standard == nil {
			if c.Intent != fencing.RequestStandardStart || t.StartRef != "" {
				return fencing.ErrConflict
			}
			return progress("grant", sp.GrantStandard(ctx, *t.Approval))
		}
		if t.StartRef != "" && !p.state.Attached {
			start := fencing.StandardStart{Operation: t.Operation, Writer: t.Operation.Successor,
				Ref: t.StartRef, RunID: p.approved.RunID, SpecDigest: t.SpecDigest}
			return progress("start", sp.AdmitStandard(ctx, start))
		}
	case fencing.VerifyService:
		if !p.state.Attached || t.RunID != p.approved.RunID {
			return fencing.ErrConflict
		}
	default:
		return fencing.ErrConflict
	}
	return p.report(ctx)
}

// The site supplies independent facts, never a command, approval or provider
// status. Preserve its observation time even if live verification takes time.
type siteReport struct {
	Version    recovery.Version
	ObservedAt time.Time
	View       fencing.StandardView
}

type observation struct {
	siteReport
	Status fencing.Status
}

func (r siteReport) fresh() bool {
	age := time.Since(r.ObservedAt)
	return age >= 0 && age < 30*time.Second
}

func (p *provider) report(ctx context.Context) error {
	c := p.state.Coordinator
	t := c.Transfer
	var r siteReport
	if err := read(filepath.Join(p.dir, "evidence.json"), &r); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errWait
		}
		return err
	}
	v := r.View
	if v.Operation != t.Operation || v.PlanDigest != t.PlanDigest || v.SpecDigest != t.SpecDigest ||
		r.Version.OperationID != c.Version.OperationID || r.Version.Term != c.Version.Term {
		return fencing.ErrConflict
	}
	if r.Version.Revision < c.Version.Revision {
		return errWait
	}
	if r.Version != c.Version || !r.fresh() || !v.AdmissionClosed ||
		v.OutcomeUnknown || v.ResetsConfirmed != c.ResetsReserved || v.OldTransportsGone != c.ResetsReserved ||
		(v.Start != nil) != p.state.Attached {
		return fencing.ErrDenied
	}
	if t.Phase == fencing.AwaitFence {
		if p.state.Fence == nil {
			if v.BackendGone || v.ClientsPrepared {
				return fencing.ErrDenied
			}
			return progress("fence", p.Fence(ctx, p.approved.Fence))
		}
		if !v.BackendGone && !v.ClientsPrepared {
			return errWait
		}
	}
	if !v.BackendGone || !v.ClientsPrepared {
		return fencing.ErrDenied
	}
	s, err := p.Observe(ctx, t.Operation)
	if err != nil {
		return err
	}
	if t.Phase == fencing.AwaitResets {
		if err := p.hardware(ctx, "receipts", t.Operation); err != nil {
			return err
		}
	}
	if !r.fresh() {
		return fencing.ErrDenied
	}
	data, err := json.Marshal(observation{r, s})
	if err != nil {
		return err
	}
	return progress(fmt.Sprintf("observation for %s revision %d", t.Phase, c.Version.Revision),
		p.patchJournal(ctx, map[string]any{"observation.json": string(data)}))
}
