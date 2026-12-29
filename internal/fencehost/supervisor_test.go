package fencehost

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

func TestSupervisorAuthority(t *testing.T) {
	root := t.TempDir()
	must(t, os.Chmod(root, 0700))
	dir, binary := filepath.Join(root, "export"), filepath.Join(root, "adapter")
	must(t, os.Mkdir(dir, 0700))
	must(t, os.WriteFile(binary, []byte("#!/bin/sh\nexit 42\n"), 0700))
	must(t, withAuthority(dir, binary, "release", func() error {
		if !errors.Is(Run(dir, binary, "release", "elect", nil), syscall.EWOULDBLOCK) ||
			!errors.Is(Supervise(t.Context(), dir, binary, "release"), syscall.EWOULDBLOCK) {
			t.Fatal("duplicate authority")
		}
		if !errors.Is(runLocked(dir, binary, "release", supervise, nil), errWait) {
			t.Fatal("did not wait for authorization")
		}
		must(t, saveFile(dir, filename, record{}))
		if !errors.Is(runLocked(dir, binary, "release", supervise, nil), os.ErrNotExist) {
			t.Fatal("ignored lost journal")
		}
		return nil
	}))
}

func TestSupervisorEvidence(t *testing.T) {
	l := setupLab(t, "e51")
	must(t, l.restore())
	c := l.state.Coordinator
	view := fencing.StandardView{Operation: c.Transfer.Operation, PlanDigest: c.Transfer.PlanDigest,
		SpecDigest: c.Transfer.SpecDigest, AdmissionClosed: true}
	report := siteReport{c.Version, time.Now(), view}
	for name, change := range map[string]func(*siteReport){
		"wrong operation":      func(r *siteReport) { r.View.Operation.ID = "other" },
		"wrong term":           func(r *siteReport) { r.Version.Term++ },
		"future revision":      func(r *siteReport) { r.Version.Revision++ },
		"expired":              func(r *siteReport) { r.ObservedAt = time.Now().Add(-time.Minute) },
		"future":               func(r *siteReport) { r.ObservedAt = time.Now().Add(time.Minute) },
		"admission open":       func(r *siteReport) { r.View.AdmissionClosed = false },
		"ambiguous":            func(r *siteReport) { r.View.OutcomeUnknown = true },
		"premature retirement": func(r *siteReport) { r.View.BackendGone = true },
	} {
		t.Run(name, func(t *testing.T) {
			bad := report
			change(&bad)
			must(t, saveFile(l.dir, "evidence.json", bad))
			if err := l.step(t.Context()); err == nil || errors.Is(err, errWait) || l.calls["cut"] != 0 {
				t.Fatalf("unsafe report: %v", err)
			}
		})
	}
	must(t, saveFile(l.dir, "evidence.json", report))
	l.fail = "cut"
	if !errors.Is(l.step(t.Context()), errHardware) {
		t.Fatal("ignored cut failure")
	}
	l.restart(t)
	must(t, l.restore())
	if !errors.Is(l.step(t.Context()), fencing.ErrPending) || l.calls["cut"] != 1 {
		t.Fatal("replayed uncertain cut")
	}
}

// Replay the host side from disk after each step. The fake API records the
// exact CAS patches. Only a separate manager consumes observations.
func TestSupervisedTransfer(t *testing.T) {
	l := setupLab(t, "e51")
	t.Setenv("PATH", l.dir)
	t.Setenv("PATCH", filepath.Join(l.dir, "patch"))
	t.Setenv("GET", filepath.Join(l.dir, "get"))
	must(t, os.WriteFile(filepath.Join(l.dir, "kubectl"), []byte(`#!/bin/sh
case "$3" in
get) /bin/cat "$GET";;
patch) printf %s "$7" > "$PATCH";;
*) exit 1;;
esac
`), 0700))
	l.approved.JournalUID = "journal"
	l.journalVersion = "42"
	manager := *l.state.Coordinator
	view := fencing.StandardView{Operation: manager.Transfer.Operation, PlanDigest: manager.Transfer.PlanDigest,
		SpecDigest: manager.Transfer.SpecDigest, AdmissionClosed: true}
	restart := func() {
		t.Helper()
		l.restart(t)
		must(t, l.restore())
	}
	step := func() {
		t.Helper()
		restart()
		if err := l.step(t.Context()); !errors.Is(err, errWait) {
			t.Fatalf("step %v: %v", manager.Version, err)
		}
	}
	submit := func() {
		t.Helper()
		must(t, saveFile(l.dir, "evidence.json", siteReport{manager.Version, time.Now().UTC(), view}))
		step()
	}
	consume := func() {
		t.Helper()
		submit()
		var patch clusterJournal
		must(t, read(os.Getenv("PATCH"), &patch))
		if patch.Metadata.UID != "journal" || patch.Metadata.ResourceVersion != "42" {
			t.Fatal("unconditional write")
		}
		var obs observation
		must(t, json.Unmarshal([]byte(patch.Data["observation.json"]), &obs))
		must(t, saveFile(l.dir, "get", patch))
		restart()
		if !errors.Is(l.loadCluster(t.Context(), supervise), errWait) {
			t.Fatal("did not wait for pending observation")
		}
		must(t, manager.Advance(obs.Version, obs.View, obs.Status, nil, time.Now().UTC()))
		raw, err := json.Marshal(manager)
		must(t, err)
		patch.Data = map[string]string{"checkpoint.json": string(raw)}
		must(t, saveFile(l.dir, "get", patch))
		must(t, l.loadCluster(t.Context(), supervise))
	}
	step()   // no site evidence
	submit() // cut
	step()   // still waiting for retirement
	view.BackendGone, view.ClientsPrepared = true, true
	consume()
	step() // reserve and reset
	manager = *l.state.Coordinator
	step() // old report cannot trigger a replay
	view.ResetsConfirmed, view.OldTransportsGone = true, true
	l.fail = "receipts"
	must(t, saveFile(l.dir, "evidence.json", siteReport{manager.Version, time.Now(), view}))
	if !errors.Is(l.step(t.Context()), errHardware) || l.state.Status.Standard != nil {
		t.Fatal("ignored missing receipts")
	}
	l.fail = ""
	consume()
	step() // grant
	step() // no manager pin yet
	if l.calls["start"] != 0 {
		t.Fatal("started before the manager pinned the grant")
	}
	consume()
	step() // start
	step() // no new report
	tr := manager.Transfer
	view.Start = &fencing.StandardRun{Writer: tr.Operation.Successor, ProofRef: tr.ProofRef, StartRef: tr.StartRef,
		RunID: l.approved.RunID, PlanDigest: tr.PlanDigest, SpecDigest: tr.SpecDigest, Serving: true}
	consume()
	view.Start.Grace = &fencing.GraceSummary{Recorded: 2, Notified: 2, Granted: 2}
	view.Start.RoutesVerified, view.Start.PostGraceIO = true, true
	consume()
	restart()
	must(t, l.step(t.Context()))
	if manager.Transfer.Phase != fencing.Available || l.calls["cut"] != 1 || l.calls["reset"] != 1 || l.calls["start"] != 1 {
		t.Fatal(manager.Transfer.Phase, l.calls)
	}
}
