package fencehost

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
	"github.com/Vicente-Cheng/Tundra/internal/recovery"
)

// The trusted site executable owns the physical exclusion and launch controls.
// Keep caller-controlled identifiers in JSON, never in a command line.
type request struct {
	Protocol, Action, Challenge string
	Epoch                       uint64
	Enrollment                  journal
	Checkpoint                  *recovery.Checkpoint
	Status                      fencing.Status
}

type evidence struct {
	Protocol, Action, Challenge                   string
	Epoch                                         uint64
	SourceInstance, DataID, StateID               string
	SourceIsolated, DataExclusive, StateExclusive bool
	Result, RunID                                 string
}

func (r request) verify(e evidence, now time.Time) error {
	op := r.Enrollment.Fence.Operation
	if e.Protocol != r.Protocol || e.Challenge != r.Challenge || e.Action != r.Action || e.Epoch != r.Epoch ||
		e.SourceInstance != op.Source.InstanceID || e.DataID != op.Data.VolumeID || e.StateID != op.State.VolumeID {
		return fencing.ErrConflict
	}
	if !now.Before(r.Enrollment.Fence.Decision.ExpiresAt) {
		return fencing.ErrDenied
	}
	if r.Action == "owner" {
		if e.Result != "enrolled" || e.RunID != "" {
			return fencing.ErrDenied
		}
		return nil
	}
	if !e.SourceIsolated || !e.DataExclusive || !e.StateExclusive {
		return fencing.ErrDenied
	}
	var result, run string
	switch r.Action {
	case "cut", "detached":
		result = "detached"
	case "reset":
		result = "reset"
	case "receipts":
		result = "verified"
	case "start", "attached":
		result, run = "running", r.Enrollment.RunID
		if r.Status.Standard == nil || r.Status.Standard.RunID != run || run == "" ||
			!now.Before(r.Status.Standard.Request.Decision.ExpiresAt) {
			return fencing.ErrDenied
		}
	default:
		return fencing.ErrDenied
	}
	if e.Result != result || e.RunID != run {
		return fencing.ErrDenied
	}
	return nil
}

// Bound a malfunctioning adapter's output without blocking its child process.
type responseBuffer struct{ data bytes.Buffer }

func (b *responseBuffer) Write(p []byte) (int, error) {
	if len(p) > 65536-b.data.Len() {
		return 0, errors.New("oversized adapter response")
	}
	return b.data.Write(p)
}

func (p *provider) invokeAdapter(ctx context.Context, dir *os.File, action string, op fencing.Operation) error {
	j := p.approved
	if err := j.Fence.Check(j.Fence, time.Now()); err != nil {
		return err
	}
	if op != j.Fence.Operation {
		return fencing.ErrConflict
	}
	deadline := j.Fence.Decision.ExpiresAt
	if g := p.state.Status.Standard; g != nil && g.Request.Decision.ExpiresAt.Before(deadline) {
		deadline = g.Request.Decision.ExpiresAt
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	epoch := op.PreviousEpoch + 1
	if action == "owner" {
		epoch = op.PreviousEpoch
	}
	var challenge [16]byte
	if _, err := rand.Read(challenge[:]); err != nil {
		return err
	}
	req := request{Protocol: "tundra.fencing/v1", Action: action, Challenge: fmt.Sprintf("%x", challenge),
		Epoch: epoch, Enrollment: j, Checkpoint: p.state.Coordinator, Status: p.state.Status}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	var out responseBuffer
	cmd := exec.CommandContext(ctx, p.site.adapter, action)
	cmd.ExtraFiles = []*os.File{dir, p.site.root}
	cmd.Stdin = bytes.NewReader(raw)
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 42 {
			return fencing.ErrDenied
		}
		return fmt.Errorf("adapter %s: %w", action, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var reply evidence
	decoder := json.NewDecoder(bytes.NewReader(out.data.Bytes()))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&reply) != nil || decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("%w: invalid %s evidence", fencing.ErrDenied, action)
	}
	return req.verify(reply, time.Now())
}
