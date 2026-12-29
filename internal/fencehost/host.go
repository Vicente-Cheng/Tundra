package fencehost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

const filename = "provider.json"

func read(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

// Detect accidental corruption of either side of the Standard HA transaction.
// The trusted state directory supplies access control and serialization.
func (r record) checksum() (string, error) {
	r.Checksum = ""
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(b)), nil
}

func (p *provider) save() error {
	if p.state.Coordinator != nil {
		sum, err := p.state.checksum()
		if err != nil {
			return err
		}
		p.state.Checksum = sum
	}
	return saveFile(p.dir, filename, p.state)
}

func saveFile(dir, name string, state any) error {
	tmp, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	err = json.NewEncoder(tmp).Encode(state)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (p *provider) invoke(ctx context.Context, action string, input []byte) error {
	var api fencing.Provider = p
	switch action {
	case "enroll", "observe":
		var op fencing.Operation
		if err := json.Unmarshal(input, &op); err != nil {
			return err
		}
		if action == "enroll" {
			return p.enroll(ctx, op)
		}
		status, err := api.Observe(ctx, op)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(status)
	case "fence":
		var r fencing.FenceRequest
		if err := json.Unmarshal(input, &r); err != nil {
			return err
		}
		return api.Fence(ctx, r)
	case "checkpoint", "elect", "reset-standard", "advance", "grant-standard", "admit-standard":
		return (standardProvider{p}).invokeStandard(ctx, action, input)
	case "grant":
		var r fencing.RecoveryRequest
		if err := json.Unmarshal(input, &r); err != nil {
			return err
		}
		return api.GrantRecovery(ctx, r)
	case "admit":
		var g fencing.Grant
		if err := json.Unmarshal(input, &g); err != nil {
			return err
		}
		return p.admit(ctx, g)
	default:
		return errors.New("unknown provider operation")
	}
}

// RunFixture supplies the lab hardware boundary to the same transaction engine.
func RunFixture(dir, id, action string, input []byte, hardware func(context.Context, *os.File, string, fencing.Operation) error) error {
	p := provider{dir: dir, standard: id == "e51", hook: hardware}
	return p.execute(action, input, id)
}

func (p *provider) execute(action string, input []byte, id string) error {
	dir, err := os.Open(p.dir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	p.hardware = func(ctx context.Context, action string, op fencing.Operation) error {
		return p.hook(ctx, dir, action, op)
	}
	supervised := action == supervise && p.site != nil
	if err := read(filepath.Join(p.dir, "journal.json"), &p.approved); err != nil {
		if supervised && errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Lstat(filepath.Join(p.dir, filename)); errors.Is(statErr, os.ErrNotExist) {
				return errWait
			}
		}
		return err
	}
	if (id != "" && p.approved.Fence.Operation.ProviderID != id) || p.standard != (p.approved.SpecDigest != "") {
		return fencing.ErrDenied
	}
	err = read(filepath.Join(p.dir, filename), &p.state)
	if supervised && errors.Is(err, os.ErrNotExist) {
		// checkOwner and loadCluster must both confirm a new enrollment.
		action = "enroll"
	}
	if action == "enroll" {
		if !errors.Is(err, os.ErrNotExist) {
			return errors.New("provider record already exists or is unreadable")
		}
	} else if err != nil {
		return err
	} else if p.standard {
		if err := p.restore(); err != nil {
			return err
		}
	} else if p.state.Coordinator != nil {
		return fencing.ErrConflict
	}
	if p.site != nil {
		if err := p.checkOwner(action); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if p.namespace != "" {
		if err := p.loadCluster(ctx, action); err != nil {
			return err
		}
	} else if p.approved.JournalUID != "" {
		return fencing.ErrDenied
	}
	if supervised {
		if action == "enroll" {
			return progress("enroll", p.enroll(ctx, p.approved.Fence.Operation))
		}
		return p.step(ctx)
	}
	return p.invoke(ctx, action, input)
}
