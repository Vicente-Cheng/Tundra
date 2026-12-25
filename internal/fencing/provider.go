// Package fencing defines the infrastructure boundary for fenced NFS recovery.
// It has no default provider. Only a trusted adapter can verify infrastructure
// state, authenticate decisions and enforce exclusion at the point of use.
package fencing

import (
	"context"
	"errors"
	"net/netip"
	"time"
)

var (
	// ErrPending means the provider knows the operation but lacks complete evidence.
	ErrPending = errors.New("fencing evidence pending")
	// ErrConflict identifies stale or conflicting ownership or authorization.
	ErrConflict = errors.New("fencing conflict")
	// ErrDenied includes invalid, expired, unsupported and incomplete requests.
	ErrDenied = errors.New("fencing denied")
)

// Provider serializes ownership changes for both backing volumes. The provider
// must authenticate callers and independently resolve each decision against
// the current recovery journal. A successful command only acknowledges receipt.
// Observe is the sole source of current evidence, including after a timeout.
type Provider interface {
	// Fence compares the enrolled owner and epoch, reserves the next epoch,
	// and excludes the source from clients and both volumes across reboot.
	// It must not release either volume to the successor.
	Fence(context.Context, FenceRequest) error

	// Observe reads live evidence for exactly one operation without side effects.
	// An error invalidates the entire result. Never fall back to cached proof.
	Observe(context.Context, Operation) (Status, error)

	// GrantRecovery permits only the pinned successor to start in recovery
	// mode. The provider must recheck the fence and journal at commit time.
	GrantRecovery(context.Context, RecoveryRequest) error
}

// Writer identifies one Pod on one infrastructure instance. Node names and
// provider display names may be reused and are insufficient for fencing.
type Writer struct {
	NodeUID, InstanceID, PodUID string
}

// Volume binds a claim to its immutable provider-scoped backing identity.
type Volume struct {
	ClaimUID, VolumeID string
}

// Operation is frozen before fencing. PreviousEpoch is the nonzero generation
// of the enrolled writer, read from provider-owned state before the outage.
type Operation struct {
	ProviderID, ClusterID, ID   string
	ExportUID                   string
	Generation                  int64
	ServiceUID                  string
	ClusterIP                   netip.Addr
	ExportPath, HandleKeyDigest string
	Data, State                 Volume
	Source, Successor           Writer
	SourceIP                    netip.Addr
	PreviousEpoch               uint64
}

// Decision points at an immutable journal entry. Ref is an identifier, never
// a bearer credential. Term belongs to the coordinator, not the provider.
type Decision struct {
	Ref       string
	Term      uint64
	ExpiresAt time.Time
}

// FenceRequest references a committed decision to isolate the old writer.
type FenceRequest struct {
	Operation Operation
	Decision  Decision
}

// Proof records the provider's current exclusion guarantees. Exclusivity
// includes preventing an old instance from reacquiring either volume.
type Proof struct {
	Operation      Operation
	Epoch          uint64
	Ref            string
	ExpiresAt      time.Time
	SourceIsolated bool
	DataExclusive  bool
	StateExclusive bool
}

// RecoveryRequest references a separate committed decision made after every
// reset receipt and the final check for surviving transports.
type RecoveryRequest struct {
	Proof      Proof
	PlanDigest string
	Decision   Decision
}

// Grant is limited to recovery mode. No grant permits normal service or
// authorizes a transfer back to the original writer.
type Grant struct {
	Ref       string
	Request   RecoveryRequest
	ExpiresAt time.Time
}

// Status is an authoritative observation. Recovery is nil until the provider
// commits the grant. A missing grant never means that A can resume service.
type Status struct {
	Proof    Proof
	Recovery *Grant
}
