package main

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"testing"
)

// The fixture supplies an independent trusted clock and enrollment. Keys are
// ephemeral and never enter the journal or the simulated messages.
type lab struct {
	s      *simulation
	c      *session
	pins   trust
	leader ed25519.PrivateKey
	nodes  map[string]*agent
	f      provider
	p      signed[proof]
}

func identity(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pub, key
}

func newLab(t *testing.T) *lab {
	t.Helper()
	s := example()
	s.isolate()
	s.v.Now = 1
	l := &lab{s: s, c: newSession(t, t.TempDir(), s), nodes: make(map[string]*agent)}
	l.pins = trust{dir: l.c.dir, agents: make(map[string]ed25519.PublicKey), leaders: make(map[uint64]ed25519.PublicKey)}
	l.pins.leaders[l.c.snapshot.Term], l.leader = identity(t)
	l.pins.provider, l.f.key = identity(t)
	l.f.state = *s.v.Provider
	l.pins.live = func() proof { return l.f.state }
	l.p = sign(l.f.key, l.f.state)
	for node, m := range s.v.Members {
		n := &agent{node: node, local: m}
		l.pins.agents[m.Principal], n.key = identity(t)
		l.nodes[node] = n
	}
	l.step(t, nil)
	l.step(t, nil)
	requireState(t, l.c.snapshot, prepare, false, 0)
	return l
}

func (l *lab) elect(t *testing.T) {
	t.Helper()
	l.c = restart(t, l.c.dir, l.s.v.Current)
	l.pins.leaders[l.c.snapshot.Term], l.leader = identity(t)
}

// Sign only the new work returned by a successful journal commit.
func (l *lab) step(t *testing.T, ack *signed[receipt]) []signed[grant] {
	t.Helper()
	work, err := l.pins.reconcile(l.c, l.s.v, l.p, ack)
	if err != nil {
		t.Fatal(err)
	}
	j := l.c.snapshot
	var batch []signed[grant]
	for _, d := range work {
		g := grant{For: j.Attempt, Term: j.Term, Phase: j.Phase, Plan: j.Plan, Work: d,
			Expires: min(j.Deadline, l.p.Payload.Expires, l.s.v.Now+5)}
		batch = append(batch, sign(l.leader, g))
	}
	return batch
}

func (l *lab) confirm(t *testing.T, node string) []signed[grant] {
	t.Helper()
	ack := sign(l.nodes[node].key, replyFor(l.s, l.c, node).Reply)
	return l.step(t, &ack)
}

func (l *lab) prepare(t *testing.T) []signed[grant] {
	t.Helper()
	l.confirm(t, "B")
	l.confirm(t, "C")
	batch := l.confirm(t, "D")
	requireState(t, l.c.snapshot, reset, false, 2)
	if len(batch) != 2 || batch[0].Payload.Work.Target != "B" || batch[1].Payload.Work.Target != "C" {
		t.Fatal("expected one grant per mounted node")
	}
	return batch
}

func (l *lab) reset(t *testing.T, cmd signed[grant]) signed[receipt] {
	t.Helper()
	ack, err := l.nodes[cmd.Payload.Work.Target].reset(&l.pins, l.s.v, l.p, cmd)
	if err != nil {
		t.Fatal(err)
	}
	return ack
}

func TestAuthDelivery(t *testing.T) {
	l := newLab(t)
	cmd := l.prepare(t)
	b := l.reset(t, cmd[0])
	duplicate := l.reset(t, cmd[0])
	if b.Payload != duplicate.Payload || !bytes.Equal(b.Signature, duplicate.Signature) || l.nodes["B"].resets != 1 {
		t.Fatal("duplicate did not return the original receipt")
	}
	c := l.reset(t, cmd[1])
	l.step(t, &c)
	l.elect(t)
	// The old leader's command has expired but the original evidence survives.
	l.s.v.Now = cmd[0].Payload.Expires
	l.s.v.OldTransportsGone = true
	l.confirm(t, "D")
	l.step(t, &c)
	requireState(t, l.c.snapshot, reset, false, 2)
	work := l.step(t, &b)
	if len(work) != 1 {
		t.Fatal("missing attachment grant")
	}
	for range 2 {
		if err := l.f.attach(&l.pins, l.s.v, l.p, work[0]); err != nil {
			t.Fatal(err)
		}
	}
	if l.f.attachments != 1 || l.nodes["C"].resets != 1 || l.nodes["D"].resets != 0 {
		t.Fatal("unexpected simulated effects")
	}
}

func TestAuthImpersonation(t *testing.T) {
	l := newLab(t)
	cmd := l.prepare(t)
	b := l.reset(t, cmd[0])
	fake := sign(l.nodes["C"].key, b.Payload)
	tampered := b
	tampered.Payload.Result.NLM = false
	for _, ack := range []signed[receipt]{fake, tampered, sign(l.f.key, b.Payload), {Payload: b.Payload}} {
		if _, err := l.pins.reconcile(l.c, l.s.v, l.p, &ack); !errors.Is(err, errDenied) {
			t.Fatalf("accepted unverified node reply: %v", err)
		}
	}
	if len(l.c.snapshot.Replies[reset]) != 0 {
		t.Fatal("unverified reply counted")
	}
	l.step(t, &b)
}
func (l *lab) transfer(t *testing.T) signed[grant] {
	t.Helper()
	for _, cmd := range l.prepare(t) {
		ack := l.reset(t, cmd)
		l.step(t, &ack)
	}
	l.s.v.OldTransportsGone = true
	work := l.confirm(t, "D")
	requireState(t, l.c.snapshot, reclaim, false, 3)
	if len(work) != 1 || work[0].Payload.Work != (decision{attach, l.s.v.Current.Successor}) {
		t.Fatal("expected one attachment grant")
	}
	return work[0]
}

// Deliver the same invalid authorizations to each endpoint. An error alone
// is insufficient if it arrives after the effect.
func TestAuthExecution(t *testing.T) {
	cases := map[string]func(*testing.T, *lab, *signed[grant]){
		"delayed-after-election": func(t *testing.T, l *lab, cmd *signed[grant]) {
			l.elect(t)
		},
		"old-key-claims-new-term": func(t *testing.T, l *lab, cmd *signed[grant]) {
			old := l.leader
			l.elect(t)
			cmd.Payload.Term = l.c.snapshot.Term
			*cmd = sign(old, cmd.Payload)
		},
		"new-leader-reissues-history": func(t *testing.T, l *lab, cmd *signed[grant]) {
			l.elect(t)
			cmd.Payload.Term = l.c.snapshot.Term
			*cmd = sign(l.leader, cmd.Payload)
		},
		"expired-grant": func(t *testing.T, l *lab, cmd *signed[grant]) {
			l.s.v.Now = cmd.Payload.Expires
		},
		"expired-proof": func(t *testing.T, l *lab, cmd *signed[grant]) {
			l.f.state.Expires = l.s.v.Now
			l.s.v.Provider.Expires = l.s.v.Now
			l.p = sign(l.f.key, l.f.state)
		},
		"revoked-fence": func(t *testing.T, l *lab, cmd *signed[grant]) {
			l.f.state.StateExclusive = false
		},
		"provider-advanced-epoch": func(t *testing.T, l *lab, cmd *signed[grant]) {
			l.f.state.For.Epoch++
		},
		"agent-signed-proof": func(t *testing.T, l *lab, cmd *signed[grant]) {
			l.p = sign(l.nodes["C"].key, l.f.state)
		},
		"provider-signed-grant": func(t *testing.T, l *lab, cmd *signed[grant]) {
			*cmd = sign(l.f.key, cmd.Payload)
		},
		"modified-expiry": func(t *testing.T, l *lab, cmd *signed[grant]) {
			cmd.Payload.Expires++
		},
		"wrong-plan": func(t *testing.T, l *lab, cmd *signed[grant]) {
			cmd.Payload.Plan = "another plan"
			*cmd = sign(l.leader, cmd.Payload)
		},
		"wrong-phase": func(t *testing.T, l *lab, cmd *signed[grant]) {
			cmd.Payload.Phase = prepare
			*cmd = sign(l.leader, cmd.Payload)
		},
		"wrong-volume": func(t *testing.T, l *lab, cmd *signed[grant]) {
			cmd.Payload.For.Data = "other volume"
			*cmd = sign(l.leader, cmd.Payload)
		},
		"wrong-target": func(t *testing.T, l *lab, cmd *signed[grant]) {
			cmd.Payload.Work.Target = "C"
			*cmd = sign(l.leader, cmd.Payload)
		},
		"blocked-on-disk": func(t *testing.T, l *lab, cmd *signed[grant]) {
			l.s.v.AdmissionClosed = false
			l.step(t, nil)
			l.s.v.AdmissionClosed = true
		},
	}
	for name, change := range cases {
		t.Run("agent/"+name, func(t *testing.T) {
			l := newLab(t)
			cmd := l.prepare(t)[0]
			change(t, l, &cmd)
			b := l.nodes["B"]
			_, err := b.reset(&l.pins, l.s.v, l.p, cmd)
			if !errors.Is(err, errDenied) || b.resets != 0 || b.saved != nil {
				t.Fatalf("resets=%d err=%v", b.resets, err)
			}
		})
		t.Run("provider/"+name, func(t *testing.T) {
			l := newLab(t)
			cmd := l.transfer(t)
			change(t, l, &cmd)
			err := l.f.attach(&l.pins, l.s.v, l.p, cmd)
			if !errors.Is(err, errDenied) || l.f.attachments != 0 {
				t.Fatalf("attachments=%d err=%v", l.f.attachments, err)
			}
		})
	}
}

func TestAuthLocalIdentity(t *testing.T) {
	l := newLab(t)
	cmd := l.prepare(t)[0]
	for name, change := range map[string]func(*agent){
		"reboot":          func(n *agent) { n.local.Boot = "new boot" },
		"replaced-socket": func(n *agent) { n.local.Plan = "different cookie" },
		"other-node-key":  func(n *agent) { n.key = l.nodes["C"].key },
	} {
		t.Run(name, func(t *testing.T) {
			b := *l.nodes["B"]
			change(&b)
			if _, err := b.reset(&l.pins, l.s.v, l.p, cmd); !errors.Is(err, errDenied) || b.resets != 0 {
				t.Fatalf("resets=%d err=%v", b.resets, err)
			}
		})
	}
}

func TestAuthAttachmentGates(t *testing.T) {
	l := newLab(t)
	l.prepare(t)
	j := l.c.snapshot
	early := sign(l.leader, grant{For: j.Attempt, Term: j.Term, Phase: j.Phase, Plan: j.Plan,
		Work: decision{attach, j.Attempt.Successor}, Expires: j.Deadline})
	if err := l.f.attach(&l.pins, l.s.v, l.p, early); !errors.Is(err, errDenied) || l.f.attachments != 0 {
		t.Fatalf("premature attachment: %v", err)
	}

	l = newLab(t)
	cmd := l.transfer(t)
	l.s.v.OldTransportsGone = false
	if err := l.f.attach(&l.pins, l.s.v, l.p, cmd); !errors.Is(err, errDenied) || l.f.attachments != 0 {
		t.Fatalf("old transport returned: %v", err)
	}
}

func TestAuthProviderIdentity(t *testing.T) {
	l := newLab(t)
	rev := l.c.snapshot.Revision
	fake := sign(l.leader, l.f.state)
	if _, err := l.pins.reconcile(l.c, l.s.v, fake, nil); !errors.Is(err, errDenied) || l.c.snapshot.Revision != rev {
		t.Fatalf("accepted fencing proof from coordinator: %v", err)
	}
}
