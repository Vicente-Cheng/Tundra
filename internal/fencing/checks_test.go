package fencing

import (
	"errors"
	"math"
	"net/netip"
	"testing"
	"time"
)

var now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func operation() Operation {
	return Operation{
		ID: "move-1", ProviderID: "lab", ClusterID: "cluster", ExportUID: "export", Generation: 3,
		ServiceUID: "service", ClusterIP: netip.MustParseAddr("10.43.1.1"), ExportPath: "/data",
		HandleKeyDigest: "digest", Data: Volume{"claim-1", "disk-1"}, State: Volume{"claim-2", "disk-2"},
		Source: Writer{"node-a", "vm-a", "pod-a"}, SourceIP: netip.MustParseAddr("10.42.1.2"),
		Successor: Writer{"node-b", "vm-b", "pod-b"}, PreviousEpoch: 7,
	}
}

func recovery() RecoveryRequest {
	return RecoveryRequest{
		Proof: Proof{Operation: operation(), Epoch: 8, Ref: "proof-8", ExpiresAt: now.Add(time.Minute),
			SourceIsolated: true, DataExclusive: true, StateExclusive: true},
		PlanDigest: "mounts", Decision: Decision{"reset-complete", 9, now.Add(30 * time.Second)},
	}
}

func TestOperation(t *testing.T) {
	for name, change := range map[string]func(*Operation){
		"missing provider":    func(o *Operation) { o.ProviderID = "" },
		"unknown generation":  func(o *Operation) { o.Generation = 0 },
		"missing epoch":       func(o *Operation) { o.PreviousEpoch = 0 },
		"epoch overflow":      func(o *Operation) { o.PreviousEpoch = math.MaxUint64 },
		"shared claim":        func(o *Operation) { o.State.ClaimUID = o.Data.ClaimUID },
		"shared disk":         func(o *Operation) { o.State.VolumeID = o.Data.VolumeID },
		"same instance":       func(o *Operation) { o.Successor.InstanceID = o.Source.InstanceID },
		"unknown instance":    func(o *Operation) { o.Source.InstanceID = " " },
		"same pod":            func(o *Operation) { o.Successor.PodUID = o.Source.PodUID },
		"same node":           func(o *Operation) { o.Successor.NodeUID = o.Source.NodeUID },
		"unspecified address": func(o *Operation) { o.ClusterIP = netip.IPv4Unspecified() },
		"wrong family":        func(o *Operation) { o.SourceIP = netip.MustParseAddr("2001:db8::1") },
		"unclean path":        func(o *Operation) { o.ExportPath = "/old/../data" },
	} {
		t.Run(name, func(t *testing.T) {
			op := operation()
			change(&op)
			if err := op.Validate(); !errors.Is(err, ErrDenied) {
				t.Fatalf("invalid operation: %v", err)
			}
		})
	}
}

func TestFenceProof(t *testing.T) {
	for name, change := range map[string]func(*Proof){
		"old server reachable": func(p *Proof) { p.SourceIsolated = false },
		"data still writable":  func(p *Proof) { p.DataExclusive = false },
		"state still writable": func(p *Proof) { p.StateExclusive = false },
		"missing reference":    func(p *Proof) { p.Ref = "" },
		"expired":              func(p *Proof) { p.ExpiresAt = now },
		"old epoch":            func(p *Proof) { p.Epoch-- },
		"unexpected epoch":     func(p *Proof) { p.Epoch++ },
		"other cluster":        func(p *Proof) { p.Operation.ClusterID = "other" },
		"recreated export":     func(p *Proof) { p.Operation.ExportUID = "replacement" },
		"replaced storage":     func(p *Proof) { p.Operation.State.VolumeID = "new" },
		"changed target":       func(p *Proof) { p.Operation.Successor.PodUID = "new" },
	} {
		t.Run(name, func(t *testing.T) {
			r := recovery()
			change(&r.Proof)
			s := Status{Proof: r.Proof}
			if err := s.CheckReset(operation(), now); err == nil {
				t.Fatal("accepted invalid fence")
			}
		})
	}
}

func TestGrantChecks(t *testing.T) {
	r := recovery()
	s := Status{Proof: r.Proof}
	if err := s.CheckGrant(r, r, time.Time{}); !errors.Is(err, ErrDenied) {
		t.Fatalf("missing clock: %v", err)
	}
	for name, change := range map[string]func(*RecoveryRequest){
		"old term":       func(r *RecoveryRequest) { r.Decision.Term-- },
		"late deadline":  func(r *RecoveryRequest) { r.Decision.ExpiresAt = r.Proof.ExpiresAt },
		"other decision": func(r *RecoveryRequest) { r.Decision.Ref = "fence" },
		"other plan":     func(r *RecoveryRequest) { r.PlanDigest = "different" },
		"other proof":    func(r *RecoveryRequest) { r.Proof.Ref = "different" },
	} {
		t.Run(name, func(t *testing.T) {
			request := r
			change(&request)
			if err := s.CheckGrant(request, r, now); !errors.Is(err, ErrConflict) {
				t.Fatalf("mismatched decision: %v", err)
			}
		})
	}
	r.PlanDigest = ""
	if err := s.CheckGrant(r, r, now); !errors.Is(err, ErrDenied) {
		t.Fatalf("missing plan: %v", err)
	}
}

func TestRestrictedStart(t *testing.T) {
	r := recovery()
	op := operation()
	s := Status{Proof: r.Proof}
	if s.CheckStart(op, op.Successor, "grant", now) == nil {
		t.Fatal("proof alone allowed startup")
	}
	s.Recovery = &Grant{Ref: "grant", Request: r, ExpiresAt: now.Add(time.Second)}
	if err := s.CheckStart(op, op.Successor, "grant", now); err != nil {
		t.Fatal(err)
	}
	if s.CheckReset(op, now) == nil || s.CheckGrant(r, r, now) == nil {
		t.Fatal("authorized new work after grant")
	}
	if s.CheckStart(op, op.Source, "grant", now) == nil ||
		s.CheckStart(op, op.Successor, "other", now) == nil ||
		s.CheckStart(op, op.Successor, "grant", s.Recovery.ExpiresAt) == nil {
		t.Fatal("accepted old writer, wrong reference or expired grant")
	}
	s.Recovery.ExpiresAt = r.Decision.ExpiresAt.Add(time.Second)
	if s.CheckStart(op, op.Successor, "grant", now) == nil {
		t.Fatal("grant outlived decision")
	}
	s.Recovery.ExpiresAt = r.Decision.ExpiresAt
	s.Proof.Ref = "reissued"
	if s.CheckStart(op, op.Successor, "grant", now) == nil {
		t.Fatal("reused old grant with new proof")
	}
}

func TestStartRevalidatesAuthority(t *testing.T) {
	r := recovery()
	op := r.Proof.Operation
	s := Status{Proof: r.Proof, Recovery: &Grant{Ref: "grant", Request: r, ExpiresAt: r.Decision.ExpiresAt}}
	// A provider advances its durable epoch while a start is queued.
	s.Proof.Epoch++
	if err := s.CheckStart(op, op.Successor, "grant", now); !errors.Is(err, ErrConflict) {
		t.Fatalf("old epoch allowed startup: %v", err)
	}
	s.Proof = r.Proof
	s.Proof.SourceIsolated = false
	if err := s.CheckStart(op, op.Successor, "grant", now); !errors.Is(err, ErrDenied) {
		t.Fatalf("lost isolation allowed startup: %v", err)
	}
}

func TestInvalidPinsAtEveryBoundary(t *testing.T) {
	r := recovery()
	r.Proof.Operation.Data = r.Proof.Operation.State
	f := FenceRequest{r.Proof.Operation, r.Decision}
	if err := f.Check(f, now); !errors.Is(err, ErrDenied) {
		t.Fatalf("invalid fence request: %v", err)
	}
	s := Status{Proof: r.Proof}
	if err := s.CheckGrant(r, r, now); !errors.Is(err, ErrDenied) {
		t.Fatalf("invalid grant request: %v", err)
	}
}

func TestJournalTimeZones(t *testing.T) {
	r := recovery()
	s := Status{Proof: r.Proof}
	delivered := r
	zone := time.FixedZone("UTC+8", 8*60*60)
	delivered.Decision.ExpiresAt = r.Decision.ExpiresAt.In(zone)
	delivered.Proof.ExpiresAt = r.Proof.ExpiresAt.In(zone)
	if err := s.CheckGrant(delivered, r, now); err != nil {
		t.Fatal(err)
	}
}
