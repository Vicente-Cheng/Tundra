package fencing

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// One enrolled volume pair. Only the provider record survives a restart.
// The clock, actual infrastructure and journal are independent test inputs.
type record struct {
	Epoch    uint64
	Fence    FenceRequest
	Grant    *Grant
	Standard *StandardGrant
}

type fixture struct {
	now      time.Time
	isolated bool
	fence    FenceRequest
	approved RecoveryRequest
	ordinary StandardRequest
	issued   int
	launches int
}

type adapter struct {
	mu    sync.Mutex
	state record
	live  *fixture
}

var _ Provider = (*adapter)(nil)

func newAdapter() *adapter {
	op := operation()
	return &adapter{
		state: record{Epoch: op.PreviousEpoch},
		live:  &fixture{now: now, fence: FenceRequest{op, Decision{"hold", 8, now.Add(time.Minute)}}},
	}
}

// Round-trip only committed state. Keep no pointers to prior responses.
func (a *adapter) restart(t *testing.T) *adapter {
	t.Helper()
	data, err := json.Marshal(a.state)
	if err != nil {
		t.Fatal(err)
	}
	next := &adapter{live: a.live}
	if err := json.Unmarshal(data, &next.state); err != nil {
		t.Fatal(err)
	}
	return next
}

func (a *adapter) Fence(ctx context.Context, r FenceRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.Check(a.live.fence, a.live.now); err != nil {
		return err
	}
	if a.state.Fence.canonical() == r.canonical() && a.state.Epoch == r.Operation.PreviousEpoch+1 {
		return nil
	}
	if a.state.Epoch != r.Operation.PreviousEpoch || a.state.Fence != (FenceRequest{}) {
		return ErrConflict
	}
	a.state.Epoch++
	a.state.Fence = r
	return nil
}

func (a *adapter) observe(op Operation) (Status, error) {
	if a.state.Fence.Operation != op || a.state.Epoch != op.PreviousEpoch+1 {
		return Status{}, ErrConflict
	}
	if !a.live.isolated {
		return Status{}, ErrPending
	}
	// The simulated infrastructure reports its own proof, never the one
	// supplied in a grant request. Expiry is fixed across retries.
	p := recovery().Proof
	if err := p.Check(op, a.live.now); err != nil {
		return Status{}, err
	}
	s := Status{Proof: p}
	if a.state.Standard != nil {
		g := *a.state.Standard
		s.Standard = &g
	}
	if a.state.Grant != nil {
		g := *a.state.Grant
		s.Recovery = &g
	}
	return s, nil
}

func (a *adapter) Observe(ctx context.Context, op Operation) (Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	s, err := a.observe(op)
	if err == nil && s.Standard != nil {
		if err := s.CheckStandard(a.live.ordinary, a.live.now); err != nil {
			return Status{}, err
		}
	}
	return s, err
}

func (a *adapter) GrantRecovery(ctx context.Context, r RecoveryRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s, err := a.observe(r.Proof.Operation)
	if err != nil {
		return err
	}
	if s.Recovery != nil && s.Recovery.Request.canonical() == r.canonical() {
		return s.CheckStart(r.Proof.Operation, r.Proof.Operation.Successor, s.Recovery.Ref, a.live.now)
	}
	if err := s.CheckGrant(r, a.live.approved, a.live.now); err != nil {
		return err
	}
	expires := r.Decision.ExpiresAt
	if r.Proof.ExpiresAt.Before(expires) {
		expires = r.Proof.ExpiresAt
	}
	a.state.Grant = &Grant{Ref: "grant-8", Request: r, ExpiresAt: expires}
	a.live.issued++
	return nil
}

func TestRestartAndLostResponses(t *testing.T) {
	ctx := t.Context()
	a := newAdapter()
	f := a.live.fence
	op := f.Operation
	if err := a.Fence(ctx, f); err != nil {
		t.Fatal(err)
	}
	// Lose the acknowledgement. A successful Fence is not an isolation proof.
	a = a.restart(t)
	if _, err := a.Observe(ctx, op); !errors.Is(err, ErrPending) {
		t.Fatalf("expected pending fence: %v", err)
	}
	if err := a.Fence(ctx, f); err != nil || a.state.Epoch != 8 {
		t.Fatalf("fence replay: epoch=%d err=%v", a.state.Epoch, err)
	}
	a.live.isolated = true
	s, err := a.Observe(ctx, op)
	if err != nil || s.CheckReset(op, now) != nil {
		t.Fatalf("expected reset eligibility: %v", err)
	}
	r := recovery()
	if err := a.GrantRecovery(ctx, r); !errors.Is(err, ErrConflict) {
		t.Fatalf("no independent reset decision: %v", err)
	}
	a.live.approved = r
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- a.GrantRecovery(ctx, r) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	// Lose the grant response. The next provider must return the same grant.
	a = a.restart(t)
	if err := a.GrantRecovery(ctx, r); err != nil || a.live.issued != 1 {
		t.Fatalf("issued %d grants, err=%v", a.live.issued, err)
	}
	s, err = a.Observe(ctx, op)
	if err != nil || s.CheckStart(op, op.Successor, "grant-8", now) != nil {
		t.Fatalf("committed grant not observable: %v", err)
	}
	a.live.now = s.Recovery.ExpiresAt
	observed, err := a.restart(t).Observe(ctx, op)
	if err != nil || !errors.Is(observed.CheckStart(op, op.Successor, "grant-8", a.live.now), ErrDenied) {
		t.Fatalf("expired grant survived restart: %v", err)
	}
	a.live.isolated = false
	if _, err := a.restart(t).Observe(ctx, op); !errors.Is(err, ErrPending) {
		t.Fatalf("used persisted grant without live isolation: %v", err)
	}
}

func TestRestartRejectsStaleCommands(t *testing.T) {
	ctx := t.Context()
	a := newAdapter()
	f := a.live.fence
	if err := a.Fence(ctx, f); err != nil {
		t.Fatal(err)
	}
	a.live.isolated = true
	r := recovery()
	a.live.approved = r
	a = a.restart(t)
	a.live.approved.Decision.Term++
	if err := a.GrantRecovery(ctx, r); !errors.Is(err, ErrConflict) {
		t.Fatalf("previous leader's delayed grant: %v", err)
	}
	a.live.fence.Operation.ID = "competing-attempt"
	if err := a.Fence(ctx, a.live.fence); !errors.Is(err, ErrConflict) {
		t.Fatalf("reused an old epoch: %v", err)
	}
	if err := a.Fence(ctx, f); !errors.Is(err, ErrConflict) {
		t.Fatalf("previous leader's fence: %v", err)
	}
	a.live.now = r.Decision.ExpiresAt
	if err := a.GrantRecovery(ctx, a.live.approved); !errors.Is(err, ErrDenied) {
		t.Fatalf("expired authorization: %v", err)
	}
	if a.live.issued != 0 || a.state.Epoch != 8 {
		t.Fatal("stale request changed ownership")
	}
}
