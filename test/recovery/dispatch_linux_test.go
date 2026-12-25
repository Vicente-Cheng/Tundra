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
