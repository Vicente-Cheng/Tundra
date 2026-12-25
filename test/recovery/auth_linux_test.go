package main

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"slices"
)

// The simulator pins distinct public keys for each role. A receiver never
// accepts a verification key or a sender identity supplied by a message.
type signed[T proof | receipt | grant] struct {
	Payload   T
	Signature []byte
}

func sign[T proof | receipt | grant](key ed25519.PrivateKey, payload T) signed[T] {
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return signed[T]{payload, ed25519.Sign(key, data)}
}

func (m signed[T]) valid(key ed25519.PublicKey) bool {
	data, err := json.Marshal(m.Payload)
	return err == nil && len(key) == ed25519.PublicKeySize && ed25519.Verify(key, data, m.Signature)
}

type grant struct {
	For     attempt
	Term    uint64
	Phase   phase
	Plan    string
	Work    decision
	Expires int
}

type trust struct {
	dir      string
	provider ed25519.PublicKey
	live     func() proof // authoritative state, independent of the delivered proof
	leaders  map[uint64]ed25519.PublicKey
	agents   map[string]ed25519.PublicKey // enrolled principal -> public key
}

var errDenied = errors.New("recovery authorization denied")

// An older signed proof may still be within its lifetime after isolation
// has been revoked. Compare the delivered proof with a fresh provider read.
func (a *trust) current(v view, p signed[proof]) bool {
	return p.valid(a.provider) && v.Provider != nil && p.Payload == *v.Provider && p.Payload == a.live()
}

// An original receipt remains useful across elections. The coordinator checks
// its attempt, boot, phase, plan and result after authenticating the sender.
func (a *trust) reconcile(c *session, v view, p signed[proof], ack *signed[receipt]) ([]decision, error) {
	if !a.current(v, p) {
		return nil, errDenied
	}
	var msg *message
	if ack != nil {
		m, ok := c.snapshot.Members[ack.Payload.Node]
		if !ok || !ack.valid(a.agents[m.Principal]) {
			return nil, errDenied
		}
		msg = &message{Principal: m.Principal, Reply: ack.Payload}
	}
	return c.step(v, msg)
}

// Serialize the final check and the simulated effect with elections and
// journal updates. The endpoint chooses the expected action and target.
func (a *trust) execute(v view, p signed[proof], cmd signed[grant], want decision, apply func(*journal) error) error {
	return withLock(a.dir, func(_ *os.File) error {
		j, err := loadJournal(a.dir, v.Current)
		if err != nil {
			return err
		}
		g := cmd.Payload
		if !cmd.valid(a.leaders[j.Term]) || g.Term != j.Term || g.For != j.Attempt ||
			g.Phase != j.Phase || g.Plan != j.Plan || g.Work != want ||
			!slices.Contains(j.Decisions[j.TermStart:], want) {
			return errDenied
		}
		if !a.current(v, p) || j.Blocked != "" || v.Offline != "" || v.Now < j.LastTick ||
			v.Now >= g.Expires || j.invalid(v) != "" {
			return errDenied
		}
		return apply(j)
	})
}

// One agent per enrolled node, scoped to one frozen attempt. The local mount
// plan includes the original socket cookies for both transports.
type agent struct {
	node   string
	local  member
	key    ed25519.PrivateKey
	saved  *signed[receipt]
	resets int
}

func (n *agent) reset(a *trust, v view, p signed[proof], cmd signed[grant]) (signed[receipt], error) {
	var reply signed[receipt]
	err := a.execute(v, p, cmd, decision{resetSockets, n.node}, func(j *journal) error {
		if j.Phase != reset || n.local.Absent || n.local != j.Members[n.node] ||
			!matchesKey(n.key, a.agents[n.local.Principal]) {
			return errDenied
		}
		if n.saved == nil {
			n.resets++
			ack := sign(n.key, receipt{
				ID: j.Attempt.ID, Epoch: j.Attempt.Epoch, Phase: reset,
				Node: n.node, Boot: n.local.Boot, Plan: j.Plan,
				Result: result{NFS: true, NLM: true},
			})
			n.saved = &ack
		}
		reply = *n.saved
		reply.Signature = slices.Clone(reply.Signature)
		return nil
	})
	return reply, err
}

func matchesKey(key ed25519.PrivateKey, pin ed25519.PublicKey) bool {
	return len(key) == ed25519.PrivateKeySize && key.Public().(ed25519.PublicKey).Equal(pin)
}

type provider struct {
	key         ed25519.PrivateKey
	state       proof
	attachments int
}

func (f *provider) attach(a *trust, v view, p signed[proof], cmd signed[grant]) error {
	return a.execute(v, p, cmd, decision{attach, v.Current.Successor}, func(j *journal) error {
		if !matchesKey(f.key, a.provider) || j.Phase != reclaim || len(j.Replies[reset]) != len(j.Members) || v.Started != "" {
			return errDenied
		}
		if f.attachments == 0 {
			f.attachments++
		}
		return nil
	})
}
