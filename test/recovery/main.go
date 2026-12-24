package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

// These scenarios replay observations. Decisions change only the in-memory
// journal. The simulated provider and clients supply their own later inputs.
type simulation struct {
	c     coordinator
	v     view
	locks []lock
}

func example() *simulation {
	a := attempt{ID: "cut-1", Epoch: 7, Export: "export@3", Service: "service/ip", Data: "data/vol1",
		State: "state/vol2", Key: "key-digest", OldNode: "A", OldPod: "A/pod1", Successor: "B/pod2"}
	members := map[string]member{
		"B": {Boot: "boot-b", Principal: "agent-b", Plan: "peer-mount/2049+4045"},
		"C": {Boot: "boot-c", Principal: "agent-c", Plan: "holder-mount/2049+4045"},
		"D": {Boot: "boot-d", Principal: "agent-d", Absent: true},
	}
	locks := []lock{{"C", "holder", "flock", "whole", "exclusive"}, {"C", "holder", "fcntl", "whole", "exclusive"}}
	j, err := begin(a, members, locks)
	if err != nil {
		panic(err)
	}
	v := view{Current: a, Members: members, Registrations: map[string]string{"B": "boot-b", "C": "boot-c"}}
	return &simulation{elect(j), v, locks}
}

func (s *simulation) observe(msg *message) {
	if err := s.c.step(s.v, msg); err != nil {
		panic(err)
	}
}

func (s *simulation) isolate() {
	s.v.AdmissionClosed = true
	s.observe(nil)
	s.v.Provider = &proof{For: s.v.Current, Expires: 100, DataExclusive: true, StateExclusive: true, OldServerIsolated: true}
	s.v.BackendGone = true
	s.observe(nil)
}

func (s *simulation) reply(node string) *message {
	j := s.c.log
	m := j.Members[node]
	r := receipt{ID: j.Attempt.ID, Epoch: j.Attempt.Epoch, Node: node, Boot: m.Boot, Phase: j.Phase, Plan: j.Plan}
	switch j.Phase {
	case prepare:
		r.Plan = m.Plan
		r.Result.Prepared = true
	case reset:
		r.Result.NFS, r.Result.NLM = true, true
	case reclaim:
		r.Result.NFS, r.Result.NLM, r.Result.Target = true, true, s.v.Started
	case resume:
		r.Result.IO = true
	}
	if m.Absent {
		r.Result = result{Absent: true}
	}
	return &message{m.Principal, r}
}

func (s *simulation) all() {
	for _, node := range slices.Sorted(maps.Keys(s.c.log.Members)) {
		s.observe(s.reply(node))
	}
}

func (s *simulation) recoverLocks() {
	s.v.Started = s.v.Current.Successor
	s.v.RecoveryOnly = true
	s.all()
	s.v.Grace = &report{For: s.v.Current, Plan: s.c.log.Plan, Granted: slices.Clone(s.locks)}
}

func replay(scenario string) *journal {
	s := example()
	j := s.c.log
	s.isolate()
	switch scenario {
	case "offline":
		s.observe(s.reply("C"))
		s.observe(s.reply("D"))
		s.v.Offline = "B"
		s.v.Now = j.Deadline
		s.observe(nil)
		return j
	case "impersonation":
		impostor := s.reply("B")
		impostor.Principal = "agent-c"
		if !errors.Is(s.c.step(s.v, impostor), errRejected) {
			panic("accepted impersonation")
		}
		s.observe(s.reply("C"))
		s.observe(s.reply("D"))
		return j
	}
	s.all()
	holder := s.reply("C")
	s.observe(holder)
	s.observe(s.reply("D"))
	s.c = elect(j)    // a new leader resumes a partially acknowledged reset
	s.observe(holder) // delayed duplicate
	peer := s.reply("B")
	switch scenario {
	case "missing receipt":
		s.v.Now = j.Deadline
		s.observe(nil)
		return j
	case "partial reset":
		peer.Reply.Result.NLM = false
		s.observe(peer)
		return j
	}
	s.v.OldTransportsGone = true
	s.observe(peer)
	s.recoverLocks()
	if scenario == "wrong lock" {
		s.v.Grace.Granted[0].Owner = "another owner"
		s.observe(nil)
		return j
	}
	s.observe(nil)
	s.v.RecoveryOnly = false
	s.all()
	return j
}

func main() {
	fmt.Println("Simulation only. No sockets, mounts or volumes are changed.")
	for _, scenario := range []string{"offline", "impersonation", "missing receipt", "partial reset", "wrong lock", "restart and replay"} {
		j := replay(scenario)
		fmt.Printf("\n%s => %s\n", scenario, j.Phase)
		for _, d := range j.Decisions {
			fmt.Printf("  %s on %s\n", d.Action, d.Target)
		}
		if j.Blocked != "" {
			fmt.Println("  blocked by", j.Blocked)
		}
		if j.Phase == prepare || j.Phase == reset {
			for _, uid := range slices.Sorted(maps.Keys(j.Members)) {
				if _, ok := j.Replies[j.Phase][uid]; !ok {
					fmt.Println("  missing receipt from", uid)
				}
			}
		}
	}
}
