package fencehost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

func TestEvidence(t *testing.T) {
	l := setupLab(t, "e51")
	op := l.state.Enrollment
	r := request{Protocol: "tundra.fencing/v1", Action: "cut", Challenge: "fresh", Epoch: 2, Enrollment: l.approved}
	e := evidence{Protocol: r.Protocol, Action: r.Action, Challenge: r.Challenge, Epoch: 2, SourceInstance: op.Source.InstanceID,
		DataID: op.Data.VolumeID, StateID: op.State.VolumeID, Result: "detached", SourceIsolated: true, DataExclusive: true, StateExclusive: true}
	must(t, r.verify(e, time.Now()))
	for name, change := range map[string]func(*evidence){
		"partial isolation": func(e *evidence) { e.SourceIsolated = false },
		"missing data":      func(e *evidence) { e.DataExclusive = false },
		"missing state":     func(e *evidence) { e.StateExclusive = false },
		"wrong disk":        func(e *evidence) { e.DataID = e.StateID },
		"wrong instance":    func(e *evidence) { e.SourceInstance = "vm-b" },
		"old epoch":         func(e *evidence) { e.Epoch-- },
		"replay":            func(e *evidence) { e.Challenge = "old" },
		"wrong action":      func(e *evidence) { e.Action = "detached" },
		"premature launch":  func(e *evidence) { e.RunID = "run" },
		"wrong result":      func(e *evidence) { e.Result = "verified" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := e
			change(&bad)
			if r.verify(bad, time.Now()) == nil {
				t.Fatal("accepted invalid evidence")
			}
		})
	}
	if r.verify(e, l.approved.Fence.Decision.ExpiresAt) == nil {
		t.Fatal("accepted expired evidence")
	}
	r.Action, e.Action, e.Result, e.RunID = "start", "start", "running", l.approved.RunID
	if r.verify(e, time.Now()) == nil {
		t.Fatal("accepted unreserved launch")
	}
	r.Status.Standard = &fencing.StandardGrant{RunID: e.RunID, Request: fencing.StandardRequest{Decision: l.approved.Fence.Decision}}
	must(t, r.verify(e, time.Now()))
	e.RunID = "second"
	if r.verify(e, time.Now()) == nil {
		t.Fatal("accepted another launch")
	}
}

func TestAdapterRequiresReply(t *testing.T) {
	l := setupLab(t, "e51")
	dir, err := os.Open(l.dir)
	must(t, err)
	defer func() { _ = dir.Close() }()
	l.site = &site{root: dir, adapter: filepath.Join(l.dir, "adapter")}
	op := l.approved.Fence.Operation
	for _, body := range []string{"exit 0", "echo '{}'", "echo '{} {}'", "exit 42", "head -c 65537 /dev/zero"} {
		must(t, os.WriteFile(l.site.adapter, []byte("#!/bin/sh\ncat >/dev/null\n"+body+"\n"), 0700))
		if err := l.invokeAdapter(t.Context(), dir, "cut", op); err == nil {
			t.Fatal("accepted", body)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(l.invokeAdapter(ctx, dir, "cut", op), context.Canceled) {
		t.Fatal("ignored cancellation")
	}
}

func TestOwnerRegistry(t *testing.T) {
	l := setupLab(t, "e51")
	root, err := os.Open(t.TempDir())
	must(t, err)
	defer func() { _ = root.Close() }()
	l.site = &site{root: root, adapter: "/site"}
	l.namespace = "release"
	l.approved.PlanDigest = strings.Repeat("a", 64)
	l.approved.JournalUID = "journal"
	op := l.approved.Fence.Operation
	ownerA := owner{ProviderID: op.ProviderID, ClusterID: op.ClusterID, JournalUID: "journal", Source: op.Source, Data: op.Data,
		State: op.State, PreviousEpoch: op.PreviousEpoch}
	if l.checkOwner("enroll") == nil {
		t.Fatal("missing registry")
	}
	for name, change := range map[string]func(*owner){
		"stale epoch":       func(o *owner) { o.PreviousEpoch++ },
		"different cluster": func(o *owner) { o.ClusterID = "other" },
		"wrong writer":      func(o *owner) { o.Source.PodUID = "old" },
		"replaced journal":  func(o *owner) { o.JournalUID = "new" },
		"rebound claim":     func(o *owner) { o.Data.VolumeID = "new" },
		"already used":      func(o *owner) { o.Reservation = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := ownerA
			change(&bad)
			must(t, saveFile(root.Name(), "owners.json", map[string]owner{"export": bad}))
			if !errors.Is(l.checkOwner("enroll"), fencing.ErrConflict) {
				t.Fatal("accepted invalid owner")
			}
		})
	}
	alias := owner{State: fencing.Volume{ClaimUID: "new", VolumeID: op.Data.VolumeID}}
	must(t, saveFile(root.Name(), "owners.json", map[string]owner{"export": ownerA, "alias": alias}))
	if !errors.Is(l.checkOwner("enroll"), fencing.ErrConflict) {
		t.Fatal("accepted shared backing volume")
	}
	must(t, saveFile(root.Name(), "owners.json", map[string]owner{"export": ownerA}))
	must(t, l.checkOwner("enroll"))
	must(t, l.site.reserve("export"))
	l.site = &site{root: root, adapter: "/site"}
	if l.checkOwner("enroll") == nil {
		t.Fatal("recreated a lost provider record")
	}
	must(t, l.checkOwner("observe"))
	l.approved.RunID = "replacement"
	if l.checkOwner("observe") == nil {
		t.Fatal("replaced pinned launch")
	}
}

func TestAuthorityBoundary(t *testing.T) {
	root := t.TempDir()
	must(t, os.Chmod(root, 0700))
	dir := filepath.Join(root, "export")
	must(t, os.Mkdir(dir, 0700))
	binary := filepath.Join(root, "adapter")
	must(t, os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0700))
	for _, action := range []string{"grant", "admit", "advance", "unfence"} {
		if !errors.Is(Run(dir, binary, "release", action, nil), fencing.ErrDenied) {
			t.Fatal("unexpected action", action)
		}
	}
	must(t, os.Chmod(dir, 0755))
	if !errors.Is(Run(dir, binary, "release", "observe", nil), fencing.ErrDenied) {
		t.Fatal("unsafe permissions")
	}
	must(t, os.Chmod(dir, 0700))
	fd, err := os.Open(root)
	must(t, err)
	defer func() { _ = fd.Close() }()
	must(t, syscall.Flock(int(fd.Fd()), syscall.LOCK_EX))
	if !errors.Is(Run(dir, binary, "release", "observe", json.RawMessage("{}")), syscall.EWOULDBLOCK) {
		t.Fatal("concurrent authority")
	}
}
