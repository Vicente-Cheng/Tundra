package fencehost

import (
	"errors"
	"strings"
	"testing"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

func TestStandardProvider(t *testing.T) {
	for _, fail := range []string{"", "start"} {
		t.Run("interrupt-"+fail, func(t *testing.T) {
			ctx := t.Context()
			l := setupLab(t, "e51")
			p := standardProvider{&l.provider}
			r := l.isolate(t)
			op := r.Proof.Operation
			r.Decision.ExpiresAt = r.Proof.ExpiresAt
			a := fencing.StandardRequest{Proof: r.Proof, PlanDigest: r.PlanDigest, SpecDigest: "sha256:" + strings.Repeat("a", 64), Decision: r.Decision}
			if !errors.Is(p.GrantStandard(ctx, a), fencing.ErrConflict) {
				t.Fatal("grant without journal")
			}
			l.approved.Transfer = &fencing.StandardTransfer{Operation: op, Phase: fencing.AwaitStart, ProofRef: a.Proof.Ref,
				PlanDigest: a.PlanDigest, SpecDigest: a.SpecDigest, Deadline: a.Decision.ExpiresAt, Approval: &a}
			l.approved.RunID = "launch"
			l.fail = "receipts"
			if !errors.Is(p.GrantStandard(ctx, a), errHardware) {
				t.Fatal("missing receipt")
			}
			l.restart(t)
			l.fail = ""
			must(t, p.GrantStandard(ctx, a))
			l.restart(t)
			must(t, p.GrantStandard(ctx, a))
			s, err := p.Observe(ctx, op)
			must(t, err)
			if s.Standard == nil || s.Standard.RunID != "" || s.Recovery != nil {
				t.Fatal("unexpected grant")
			}
			start := fencing.StandardStart{Operation: op, Writer: op.Successor, SpecDigest: a.SpecDigest, Ref: s.Standard.Ref, RunID: "launch"}
			l.approved.Transfer.StartRef = start.Ref
			wrong := start
			wrong.SpecDigest = "changed"
			if !errors.Is(p.AdmitStandard(ctx, wrong), fencing.ErrConflict) {
				t.Fatal("accepted substituted workload")
			}
			l.fail = fail
			err = p.AdmitStandard(ctx, start)
			l.restart(t)
			if fail == "" {
				must(t, err)
				if !errors.Is(p.AdmitStandard(ctx, start), fencing.ErrConflict) {
					t.Fatal("duplicate start")
				}
				s, err = p.Observe(ctx, op)
				must(t, err)
				if s.Standard.RunID != start.RunID {
					t.Fatal("lost reservation")
				}
			} else if !errors.Is(err, errHardware) || !errors.Is(p.AdmitStandard(ctx, start), fencing.ErrPending) {
				t.Fatal("retried uncertain startup")
			}
			if l.calls["start"] != 1 || l.calls["attach"] != 0 {
				t.Fatal(l.calls)
			}
		})
	}
}
