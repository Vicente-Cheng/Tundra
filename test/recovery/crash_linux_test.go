package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

func checkStep(t *testing.T, c *session, v view, msg *message, want ...decision) {
	t.Helper()
	got, err := c.step(v, msg)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%s: dispatch=%v err=%v, want %v", c.snapshot.Phase, got, err, want)
	}
}

func replyFor(s *simulation, c *session, node string) *message {
	agent := simulation{c: coordinator{log: c.snapshot}, v: s.v}
	return agent.reply(node)
}

// A marker stands in for a node executing a reset. It is observable by the
// test, but the coordinator must never use it as a substitute for a receipt.
func executeReset(t *testing.T, dir string, d decision) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, "effects"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString(d.Target)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		t.Fatal(err)
	}
}

// Only run the crash workload in a child copy of this test binary.
func TestJournalCrashHelper(t *testing.T) {
	cut := os.Getenv("TUNDRA_TEST_CUT")
	if cut == "" {
		t.Skip("subprocess only")
	}
	crash := func() {
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	}
	s := example()
	c := newSession(t, os.Getenv("TUNDRA_TEST_DIR"), s)
	s.isolate()
	s.v.Now = 2
	checkStep(t, c, s.v, nil)
	checkStep(t, c, s.v, nil)
	for _, node := range []string{"B", "C"} {
		checkStep(t, c, s.v, replyFor(s, c, node))
	}
	if cut == "staging-intent" {
		c.beforeRename = crash
	}
	work, err := c.step(s.v, replyFor(s, c, "D"))
	if err != nil || !slices.Equal(work, []decision{{resetSockets, "B"}, {resetSockets, "C"}}) {
		t.Fatalf("unexpected reset batch: %v, %v", work, err)
	}
	if cut == "after-intent" {
		crash()
	}

	executeReset(t, c.dir, work[1])
	checkStep(t, c, s.v, replyFor(s, c, "C"))
	checkStep(t, c, s.v, replyFor(s, c, "D"))
	executeReset(t, c.dir, work[0])
	if cut == "after-effect" {
		crash()
	}

	// B has its own copy of the original reply, independent of the
	// coordinator commit. On restart only this exact reply can be redelivered.
	ack := replyFor(s, c, "B")
	data, err := json.Marshal(ack)
	if err != nil {
		t.Fatal(err)
	}
	if err := withLock(c.dir, func(dir *os.File) error {
		return replaceFile(dir, "B.receipt", data, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if cut == "staging-ack" {
		c.beforeRename = crash
	}
	checkStep(t, c, s.v, ack)
	if cut == "after-ack" {
		crash()
	}
	t.Fatal("missed crash point", cut)
}

func runUntilCrash(t *testing.T, cut string) string {
	t.Helper()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestJournalCrashHelper$")
	cmd.Env = append(os.Environ(), "TUNDRA_TEST_CUT="+cut, "TUNDRA_TEST_DIR="+dir)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected SIGKILL, got %v: %s", err, output)
	}
	return dir
}

func TestJournalCrash(t *testing.T) {
	for _, cut := range []string{"staging-intent", "after-intent", "after-effect", "staging-ack", "after-ack"} {
		t.Run(cut, func(t *testing.T) {
			dir := runUntilCrash(t, cut)
			s := example()
			s.isolate()
			s.v.Now = 5
			c := restart(t, dir, s.v.Current)
			j := c.snapshot
			if j.Term != 2 || j.LastTick != 2 || j.Deadline != 2+phaseTicks {
				t.Fatalf("term=%d tick=%d deadline=%d", j.Term, j.LastTick, j.Deadline)
			}
			effects, err := os.ReadFile(filepath.Join(dir, "effects"))
			if cut == "staging-intent" || cut == "after-intent" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unexpected reset before execution")
				}
			} else if err != nil || string(effects) != "CB" {
				t.Fatalf("reset effects=%q err=%v", effects, err)
			}
			if cut == "staging-intent" {
				requireState(t, j, prepare, false, 0)
				checkStep(t, c, s.v, replyFor(s, c, "D"), decision{resetSockets, "B"}, decision{resetSockets, "C"})
				return
			}
			requireState(t, j, reset, false, 2)
			s.v.OldTransportsGone = true
			switch cut {
			case "after-intent", "after-effect":
				checkUnknownOutcome(t, c, s, cut)
			case "staging-ack", "after-ack":
				checkSavedReceipt(t, c, s, cut)
			}
		})
	}
}

func checkUnknownOutcome(t *testing.T, c *session, s *simulation, cut string) {
	t.Helper()
	j := c.snapshot
	if _, err := os.Stat(filepath.Join(c.dir, "B.receipt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected B receipt")
	}
	if cut == "after-effect" && len(j.Replies[reset]) != 2 {
		t.Fatal("lost C or D receipt")
	}
	checkStep(t, c, s.v, nil)
	requireState(t, c.snapshot, reset, false, 2)
	s.v.Now = j.Deadline
	checkStep(t, c, s.v, nil)
	blocked := restart(t, c.dir, s.v.Current)
	requireState(t, blocked.snapshot, reset, true, 2)
	if blocked.snapshot.Blocked != "phase deadline expired" {
		t.Fatal(blocked.snapshot.Blocked)
	}
}

func checkSavedReceipt(t *testing.T, c *session, s *simulation, cut string) {
	t.Helper()
	dir, j := c.dir, c.snapshot
	data, err := os.ReadFile(filepath.Join(dir, "B.receipt"))
	if err != nil {
		t.Fatal(err)
	}
	var ack message
	if err := json.Unmarshal(data, &ack); err != nil {
		t.Fatal(err)
	}
	if cut == "staging-ack" {
		checkStep(t, c, s.v, nil)
		stale := ack
		stale.Reply.Epoch--
		if work, err := c.step(s.v, &stale); !errors.Is(err, errRejected) || len(work) != 0 {
			t.Fatalf("stale receipt: %v, %v", work, err)
		}
		c = restart(t, dir, s.v.Current)
		if c.snapshot.LastTick != s.v.Now || c.snapshot.Revision != j.Revision+2 {
			t.Fatal("lost progress on rejected receipt")
		}
		checkStep(t, c, s.v, &ack, decision{attach, s.v.Current.Successor})
	} else {
		checkStep(t, c, s.v, nil, decision{attach, s.v.Current.Successor})
	}
	checkStep(t, c, s.v, &ack)
	finishRecovery(t, c, s)
}

func finishRecovery(t *testing.T, c *session, s *simulation) {
	t.Helper()
	s.v.Started, s.v.RecoveryOnly = s.v.Current.Successor, true
	for _, node := range []string{"B", "C"} {
		checkStep(t, c, s.v, replyFor(s, c, node))
	}
	checkStep(t, c, s.v, replyFor(s, c, "D"), decision{startGrace, s.v.Started})
	c = restart(t, c.dir, s.v.Current)
	checkStep(t, c, s.v, nil)
	s.v.Grace = &report{For: s.v.Current, Plan: c.snapshot.Plan, Granted: s.locks}
	checkStep(t, c, s.v, nil, decision{serve, s.v.Started})
	s.v.RecoveryOnly = false
	for _, node := range []string{"B", "C"} {
		checkStep(t, c, s.v, replyFor(s, c, node))
	}
	checkStep(t, c, s.v, replyFor(s, c, "D"), decision{admit, s.v.Started})
	requireState(t, restart(t, c.dir, s.v.Current).snapshot, ready, false, 6)
}

func TestJournalRevalidateProof(t *testing.T) {
	dir := runUntilCrash(t, "after-ack")
	s := example()
	s.isolate()
	s.v.OldTransportsGone = true
	s.v.Now, s.v.Provider.Expires = 5, 5
	c := restart(t, dir, s.v.Current)
	checkStep(t, c, s.v, nil)
	requireState(t, c.snapshot, reset, true, 2)
}
