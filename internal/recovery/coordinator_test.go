package recovery

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

var now = time.Unix(1000, 0).UTC()

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func prepared(t *testing.T) (Checkpoint, fencing.StandardView, fencing.Status) {
	t.Helper()
	op := fencing.Operation{
		ProviderID: "lab", ClusterID: "c", ID: "attempt", ExportUID: "export", Generation: 1,
		ServiceUID: "svc", ClusterIP: netip.MustParseAddr("10.0.0.1"), ExportPath: "/data", HandleKeyDigest: "key",
		Data: fencing.Volume{ClaimUID: "data", VolumeID: "1"}, State: fencing.Volume{ClaimUID: "state", VolumeID: "2"},
		Source: fencing.Writer{NodeUID: "a", InstanceID: "vm-a", PodUID: "old"}, SourceIP: netip.MustParseAddr("10.0.0.2"),
		Successor: fencing.Writer{NodeUID: "b", InstanceID: "vm-b", PodUID: "new"}, PreviousEpoch: 4,
	}
	f := fencing.FenceRequest{Operation: op, Decision: fencing.Decision{Ref: "hold", Term: 7, ExpiresAt: now.Add(time.Minute)}}
	view := fencing.StandardView{Operation: op, PlanDigest: "clients", SpecDigest: "sha256:" + strings.Repeat("a", 64),
		AdmissionClosed: true, BackendGone: true, ClientsPrepared: true}
	s := fencing.Status{Proof: fencing.Proof{Operation: op, Epoch: 5, Ref: "fenced", ExpiresAt: now.Add(30 * time.Second),
		SourceIsolated: true, DataExclusive: true, StateExclusive: true}}
	c, err := Begin(f, view.PlanDigest, view.SpecDigest, now)
	must(t, err)
	must(t, c.Advance(c.Version, view, s, nil, now))
	if c.Intent != fencing.RequestResets {
		t.Fatal(c.Transfer)
	}
	return c, view, s
}

func TestResume(t *testing.T) {
	c, view, s := prepared(t)
	first := c.Version
	must(t, c.Advance(first, view, s, nil, now))
	if c.ReserveResets(first, s, now) == nil {
		t.Fatal("accepted stale revision")
	}
	must(t, c.ReserveResets(c.Version, s, now))
	old := c.Version
	must(t, c.Elect(old))
	stale := c.Version
	stale.Term--
	other := c.Version
	other.OperationID = "other"
	for _, v := range []Version{old, stale, other} {
		if c.Elect(v) == nil || c.Advance(v, view, s, nil, now) == nil {
			t.Fatal("accepted stale writer")
		}
	}
	must(t, c.Advance(c.Version, view, s, nil, now))
	if c.Intent != fencing.NoIntent || c.ReserveResets(c.Version, s, now) == nil {
		t.Fatal("reset repeated")
	}
	view.ResetsConfirmed, view.OldTransportsGone = true, true
	must(t, c.Advance(c.Version, view, s, nil, now))
	a := c.Transfer.Approval
	must(t, c.CheckStart(c.Version))
	if c.Intent != fencing.RequestStandardStart || a.Decision.Term != 8 || !a.Decision.ExpiresAt.Equal(s.Proof.ExpiresAt) {
		t.Fatal("approval does not match leadership or proof")
	}
	must(t, s.IssueStandard(*a, *a, "grant", now))
	launch := fencing.StandardStart{Operation: view.Operation, Writer: view.Operation.Successor, Ref: "grant", RunID: "run", SpecDigest: view.SpecDigest}
	must(t, s.ReserveStandard(launch, *a, now))
	must(t, c.Elect(c.Version))
	if !errors.Is(c.CheckStart(c.Version), fencing.ErrConflict) {
		t.Fatal("old grant usable by new leader")
	}
	must(t, c.Advance(c.Version, view, s, nil, now))
	if c.Transfer.RunID != "run" || c.Transfer.Approval.Decision.Term != 8 || c.Intent != "" {
		t.Fatal("lost or replaced reservation")
	}
}

func TestStop(t *testing.T) {
	for _, reason := range []string{"unrequested receipts", "unknown effect", "deadline", "abandoned approval"} {
		t.Run(reason, func(t *testing.T) {
			c, view, s := prepared(t)
			at := now
			if reason != "unrequested receipts" {
				must(t, c.ReserveResets(c.Version, s, now))
			}
			switch reason {
			case "unknown effect":
				view.OutcomeUnknown = true
			case "deadline":
				at = c.Transfer.Deadline
			default:
				view.ResetsConfirmed, view.OldTransportsGone = true, true
			}
			if reason == "abandoned approval" {
				must(t, c.Advance(c.Version, view, s, nil, at))
			}
			must(t, c.Elect(c.Version))
			must(t, c.Advance(c.Version, view, s, nil, at))
			if c.Transfer.Phase != fencing.ManualRequired || c.Intent != "" || c.CheckStart(c.Version) == nil || c.Elect(c.Version) == nil {
				t.Fatal(c.Transfer)
			}
		})
	}
}
