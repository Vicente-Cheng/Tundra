package fencehost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

func prepare(t *testing.T) (*lab, command) {
	t.Helper()
	l := setupLab(t, "e51")
	l.isolate(t)
	must(t, l.restore())
	view := fencing.StandardView{Operation: l.state.Enrollment, PlanDigest: l.approved.PlanDigest,
		SpecDigest: l.approved.SpecDigest, AdmissionClosed: true, BackendGone: true, ClientsPrepared: true}
	cmd := command{Version: l.state.Coordinator.Version, View: view}
	must(t, (standardProvider{&l.provider}).coordinate(t.Context(), "advance", cmd))
	l.restart(t)
	must(t, l.restore())
	cmd.Version = l.state.Coordinator.Version
	return l, cmd
}

func TestResetCrash(t *testing.T) {
	if dir := os.Getenv("TUNDRA_TEST_RESET_CHILD"); dir != "" {
		p := provider{dir: dir, standard: true}
		must(t, read(filepath.Join(dir, filename), &p.state))
		must(t, read(filepath.Join(dir, "journal.json"), &p.approved))
		must(t, p.restore())
		p.hardware = func(_ context.Context, action string, _ fencing.Operation) error {
			if action == "reset" {
				return syscall.Kill(os.Getpid(), syscall.SIGKILL)
			}
			return nil
		}
		must(t, (standardProvider{&p}).coordinate(t.Context(), "reset-standard", command{Version: p.state.Coordinator.Version}))
		t.Fatal("reset not interrupted")
	}
	l, cmd := prepare(t)
	j, err := json.Marshal(l.approved)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(l.dir, "journal.json"), j, 0600))
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestResetCrash$")
	child.Env = append(os.Environ(), "TUNDRA_TEST_RESET_CHILD="+l.dir)
	var exit *exec.ExitError
	if err := child.Run(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("child: %v", err)
	}
	l.restart(t)
	must(t, l.restore())
	p := standardProvider{&l.provider}
	if !l.state.Coordinator.ResetsReserved || p.coordinate(t.Context(), "reset-standard", cmd) == nil {
		t.Fatal("lost reset reservation")
	}
	cmd.Version = l.state.Coordinator.Version
	must(t, p.coordinate(t.Context(), "elect", cmd))
	l.restart(t)
	must(t, l.restore())
	cmd.Version = l.state.Coordinator.Version
	if p.coordinate(t.Context(), "reset-standard", cmd) == nil || l.calls["reset"] != 0 {
		t.Fatal("replayed uncertain reset")
	}
	l.fail = "receipts"
	cmd.View.ResetsConfirmed, cmd.View.OldTransportsGone = true, true
	must(t, p.coordinate(t.Context(), "advance", cmd))
	l.restart(t)
	must(t, l.restore())
	if l.approved.Transfer.Phase != fencing.ManualRequired || l.approved.Transfer.Approval != nil {
		t.Fatal("accepted missing receipts")
	}
}

func TestConcurrentElection(t *testing.T) {
	l, cmd := prepare(t)
	j, err := json.Marshal(l.approved)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(l.dir, "journal.json"), j, 0600))
	payload, err := json.Marshal(cmd)
	must(t, err)
	results := make(chan error, 2)
	for range 2 {
		go func() { p := provider{dir: l.dir, standard: true}; results <- p.execute("elect", payload, "e51") }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	must(t, first)
	if !errors.Is(second, fencing.ErrConflict) {
		t.Fatalf("second election: %v", second)
	}
	l.restart(t)
	must(t, l.restore())
	if l.state.Coordinator.Version.Term != cmd.Version.Term+1 {
		t.Fatal("incorrect term")
	}
}

func TestDamagedCheckpoint(t *testing.T) {
	l, _ := prepare(t)
	l.state.Coordinator.ResetsReserved = true
	if l.restore() == nil {
		t.Fatal("unchecked progress")
	}
	l.restart(t)
	l.approved.PlanDigest = "replacement"
	if l.restore() == nil {
		t.Fatal("accepted changed enrollment")
	}
	l.state.Coordinator = nil
	if l.restore() == nil {
		t.Fatal("recreated missing progress")
	}
}
