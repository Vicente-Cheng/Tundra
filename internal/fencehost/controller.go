package fencehost

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"reflect"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
	"github.com/Vicente-Cheng/Tundra/internal/recovery"
)

// The host keeps the hardware reservation on disk and takes transfer decisions
// only from the manager's journal. The adapter is the sole provider writer.
type clusterJournal struct {
	Metadata struct {
		UID, ResourceVersion string
		DeletionTimestamp    *string
	}
	Data map[string]string
}

func (p *provider) kubectl(ctx context.Context, verb string, args ...string) *exec.Cmd {
	name := "configmap/tundra-ha-" + p.approved.Fence.Operation.ExportUID
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"-n", p.namespace, verb, name}, args...)...)
	cmd.Stderr = os.Stderr
	return cmd
}

func (p *provider) loadCluster(ctx context.Context, action string) error {
	if action == "advance" {
		return fencing.ErrDenied
	}
	data, err := p.kubectl(ctx, "get", "-o", "json").Output()
	if err != nil {
		return err
	}
	var j clusterJournal
	if err := json.Unmarshal(data, &j); err != nil {
		return err
	}
	meta := j.Metadata
	if meta.UID == "" || meta.UID != p.approved.JournalUID || meta.ResourceVersion == "" || meta.DeletionTimestamp != nil {
		return fencing.ErrConflict
	}
	p.journalVersion = meta.ResourceVersion
	if raw, pending := j.Data["observation.json"]; pending {
		if action == supervise {
			var obs observation
			if json.Unmarshal([]byte(raw), &obs) == nil && obs.Version == p.state.Coordinator.Version && obs.fresh() {
				return errWait
			}
		}
		return fencing.ErrConflict
	}
	raw, exists := j.Data["checkpoint.json"]
	if action == "enroll" {
		if exists {
			return fencing.ErrConflict
		}
		return nil
	}
	var next recovery.Checkpoint
	if err := json.Unmarshal([]byte(raw), &next); err != nil {
		return err
	}
	current := p.state.Coordinator
	if reflect.DeepEqual(*current, next) {
		return nil
	}
	if err := acceptDecision(*current, next); err != nil {
		return err
	}
	*current = next
	return p.save()
}

// The manager may advance one revision. Only this adapter can change term
// or reserve a reset. Never import these effects from a controller reply.
func acceptDecision(old, next recovery.Checkpoint) error {
	v := old.Version
	if err := old.Check(v); err != nil {
		return err
	}
	v.Revision++
	a, b := old.Transfer, next.Transfer
	if next.Version != v || old.ResetsReserved != next.ResetsReserved ||
		a.Operation != b.Operation || a.PlanDigest != b.PlanDigest || a.SpecDigest != b.SpecDigest ||
		!a.Deadline.Equal(b.Deadline) || b.LastCheck.IsZero() || b.LastCheck.Before(a.LastCheck) ||
		(a.ProofRef != "" && a.ProofRef != b.ProofRef) || (a.Approval != nil && !reflect.DeepEqual(a.Approval, b.Approval)) ||
		(a.StartRef != "" && a.StartRef != b.StartRef) || (a.RunID != "" && a.RunID != b.RunID) {
		return fencing.ErrConflict
	}
	switch a.Phase {
	case fencing.AwaitFence:
		if b.Phase == fencing.AwaitResets && next.Intent == fencing.RequestResets && b.Approval == nil {
			return nil
		}
	case fencing.AwaitResets:
		if old.ResetsReserved && b.Phase == fencing.AwaitStart && next.Intent == fencing.RequestStandardStart &&
			b.Approval != nil && b.Approval.Decision.Term == v.Term {
			return nil
		}
	case fencing.AwaitStart:
		if (b.Phase == fencing.AwaitStart || b.Phase == fencing.VerifyService) && next.Intent == fencing.NoIntent {
			return nil
		}
	case fencing.VerifyService:
		if b.Phase == fencing.Available && next.Intent == fencing.NoIntent {
			return nil
		}
	}
	return fencing.ErrDenied
}

// Publish only Begin, ReserveResets and Elect. Persist locally first. Any
// conflict stops the host before dispatch, with no automatic repair or retry.
func (p *provider) commitProviderStep(ctx context.Context) error {
	if err := p.save(); err != nil {
		return err
	}
	if p.journalVersion == "" {
		return nil
	}
	checkpoint, err := json.Marshal(p.state.Coordinator)
	if err != nil {
		return err
	}
	return p.patchJournal(ctx, map[string]any{"checkpoint.json": string(checkpoint), "serving.json": nil})
}

func (p *provider) patchJournal(ctx context.Context, data map[string]any) error {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"uid": p.approved.JournalUID, "resourceVersion": p.journalVersion},
		"data":     data,
	})
	if err != nil {
		return err
	}
	return p.kubectl(ctx, "patch", "--type=merge", "-p", string(patch)).Run()
}
