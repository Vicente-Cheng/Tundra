// Package main simulates one fenced recovery attempt. It only records decisions.
// No controller, network, storage or host socket APIs are involved.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

type phase string

const (
	hold    phase = "Hold"
	fence   phase = "Fence"
	prepare phase = "Prepare"
	reset   phase = "Reset"
	reclaim phase = "Reclaim"
	resume  phase = "Resume"
	ready   phase = "Ready"
)

// Identity values are opaque references. A volume reference includes both
// the PVC UID and its backing volume. The successor names a specific node/Pod.
type attempt struct {
	ID                                string
	Epoch                             uint64
	Export, Service, Data, State, Key string
	OldNode, OldPod, Successor        string
}

// A plan identifies the original mount and both transports, including their
// cookies. Only nodes with proven continuous absence may omit it.
type member struct {
	Boot, Principal, Plan string
	Absent                bool
}

type lock struct {
	Node, Owner, File, Range, Mode string
}

type proof struct {
	For                                              attempt
	Expires                                          int
	DataExclusive, StateExclusive, OldServerIsolated bool
}

type report struct {
	For                 attempt
	Plan                string
	Granted             []lock
	Refused, Unresolved int
}

// A view supplies independently observed facts for one reconciliation.
// The provider and server are trusted inputs, never fields in agent replies.
type view struct {
	Registrations                                   map[string]string // server record of mounted node UIDs and boot IDs
	Now                                             int
	Offline                                         string // first unreachable member, if any
	Current                                         attempt
	Members                                         map[string]member // Node UID -> current enrollment and pinned plan
	AdmissionClosed, BackendGone, OldTransportsGone bool
	Provider                                        *proof
	Started                                         string
	RecoveryOnly                                    bool
	Grace                                           *report
}

type receipt struct {
	ID               string
	Epoch            uint64
	Phase            phase
	Node, Boot, Plan string
	// Prepare confirms the local plan. Reset confirms kernel receipts.
	// Reclaim confirms routes to the successor. Resume confirms fresh I/O.
	Result result
}

type result struct {
	Prepared, NFS, NLM, IO, Absent bool
	Target                         string
}

type message struct {
	Principal string // authenticated channel identity, separate from the payload
	Reply     receipt
}

type action string

const (
	resetSockets action = "Reset both ports"
	attach       action = "Attach in recovery mode"
	startGrace   action = "Start grace"
	serve        action = "Serve existing mounts"
	admit        action = "Admit new mounts"
)

type decision struct {
	Action action
	Target string
}

// journal survives simulated coordinator restarts. The term fences the
// previous leader. Revision rejects stale reads even within the same term.
type journal struct {
	Term, Revision     uint64
	Attempt            attempt
	Members            map[string]member
	Expected           map[lock]bool
	Phase              phase
	LastTick, Deadline int
	Plan               string
	Replies            map[phase]map[string]receipt
	Decisions          []decision
	TermStart          int // earlier decisions cannot authorize new work
	GraceStarted       bool
	Blocked            string
}

const phaseTicks = 10 // logical time, not a production timeout

func begin(a attempt, members map[string]member, locks []lock) (*journal, error) {
	if a.ID == "" || a.Epoch == 0 || a.Export == "" || a.Service == "" || a.Key == "" ||
		a.Data == "" || a.State == "" || a.Data == a.State || a.OldNode == "" || a.OldPod == "" ||
		a.Successor == "" || a.Successor == a.OldPod || len(members) == 0 {
		return nil, errors.New("invalid recovery identity")
	}
	principals := map[string]bool{}
	for uid, m := range members {
		if uid == "" || uid == a.OldNode || m.Boot == "" || m.Principal == "" || principals[m.Principal] ||
			m.Absent != (m.Plan == "") {
			return nil, fmt.Errorf("invalid enrollment for %q", uid)
		}
		principals[m.Principal] = true
	}
	if locks == nil {
		return nil, errors.New("missing lock inventory")
	}
	expected := map[lock]bool{}
	for _, l := range locks {
		m, ok := members[l.Node]
		if !ok || m.Absent || l.Owner == "" || l.File == "" || l.Range == "" || l.Mode == "" || expected[l] {
			return nil, errors.New("invalid lock inventory")
		}
		expected[l] = true
	}
	return &journal{Attempt: a, Members: maps.Clone(members), Expected: expected, Phase: hold,
		Deadline: phaseTicks, Replies: make(map[phase]map[string]receipt)}, nil
}

type coordinator struct {
	log            *journal
	term, revision uint64
}

// Events are serialized. Election changes ownership without restarting the clock.
func elect(j *journal) coordinator {
	j.Term++
	j.TermStart = len(j.Decisions)
	return coordinator{j, j.Term, j.Revision}
}

var (
	errStale    = errors.New("stale writer")
	errRejected = errors.New("untrusted or stale reply")
)

func (c *coordinator) step(v view, msg *message) error {
	j := c.log
	if c.term != j.Term || c.revision != j.Revision {
		return errStale
	}
	if j.Blocked != "" || j.Phase == ready {
		return nil
	}
	if v.Now < j.LastTick {
		return errors.New("clock moved backwards")
	}
	j.LastTick = v.Now
	j.Revision++
	c.revision = j.Revision

	if reason := j.invalid(v); reason != "" {
		j.Blocked = reason
		return nil
	}
	if v.Offline != "" {
		// Keep the frozen set and the original deadline while waiting.
		return nil
	}
	if msg != nil {
		if err := j.accept(v, *msg); err != nil {
			return err
		}
		if j.Blocked != "" {
			return nil
		}
	}
	j.advance(v)
	return nil
}

// Check the independent server inventory, including contacts outside
// the enrolled set. An empty snapshot differs from unavailable evidence.
func (j *journal) accountedFor(registrations map[string]string) bool {
	if registrations == nil {
		return false
	}
	mounted := 0
	for uid, m := range j.Members {
		if !m.Absent {
			mounted++
			if registrations[uid] != m.Boot {
				return false
			}
		}
	}
	return mounted == len(registrations)
}

func (j *journal) invalid(v view) string {
	switch {
	case v.Now >= j.Deadline:
		return "phase deadline expired"
	case v.Current != j.Attempt:
		return "export, storage or attempt changed"
	case !maps.Equal(v.Members, j.Members):
		return "membership, boot or mount changed"
	case !j.accountedFor(v.Registrations):
		return "inconsistent server registrations"
	case v.Grace != nil && !j.GraceStarted:
		return "premature grace report"
	case j.Phase != hold && !v.AdmissionClosed:
		return "admission reopened"
	case j.Phase != reclaim && j.Phase != resume && v.Started != "":
		return "premature successor"
	}
	if j.Phase == hold {
		return ""
	}
	p := v.Provider
	if p == nil {
		if j.Phase == fence {
			return ""
		}
		return "lost fencing proof"
	}
	if p.For != j.Attempt || p.Expires <= v.Now || !p.OldServerIsolated || !p.DataExclusive || !p.StateExclusive {
		return "invalid fencing proof"
	}
	if j.Phase != fence && !v.BackendGone {
		return "old backend returned"
	}
	if j.Phase == reclaim || j.Phase == resume {
		if !v.OldTransportsGone {
			return "stale transport returned"
		}
		if v.Started != "" && v.Started != j.Attempt.Successor {
			return "unexpected successor"
		}
		if v.Started == "" && (j.Phase == resume || len(j.Replies[reclaim]) > 0) {
			return "successor lost"
		}
		if j.Phase == resume && !j.matches(v.Grace) {
			return "lost recovery evidence"
		}
		if j.Phase == reclaim && v.Started != "" && !v.RecoveryOnly {
			return "premature service"
		}
	}
	return ""
}

func (j *journal) accept(v view, msg message) error {
	r := msg.Reply
	m, ok := j.Members[r.Node]
	if !ok || m.Principal != msg.Principal || r.Boot != m.Boot || r.ID != j.Attempt.ID || r.Epoch != j.Attempt.Epoch {
		return errRejected
	}
	if prev, seen := j.Replies[r.Phase][r.Node]; seen && prev == r {
		return nil
	}
	if r.Phase != j.Phase {
		return errRejected
	}
	wantPlan := j.Plan
	want := result{}
	switch j.Phase {
	case prepare:
		wantPlan = m.Plan
		want.Prepared = true
	case reset:
		want.NFS, want.NLM = true, true
	case reclaim:
		if v.Started == "" {
			return errRejected
		}
		want.NFS, want.NLM, want.Target = true, true, j.Attempt.Successor
	case resume:
		if v.RecoveryOnly {
			return errRejected
		}
		want.IO = true
	default:
		return errRejected
	}
	if r.Plan != wantPlan {
		return errRejected
	}
	if m.Absent {
		want = result{Absent: true}
	}
	if r.Result != want {
		j.Blocked = "incomplete or conflicting receipt from " + r.Node
		return nil
	}
	if j.Replies[j.Phase] == nil {
		j.Replies[j.Phase] = make(map[string]receipt)
	}
	j.Replies[j.Phase][r.Node] = r
	return nil
}

func (j *journal) move(next phase) {
	j.Phase = next
	j.Deadline = j.LastTick + phaseTicks
}

func (j *journal) record(a action, target string) {
	j.Decisions = append(j.Decisions, decision{a, target})
}

func (j *journal) advance(v view) {
	all := len(j.Replies[j.Phase]) == len(j.Members)
	switch j.Phase {
	case hold:
		if v.AdmissionClosed {
			j.move(fence)
		}
	case fence:
		if v.Provider != nil && v.BackendGone {
			j.move(prepare)
		}
	case prepare:
		if !all {
			return
		}
		// JSON orders string keys. This binds later receipts to a fixed plan,
		// independent of delivery order. The digest is not authentication.
		data, err := json.Marshal([]any{j.Attempt, j.Members})
		if err != nil {
			j.Blocked = err.Error()
			return
		}
		j.Plan = fmt.Sprintf("%x", sha256.Sum256(data))
		j.move(reset)
		for _, uid := range slices.Sorted(maps.Keys(j.Members)) {
			if !j.Members[uid].Absent {
				j.record(resetSockets, uid)
			}
		}
	case reset:
		if !all || !v.OldTransportsGone {
			return
		}
		j.record(attach, j.Attempt.Successor)
		j.move(reclaim)
	case reclaim:
		if !all || v.Started == "" {
			return
		}
		if !j.GraceStarted {
			j.record(startGrace, v.Started)
			j.GraceStarted = true
			return
		}
		if v.Grace == nil {
			return
		}
		if !j.matches(v.Grace) {
			j.Blocked = "incomplete or mismatched lock recovery"
			return
		}
		j.record(serve, v.Started)
		j.move(resume)
	case resume:
		if all && !v.RecoveryOnly {
			j.record(admit, v.Started)
			j.move(ready)
		}
	}
}

func (j *journal) matches(r *report) bool {
	if r == nil || r.Granted == nil || r.For != j.Attempt || r.Plan != j.Plan || r.Refused != 0 || r.Unresolved != 0 ||
		len(r.Granted) != len(j.Expected) {
		return false
	}
	remaining := maps.Clone(j.Expected)
	for _, l := range r.Granted {
		if !remaining[l] {
			return false
		}
		delete(remaining, l)
	}
	return true
}
