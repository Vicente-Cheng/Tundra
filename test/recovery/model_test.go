package main

import (
	"errors"
	"slices"
	"testing"
)

func requireState(t *testing.T, j *journal, want phase, blocked bool, decisions int) {
	t.Helper()
	if j.Phase != want || (j.Blocked != "") != blocked || len(j.Decisions) != decisions {
		t.Fatalf("phase=%s blocked=%q decisions=%v", j.Phase, j.Blocked, j.Decisions)
	}
}

func TestReplay(t *testing.T) {
	for _, tt := range []struct {
		name    string
		where   phase
		stopped bool
		count   int
	}{
		{"offline", prepare, true, 0},
		{"impersonation", prepare, false, 0},
		{"missing receipt", reset, true, 2},
		{"partial reset", reset, true, 2},
		{"wrong lock", reclaim, true, 4},
		{"restart and replay", ready, false, 6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requireState(t, replay(tt.name), tt.where, tt.stopped, tt.count)
		})
	}
}

func TestEnrollment(t *testing.T) {
	for name, change := range map[string]func(*simulation){
		"missing inventory":     func(s *simulation) { s.locks = nil },
		"unknown holder":        func(s *simulation) { s.locks[0].Node = "unknown" },
		"absent holder":         func(s *simulation) { s.locks[0].Node = "D" },
		"duplicate lock":        func(s *simulation) { s.locks[1] = s.locks[0] },
		"shared principal":      func(s *simulation) { s.v.Members["C"] = s.v.Members["B"] },
		"lost node is a client": func(s *simulation) { s.v.Current.OldNode = "C" },
		"ambiguous absence":     func(s *simulation) { m := s.v.Members["D"]; m.Plan = "mounted"; s.v.Members["D"] = m },
		"unknown epoch":         func(s *simulation) { s.v.Current.Epoch = 0 },
		"shared storage":        func(s *simulation) { s.v.Current.State = s.v.Current.Data },
	} {
		t.Run(name, func(t *testing.T) {
			s := example()
			change(s)
			if _, err := begin(s.v.Current, s.v.Members, s.locks); err == nil {
				t.Fatal("accepted invalid attempt")
			}
		})
	}
}

func TestFencingGates(t *testing.T) {
	s := example()
	j := s.c.log
	s.observe(nil)
	requireState(t, j, hold, false, 0)
	s.v.AdmissionClosed = true
	s.observe(nil)
	s.v.BackendGone = true
	s.observe(nil)
	requireState(t, j, fence, false, 0)
	s.v.Provider = &proof{For: s.v.Current, Expires: 5, DataExclusive: true, StateExclusive: true, OldServerIsolated: true}
	s.v.BackendGone = false
	s.observe(nil)
	requireState(t, j, fence, false, 0)
	s.v.BackendGone = true
	s.observe(nil)
	requireState(t, j, prepare, false, 0)
}

// Every prefix includes a duplicate and a simulated leader replacement.
// Every ordering must produce exactly one decision per mounted node and
// no attachment until both kernel receipts and the final transport check.
func TestAllReceiptOrders(t *testing.T) {
	orders := []string{"BCD", "BDC", "CBD", "CDB", "DBC", "DCB"}
	var plan string
	for _, first := range orders {
		for _, second := range orders {
			s := example()
			j := s.c.log
			s.isolate()
			for i, uid := range first {
				m := s.reply(string(uid))
				s.observe(m)
				s.c = elect(j)
				s.observe(m)
				if i < 2 {
					requireState(t, j, prepare, false, 0)
				}
			}
			requireState(t, j, reset, false, 2)
			if j.Plan == "" || (plan != "" && plan != j.Plan) {
				t.Fatal("plan depends on delivery order")
			}
			plan = j.Plan
			for _, uid := range second {
				m := s.reply(string(uid))
				s.observe(m)
				s.c = elect(j)
				s.observe(m)
				requireState(t, j, reset, false, 2)
			}
			s.v.OldTransportsGone = true
			s.observe(nil)
			requireState(t, j, reclaim, false, 3)
			s.recoverLocks()
			s.observe(nil)
			requireState(t, j, resume, false, 5)
			s.v.RecoveryOnly = false
			s.all()
			s.c = elect(j)
			s.observe(nil)
			requireState(t, j, ready, false, 6)
			want := []decision{{resetSockets, "B"}, {resetSockets, "C"}, {attach, "B/pod2"},
				{startGrace, "B/pod2"}, {serve, "B/pod2"}, {admit, "B/pod2"}}
			if !slices.Equal(j.Decisions, want) {
				t.Fatalf("%s/%s: %v", first, second, j.Decisions)
			}
		}
	}
}

func TestRejectMismatchedReplies(t *testing.T) {
	for name, change := range map[string]func(*message){
		"impostor":      func(m *message) { m.Principal = "agent-c" },
		"unknown node":  func(m *message) { m.Reply.Node = "X" },
		"old boot":      func(m *message) { m.Reply.Boot = "old" },
		"old operation": func(m *message) { m.Reply.ID = "cut-0" },
		"stale epoch":   func(m *message) { m.Reply.Epoch-- },
		"future phase":  func(m *message) { m.Reply.Phase = reclaim },
		"expired phase": func(m *message) { m.Reply.Phase = prepare },
		"wrong plan":    func(m *message) { m.Reply.Plan = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			s := example()
			s.isolate()
			s.all()
			s.observe(s.reply("C"))
			s.observe(s.reply("D"))
			s.v.OldTransportsGone = true
			m := s.reply("B")
			change(m)
			if err := s.c.step(s.v, m); !errors.Is(err, errRejected) {
				t.Fatalf("rejection: %v", err)
			}
			s.observe(nil)
			requireState(t, s.c.log, reset, false, 2)
			s.observe(s.reply("B"))
			requireState(t, s.c.log, reclaim, false, 3)
		})
	}
}

func TestLeaderAndRevision(t *testing.T) {
	s := example()
	s.isolate()
	j := s.c.log
	stale := s.c
	s.observe(s.reply("B"))
	if err := stale.step(s.v, s.reply("C")); !errors.Is(err, errStale) {
		t.Fatal(err)
	}
	old := s.c
	s.c = elect(j)
	if err := old.step(s.v, s.reply("C")); !errors.Is(err, errStale) {
		t.Fatal(err)
	}
	s.observe(s.reply("D"))
	requireState(t, j, prepare, false, 0)
	s.v.Now = j.Deadline - 1
	s.observe(nil)
	s.c = elect(j)
	s.v.Now++
	s.observe(s.reply("C"))
	requireState(t, j, prepare, true, 0)
}

func TestLostAuthorityDuringReset(t *testing.T) {
	for name, change := range map[string]func(*view){
		"proof expired":      func(v *view) { v.Provider.Expires = v.Now },
		"wrong instance":     func(v *view) { v.Provider.For.OldNode = "other" },
		"old proof":          func(v *view) { v.Provider.For.Epoch-- },
		"writer returned":    func(v *view) { v.Provider.DataExclusive = false },
		"state disk lost":    func(v *view) { v.Provider.StateExclusive = false },
		"network partition":  func(v *view) { v.Provider.OldServerIsolated = false },
		"provider offline":   func(v *view) { v.Provider = nil },
		"endpoint returned":  func(v *view) { v.BackendGone = false },
		"admission opened":   func(v *view) { v.AdmissionClosed = false },
		"premature startup":  func(v *view) { v.Started = v.Current.Successor },
		"Service reused":     func(v *view) { v.Current.Service = "new service/same ip" },
		"data PVC replaced":  func(v *view) { v.Current.Data = "new PVC" },
		"state PVC replaced": func(v *view) { v.Current.State = "new PVC" },
		"export changed":     func(v *view) { v.Current.Export = "export@4" },
		"member removed":     func(v *view) { delete(v.Members, "D") },
		"node reboot":        func(v *view) { m := v.Members["C"]; m.Boot = "reboot"; v.Members["C"] = m },
		"late mount":         func(v *view) { m := v.Members["D"]; m.Absent = false; m.Plan = "late"; v.Members["D"] = m },
		"cookie reuse":       func(v *view) { m := v.Members["B"]; m.Plan = "new transports"; v.Members["B"] = m },
	} {
		t.Run(name, func(t *testing.T) {
			s := example()
			s.isolate()
			s.all()
			s.observe(s.reply("C"))
			s.observe(s.reply("D"))
			last := s.reply("B")
			j := s.c.log
			s.c = elect(j)
			change(&s.v)
			s.v.OldTransportsGone = true
			s.observe(last)
			requireState(t, j, reset, true, 2)
			s.c = elect(j)
			s.observe(last)
			requireState(t, j, reset, true, 2)
		})
	}
}

func attached() *simulation {
	s := example()
	s.isolate()
	s.all()
	s.v.OldTransportsGone = true
	s.all()
	return s
}

func TestReclaimGates(t *testing.T) {
	s := attached()
	j := s.c.log
	if err := s.c.step(s.v, s.reply("C")); !errors.Is(err, errRejected) {
		t.Fatal("route before startup")
	}
	s.v.Started = s.v.Current.Successor
	s.v.RecoveryOnly = true
	s.observe(s.reply("B"))
	s.observe(s.reply("C"))
	requireState(t, j, reclaim, false, 3)
	s.observe(s.reply("D"))
	requireState(t, j, reclaim, false, 4)
	s.observe(nil)
	requireState(t, j, reclaim, false, 4)
	s.v.Now = j.Deadline
	s.observe(nil)
	requireState(t, j, reclaim, true, 4)
}

func TestGraceRequiresExactInventory(t *testing.T) {
	for name, change := range map[string]func(*report){
		"notifications alone": func(r *report) { r.Granted = []lock{} },
		"missing":             func(r *report) { r.Granted = r.Granted[:1] },
		"wrong range":         func(r *report) { r.Granted[0].Range = "partial" },
		"wrong mode":          func(r *report) { r.Granted[0].Mode = "shared" },
		"duplicate":           func(r *report) { r.Granted[0] = r.Granted[1] },
		"refused":             func(r *report) { r.Refused++ },
		"unresolved unlock":   func(r *report) { r.Unresolved++ },
		"wrong attempt":       func(r *report) { r.For.Epoch++ },
		"wrong plan":          func(r *report) { r.Plan = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			s := attached()
			s.recoverLocks()
			change(s.v.Grace)
			s.observe(nil)
			requireState(t, s.c.log, reclaim, true, 4)
		})
	}
}

func TestDegradedClientCannotReopenAdmission(t *testing.T) {
	s := attached()
	s.recoverLocks()
	s.observe(nil)
	if err := s.c.step(s.v, s.reply("C")); !errors.Is(err, errRejected) {
		t.Fatal("I/O before service")
	}
	s.v.RecoveryOnly = false
	s.observe(s.reply("C"))
	s.observe(s.reply("D"))
	requireState(t, s.c.log, resume, false, 5)
	m := s.reply("B")
	m.Reply.Result.IO = false
	s.observe(m)
	requireState(t, s.c.log, resume, true, 5)
}

func TestIndependentRegistrations(t *testing.T) {
	for name, registrations := range map[string]map[string]string{
		"missing evidence":     nil,
		"empty":                {},
		"unknown contact":      {"B": "boot-b", "C": "boot-c", "X": "boot-x"},
		"wrong boot":           {"B": "old-boot", "C": "boot-c"},
		"absence contradicted": {"B": "boot-b", "C": "boot-c", "D": "boot-d"},
	} {
		t.Run(name, func(t *testing.T) {
			s := example()
			s.isolate()
			s.observe(s.reply("B"))
			s.observe(s.reply("C"))
			s.v.Registrations = registrations
			s.observe(s.reply("D"))
			requireState(t, s.c.log, prepare, true, 0)
		})
	}
}

func TestOfflineAfterReceipt(t *testing.T) {
	s := example()
	s.isolate()
	s.all()
	s.all()
	s.v.OldTransportsGone = true
	s.v.Offline = "B"
	s.observe(nil)
	requireState(t, s.c.log, reset, false, 2)
	s.v.Now = s.c.log.Deadline
	s.v.Offline = ""
	s.observe(nil)
	requireState(t, s.c.log, reset, true, 2)
}

func TestNoServiceWithInvalidSuccessor(t *testing.T) {
	for name, change := range map[string]func(*view){
		"changed Pod":         func(v *view) { v.Started = "B/other" },
		"lost successor":      func(v *view) { v.Started = "" },
		"opened early":        func(v *view) { v.RecoveryOnly = false },
		"old socket returned": func(v *view) { v.OldTransportsGone = false },
		"expired fence":       func(v *view) { v.Provider.Expires = v.Now },
	} {
		t.Run(name, func(t *testing.T) {
			s := attached()
			s.recoverLocks()
			change(&s.v)
			s.observe(nil)
			requireState(t, s.c.log, reclaim, true, 4)
		})
	}
}

func TestRejectEarlyAndWithdrawnGrace(t *testing.T) {
	s := attached()
	s.v.Grace = &report{For: s.v.Current, Plan: s.c.log.Plan, Granted: s.locks}
	s.observe(nil)
	requireState(t, s.c.log, reclaim, true, 3)
	s = attached()
	s.recoverLocks()
	s.observe(nil)
	s.v.Grace = nil
	s.observe(nil)
	requireState(t, s.c.log, resume, true, 5)
}
