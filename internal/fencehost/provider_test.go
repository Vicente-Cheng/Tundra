package fencehost

import (
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

type lab struct {
	provider
	calls map[string]int
	fail  string
}

var errHardware = errors.New("infrastructure unavailable")

func setup(t *testing.T) *lab {
	t.Helper()
	return setupLab(t, "e48")
}

func setupLab(t *testing.T, id string) *lab {
	t.Helper()
	op := fencing.Operation{
		ProviderID: id, ClusterID: "cluster", ID: "transfer", ExportUID: "export", Generation: 1,
		ServiceUID: "service", ClusterIP: netip.MustParseAddr("10.43.1.1"), ExportPath: "/data", HandleKeyDigest: "digest",
		Data: fencing.Volume{ClaimUID: "data", VolumeID: "1"}, State: fencing.Volume{ClaimUID: "state", VolumeID: "2"},
		Source: fencing.Writer{NodeUID: "a", InstanceID: "vm-a", PodUID: "writer"}, SourceIP: netip.MustParseAddr("10.42.1.1"),
		Successor: fencing.Writer{NodeUID: "b", InstanceID: "vm-b", PodUID: "probe"}, PreviousEpoch: 1,
	}
	l := &lab{calls: map[string]int{}}
	l.dir = t.TempDir()
	l.standard = id == "e51"
	l.approved.Fence = fencing.FenceRequest{Operation: op, Decision: fencing.Decision{Ref: "hold", Term: 1, ExpiresAt: time.Now().Add(time.Minute)}}
	if id == "e51" {
		l.approved.RunID = "launch"
		l.approved.PlanDigest = "both-clients"
		l.approved.SpecDigest = "sha256:" + strings.Repeat("a", 64)
	}
	l.hardware = func(_ context.Context, action string, got fencing.Operation) error {
		if got != op {
			t.Fatal("hardware received a different operation")
		}
		l.calls[action]++
		if l.fail == action {
			return errHardware
		}
		return nil
	}
	must(t, l.enroll(t.Context(), op))
	return l
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (l *lab) restart(t *testing.T) {
	t.Helper()
	l.state = record{}
	must(t, read(filepath.Join(l.dir, filename), &l.state))
}

func (l *lab) isolate(t *testing.T) fencing.RecoveryRequest {
	t.Helper()
	f := l.approved.Fence
	l.restart(t)
	must(t, l.Fence(t.Context(), f))
	l.restart(t)
	must(t, l.Fence(t.Context(), f))
	s, err := l.Observe(t.Context(), f.Operation)
	must(t, err)
	must(t, s.CheckReset(f.Operation, time.Now()))
	return fencing.RecoveryRequest{Proof: s.Proof, PlanDigest: "both-clients",
		Decision: fencing.Decision{Ref: "reset", Term: 2, ExpiresAt: time.Now().Add(time.Hour)}}
}

func TestRestart(t *testing.T) {
	ctx := t.Context()
	l := setup(t)
	r := l.isolate(t)
	if !errors.Is(l.GrantRecovery(ctx, r), fencing.ErrConflict) {
		t.Fatal("granted without a decision")
	}
	l.approved.Recovery = &r
	stale := r
	stale.Decision.Term--
	if !errors.Is(l.GrantRecovery(ctx, stale), fencing.ErrConflict) {
		t.Fatal("accepted stale term")
	}
	l.fail = "receipts"
	if !errors.Is(l.GrantRecovery(ctx, r), errHardware) {
		t.Fatal("ignored missing receipts")
	}
	l.restart(t)
	l.fail = ""
	must(t, l.GrantRecovery(ctx, r))
	g := *l.state.Status.Recovery
	if !g.ExpiresAt.Equal(r.Proof.ExpiresAt) {
		t.Fatal("grant outlives proof")
	}
	l.restart(t)
	must(t, l.GrantRecovery(ctx, r))
	wrong := g
	wrong.Ref = "other"
	if !errors.Is(l.admit(ctx, wrong), fencing.ErrConflict) {
		t.Fatal("accepted wrong reference")
	}
	l.approved.Recovery = nil
	if !errors.Is(l.admit(ctx, g), fencing.ErrConflict) {
		t.Fatal("used revoked decision")
	}
	l.approved.Recovery = &r
	must(t, l.admit(ctx, g))
	l.restart(t)
	must(t, l.admit(ctx, g))
	if l.calls["cut"] != 1 || l.calls["attach"] != 1 || l.calls["receipts"] != 2 {
		t.Fatalf("unexpected effects: %v", l.calls)
	}
	l.fail = "attached"
	s, err := l.Observe(ctx, r.Proof.Operation)
	if !errors.Is(err, errHardware) || s != (fencing.Status{}) {
		t.Fatal("returned cached evidence")
	}
}

func TestUncertainEffect(t *testing.T) {
	for _, step := range []string{"cut", "attach"} {
		t.Run(step, func(t *testing.T) {
			l := setup(t)
			ctx := t.Context()
			f := l.approved.Fence
			act := func() error { return l.Fence(ctx, f) }
			if step == "attach" {
				r := l.isolate(t)
				l.approved.Recovery = &r
				must(t, l.GrantRecovery(ctx, r))
				g := *l.state.Status.Recovery
				act = func() error { return l.admit(ctx, g) }
			}
			l.fail = step
			if !errors.Is(act(), errHardware) {
				t.Fatal("expected interrupted operation")
			}
			l.restart(t)
			l.fail = ""
			if !errors.Is(act(), fencing.ErrPending) || l.calls[step] != 1 {
				t.Fatal("replayed uncertain effect")
			}
			if _, err := l.Observe(ctx, f.Operation); !errors.Is(err, fencing.ErrPending) {
				t.Fatal("expected pending")
			}
		})
	}
}
