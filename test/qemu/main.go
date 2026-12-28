package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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

// Detect accidental corruption of either side of the E51 transaction.
// The trusted lab directory supplies access control and serialization.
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
	tmp, err := os.CreateTemp(p.dir, ".pending-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	err = json.NewEncoder(tmp).Encode(p.state)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), filepath.Join(p.dir, filename)); err != nil {
		return err
	}
	d, err := os.Open(p.dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func hardware(ctx context.Context, dir *os.File, action string, op fencing.Operation) error {
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	script := "ci/safety/qemu.py"
	if os.Getenv("SCENARIO") == "standard" || os.Getenv("SCENARIO") == "controller" {
		script = "ci/safety/standard.py"
	}
	cmd := exec.CommandContext(ctx, "python3", "-Bu", script, action)
	// Keep the flock alive if the coordinator exits during a hardware call.
	cmd.ExtraFiles = []*os.File{dir}
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 42 {
		return fmt.Errorf("%w: unsupported recovery image", fencing.ErrDenied)
	}
	return err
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
		return errors.New("unknown lab operation")
	}
}

func run() error {
	root := os.Getenv("TUNDRA_LAB")
	if os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || !filepath.IsAbs(root) || len(os.Args) != 2 {
		return errors.New("requires one operation in a disposable hosted lab")
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	lab := "e48"
	if os.Getenv("SCENARIO") == "standard" || os.Getenv("SCENARIO") == "controller" {
		lab = "e51"
	}
	p := provider{dir: filepath.Join(root, lab)}
	return p.execute(os.Args[1], input, lab)
}

func (p *provider) execute(action string, input []byte, lab string) error {
	dir, err := os.Open(p.dir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	p.hardware = func(ctx context.Context, action string, op fencing.Operation) error {
		return hardware(ctx, dir, action, op)
	}
	if err := read(filepath.Join(p.dir, "journal.json"), &p.approved); err != nil {
		return err
	}
	if p.approved.Fence.Operation.ProviderID != lab || (lab == "e51") != (p.approved.SpecDigest != "") {
		return fencing.ErrDenied
	}
	err = read(filepath.Join(p.dir, filename), &p.state)
	if action == "enroll" {
		if !errors.Is(err, os.ErrNotExist) {
			return errors.New("provider record already exists or is unreadable")
		}
	} else if err != nil {
		return err
	} else if lab == "e51" {
		if err := p.restore(); err != nil {
			return err
		}
	} else if p.state.Coordinator != nil {
		return fencing.ErrConflict
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if os.Getenv("SCENARIO") == "controller" {
		if err := p.loadCluster(ctx, action); err != nil {
			return err
		}
	} else if p.approved.JournalUID != "" {
		return fencing.ErrDenied
	}
	return p.invoke(ctx, action, input)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if rejection(err) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}
